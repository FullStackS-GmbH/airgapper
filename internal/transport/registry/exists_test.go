package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

func TestManifestExists(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		status     int
		wantExists bool
		wantErr    bool
	}{
		{name: "present", status: http.StatusOK, wantExists: true},
		{name: "absent", status: http.StatusNotFound},
		{name: "server error is not absence", status: http.StatusInternalServerError, wantErr: true},
		{name: "forbidden is not absence", status: http.StatusForbidden, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				if tt.status == http.StatusOK {
					w.Header().Set("Docker-Content-Digest", "sha256:"+"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
				}
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			ref, err := ParseRef(srv.Listener.Addr().String() + "/repo/app:v1")
			require.NoError(t, err)
			exists, err := ManifestExists(context.Background(), SystemContext(nil, true, ""), ref, nil)
			assert.Equal(t, tt.wantExists, exists)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestManifestDigest(t *testing.T) {
	t.Parallel()
	const want = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tt := range []struct {
		name         string
		status       int
		wantNotFound bool
		wantErr      bool
	}{
		{name: "present", status: http.StatusOK},
		{name: "absent wraps ErrNotFound", status: http.StatusNotFound, wantErr: true, wantNotFound: true},
		{name: "forbidden is not absence", status: http.StatusForbidden, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				assert.Equal(t, http.MethodHead, r.Method, "a digest lookup must not download the manifest")
				if tt.status == http.StatusOK {
					w.Header().Set("Docker-Content-Digest", want)
				}
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			ref, err := ParseRef(srv.Listener.Addr().String() + "/repo/app:v1")
			require.NoError(t, err)
			got, err := ManifestDigest(context.Background(), SystemContext(nil, true, ""), ref)
			if !tt.wantErr {
				require.NoError(t, err)
				assert.Equal(t, want, got.String())
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantNotFound, errors.Is(err, domain.ErrNotFound))
		})
	}
}
