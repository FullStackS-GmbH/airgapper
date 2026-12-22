package image_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

// These tests check issue #43 against real registries: a version is scanned
// only when it is about to be written, the scan sees the digest the tag
// resolved to, and exactly that digest is copied, however the tag moves.

// recordingScan returns a scan hook that records every artifact it is asked
// about and then runs during, if set, before answering with verdict.
func recordingScan(seen *[]domain.ArtifactRef, during func(), verdict error) domain.ScanFunc {
	return func(_ context.Context, artifact domain.ArtifactRef) error {
		*seen = append(*seen, artifact)
		if during != nil {
			during()
		}
		return verdict
	}
}

func TestE2EScanAndCopySameDigestWhenTagMoves(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	scannedDigest := src.PushImage(t, "team/app", "v1")
	var movedDigest string
	var seen []domain.ArtifactRef
	// The "scanner" re-pushes the source tag while it scans: the content that
	// lands at the destination must still be the content it scanned.
	scan := recordingScan(&seen, func() { movedDigest = src.PushImage(t, "team/app", "v1") }, nil)

	result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{Scan: scan})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	require.Len(t, seen, 1)
	assert.Equal(t, scannedDigest, seen[0].Digest)
	assert.Equal(t, src.Host+"/team/app@"+scannedDigest, seen[0].FullRef(), "{source} references the scanned digest")
	assert.Equal(t, "v1", seen[0].Version)
	require.NotEqual(t, scannedDigest, movedDigest)
	assert.Equal(t, movedDigest, src.Digest(t, "team/app", "v1"), "the tag did move at the source")
	assert.Equal(t, scannedDigest, dst.Digest(t, "mirror/app", "v1"), "the destination holds exactly the scanned digest")
	assert.False(t, dst.HasManifest(t, "mirror/app", movedDigest), "unscanned content must not be mirrored")
}

func TestE2EScanAndCopySameIndexWhenTagMovesWithPlatformFilter(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	scannedIndex := src.PushIndex(t, "team/app", "v1", "linux/amd64", "linux/arm64")
	scannedAMD64 := entryDigest(t, src, "team/app", scannedIndex, "linux/amd64")
	var seen []domain.ArtifactRef
	scan := recordingScan(&seen, func() { src.PushIndex(t, "team/app", "v1", "linux/amd64", "linux/arm64") }, nil)
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	resource.Platforms = []domain.Platform{{OS: "linux", Architecture: "amd64"}}

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{Scan: scan})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, seen, 1)
	assert.Equal(t, scannedIndex, seen[0].Digest, "the scanner sees the source index digest")
	assert.NotEqual(t, scannedIndex, src.Digest(t, "team/app", "v1"), "the tag did move at the source")
	assert.Equal(t, []registrytest.IndexEntry{{Platform: "linux/amd64", Digest: scannedAMD64}}, dst.Index(t, "mirror/app", "v1"),
		"the destination holds the selected image of the scanned index")
}

// writePolicy writes a containers/image signature policy and returns its path.
func writePolicy(t *testing.T, policy string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(path, []byte(policy), 0o600))
	return path
}

// With a signature policy the copy reads the tag, so signatures are matched
// against the tag as before; it only proceeds while the tag still serves the
// scanned digest, and is refused otherwise.
func TestE2EScanWithSignaturePolicy(t *testing.T) {
	t.Parallel()
	const acceptAll = `{"default":[{"type":"insecureAcceptAnything"}]}`
	for _, tc := range []struct {
		name     string
		policy   string
		moveTag  bool
		wantErr  string
		wantCopy bool
	}{
		{name: "unchanged tag is copied", policy: acceptAll, wantCopy: true},
		{name: "moved tag is refused", policy: acceptAll, moveTag: true, wantErr: "tag moved at the source after it was scanned"},
		{name: "the policy still applies", policy: `{"default":[{"type":"reject"}]}`, wantErr: "rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			scanned := src.PushImage(t, "team/app", "v1")
			var during func()
			if tc.moveTag {
				during = func() { src.PushImage(t, "team/app", "v1") }
			}
			var seen []domain.ArtifactRef
			resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
			resource.PolicyPath = writePolicy(t, tc.policy)

			result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{Scan: recordingScan(&seen, during, nil)})

			require.NoError(t, err)
			require.Len(t, seen, 1)
			assert.Equal(t, scanned, seen[0].Digest)
			if tc.wantCopy {
				require.Len(t, result.Synced, 1)
				assert.Equal(t, scanned, dst.Digest(t, "mirror/app", "v1"))
				return
			}
			require.Len(t, result.Failed, 1)
			assert.ErrorContains(t, result.Failed[0].Error, tc.wantErr)
			assert.Empty(t, dst.Tags(t, "mirror/app"), "nothing unscanned or unverified may be tagged")
		})
	}
}

func TestE2EScanRunsOnlyForWrittenVersions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		pushMode   domain.PushMode
		dryRun     bool
		existing   bool // destination already holds the source image
		moved      bool // the source tag moved since the destination was synced
		wantScan   bool
		wantStatus domain.SyncStatus
	}{
		{name: "absent is scanned", pushMode: domain.PushModeSkip, wantScan: true, wantStatus: domain.SyncStatusSynced},
		{name: "skip of an existing tag is not scanned", pushMode: domain.PushModeSkip, existing: true, moved: true, wantStatus: domain.SyncStatusSkipped},
		{name: "force of an existing tag is scanned", pushMode: domain.PushModeForce, existing: true, wantScan: true, wantStatus: domain.SyncStatusSynced},
		{name: "update of an unchanged tag is not scanned", pushMode: domain.PushModeUpdate, existing: true, wantStatus: domain.SyncStatusUnchanged},
		{name: "update of a moved tag is scanned", pushMode: domain.PushModeUpdate, existing: true, moved: true, wantScan: true, wantStatus: domain.SyncStatusSynced},
		{name: "dry run scans what it would write", pushMode: domain.PushModeSkip, dryRun: true, wantScan: true, wantStatus: domain.SyncStatusSkipped},
		{name: "dry run does not scan what it would skip", pushMode: domain.PushModeSkip, dryRun: true, existing: true, wantStatus: domain.SyncStatusSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			srcDigest := src.PushImage(t, "team/app", "v1")
			tr := newE2ETransporter()
			if tc.existing {
				_, err := tr.Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{})
				require.NoError(t, err)
			}
			if tc.moved {
				srcDigest = src.PushImage(t, "team/app", "v1")
			}
			writes := dst.Writes()
			var seen []domain.ArtifactRef

			result, err := tr.Sync(t.Context(), e2eResource(src, dst, tc.pushMode, "v1"), domain.SyncOptions{DryRun: tc.dryRun, Scan: recordingScan(&seen, nil, nil)})

			require.NoError(t, err)
			all := result.VersionResults()
			require.Len(t, all, 1)
			assert.Equal(t, tc.wantStatus, all[0].Status, all[0].Message)
			if !tc.wantScan {
				assert.Empty(t, seen)
				return
			}
			require.Len(t, seen, 1)
			assert.Equal(t, srcDigest, seen[0].Digest)
			if tc.dryRun {
				assert.Equal(t, writes, dst.Writes(), "a dry run writes nothing")
			} else {
				assert.Equal(t, srcDigest, dst.Digest(t, "mirror/app", "v1"))
			}
		})
	}
}

func TestE2EScanRejectionWritesNothing(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	src.PushImage(t, "team/app", "v1")
	rejected := errors.New(`scanner "trivy" rejected the artifact (exit code 1)`)
	var seen []domain.ArtifactRef

	result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{Scan: recordingScan(&seen, nil, rejected)})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	require.ErrorIs(t, result.Failed[0].Error, rejected)
	assert.Equal(t, []domain.OperationType{domain.OpFail}, operations(result))
	assert.Zero(t, dst.Writes())
	assert.Empty(t, dst.Tags(t, "mirror/app"))
}

// push_mode update against real registries: a repeat run leaves an unchanged
// tag alone and refreshes a tag that moved at the source, with and without a
// platform filter (which strips the index, so its digest never matches).
func TestE2EUpdateModeUnchangedAndUpdated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		platforms []domain.Platform
		push      func(t *testing.T, reg *registrytest.Registry) string
	}{
		{name: "single image", push: func(t *testing.T, reg *registrytest.Registry) string {
			t.Helper()
			return reg.PushImage(t, "team/app", "v1")
		}},
		{name: "full index", push: func(t *testing.T, reg *registrytest.Registry) string {
			t.Helper()
			return reg.PushIndex(t, "team/app", "v1", "linux/amd64", "linux/arm64")
		}},
		{name: "index with platform filter", platforms: []domain.Platform{{OS: "linux", Architecture: "arm64"}}, push: func(t *testing.T, reg *registrytest.Registry) string {
			t.Helper()
			return reg.PushIndex(t, "team/app", "v1", "linux/amd64", "linux/arm64")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			tc.push(t, src)
			resource := e2eResource(src, dst, domain.PushModeUpdate, "v1")
			resource.Platforms = tc.platforms
			tr := newE2ETransporter()
			sync := func() *domain.SyncResult {
				t.Helper()
				result, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})
				require.NoError(t, err)
				require.Empty(t, result.Failed)
				return result
			}

			first := sync()
			require.Len(t, first.Synced, 1)
			copied := dst.Digest(t, "mirror/app", "v1")
			writes := dst.Writes()

			second := sync()
			require.Len(t, second.Unchanged, 1)
			assert.Equal(t, "content matches source", second.Unchanged[0].Message)
			assert.Equal(t, []domain.OperationType{domain.OpUnchanged}, operations(second))
			assert.Equal(t, writes, dst.Writes(), "an unchanged tag is not written")

			moved := tc.push(t, src)
			third := sync()
			require.Len(t, third.Synced, 1)
			assert.Equal(t, "updated (content differs)", third.Synced[0].Message)
			assert.Equal(t, []domain.OperationType{domain.OpPull, domain.OpOverwrite}, operations(third))
			updated := dst.Digest(t, "mirror/app", "v1")
			assert.NotEqual(t, copied, updated)
			if tc.platforms == nil {
				assert.Equal(t, moved, updated, "the moved tag is mirrored unchanged")
			} else {
				want := entryDigest(t, src, "team/app", moved, "linux/arm64")
				assert.Equal(t, []registrytest.IndexEntry{{Platform: "linux/arm64", Digest: want}}, dst.Index(t, "mirror/app", "v1"))
			}

			fourth := sync()
			require.Len(t, fourth.Unchanged, 1, "after the update the tag matches again")
		})
	}
}

// entryDigest returns the digest of the platform's image in the index ref.
func entryDigest(t *testing.T, reg *registrytest.Registry, repo, ref, platform string) string {
	t.Helper()
	for _, entry := range reg.Index(t, repo, ref) {
		if entry.Platform == platform {
			return entry.Digest
		}
	}
	t.Fatalf("index %s@%s has no %s image", repo, ref, platform)
	return ""
}
