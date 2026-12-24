package registrytest_test

import (
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

func TestRegistryImageRoundTrip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts []registrytest.Option
	}{
		{name: "tls"},
		{name: "plain http", opts: []registrytest.Option{registrytest.WithPlainHTTP()}},
		{name: "tls with basic auth", opts: []registrytest.Option{registrytest.WithBasicAuth("alice", "s3cret")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := registrytest.New(t, tc.opts...)

			assert.Empty(t, reg.Tags(t, "app"), "unknown repository has no tags")
			assert.False(t, reg.HasManifest(t, "app", "v1"))

			digest := reg.PushImage(t, "app", "v1")
			assert.True(t, reg.HasManifest(t, "app", "v1"))
			assert.True(t, reg.HasManifest(t, "app", digest), "digest references resolve too")
			assert.Equal(t, digest, reg.Digest(t, "app", "v1"))
			assert.NotEqual(t, digest, reg.PushImage(t, "app", "v2"), "every push is new content")
			assert.Equal(t, []string{"v1", "v2"}, reg.Tags(t, "app"))
			assert.Positive(t, reg.Writes())
			assert.GreaterOrEqual(t, reg.Requests(), reg.Writes())
		})
	}
}

func TestRegistryIndex(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t)

	digest := reg.PushIndex(t, "multi", "v1", "linux/amd64", "linux/arm64", "linux/arm/v7")

	assert.Equal(t, digest, reg.Digest(t, "multi", "v1"))
	assert.Equal(t, []string{"linux/amd64", "linux/arm/v7", "linux/arm64"}, reg.IndexPlatforms(t, "multi", "v1"))
	for _, entry := range reg.Index(t, "multi", "v1") {
		assert.True(t, reg.HasManifest(t, "multi", entry.Digest), "index entry %s must be stored", entry.Platform)
	}
}

func TestRegistryEndpoints(t *testing.T) {
	t.Parallel()
	tlsReg := registrytest.New(t, registrytest.WithBasicAuth("alice", "s3cret"))
	plainReg := registrytest.New(t, registrytest.WithPlainHTTP())

	ep := tlsReg.Endpoint("team/app")
	assert.Equal(t, domain.Endpoint{Registry: tlsReg.Host, Repository: "team/app", CACertPath: tlsReg.CACertDir}, ep)
	pemData, err := os.ReadFile(filepath.Join(tlsReg.CACertDir, "ca.crt"))
	require.NoError(t, err)
	assert.Contains(t, string(pemData), "BEGIN CERTIFICATE")

	assert.Equal(t, domain.Endpoint{Registry: tlsReg.Host, Repository: "team/app", Insecure: true}, tlsReg.InsecureEndpoint("team/app"))
	assert.Equal(t, domain.Endpoint{Registry: plainReg.Host, Repository: "app", Insecure: true}, plainReg.Endpoint("app"))
	assert.Empty(t, plainReg.CACertDir)

	assert.Equal(t, tlsReg.Host+"/team/app:v1", tlsReg.Ref("team/app", "v1"))
	assert.Equal(t, tlsReg.Host+"/team/app@sha256:abc", tlsReg.Ref("team/app", "sha256:abc"))
	assert.Equal(t,
		domain.Credential{Name: "reg", Type: domain.CredentialTypeImage, Username: "alice", Password: "s3cret"},
		tlsReg.Credential("reg", domain.CredentialTypeImage))
	assert.Contains(t, tlsReg.String(), "https://"+tlsReg.Host)
	assert.Contains(t, plainReg.String(), "http://"+plainReg.Host)
}

func TestRegistryBasicAuthRejectsAnonymousAndWrongCredentials(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t, registrytest.WithBasicAuth("alice", "s3cret"))

	for _, tc := range []struct {
		name       string
		user, pass string
		want       int
	}{
		{name: "anonymous", want: http.StatusUnauthorized},
		{name: "wrong password", user: "alice", pass: "nope", want: http.StatusUnauthorized},
		{name: "valid", user: "alice", pass: "s3cret", want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, reg.Server.URL+"/v2/", nil)
			require.NoError(t, err)
			if tc.user != "" {
				req.SetBasicAuth(tc.user, tc.pass)
			}
			resp, err := reg.Server.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, tc.want, resp.StatusCode)
			if tc.want == http.StatusUnauthorized {
				assert.Equal(t, `Basic realm="registrytest"`, resp.Header.Get("WWW-Authenticate"))
			}
		})
	}
}

func TestRegistryMiddlewareSeesEveryRequest(t *testing.T) {
	t.Parallel()
	var seen atomic.Int64
	reg := registrytest.New(t, registrytest.WithMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen.Add(1)
			next.ServeHTTP(w, r)
		})
	}))

	reg.PushImage(t, "app", "v1")

	assert.Equal(t, reg.Requests(), seen.Load())
}

func TestRegistriesHaveDistinctCAs(t *testing.T) {
	t.Parallel()
	a, b := registrytest.New(t), registrytest.New(t)

	get := func(client *http.Client, url string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/v2/", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	require.NoError(t, get(a.Server.Client(), a.Server.URL))
	assert.ErrorContains(t, get(a.Server.Client(), b.Server.URL), "certificate", "a's CA must not vouch for b")
}
