package git

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// authCapturingServer answers every request with 401 and records the
// Authorization header of the last one.
func authCapturingServer(t *testing.T) (*httptest.Server, func() string, *atomic.Int32) {
	t.Helper()
	var (
		mu       sync.Mutex
		got      string
		requests atomic.Int32
	)
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		requests.Add(1)
		mu.Lock()
		got = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(nethttp.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return got
	}, &requests
}

func azureCredential(envVar string) *domain.Credential {
	return &domain.Credential{Type: domain.CredentialTypeGit, Username: azureReposAuthSentinel, Password: envVar}
}

// The Azure Repos workaround must send the header the environment variable
// holds, as docs/credentials.md describes, not basic auth wrapping it.
func TestAzureReposAuth_SendsDocumentedHeader(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(":my-pat"))

	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "documented export with header name", value: "Authorization: " + basic, want: basic},
		{name: "header name in another case", value: "authorization:" + basic, want: basic},
		{name: "header value only", value: basic, want: basic},
		{name: "surrounding whitespace", value: "  Authorization:  " + basic + "\n", want: basic},
		{name: "bearer token", value: "Authorization: Bearer abc.def", want: "Bearer abc.def"},
		{
			name:  "bare token stays basic auth password",
			value: "my-pat",
			want:  "Basic " + base64.StdEncoding.EncodeToString([]byte(azureReposAuthSentinel+":my-pat")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AIRGAPPER_TEST_REPO_AUTH_HEADER", tt.value)
			srv, got, _ := authCapturingServer(t)

			_, err := New(discardTestLogger()).Exists(context.Background(),
				domain.Endpoint{Repository: srv.URL + "/org/_git/repo"}, "main",
				azureCredential("AIRGAPPER_TEST_REPO_AUTH_HEADER"))
			require.Error(t, err, "the test server rejects every request")
			assert.Equal(t, tt.want, got())
		})
	}
}

func TestAzureReposAuth_ConfigErrorsNameTheVariableOnly(t *testing.T) {
	tests := []struct {
		name    string
		envVar  string
		value   *string
		wantErr string
	}{
		{name: "unset", envVar: "AIRGAPPER_TEST_UNSET_AUTH", wantErr: `"AIRGAPPER_TEST_UNSET_AUTH" is not set or empty`},
		{name: "empty", envVar: "AIRGAPPER_TEST_EMPTY_AUTH", value: ptr(""), wantErr: "is not set or empty"},
		{name: "header name only", envVar: "AIRGAPPER_TEST_NAME_ONLY", value: ptr("Authorization: "), wantErr: "is not set or empty"},
		{name: "line break", envVar: "AIRGAPPER_TEST_CRLF", value: ptr("Basic c2VjcmV0\r\nX-Evil: 1"), wantErr: "line break"},
		{name: "no variable named", envVar: "", wantErr: "must name the environment variable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value != nil {
				t.Setenv(tt.envVar, *tt.value)
			} else if tt.envVar != "" {
				require.NoError(t, os.Unsetenv(tt.envVar))
			}
			srv, _, requests := authCapturingServer(t)

			_, err := New(discardTestLogger()).Exists(context.Background(),
				domain.Endpoint{Repository: srv.URL + "/org/_git/repo"}, "main", azureCredential(tt.envVar))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), "c2VjcmV0", "the error must not reveal the value")
			assert.Zero(t, requests.Load(), "a misconfigured credential must not reach the remote")
		})
	}
}

func TestAzureReposAuth_StringHidesSecret(t *testing.T) {
	t.Setenv("AIRGAPPER_TEST_REPO_AUTH_HEADER", "Authorization: Basic c2VjcmV0LXBhdA==")

	auth, err := credToTransportAuth(azureCredential("AIRGAPPER_TEST_REPO_AUTH_HEADER"), "https://dev.azure.com/org/_git/repo")
	require.NoError(t, err)
	_, ok := auth.(http.AuthMethod)
	require.True(t, ok, "go-git's HTTP transport only accepts an http.AuthMethod, got %T", auth)
	assert.NotContains(t, auth.String(), "c2VjcmV0")
	assert.NotContains(t, auth.Name(), "c2VjcmV0")
	assert.Contains(t, auth.String(), "AIRGAPPER_TEST_REPO_AUTH_HEADER")
}

func TestSSHUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		url      string
		username string
		want     string
	}{
		{name: "ssh URL user", url: "ssh://alice@git.example.com/srv/repo.git", want: "alice"},
		{name: "scp-like user", url: "deploy@nas:repo.git", want: "deploy"},
		{name: "URL user wins over credential", url: "ssh://alice@git.example.com/repo.git", username: "bob", want: "alice"},
		{name: "credential username without URL user", url: "ssh://git.example.com/repo.git", username: "bob", want: "bob"},
		{name: "default", url: "ssh://git.example.com/repo.git", want: "git"},
		{name: "github scp-like", url: "git@github.com:org/repo.git", username: "octocat", want: "git"},
		{name: "unparsable URL", url: "ssh://[::1", username: "bob", want: "bob"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, sshUser(tt.url, &domain.Credential{Username: tt.username}))
		})
	}
}

// go-git ignores the user in an SSH URL once an auth method is set, so the key
// must be offered for the URL's user, as git does.
func TestSSHKeyAuth_LogsInAsURLUser(t *testing.T) {
	addr, users := recordingSSHServer(t)
	dir := t.TempDir()
	key := filepath.Join(dir, "id")
	writeTestSSHKey(t, key)

	tests := []struct {
		name     string
		url      string
		username string
		want     string
	}{
		{name: "ssh URL user", url: "ssh://alice@" + addr + "/srv/git/repo.git", want: "alice"},
		{name: "credential username", url: "ssh://" + addr + "/srv/git/repo.git", username: "bob", want: "bob"},
		{name: "default user", url: "ssh://" + addr + "/srv/git/repo.git", want: "git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(users())
			_, err := New(discardTestLogger()).Exists(context.Background(), domain.Endpoint{Repository: tt.url}, "main",
				&domain.Credential{Type: domain.CredentialTypeGit, Username: tt.username, SSHKeyPath: key})
			require.Error(t, err, "the test server denies every key")
			tried := users()[before:]
			require.NotEmpty(t, tried, "the client never offered a key: %v", err)
			for _, u := range tried {
				assert.Equal(t, tt.want, u)
			}
		})
	}
}

// recordingSSHServer starts an SSH server on localhost that records the user
// of every public key offered and denies them all. It points SSH_KNOWN_HOSTS
// at a file trusting its host key, so the test cannot be used in parallel.
func recordingSSHServer(t *testing.T) (string, func() []string) {
	t.Helper()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	require.NoError(t, err)

	var (
		mu    sync.Mutex
		users []string
	)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
		mu.Lock()
		users = append(users, c.User())
		mu.Unlock()
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _, _, _ = ssh.NewServerConn(c, cfg)
				_ = c.Close()
			}()
		}
	}()

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(ln.Addr().String())}, hostSigner.PublicKey())
	require.NoError(t, os.WriteFile(knownHosts, []byte(line+"\n"), 0o600))
	t.Setenv("SSH_KNOWN_HOSTS", knownHosts)

	return ln.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), users...)
	}
}

func discardTestLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func ptr[T any](v T) *T { return &v }
