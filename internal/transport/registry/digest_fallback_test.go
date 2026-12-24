package registry

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// testManifest is a minimal OCI image manifest.
const testManifest = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",` +
	`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},` +
	`"layers":[]}`

// The OCI distribution spec makes Docker-Content-Digest on a HEAD response a
// SHOULD, not a MUST. A registry that omits it (or sends garbage) still has
// the manifest; its digest is computed from the manifest itself.
func TestManifestDigestWithoutDigestHeader(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		header    string
		getStatus int
		wantErr   bool
	}{
		{name: "header missing", getStatus: http.StatusOK},
		{name: "header malformed", header: "not-a-digest", getStatus: http.StatusOK},
		{name: "header with unsupported algorithm", header: "md5:0123", getStatus: http.StatusOK},
		{name: "manifest unreadable", getStatus: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var gets atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				if tt.header != "" {
					w.Header().Set("Docker-Content-Digest", tt.header)
				}
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				if r.Method == http.MethodHead {
					return
				}
				gets.Add(1)
				w.WriteHeader(tt.getStatus)
				_, _ = w.Write([]byte(testManifest))
			}))
			defer srv.Close()

			ref, err := ParseRef(srv.Listener.Addr().String() + "/repo/app:v1")
			require.NoError(t, err)
			got, err := ManifestDigest(t.Context(), SystemContext(nil, true, ""), ref)
			if tt.wantErr {
				require.Error(t, err)
				assert.False(t, errors.Is(err, domain.ErrNotFound), "an unreadable manifest is not an absent one")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, digest.FromString(testManifest), got)
			assert.Positive(t, gets.Load(), "the digest comes from the manifest body")
		})
	}
}

// Port of the review repro: a registry that answers HEAD with 200 and no
// digest header has the manifest, so ManifestExists must say so.
func TestManifestExistsWithoutDigestHeader(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" || r.Method == http.MethodHead {
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		_, _ = w.Write([]byte(testManifest))
	}))
	defer srv.Close()

	ref, err := ParseRef(srv.Listener.Addr().String() + "/repo/app:v1")
	require.NoError(t, err)
	exists, err := ManifestExists(t.Context(), SystemContext(nil, true, ""), ref, nil)
	require.NoError(t, err)
	assert.True(t, exists)
}
