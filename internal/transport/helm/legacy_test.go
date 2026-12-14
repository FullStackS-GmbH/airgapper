package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	helmloader "helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

func TestPullChartFromIndexWithOCIURLs(t *testing.T) {
	t.Parallel()
	const version = "1.2.3+build"

	archive := testChartArchive(t, "demo", version)
	config := []byte(`{"name":"demo","version":"1.2.3+build"}`)
	configDescriptor := ocispec.Descriptor{MediaType: registry.ConfigMediaType, Digest: digest.FromBytes(config), Size: int64(len(config))}
	chartDescriptor := ocispec.Descriptor{MediaType: registry.ChartLayerMediaType, Digest: digest.FromBytes(archive), Size: int64(len(archive))}
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDescriptor,
		Layers:    []ocispec.Descriptor{chartDescriptor},
	})
	require.NoError(t, err)
	manifestDigest := digest.FromBytes(manifest)

	for _, tc := range []struct {
		name      string
		suffix    string
		selector  string
		wantError bool
	}{
		{name: "tag", suffix: ":" + version, selector: "1.2.3_build"},
		{name: "tag plus digest", suffix: ":1.2.3_build@" + manifestDigest.String(), selector: manifestDigest.String()},
		{name: "digest only", suffix: "@" + manifestDigest.String(), selector: manifestDigest.String()},
		{name: "missing digest", suffix: ":1.2.3_build@" + digest.FromString("missing").String(), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var manifestRequests atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, password, ok := r.BasicAuth()
				if !ok {
					w.Header().Set("WWW-Authenticate", `Basic realm="charts"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				assert.Equal(t, "registry-user", user)
				assert.Equal(t, "registry-password", password)
				switch r.URL.Path {
				case "/v2/":
					w.WriteHeader(http.StatusOK)
				case "/v2/catalog/demo/manifests/" + tc.selector:
					manifestRequests.Add(1)
					w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
					w.Header().Set("Docker-Content-Digest", manifestDigest.String())
					w.Header().Set("Content-Length", fmt.Sprint(len(manifest)))
					_, err := w.Write(manifest)
					assert.NoError(t, err)
				case "/v2/catalog/demo/blobs/" + configDescriptor.Digest.String():
					_, err := w.Write(config)
					assert.NoError(t, err)
				case "/v2/catalog/demo/blobs/" + chartDescriptor.Digest.String():
					_, err := w.Write(archive)
					assert.NoError(t, err)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(target.Close)
			host := strings.TrimPrefix(target.URL, "http://")
			chartURL := "oci://" + host + "/catalog/demo" + tc.suffix
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/index.yaml", r.URL.Path)
				user, password, _ := r.BasicAuth()
				assert.Equal(t, "index-user", user)
				assert.Equal(t, "index-password", password)
				_, err := fmt.Fprintf(w, "entries:\n  demo:\n  - version: %s\n    urls: [%q]\n", version, chartURL)
				assert.NoError(t, err)
			}))
			t.Cleanup(index.Close)
			store := credentials.NewFileStore([]domain.Credential{
				{Name: "index", Type: domain.CredentialTypeHelm, Username: "index-user", Password: "index-password"},
				{Name: host, Type: domain.CredentialTypeHelm, Username: "registry-user", Password: "registry-password"},
			})
			resource := domain.Resource{
				Source:               domain.Endpoint{Registry: index.URL, Repository: "demo"},
				SourceCredentialsRef: "index",
			}

			got, err := New(discardTestLogger()).PullChartBytes(context.Background(), resource, version, store)
			if tc.wantError {
				require.Error(t, err)
				assert.Zero(t, manifestRequests.Load())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, archive, got)
			assert.Positive(t, manifestRequests.Load())
		})
	}
}

func TestLegacyListVersionsAndExists(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `apiVersion: v1
entries:
  neuvector-crd:
    - version: 108.0.1+up2.8.10
      urls:
        - charts/neuvector-crd-108.0.1+up2.8.10.tgz
    - version: 108.0.0+up2.8.9
      urls:
        - charts/neuvector-crd-108.0.0+up2.8.9.tgz
`)
	}))
	t.Cleanup(srv.Close)

	transporter := New(discardTestLogger())
	endpoint := domain.Endpoint{Registry: srv.URL, Repository: "neuvector-crd"}

	versions, err := transporter.ListVersions(context.Background(), endpoint, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"108.0.1+up2.8.10", "108.0.0+up2.8.9"}, versions)

	exists, err := transporter.Exists(context.Background(), endpoint, "108.0.1+up2.8.10", nil)
	require.NoError(t, err)
	assert.True(t, exists)

	exists, err = transporter.Exists(context.Background(), endpoint, "108.0.2+up2.8.11", nil)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestPullLegacyChartResolvesRelativeURL(t *testing.T) {
	t.Parallel()

	archive := testChartArchive(t, "neuvector-crd", "108.0.1+up2.8.10")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			_, _ = fmt.Fprint(w, `apiVersion: v1
entries:
  neuvector-crd:
    - version: 108.0.1+up2.8.10
      urls:
        - charts/neuvector-crd-108.0.1+up2.8.10.tgz
`)
		case "/charts/neuvector-crd-108.0.1+up2.8.10.tgz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	transporter := New(discardTestLogger())
	endpoint := domain.Endpoint{Registry: srv.URL, Repository: "neuvector-crd"}

	got, sourceURL, err := transporter.pullLegacyChart(context.Background(), endpoint, "108.0.1+up2.8.10", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, srv.URL+"/charts/neuvector-crd-108.0.1+up2.8.10.tgz", sourceURL)
	assert.Equal(t, archive, got)
}

func TestDestinationChartRepository(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		destinationRepo string
		sourceChart     string
		want            string
	}{
		{
			name:            "append chart name to base repository",
			destinationRepo: "platform-charts",
			sourceChart:     "neuvector-crd",
			want:            "platform-charts/neuvector-crd",
		},
		{
			name:            "do not duplicate chart name",
			destinationRepo: "platform-charts/neuvector-crd",
			sourceChart:     "neuvector-crd",
			want:            "platform-charts/neuvector-crd",
		},
		{
			name:            "source chart with namespace",
			destinationRepo: "charts",
			sourceChart:     "bitnamicharts/postgresql",
			want:            "charts/postgresql",
		},
		{
			name:            "empty destination repo",
			destinationRepo: "",
			sourceChart:     "neuvector-crd",
			want:            "neuvector-crd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, destinationChartRepository(tt.destinationRepo, tt.sourceChart, ""))
		})
	}
}

func TestDestinationChartRepositoryOverride(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "platform-charts/suse-private-registry", destinationChartRepository(
		"platform-charts",
		"private-registry/1.2/private-registry-helm",
		"suse-private-registry",
	))
}

func TestRenameChartArchive(t *testing.T) {
	t.Parallel()

	archive := testChartArchive(t, "private-registry-helm", "1.2.1")
	renamed, name, err := prepareChartArchive(archive, "suse-private-registry")
	require.NoError(t, err)
	assert.Equal(t, "suse-private-registry", name)

	chart, err := helmloader.LoadArchive(bytes.NewReader(renamed))
	require.NoError(t, err)
	assert.Equal(t, "suse-private-registry", chart.Metadata.Name)
	assert.Equal(t, "1.2.1", chart.Metadata.Version)

	gzipReader, err := gzip.NewReader(bytes.NewReader(renamed))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gzipReader.Close()) })
	header, err := tar.NewReader(gzipReader).Next()
	require.NoError(t, err)
	assert.Equal(t, "suse-private-registry/Chart.yaml", header.Name)
}

func TestPrepareChartArchiveUsesMetadataNameByDefault(t *testing.T) {
	t.Parallel()

	archive := testChartArchiveWithRoot(t, "private-registry-helm", "suse-private-registry", "1.2.1")
	prepared, name, err := prepareChartArchive(archive, "")
	require.NoError(t, err)
	assert.Equal(t, "suse-private-registry", name)

	gzipReader, err := gzip.NewReader(bytes.NewReader(prepared))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gzipReader.Close()) })
	header, err := tar.NewReader(gzipReader).Next()
	require.NoError(t, err)
	assert.Equal(t, "suse-private-registry/Chart.yaml", header.Name)
}

func testChartArchive(t *testing.T, name, version string) []byte {
	t.Helper()
	return testChartArchiveWithRoot(t, name, name, version)
}

func testChartArchiveWithRoot(t *testing.T, root, name, version string) []byte {
	t.Helper()

	var buf bytes.Buffer
	gzipWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzipWriter)

	chartYAML := fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\n", name, version)
	err := tarWriter.WriteHeader(&tar.Header{
		Name: fmt.Sprintf("%s/Chart.yaml", root),
		Mode: 0o644,
		Size: int64(len(chartYAML)),
	})
	require.NoError(t, err)
	_, err = tarWriter.Write([]byte(chartYAML))
	require.NoError(t, err)
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())

	return buf.Bytes()
}

func discardTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(testDiscardWriter{}, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

type testDiscardWriter struct{}

func (testDiscardWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestFetchLegacyIndexRetriesTransientFailures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		failWith  int
		wantCalls int32
		wantErr   bool
	}{
		{name: "503 then success", failWith: http.StatusServiceUnavailable, wantCalls: 3},
		{name: "404 is terminal", failWith: http.StatusNotFound, wantCalls: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if n := calls.Add(1); n < 3 {
					w.WriteHeader(tc.failWith)
					return
				}
				_, _ = io.WriteString(w, "entries:\n  app:\n  - version: 1.0.0\n    urls: [app-1.0.0.tgz]\n")
			}))
			defer srv.Close()

			tr := New(slog.New(slog.NewTextHandler(io.Discard, nil))).WithRetry(retry.Policy{Attempts: 3, BaseDelay: time.Millisecond})
			entries, err := tr.legacyChartVersions(context.Background(), domain.Endpoint{Registry: srv.URL, Repository: "app"}, nil)

			assert.Equal(t, tc.wantCalls, calls.Load())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Len(t, entries, 1)
		})
	}
}
