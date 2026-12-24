package helm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

// These tests check issue #43 for Helm: a chart version is scanned only when
// it is about to be written, the scanner is told the digest that pins it, and
// exactly that content is pushed.

// recordingHelmScan returns a scan hook that records every artifact it is
// asked about and then runs during, if set, before answering with verdict.
func recordingHelmScan(seen *[]domain.ArtifactRef, during func(), verdict error) domain.ScanFunc {
	return func(_ context.Context, artifact domain.ArtifactRef) error {
		*seen = append(*seen, artifact)
		if during != nil {
			during()
		}
		return verdict
	}
}

func TestE2EHelmScanAndCopySameDigestWhenTagMoves(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	scanned := pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "scanned"))
	var seen []domain.ArtifactRef
	// The "scanner" republishes the version with other content while it scans.
	scan := recordingHelmScan(&seen, func() { pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "moved")) }, nil)

	result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3"), domain.SyncOptions{Scan: scan})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	require.Len(t, seen, 1)
	assert.Equal(t, domain.ArtifactRef{Type: domain.ResourceTypeHelm, Registry: src.Host, Repository: "charts/demo", Version: "1.2.3", Digest: scanned}, seen[0])
	assert.Equal(t, src.Host+"/charts/demo@"+scanned, seen[0].FullRef())
	assert.NotEqual(t, scanned, src.Digest(t, "charts/demo", "1.2.3"), "the tag did move at the source")
	assert.Equal(t, "scanned", pullE2EChart(t, dst, "mirror/demo", "1.2.3").Metadata.Description, "the destination holds the scanned chart")
}

// The chart is pulled by the digest its tag resolved to, so the scanner is
// told the digest of the content that is pushed even if the tag moves between
// the lookup and the download.
func TestE2EHelmPullsThePinnedDigest(t *testing.T) {
	t.Parallel()
	var resolved atomic.Bool
	// Once the tag has been resolved, the registry serves other content for it.
	src := registrytest.New(t, registrytest.WithPlainHTTP(), registrytest.WithMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/manifests/1.2.3") {
				if r.Method == http.MethodHead {
					resolved.Store(true)
				} else if resolved.Load() {
					r = r.Clone(r.Context())
					r.URL.Path = strings.TrimSuffix(r.URL.Path, "1.2.3") + "9.9.9"
				}
			}
			next.ServeHTTP(w, r)
		})
	}))
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pinned := pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "pinned"))
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "9.9.9", "moved"))
	resolved.Store(false)
	var seen []domain.ArtifactRef

	result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3"),
		domain.SyncOptions{Scan: recordingHelmScan(&seen, nil, nil)})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, seen, 1)
	assert.Equal(t, pinned, seen[0].Digest)
	got := pullE2EChart(t, dst, "mirror/demo", "1.2.3")
	assert.Equal(t, "pinned", got.Metadata.Description, "the pinned content is pushed")
}

func TestE2EHelmScanRunsOnlyForWrittenVersions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		pushMode   domain.PushMode
		dryRun     bool
		existing   bool
		moved      bool
		wantScan   bool
		wantStatus domain.SyncStatus
	}{
		{name: "absent is scanned", pushMode: domain.PushModeSkip, wantScan: true, wantStatus: domain.SyncStatusSynced},
		{name: "skip of an existing chart is not scanned", pushMode: domain.PushModeSkip, existing: true, moved: true, wantStatus: domain.SyncStatusSkipped},
		{name: "force of an existing chart is scanned", pushMode: domain.PushModeForce, existing: true, wantScan: true, wantStatus: domain.SyncStatusSynced},
		{name: "update of an unchanged chart is not scanned", pushMode: domain.PushModeUpdate, existing: true, wantStatus: domain.SyncStatusUnchanged},
		{name: "update of a republished chart is scanned", pushMode: domain.PushModeUpdate, existing: true, moved: true, wantScan: true, wantStatus: domain.SyncStatusSynced},
		{name: "dry run scans what it would write", pushMode: domain.PushModeSkip, dryRun: true, wantScan: true, wantStatus: domain.SyncStatusSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var blobReads atomic.Int32
			src := registrytest.New(t, registrytest.WithPlainHTTP(), registrytest.WithMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
						blobReads.Add(1)
					}
					next.ServeHTTP(w, r)
				})
			}))
			dst := registrytest.New(t, registrytest.WithPlainHTTP())
			want := pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "first"))
			tr := newE2EHelmTransporter()
			if tc.existing {
				_, err := tr.Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3"), domain.SyncOptions{})
				require.NoError(t, err)
			}
			if tc.moved {
				want = pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "second"))
			}
			blobReads.Store(0)
			writes := dst.Writes()
			var seen []domain.ArtifactRef

			result, err := tr.Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", tc.pushMode, "1.2.3"),
				domain.SyncOptions{DryRun: tc.dryRun, Scan: recordingHelmScan(&seen, nil, nil)})

			require.NoError(t, err)
			all := result.VersionResults()
			require.Len(t, all, 1)
			assert.Equal(t, tc.wantStatus, all[0].Status, all[0].Message)
			if !tc.wantScan {
				assert.Empty(t, seen)
				return
			}
			require.Len(t, seen, 1)
			assert.Equal(t, want, seen[0].Digest)
			if tc.dryRun {
				assert.Zero(t, blobReads.Load(), "a dry run pins an OCI chart without downloading it")
				assert.Equal(t, writes, dst.Writes())
			}
		})
	}
}

func TestE2EHelmScanRejectionPushesNothing(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "from source"))
	rejected := errors.New("rejected")
	var seen []domain.ArtifactRef

	result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3"),
		domain.SyncOptions{Scan: recordingHelmScan(&seen, nil, rejected)})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	require.ErrorIs(t, result.Failed[0].Error, rejected)
	assert.Equal(t, []domain.OperationType{domain.OpPull, domain.OpFail}, helmOperations(result))
	assert.Zero(t, dst.Writes())
	assert.Empty(t, dst.Tags(t, "mirror/demo"))
}

// push_mode update OCI to OCI: a repeat run leaves an unchanged chart alone
// and refreshes a version that was republished with other content.
func TestE2EHelmUpdateModeUnchangedAndUpdated(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "first"))
	resource := e2eHelmResource(src, dst, "charts/demo", domain.PushModeUpdate, "1.2.3")
	tr := newE2EHelmTransporter()
	sync := func() *domain.SyncResult {
		t.Helper()
		result, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})
		require.NoError(t, err)
		require.Empty(t, result.Failed)
		return result
	}

	require.Len(t, sync().Synced, 1)
	writes := dst.Writes()

	second := sync()
	require.Len(t, second.Unchanged, 1)
	assert.Equal(t, []domain.OperationType{domain.OpUnchanged}, helmOperations(second))
	assert.Equal(t, writes, dst.Writes(), "an unchanged chart is not written")

	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "republished"))
	third := sync()
	require.Len(t, third.Synced, 1)
	assert.Equal(t, "updated (content differs)", third.Synced[0].Message)
	assert.Equal(t, []domain.OperationType{domain.OpPull, domain.OpOverwrite}, helmOperations(third))
	assert.Equal(t, "republished", pullE2EChart(t, dst, "mirror/demo", "1.2.3").Metadata.Description)

	require.Len(t, sync().Unchanged, 1, "after the update the chart matches again")
}

// legacyRepo is an HTTP chart repository for chart "demo". Each archive URL
// serves its versions in turn, the last one repeatedly, so a test can make a
// chart change between downloads.
type legacyRepo struct {
	*httptest.Server
	mu        sync.Mutex
	archives  map[string][][]byte // version -> archives served in turn
	downloads atomic.Int32
}

func newLegacyRepo(t *testing.T, archives map[string][][]byte) *legacyRepo {
	t.Helper()
	repo := &legacyRepo{archives: archives}
	repo.Server = httptest.NewServer(http.HandlerFunc(repo.serve))
	t.Cleanup(repo.Close)
	return repo
}

func (r *legacyRepo) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.URL.Path == "/index.yaml" {
		var index strings.Builder
		index.WriteString("apiVersion: v1\nentries:\n  demo:\n")
		for version := range r.archives {
			fmt.Fprintf(&index, "  - name: demo\n    version: %s\n    urls: [demo-%s.tgz]\n", version, version)
		}
		_, _ = w.Write([]byte(index.String()))
		return
	}
	version := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/demo-"), ".tgz")
	served, ok := r.archives[version]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	r.downloads.Add(1)
	_, _ = w.Write(served[0])
	if len(served) > 1 {
		r.archives[version] = served[1:]
	}
}

// An HTTP repository offers no immutable reference, so the archive is
// downloaded once and that one archive is pinned, scanned and pushed, even if
// the repository serves other content for the version afterwards.
func TestE2EHelmLegacyScanAndPushShareOneArchive(t *testing.T) {
	t.Parallel()
	scanned := e2eChartArchive(t, "demo", "1.0.0", "scanned")
	src := newLegacyRepo(t, map[string][][]byte{"1.0.0": {scanned, e2eChartArchive(t, "demo", "1.0.0", "moved")}})
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	var seen []domain.ArtifactRef
	resource := domain.Resource{
		Type:        domain.ResourceTypeHelm,
		Source:      domain.Endpoint{Registry: src.URL, Repository: "demo"},
		Destination: domain.Endpoint{Registry: dst.Host, Repository: "mirror"},
		Versions:    []string{"1.0.0"},
		PushMode:    domain.PushModeSkip,
	}

	result, err := newE2EHelmTransporter().Sync(t.Context(), resource, domain.SyncOptions{Scan: recordingHelmScan(&seen, nil, nil)})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, int32(1), src.downloads.Load(), "the chart is downloaded once")
	require.Len(t, seen, 1)
	assert.Equal(t, digest.FromBytes(scanned).String(), seen[0].Digest, "the scanner is told the digest of the archive that is pushed")
	assert.Equal(t, "scanned", pullE2EChart(t, dst, "mirror/demo", "1.0.0").Metadata.Description)
}

// Regression for the review finding: the destination repository resolved for
// one version leaked into the next, so a chart renamed between versions
// landed at charts/alpha/beta. Each version derives it from the configured
// repository.
func TestE2EHelmDestinationDoesNotLeakBetweenVersions(t *testing.T) {
	t.Parallel()
	src := newLegacyRepo(t, map[string][][]byte{
		"1.0.0": {e2eChartArchive(t, "alpha", "1.0.0", "first name")},
		"2.0.0": {e2eChartArchive(t, "beta", "2.0.0", "second name")},
	})
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	resource := domain.Resource{
		Type:        domain.ResourceTypeHelm,
		Source:      domain.Endpoint{Registry: src.URL, Repository: "demo"},
		Destination: domain.Endpoint{Registry: dst.Host, Repository: "charts"},
		Versions:    []string{"1.0.0", "2.0.0"},
		PushMode:    domain.PushModeSkip,
	}
	tr := newE2EHelmTransporter()

	result, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 2)
	assert.Equal(t, []string{"1.0.0"}, dst.Tags(t, "charts/alpha"))
	assert.Equal(t, []string{"2.0.0"}, dst.Tags(t, "charts/beta"))
	assert.Empty(t, dst.Tags(t, "charts/alpha/beta"), "the previous version's chart name must not nest")
	assert.Equal(t, "charts/beta", result.Resource.Destination.Repository, "the result names the last resolved destination")
	assert.Equal(t, "charts", resource.Destination.Repository, "the caller's resource is not modified")

	again, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})
	require.NoError(t, err)
	assert.Len(t, again.Skipped, 2, "a repeat run finds both versions under their own names")
}
