package helm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

func TestIndexDigest(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("ab", 32)
	for _, tt := range []struct {
		name   string
		value  string
		want   string
		wantOK bool
	}{
		{name: "bare hex as helm writes it", value: hex, want: "sha256:" + hex, wantOK: true},
		{name: "upper-case hex", value: strings.ToUpper(hex), want: "sha256:" + hex, wantOK: true},
		{name: "with algorithm", value: "sha256:" + hex, want: "sha256:" + hex, wantOK: true},
		{name: "absent", value: ""},
		{name: "malformed", value: "not-a-digest"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := indexDigest(tt.value)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.want, got.String())
			}
		})
	}
}

// chartRegistry is a minimal in-memory OCI endpoint for one chart repository:
// manifests by tag, and blob uploads as oras pushes them.
type chartRegistry struct {
	*httptest.Server
	mu        sync.Mutex
	manifests map[string][]byte
	blobs     map[digest.Digest][]byte
	writes    atomic.Int32
}

func newChartRegistry(t *testing.T) *chartRegistry {
	t.Helper()
	r := &chartRegistry{manifests: map[string][]byte{}, blobs: map[digest.Digest][]byte{}}
	r.Server = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.Close)
	return r
}

func (r *chartRegistry) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	path := req.URL.Path
	last := path[strings.LastIndex(path, "/")+1:]
	switch {
	case path == "/v2/":
	case strings.Contains(path, "/manifests/") && req.Method == http.MethodPut:
		body, _ := io.ReadAll(req.Body)
		r.manifests[last] = body
		r.writes.Add(1)
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
		w.WriteHeader(http.StatusCreated)
	case strings.Contains(path, "/manifests/"):
		raw, ok := r.manifests[last]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(raw).String())
		if req.Method == http.MethodGet {
			_, _ = w.Write(raw)
		}
	case req.Method == http.MethodPost && strings.HasSuffix(path, "/blobs/uploads/"):
		w.Header().Set("Location", path+"upload")
		w.WriteHeader(http.StatusAccepted)
	case req.Method == http.MethodPut && strings.Contains(path, "/blobs/uploads/"):
		body, _ := io.ReadAll(req.Body)
		r.blobs[digest.FromBytes(body)] = body
		r.writes.Add(1)
		w.WriteHeader(http.StatusCreated)
	case strings.Contains(path, "/blobs/"):
		blob, ok := r.blobs[digest.Digest(last)]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if req.Method == http.MethodGet {
			_, _ = w.Write(blob)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// putChart stores a chart manifest under tag, with the given annotations.
func (r *chartRegistry) putChart(t *testing.T, tag string, archive []byte, annotations map[string]string) {
	t.Helper()
	config := []byte(`{"name":"demo","version":"1.2.3"}`)
	raw, err := json.Marshal(ocispec.Manifest{
		Versioned:   specs.Versioned{SchemaVersion: 2},
		MediaType:   ocispec.MediaTypeImageManifest,
		Config:      ocispec.Descriptor{MediaType: registry.ConfigMediaType, Digest: digest.FromBytes(config), Size: int64(len(config))},
		Layers:      []ocispec.Descriptor{{MediaType: registry.ChartLayerMediaType, Digest: digest.FromBytes(archive), Size: int64(len(archive))}},
		Annotations: annotations,
	})
	require.NoError(t, err)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.manifests[tag] = raw
	r.blobs[digest.FromBytes(config)] = config
	r.blobs[digest.FromBytes(archive)] = archive
}

func (r *chartRegistry) manifest(t *testing.T, tag string) ocispec.Manifest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var m ocispec.Manifest
	require.NoError(t, json.Unmarshal(r.manifests[tag], &m))
	return m
}

func (r *chartRegistry) host() string {
	return strings.TrimPrefix(r.URL, "http://")
}

func TestSyncUpdateModeFromHTTPRepository(t *testing.T) {
	t.Parallel()
	archive := testChartArchive(t, "demo", "1.2.3")
	archiveDigest := digest.FromBytes(archive).String()
	stale := digest.FromString("older chart").String()

	for _, tt := range []struct {
		name          string
		dryRun        bool
		indexDigest   string
		recorded      string // annotation on the destination chart; "-" for no destination chart
		wantStatus    domain.SyncStatus
		wantOp        domain.OperationType
		wantMessage   string
		wantDownloads int32
		wantPush      bool
	}{
		{
			name: "recorded digest matches the index", indexDigest: strings.TrimPrefix(archiveDigest, "sha256:"), recorded: archiveDigest,
			wantStatus: domain.SyncStatusUnchanged, wantOp: domain.OpUnchanged, wantMessage: "content matches source",
		},
		{
			name: "dry run reports a changed chart", dryRun: true, indexDigest: strings.TrimPrefix(archiveDigest, "sha256:"), recorded: stale,
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpOverwrite, wantMessage: "dry-run: would update (content differs)",
		},
		{
			name: "a chart pushed without the annotation counts as changed", dryRun: true, indexDigest: strings.TrimPrefix(archiveDigest, "sha256:"),
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpOverwrite, wantMessage: "dry-run: would update (content differs)",
		},
		{
			name: "an index without digests is hashed after download", recorded: archiveDigest,
			wantStatus: domain.SyncStatusUnchanged, wantOp: domain.OpUnchanged, wantMessage: "content matches source", wantDownloads: 1,
		},
		{
			name: "a changed chart is replaced and its digest recorded", indexDigest: strings.TrimPrefix(archiveDigest, "sha256:"), recorded: stale,
			wantStatus: domain.SyncStatusSynced, wantOp: domain.OpOverwrite, wantMessage: "updated (content differs)", wantDownloads: 1, wantPush: true,
		},
		{
			name: "an absent chart is copied without comparing", recorded: "-",
			wantStatus: domain.SyncStatusSynced, wantOp: domain.OpPush, wantMessage: "copied", wantDownloads: 1, wantPush: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var downloads atomic.Int32
			repo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/index.yaml" {
					_, _ = fmt.Fprintf(w, "entries:\n  demo:\n  - version: 1.2.3\n    digest: %q\n    urls: [demo-1.2.3.tgz]\n", tt.indexDigest)
					return
				}
				downloads.Add(1)
				_, _ = w.Write(archive)
			}))
			t.Cleanup(repo.Close)

			dst := newChartRegistry(t)
			if tt.recorded != "-" {
				var annotations map[string]string
				if tt.recorded != "" {
					annotations = map[string]string{sourceDigestAnnotation: tt.recorded}
				}
				dst.putChart(t, "1.2.3", testChartArchive(t, "demo", "1.2.3"), annotations)
			}

			resource := domain.Resource{
				Type:        domain.ResourceTypeHelm,
				Source:      domain.Endpoint{Registry: repo.URL, Repository: "demo"},
				Destination: domain.Endpoint{Registry: dst.host(), Repository: "charts"},
				Versions:    []string{"1.2.3"},
				PushMode:    domain.PushModeUpdate,
			}
			result, err := New(discardTestLogger()).Sync(context.Background(), resource, domain.SyncOptions{DryRun: tt.dryRun})
			require.NoError(t, err)

			all := result.VersionResults()
			require.Len(t, all, 1)
			assert.Equal(t, tt.wantStatus, all[0].Status, all[0].Message)
			assert.Equal(t, tt.wantMessage, all[0].Message)
			assert.Equal(t, tt.wantOp, result.Operations[len(result.Operations)-1].Operation)
			assert.Equal(t, tt.wantDownloads, downloads.Load(), "the chart is downloaded only to copy it or when the index has no digest")
			if !tt.wantPush {
				assert.Zero(t, dst.writes.Load(), "nothing is written")
				return
			}
			assert.Equal(t, archiveDigest, dst.manifest(t, "1.2.3").Annotations[sourceDigestAnnotation],
				"the next run compares against the pushed content")
		})
	}
}

func TestSyncUpdateModeFromOCIRegistry(t *testing.T) {
	t.Parallel()
	archive := testChartArchive(t, "demo", "1.2.3")
	src := newChartRegistry(t)
	src.putChart(t, "1.2.3", archive, map[string]string{ocispec.AnnotationCreated: "2026-01-01T00:00:00Z"})
	dst := newChartRegistry(t)
	dst.putChart(t, "1.2.3", testChartArchive(t, "demo", "1.2.3"), map[string]string{sourceDigestAnnotation: digest.FromBytes(archive).String()})
	transporter := New(discardTestLogger())

	got, err := transporter.ChartDigest(context.Background(), domain.Endpoint{Registry: "oci://" + src.host(), Repository: "demo"}, "1.2.3", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, digest.FromBytes(archive).String(), got, "the identity is the chart layer, not the manifest")

	resource := domain.Resource{
		Type:        domain.ResourceTypeHelm,
		Source:      domain.Endpoint{Registry: "oci://" + src.host(), Repository: "demo"},
		Destination: domain.Endpoint{Registry: dst.host(), Repository: "charts"},
		Versions:    []string{"1.2.3"},
		PushMode:    domain.PushModeUpdate,
	}
	result, err := transporter.Sync(context.Background(), resource, domain.SyncOptions{})
	require.NoError(t, err)
	require.Len(t, result.Unchanged, 1, "%+v", result.VersionResults())
	assert.Zero(t, dst.writes.Load())

	// The source chart is re-pushed with only a new creation time: the chart
	// itself is the same, so the destination stays unchanged.
	src.putChart(t, "1.2.3", archive, map[string]string{ocispec.AnnotationCreated: "2026-06-01T00:00:00Z"})
	result, err = transporter.Sync(context.Background(), resource, domain.SyncOptions{})
	require.NoError(t, err)
	require.Len(t, result.Unchanged, 1, "%+v", result.VersionResults())

	_, err = transporter.ChartDigest(context.Background(), domain.Endpoint{Registry: "oci://" + src.host(), Repository: "demo"}, "9.9.9", nil, nil)
	require.Error(t, err)
}
