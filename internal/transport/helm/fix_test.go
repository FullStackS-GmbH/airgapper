package helm

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/docker/reference"
	"helm.sh/helm/v4/pkg/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// fakeOCIRegistry is a minimal in-memory OCI distribution registry: enough for
// Helm's registry client to pull, for oras to push, and for containers/image
// to check manifests and list tags.
type fakeOCIRegistry struct {
	// username and password, when set, are required on every request.
	username, password string

	mu        sync.Mutex
	blobs     map[digest.Digest][]byte
	manifests map[string]fakeManifest // "repo@reference" -> manifest
	usersSeen []string                // basic-auth user names received
	uploads   int
}

type fakeManifest struct {
	mediaType string
	body      []byte
}

func newFakeOCIRegistry() *fakeOCIRegistry {
	return &fakeOCIRegistry{blobs: map[digest.Digest][]byte{}, manifests: map[string]fakeManifest{}}
}

func (r *fakeOCIRegistry) seenUsers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.usersSeen...)
}

// seedChart stores archive as a Helm OCI chart at repo:tag.
func (r *fakeOCIRegistry) seedChart(t *testing.T, repo, tag string, archive []byte) {
	t.Helper()
	config := []byte(`{"apiVersion":"v2","name":"demo","version":"1.0.0"}`)
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: registry.ConfigMediaType, Digest: digest.FromBytes(config), Size: int64(len(config))},
		Layers:    []ocispec.Descriptor{{MediaType: registry.ChartLayerMediaType, Digest: digest.FromBytes(archive), Size: int64(len(archive))}},
	})
	require.NoError(t, err)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[digest.FromBytes(config)] = config
	r.blobs[digest.FromBytes(archive)] = archive
	m := fakeManifest{mediaType: ocispec.MediaTypeImageManifest, body: manifest}
	r.manifests[repo+"@"+tag] = m
	r.manifests[repo+"@"+digest.FromBytes(manifest).String()] = m
}

func (r *fakeOCIRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	user, pass, hasAuth := req.BasicAuth()
	if hasAuth {
		r.usersSeen = append(r.usersSeen, user)
	}
	if r.username != "" && (!hasAuth || user != r.username || pass != r.password) {
		w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(req.URL.Path, "/v2/")
	if path == "" || path == "/v2" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if repo, ref, ok := strings.Cut(path, "/manifests/"); ok {
		r.serveManifest(w, req, repo, ref)
		return
	}
	if repo, _, ok := strings.Cut(path, "/blobs/uploads/"); ok {
		r.serveUpload(w, req, repo)
		return
	}
	if _, dgst, ok := strings.Cut(path, "/blobs/"); ok {
		data, found := r.blobs[digest.Digest(dgst)]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("Docker-Content-Digest", dgst)
		if req.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
		return
	}
	if repo, ok := strings.CutSuffix(path, "/tags/list"); ok {
		tags := []string{}
		for key := range r.manifests {
			if keyRepo, ref, _ := strings.Cut(key, "@"); keyRepo == repo && !strings.Contains(ref, ":") {
				tags = append(tags, ref)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (r *fakeOCIRegistry) serveManifest(w http.ResponseWriter, req *http.Request, repo, ref string) {
	if req.Method == http.MethodPut {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m := fakeManifest{mediaType: req.Header.Get("Content-Type"), body: body}
		dgst := digest.FromBytes(body)
		r.manifests[repo+"@"+ref] = m
		r.manifests[repo+"@"+dgst.String()] = m
		w.Header().Set("Docker-Content-Digest", dgst.String())
		w.WriteHeader(http.StatusCreated)
		return
	}
	m, ok := r.manifests[repo+"@"+ref]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", m.mediaType)
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(m.body).String())
	w.Header().Set("Content-Length", fmt.Sprint(len(m.body)))
	if req.Method == http.MethodGet {
		_, _ = w.Write(m.body)
	}
}

func (r *fakeOCIRegistry) serveUpload(w http.ResponseWriter, req *http.Request, repo string) {
	switch req.Method {
	case http.MethodPost:
		r.uploads++
		w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%d", repo, r.uploads))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		body, err := io.ReadAll(req.Body)
		want := digest.Digest(req.URL.Query().Get("digest"))
		if err != nil || want != digest.FromBytes(body) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.blobs[want] = body
		w.Header().Set("Docker-Content-Digest", want.String())
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// snapshotDir returns the relative path and content of every file below dir.
func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		files[rel] = string(data)
		return err
	}))
	return files
}

// Bug: pulling an OCI chart called Helm's Login, which wrote the source
// credential to $HELM_CONFIG_HOME/registry/config.json (or a keychain) and
// failed on a read-only or malformed config; the client also fell back to the
// Helm and Docker credential files for anything else.
func TestPullOCIChartKeepsCredentialsInMemory(t *testing.T) {
	archive := testChartArchive(t, "demo", "1.0.0")

	for _, tc := range []struct {
		name       string
		helmConfig string // content of $HELM_CONFIG_HOME/registry/config.json
		cred       *domain.Credential
		wantErr    bool
	}{
		{name: "credential is not persisted", cred: &domain.Credential{Username: "alice", Password: "s3cret"}},
		{name: "malformed Helm registry config is not read", helmConfig: "{not json", cred: &domain.Credential{Username: "alice", Password: "s3cret"}},
		{name: "ambient Docker credentials are not used", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newFakeOCIRegistry()
			reg.username, reg.password = "alice", "s3cret"
			reg.seedChart(t, "charts/demo", "1.0.0", archive)
			srv := httptest.NewServer(reg)
			t.Cleanup(srv.Close)
			host := strings.TrimPrefix(srv.URL, "http://")

			helmHome, dockerHome := t.TempDir(), t.TempDir()
			t.Setenv("HELM_CONFIG_HOME", helmHome)
			t.Setenv("DOCKER_CONFIG", dockerHome)
			if tc.helmConfig != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(helmHome, "registry"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(helmHome, "registry", "config.json"), []byte(tc.helmConfig), 0o600))
			}
			ambient := base64.StdEncoding.EncodeToString([]byte("ambient:ambient-secret"))
			require.NoError(t, os.WriteFile(filepath.Join(dockerHome, "config.json"),
				[]byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, ambient)), 0o600))
			helmBefore, dockerBefore := snapshotDir(t, helmHome), snapshotDir(t, dockerHome)

			src := domain.Endpoint{Registry: "oci://" + host, Repository: "charts/demo"}
			data, err := pullOCIChart(context.Background(), src, NormalizeOCIRef(src.Registry, src.Repository, "1.0.0"), tc.cred)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, archive, data)
			}

			assert.Equal(t, helmBefore, snapshotDir(t, helmHome), "the Helm config directory must not change")
			assert.Equal(t, dockerBefore, snapshotDir(t, dockerHome), "the Docker config directory must not change")
			assert.NotContains(t, reg.seenUsers(), "ambient", "credentials from ~/.docker/config.json must not be sent")
		})
	}
}

// Bug: the insecure and CA-cert HTTP clients used for Helm OCI registries were
// bare http.Transports without Proxy, so HTTPS_PROXY was ignored exactly for
// the private registries that sit behind corporate proxies.
func TestOCIRegistryClientsHonourProxyEnvironment(t *testing.T) {
	t.Parallel()

	tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsServer.Close)
	certDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(certDir, "ca.crt"),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw}), 0o600))
	caClient, err := caCertHTTPClient(certDir)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "https://registry.example.test/v2/", nil)
	wantProxy, wantErr := http.ProxyFromEnvironment(req)
	for name, client := range map[string]*http.Client{"insecure": insecureHTTPClient, "CA cert": caClient} {
		transport, ok := client.Transport.(*http.Transport)
		require.True(t, ok, name)
		require.NotNil(t, transport.Proxy, "%s: the transport must use the proxy from the environment", name)
		gotProxy, gotErr := transport.Proxy(req)
		assert.Equal(t, wantProxy, gotProxy, name)
		assert.Equal(t, wantErr, gotErr, name)
		assert.NotZero(t, transport.TLSHandshakeTimeout, "%s: default transport settings are kept", name)
	}
	assert.True(t, insecureHTTPClient.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify)
	assert.NotNil(t, caClient.Transport.(*http.Transport).TLSClientConfig.RootCAs)
	if cfg := http.DefaultTransport.(*http.Transport).TLSClientConfig; cfg != nil {
		assert.False(t, cfg.InsecureSkipVerify, "the shared default transport must not be modified")
		assert.Nil(t, cfg.RootCAs, "the shared default transport must not be modified")
	}
}

// Bug: an insecure plain-HTTP registry passed the containers/image destination
// check (which falls back to HTTP) but the oras push and the Helm pull only
// skipped TLS verification and kept speaking HTTPS to it.
func TestUsePlainHTTPProbesInsecureRegistries(t *testing.T) {
	t.Parallel()

	v2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	plain := httptest.NewServer(v2)
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(v2)
	t.Cleanup(secure.Close)
	missing := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(missing.Close)

	addr := func(s *httptest.Server) string { return s.Listener.Addr().String() }
	for _, tc := range []struct {
		name     string
		endpoint domain.Endpoint
		host     string
		want     bool
	}{
		{"insecure plain-HTTP registry", domain.Endpoint{Registry: "oci://registry.example.test", Insecure: true}, addr(plain), true},
		{"insecure HTTPS registry stays on HTTPS", domain.Endpoint{Registry: "oci://registry.example.test", Insecure: true}, addr(secure), false},
		{"insecure host that is no registry stays on HTTPS", domain.Endpoint{Registry: "oci://registry.example.test", Insecure: true}, addr(missing), false},
		{"verified endpoints are never downgraded", domain.Endpoint{Registry: "oci://registry.example.test"}, addr(plain), false},
		{"explicit http:// registry", domain.Endpoint{Registry: "oci://http://registry.example.test"}, "registry.example.test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, err := ociTransport(tc.endpoint)
			require.NoError(t, err)
			assert.Equal(t, tc.want, usePlainHTTP(context.Background(), tc.endpoint, tc.host, rt))
		})
	}
}

// nonLoopbackIPv4 returns an IPv4 address of a local interface that the Helm
// transport does not already treat as a local plain-HTTP registry.
func nonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skip("cannot list interface addresses:", err)
	}
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
			return ipNet.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4 address")
	return ""
}

// End-to-end form of the insecure plain-HTTP bug, on a non-loopback address
// so the localhost shortcut does not apply.
func TestInsecurePlainHTTPRegistryPushAndPull(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", net.JoinHostPort(nonLoopbackIPv4(t), "0"))
	if err != nil {
		t.Skip("cannot listen on a non-loopback address:", err)
	}
	host := ln.Addr().String()
	for _, scheme := range []string{"http", "https"} {
		// Through a proxy the HTTPS attempts take seconds each and the result
		// depends on the proxy, not on this code.
		if proxy, _ := http.ProxyFromEnvironment(httptest.NewRequest(http.MethodGet, scheme+"://"+host+"/v2/", nil)); proxy != nil {
			_ = ln.Close()
			t.Skipf("a proxy is configured for %s://%s", scheme, host)
		}
	}
	reg := newFakeOCIRegistry()
	srv := httptest.NewUnstartedServer(reg)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	archive := testChartArchive(t, "demo", "1.2.3")
	endpoint := domain.Endpoint{Registry: "oci://" + host, Repository: "charts/demo", Insecure: true}
	ctx := context.Background()

	exists, err := New(discardTestLogger()).Exists(ctx, endpoint, "1.2.3", nil)
	require.NoError(t, err)
	assert.False(t, exists)

	require.NoError(t, pushChart(ctx, archive, endpoint, "1.2.3", nil, ""), "push must reach the insecure plain-HTTP registry")

	exists, err = New(discardTestLogger()).Exists(ctx, endpoint, "1.2.3", nil)
	require.NoError(t, err)
	assert.True(t, exists)

	pulled, err := pullOCIChart(ctx, endpoint, NormalizeOCIRef(endpoint.Registry, endpoint.Repository, "1.2.3"), nil)
	require.NoError(t, err, "pull must reach the insecure plain-HTTP registry")
	assert.Equal(t, archive, pulled)
}

// Bug: an "http://host" destination was pushed to over plain HTTP, but the
// destination check (given "oci://http://host") kept the scheme in the
// reference and failed with "invalid reference format".
func TestHTTPSchemeDestinationIsCheckedAndListed(t *testing.T) {
	t.Parallel()

	reg := newFakeOCIRegistry()
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)

	ctx := context.Background()
	tr := New(discardTestLogger())
	destination := domain.Endpoint{Registry: srv.URL, Repository: "charts/demo"}
	checked := domain.Endpoint{Registry: "oci://" + srv.URL, Repository: "charts/demo"} // as the sync check passes it

	exists, err := tr.Exists(ctx, checked, "1.2.3", nil)
	require.NoError(t, err)
	assert.False(t, exists)

	require.NoError(t, pushChart(ctx, testChartArchive(t, "demo", "1.2.3"), destination, "1.2.3", nil, ""))

	exists, err = tr.Exists(ctx, checked, "1.2.3", nil)
	require.NoError(t, err)
	assert.True(t, exists)

	versions, err := tr.ListVersions(ctx, checked, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.2.3"}, versions)
}

func TestRegistryStringsDropSchemes(t *testing.T) {
	t.Parallel()

	for registry, want := range map[string]string{
		"oci://http://registry.corp:5000/": "registry.corp:5000",
		"oci://https://registry.corp/team": "registry.corp/team",
		"http://registry.corp:5000":        "registry.corp:5000",
		"oci://nexus":                      "nexus",
		"registry.corp/":                   "registry.corp",
	} {
		assert.Equal(t, want, extractHost(registry), registry)
	}
	assert.Equal(t, "oci://ghcr.io/org/demo:1.0.0", NormalizeOCIRef("https://ghcr.io/org", "demo", "1.0.0"))
	assert.Equal(t, "registry.corp:5000", registryHost("oci://http://registry.corp:5000/team"))

	for registry, want := range map[string]bool{
		"oci://http://registry.corp:5000": true,
		"http://registry.corp:5000":       true,
		"oci://localhost:5000":            true,
		"localhost:5000":                  true,
		"oci://https://localhost:5000":    false,
		"oci://registry.corp":             false,
		"https://registry.corp":           false,
	} {
		assert.Equal(t, want, needsPlainHTTP(registry), registry)
	}
}

// Bug: Exists and ListVersions parsed destination references with Docker
// normalization, so a single-label registry host such as "nexus" became the
// Docker Hub namespace docker.io/nexus: the check (with the destination
// credentials) went to Docker Hub while the push went to "nexus".
func TestParseOCIRefKeepsRegistryHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in, wantDomain, wantRef string
	}{
		{"nexus/charts/demo:1.0.0", "nexus", "nexus/charts/demo:1.0.0"},
		{"harbor/demo", "harbor", "harbor/demo:latest"},
		{"nexus:8443/charts/demo:1.0.0", "nexus:8443", "nexus:8443/charts/demo:1.0.0"},
		{"registry.corp/team/demo:1.0.0_build", "registry.corp", "registry.corp/team/demo:1.0.0_build"},
		{"localhost:5000/demo:1", "localhost:5000", "localhost:5000/demo:1"},
		{"docker.io/bitnamicharts/nginx:18.0.0", "docker.io", "docker.io/bitnamicharts/nginx:18.0.0"},
	} {
		ref, err := parseOCIRef(tc.in)
		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.wantDomain, reference.Domain(ref.DockerReference()), tc.in)
		assert.Equal(t, tc.wantRef, ref.DockerReference().String(), tc.in)
	}
	for _, bad := range []string{"nexus_1/demo:1", "nexus/Demo:1", "nexus/demo:bad tag"} {
		_, err := parseOCIRef(bad)
		assert.Error(t, err, bad)
	}
}

// Bug: the per-version digest in index.yaml was ignored, so an archive from
// the chart URL (possibly on another host than the index) was mirrored
// unchecked, while Helm's own downloader rejects a mismatch.
func TestLegacyIndexDigestIsVerified(t *testing.T) {
	t.Parallel()

	published := testChartArchive(t, "demo", "1.0.0")
	tampered := append(testChartArchive(t, "demo", "1.0.0"), 0) // still loads, different bytes
	sum := sha256.Sum256(published)

	for _, tc := range []struct {
		name    string
		digest  string
		served  []byte
		wantErr string
	}{
		{name: "matching digest", digest: fmt.Sprintf("%x", sum), served: published},
		{name: "matching digest with algorithm", digest: fmt.Sprintf("sha256:%x", sum), served: published},
		{name: "no digest in index", served: tampered},
		{name: "mismatching archive", digest: fmt.Sprintf("%x", sum), served: tampered, wantErr: "digest mismatch"},
		{name: "invalid digest", digest: "not-hex", served: published, wantErr: "invalid chart digest"},
		{name: "unsupported algorithm", digest: "sha512:" + strings.Repeat("ab", 64), served: published, wantErr: "unsupported chart digest algorithm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/index.yaml" {
					digestLine := ""
					if tc.digest != "" {
						digestLine = "\n    digest: " + tc.digest
					}
					_, _ = fmt.Fprintf(w, "entries:\n  demo:\n  - version: 1.0.0%s\n    urls: [demo-1.0.0.tgz]\n", digestLine)
					return
				}
				_, _ = w.Write(tc.served)
			}))
			t.Cleanup(srv.Close)

			data, _, err := New(discardTestLogger()).pullLegacyChart(context.Background(), domain.Endpoint{Registry: srv.URL, Repository: "demo"}, "1.0.0", nil, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, data)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.served, data)
		})
	}
}

// The index digest also covers archives the index lists as OCI references,
// as in Helm's downloader.
func TestLegacyIndexDigestIsVerifiedForOCIURLs(t *testing.T) {
	t.Parallel()

	archive := testChartArchive(t, "demo", "1.0.0")
	reg := newFakeOCIRegistry()
	reg.seedChart(t, "charts/demo", "1.0.0", archive)
	ociSrv := httptest.NewServer(reg)
	t.Cleanup(ociSrv.Close)
	ociHost := strings.TrimPrefix(ociSrv.URL, "http://")

	for name, tc := range map[string]struct {
		digest  [32]byte
		wantErr bool
	}{
		"matching":    {digest: sha256.Sum256(archive)},
		"mismatching": {digest: sha256.Sum256([]byte("other")), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, "entries:\n  demo:\n  - version: 1.0.0\n    digest: %x\n    urls: [oci://%s/charts/demo:1.0.0]\n", tc.digest, ociHost)
			}))
			t.Cleanup(index.Close)

			data, _, err := New(discardTestLogger()).pullLegacyChart(context.Background(), domain.Endpoint{Registry: index.URL, Repository: "demo"}, "1.0.0", nil, nil)
			if tc.wantErr {
				require.ErrorIs(t, err, errChartDigestMismatch)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, archive, data)
		})
	}
}

// tlsConfigOf returns the TLS configuration of an *http.Transport round
// tripper, for assertions.
func tlsConfigOf(t *testing.T, rt http.RoundTripper) *tls.Config {
	t.Helper()
	transport, ok := rt.(*http.Transport)
	require.True(t, ok)
	return transport.TLSClientConfig
}

func TestOCITransportSelection(t *testing.T) {
	t.Parallel()

	rt, err := ociTransport(domain.Endpoint{Registry: "registry.corp"})
	require.NoError(t, err)
	assert.Same(t, http.DefaultTransport, rt)

	rt, err = ociTransport(domain.Endpoint{Registry: "registry.corp", Insecure: true, CACertPath: "/does/not/exist"})
	require.NoError(t, err, "insecure takes precedence over the CA directory")
	assert.True(t, tlsConfigOf(t, rt).InsecureSkipVerify)

	_, err = ociTransport(domain.Endpoint{Registry: "registry.corp", CACertPath: t.TempDir()})
	assert.ErrorContains(t, err, "ca.crt")
}
