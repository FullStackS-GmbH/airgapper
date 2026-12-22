package image

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/manifest"
	ocilayout "go.podman.io/image/v5/oci/layout"
	"go.podman.io/image/v5/types"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

var (
	linuxAMD64 = domain.Platform{OS: "linux", Architecture: "amd64"}
	linuxARM64 = domain.Platform{OS: "linux", Architecture: "arm64"}
)

// testIndex builds an OCI image index whose entries have the given platforms.
// Entry digests are derived from the platform, so two indexes listing the
// same platform reference the same image.
func testIndex(t *testing.T, platforms ...domain.Platform) []byte {
	t.Helper()
	entries := make([]map[string]any, 0, len(platforms))
	for _, p := range platforms {
		entries = append(entries, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    digest.FromString("image " + p.String()).String(),
			"size":      100,
			"platform":  map[string]string{"os": p.OS, "architecture": p.Architecture},
		})
	}
	data, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     entries,
	})
	require.NoError(t, err)
	return data
}

// testImageManifest builds a single-image manifest; seed makes it unique.
func testImageManifest(t *testing.T, seed string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    digest.FromString(seed).String(),
			"size":      2,
		},
		"layers": []any{},
	})
	require.NoError(t, err)
	return data
}

func imageDigest(p domain.Platform) digest.Digest {
	return digest.FromString("image " + p.String())
}

func TestSelectInstances(t *testing.T) {
	t.Parallel()
	single := testImageManifest(t, "single")
	index := testIndex(t, linuxARM64, linuxAMD64)
	for _, tt := range []struct {
		name      string
		raw       []byte
		mimeType  string
		platforms []domain.Platform
		want      []digest.Digest
		wantErr   string
	}{
		{name: "single image is its own digest", raw: single, mimeType: "application/vnd.oci.image.manifest.v1+json", platforms: []domain.Platform{linuxAMD64}, want: []digest.Digest{digest.FromBytes(single)}},
		{name: "index without filter lists every entry, sorted", raw: index, mimeType: "application/vnd.oci.image.index.v1+json", want: sorted(imageDigest(linuxAMD64), imageDigest(linuxARM64))},
		{name: "index with filter lists matching entries", raw: index, mimeType: "application/vnd.oci.image.index.v1+json", platforms: []domain.Platform{linuxARM64}, want: []digest.Digest{imageDigest(linuxARM64)}},
		{name: "missing MIME type is guessed", raw: index, platforms: []domain.Platform{linuxAMD64}, want: []digest.Digest{imageDigest(linuxAMD64)}},
		{name: "platform without entry fails like the copy", raw: index, mimeType: "application/vnd.oci.image.index.v1+json", platforms: []domain.Platform{{OS: "windows", Architecture: "amd64"}}, wantErr: "no instances found for platform windows/amd64"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := selectInstances(tt.raw, tt.mimeType, tt.platforms)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func sorted(digests ...digest.Digest) []digest.Digest {
	slices.Sort(digests)
	return digests
}

// TestPlatformFilteredCopyComparesEqual guards the update comparison against
// what the copy really writes: a platform-filtered copy strips the index, so
// the destination index digest differs from the source on every run, while the
// selected instances must compare equal.
func TestPlatformFilteredCopyComparesEqual(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	source, err := ocilayout.ParseReference(multiPlatformLayout(t) + ":test")
	require.NoError(t, err)

	for _, tt := range []struct {
		name          string
		platforms     []domain.Platform
		wantSameIndex bool
	}{
		{name: "all platforms keep the index", wantSameIndex: true},
		{name: "one platform strips the index", platforms: []domain.Platform{linuxARM64}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			destination, err := ocilayout.ParseReference(t.TempDir() + ":test")
			require.NoError(t, err)
			require.NoError(t, copyImage(ctx, destination, source, "", copyOptions(tt.platforms)))

			srcRaw, srcType := readManifest(t, source)
			dstRaw, dstType := readManifest(t, destination)
			srcDigest, err := manifest.Digest(srcRaw)
			require.NoError(t, err)
			dstDigest, err := manifest.Digest(dstRaw)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSameIndex, srcDigest == dstDigest)

			want, err := selectInstances(srcRaw, srcType, tt.platforms)
			require.NoError(t, err)
			got, err := selectInstances(dstRaw, dstType, nil)
			require.NoError(t, err)
			assert.Equal(t, want, got, "the destination holds exactly the selected source images")
		})
	}
}

func readManifest(t *testing.T, ref types.ImageReference) ([]byte, string) {
	t.Helper()
	src, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, src.Close()) }()
	raw, mimeType, err := src.GetManifest(context.Background(), nil)
	require.NoError(t, err)
	return raw, mimeType
}

// manifestServer is a minimal registry that only serves manifests, by tag or
// digest: just enough for the destination check and the update comparison.
// Any write is counted and refused.
type manifestServer struct {
	*httptest.Server
	mu        sync.Mutex
	manifests map[string][]byte // "repo:tag" -> manifest
	requests  map[string]int    // repository -> manifest requests
	writes    atomic.Int32
	status    int // when set, every manifest request fails with it
}

func newManifestServer(t *testing.T) *manifestServer {
	t.Helper()
	s := &manifestServer{manifests: map[string][]byte{}, requests: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *manifestServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v2/" {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writes.Add(1)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	repo, tag, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.mu.Lock()
	s.requests[repo]++
	raw, found := s.manifests[repo+":"+tag]
	if strings.HasPrefix(tag, "sha256:") {
		for key, m := range s.manifests {
			if strings.HasPrefix(key, repo+":") && digest.FromBytes(m).String() == tag {
				raw, found = m, true
			}
		}
	}
	status := s.status
	s.mu.Unlock()
	switch {
	case status != 0:
		w.WriteHeader(status)
		return
	case !found:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", manifest.GuessMIMEType(raw))
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(raw).String())
	if r.Method == http.MethodGet {
		_, _ = w.Write(raw)
	}
}

func (s *manifestServer) put(repo, tag string, raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if raw == nil {
		delete(s.manifests, repo+":"+tag)
		return
	}
	s.manifests[repo+":"+tag] = raw
}

func (s *manifestServer) failWith(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

func (s *manifestServer) requestsFor(repo string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[repo]
}

func (s *manifestServer) endpoint(repo string) domain.Endpoint {
	return domain.Endpoint{Registry: s.Listener.Addr().String(), Repository: repo, Insecure: true}
}

func TestSyncPushModes(t *testing.T) {
	t.Parallel()
	single := testImageManifest(t, "v1")
	rebuilt := testImageManifest(t, "v2")
	fullIndex := testIndex(t, linuxAMD64, linuxARM64)
	strippedIndex := testIndex(t, linuxAMD64)
	otherIndex := testIndex(t, linuxARM64)

	for _, tt := range []struct {
		name           string
		mode           domain.PushMode
		dryRun         bool
		platforms      []domain.Platform
		src, dst       []byte
		dstStatus      int
		wantStatus     domain.SyncStatus
		wantOp         domain.OperationType
		wantMessage    string
		wantSourceRead bool
	}{
		{
			name: "update leaves an identical tag alone", mode: domain.PushModeUpdate, src: single, dst: single,
			wantStatus: domain.SyncStatusUnchanged, wantOp: domain.OpUnchanged, wantMessage: "content matches source", wantSourceRead: true,
		},
		{
			name: "update dry run reports an identical tag as unchanged", mode: domain.PushModeUpdate, dryRun: true, src: single, dst: single,
			wantStatus: domain.SyncStatusUnchanged, wantOp: domain.OpUnchanged, wantMessage: "dry-run: would skip (unchanged)", wantSourceRead: true,
		},
		{
			name: "update dry run reports a moved tag", mode: domain.PushModeUpdate, dryRun: true, src: rebuilt, dst: single,
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpOverwrite, wantMessage: "dry-run: would update (content differs)", wantSourceRead: true,
		},
		{
			name: "update compares the selected platforms of a stripped index", mode: domain.PushModeUpdate, platforms: []domain.Platform{linuxAMD64}, src: fullIndex, dst: strippedIndex,
			wantStatus: domain.SyncStatusUnchanged, wantOp: domain.OpUnchanged, wantMessage: "content matches source", wantSourceRead: true,
		},
		{
			name: "update detects a changed platform image", mode: domain.PushModeUpdate, dryRun: true, platforms: []domain.Platform{linuxARM64}, src: fullIndex, dst: strippedIndex,
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpOverwrite, wantMessage: "dry-run: would update (content differs)", wantSourceRead: true,
		},
		{
			name: "update without a platform filter compares the index itself", mode: domain.PushModeUpdate, dryRun: true, src: fullIndex, dst: otherIndex,
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpOverwrite, wantMessage: "dry-run: would update (content differs)", wantSourceRead: true,
		},
		{
			name: "update copies an absent tag without comparing", mode: domain.PushModeUpdate, dryRun: true, src: single,
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpPush, wantMessage: "dry-run: would sync",
		},
		{
			name: "skip does not compare", mode: domain.PushModeSkip, src: rebuilt, dst: single,
			wantStatus: domain.SyncStatusSkipped, wantOp: domain.OpSkip, wantMessage: "already exists",
		},
		{
			name: "update fails when the source tag is gone", mode: domain.PushModeUpdate, dst: single,
			wantStatus: domain.SyncStatusFailed, wantOp: domain.OpFail, wantMessage: "compare with source: resolve source digest", wantSourceRead: true,
		},
		{
			name: "update fails when the destination cannot be checked", mode: domain.PushModeUpdate, src: single, dst: single, dstStatus: http.StatusInternalServerError,
			wantStatus: domain.SyncStatusFailed, wantOp: domain.OpFail, wantMessage: "check destination",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srcRegistry, dstRegistry := newManifestServer(t), newManifestServer(t)
			srcRegistry.put("src/app", "v1", tt.src)
			dstRegistry.put("dst/app", "v1", tt.dst)
			dstRegistry.failWith(tt.dstStatus)

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			resource := domain.Resource{
				Type:        domain.ResourceTypeImage,
				Source:      srcRegistry.endpoint("src/app"),
				Destination: dstRegistry.endpoint("dst/app"),
				Versions:    []string{"v1"},
				PushMode:    tt.mode,
				Platforms:   tt.platforms,
			}
			result, err := New(logger).Sync(context.Background(), resource, domain.SyncOptions{DryRun: tt.dryRun, Logger: logger})
			require.NoError(t, err)

			all := result.VersionResults()
			require.Len(t, all, 1)
			assert.Equal(t, tt.wantStatus, all[0].Status)
			assert.Contains(t, all[0].Message, tt.wantMessage)
			require.Len(t, result.Operations, 1)
			assert.Equal(t, tt.wantOp, result.Operations[0].Operation)
			assert.Equal(t, tt.wantSourceRead, srcRegistry.requestsFor("src/app") > 0, "the source is read only to compare content")
			assert.Zero(t, srcRegistry.writes.Load()+dstRegistry.writes.Load(), "nothing is written")
		})
	}
}

func TestResolveDigest(t *testing.T) {
	t.Parallel()
	registry := newManifestServer(t)
	raw := testImageManifest(t, "v1")
	registry.put("repo/app", "v1", raw)
	transporter := New(slog.New(slog.NewTextHandler(io.Discard, nil)))

	got, err := transporter.ResolveDigest(context.Background(), registry.endpoint("repo/app"), "v1", nil)
	require.NoError(t, err)
	assert.Equal(t, digest.FromBytes(raw).String(), got)

	_, err = transporter.ResolveDigest(context.Background(), registry.endpoint("repo/app"), "missing", nil)
	require.ErrorIs(t, err, domain.ErrNotFound)
}
