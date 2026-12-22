package git

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// Regression for the review finding: a dry run looked the short name up at
// the destination, where "feature" also matches a tag, and predicted a skip;
// the real run resolves it to refs/heads/feature at the source and pushes.
// Both now resolve the ref at the source first.
func TestDryRunAgreesWithRealRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		prepare    func(t *testing.T, dst string)
		wantDryRun string
		wantStatus domain.SyncStatus
	}{
		{
			name: "destination has a tag named like the source branch",
			prepare: func(t *testing.T, dst string) {
				t.Helper()
				other := newSourceRepo(t)
				runGit(t, other, "tag", "feature")
				runGit(t, other, "push", "-q", dst, "refs/tags/feature:refs/tags/feature")
			},
			wantDryRun: "dry-run: would sync",
			wantStatus: domain.SyncStatusSynced,
		},
		{
			name:       "destination lacks the branch",
			prepare:    func(*testing.T, string) {},
			wantDryRun: "dry-run: would sync",
			wantStatus: domain.SyncStatusSynced,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := newSourceRepo(t), newBareRepo(t)
			tc.prepare(t, dst)
			res := syncResource(src, dst, domain.PushModeSkip, "feature")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			dry, err := New(logger).Sync(t.Context(), res, domain.SyncOptions{DryRun: true, Logger: logger})
			require.NoError(t, err)
			real := runSync(t, res)

			require.Len(t, dry.Skipped, 1)
			assert.Equal(t, tc.wantDryRun, dry.Skipped[0].Message)
			all := real.VersionResults()
			require.Len(t, all, 1)
			assert.Equal(t, tc.wantStatus, all[0].Status, all[0].Message)
			assert.Equal(t, runGit(t, src, "rev-parse", "feature"), runGit(t, dst, "rev-parse", "refs/heads/feature"))
		})
	}
}

// scanHook records every artifact it is asked about and runs during, if
// set, before letting the version through.
func scanHook(seen *[]domain.ArtifactRef, during func()) domain.ScanFunc {
	return func(_ context.Context, artifact domain.ArtifactRef) error {
		*seen = append(*seen, artifact)
		if during != nil {
			during()
		}
		return nil
	}
}

func syncWithScan(t *testing.T, res domain.Resource, scan domain.ScanFunc) *domain.SyncResult {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	result, err := New(logger).Sync(t.Context(), res, domain.SyncOptions{Logger: logger, Scan: scan})
	require.NoError(t, err)
	return result
}

// The ref is resolved to a commit once; the scanner is told that commit and
// exactly that commit is pushed, although the branch advanced meanwhile.
func TestScanAndPushSameCommitWhenBranchMoves(t *testing.T) {
	t.Parallel()
	src, dst := newSourceRepo(t), newBareRepo(t)
	scanned := runGit(t, src, "rev-parse", "main")
	var seen []domain.ArtifactRef
	advance := func() { runGit(t, src, "commit", "-q", "--allow-empty", "-m", "unscanned") }

	result := syncWithScan(t, syncResource(src, dst, domain.PushModeSkip, "main"), scanHook(&seen, advance))

	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	require.Len(t, seen, 1)
	assert.Equal(t, domain.ArtifactRef{Type: domain.ResourceTypeGit, Repository: "file://" + src, Version: "main", Digest: scanned}, seen[0])
	assert.Equal(t, "file://"+src+"@"+scanned, seen[0].FullRef())
	assert.NotEqual(t, scanned, runGit(t, src, "rev-parse", "main"), "the branch did move at the source")
	assert.Equal(t, scanned, runGit(t, dst, "rev-parse", "refs/heads/main"), "the destination holds the scanned commit")
}

// A rewritten branch no longer contains the scanned commit; pushing its new
// tip would mirror unscanned content, so the ref fails instead.
func TestScannedCommitNoLongerReachableFails(t *testing.T) {
	t.Parallel()
	src, dst := newSourceRepo(t), newBareRepo(t)
	rewrite := func() {
		runGit(t, src, "checkout", "-q", "--orphan", "rewritten")
		runGit(t, src, "commit", "-q", "--allow-empty", "-m", "rewritten history")
		runGit(t, src, "branch", "-q", "-f", "feature", "rewritten")
	}
	var seen []domain.ArtifactRef

	result := syncWithScan(t, syncResource(src, dst, domain.PushModeSkip, "feature"), scanHook(&seen, rewrite))

	require.Len(t, result.Failed, 1)
	assert.Contains(t, result.Failed[0].Message, "no longer reachable")
	assert.Empty(t, runGit(t, dst, "for-each-ref"), "nothing may be pushed")
}

// For an annotated tag the scanner is told the commit the tag points to, and
// the tag object itself is pushed, so the destination tag stays annotated.
func TestScanSeesCommitOfAnnotatedTag(t *testing.T) {
	t.Parallel()
	src, dst := newSourceRepo(t), newBareRepo(t)
	runGit(t, src, "tag", "-a", "v2", "-m", "release v2")
	commit := runGit(t, src, "rev-parse", "v2^{commit}")
	tagObject := runGit(t, src, "rev-parse", "v2")
	require.NotEqual(t, commit, tagObject)
	var seen []domain.ArtifactRef

	result := syncWithScan(t, syncResource(src, dst, domain.PushModeSkip, "v2"), scanHook(&seen, nil))

	require.Empty(t, result.Failed)
	require.Len(t, seen, 1)
	assert.Equal(t, commit, seen[0].Digest)
	assert.Equal(t, tagObject, runGit(t, dst, "rev-parse", "refs/tags/v2"))
}

func TestScanRunsOnlyForWrittenRefs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		pushMode domain.PushMode
		dryRun   bool
		moved    bool
		wantScan bool
	}{
		{name: "skip of an existing ref", pushMode: domain.PushModeSkip, moved: true},
		{name: "update of an unchanged ref", pushMode: domain.PushModeUpdate},
		{name: "update of a moved ref", pushMode: domain.PushModeUpdate, moved: true, wantScan: true},
		{name: "force of an existing ref", pushMode: domain.PushModeForce, wantScan: true},
		{name: "dry run of a moved ref in update mode", pushMode: domain.PushModeUpdate, dryRun: true, moved: true, wantScan: true},
		{name: "dry run of an existing ref in skip mode", pushMode: domain.PushModeSkip, dryRun: true, moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := newSourceRepo(t), newBareRepo(t)
			runSync(t, syncResource(src, dst, domain.PushModeSkip, "main"))
			if tc.moved {
				runGit(t, src, "commit", "-q", "--allow-empty", "-m", "second")
			}
			var seen []domain.ArtifactRef
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			_, err := New(logger).Sync(t.Context(), syncResource(src, dst, tc.pushMode, "main"),
				domain.SyncOptions{Logger: logger, DryRun: tc.dryRun, Scan: scanHook(&seen, nil)})

			require.NoError(t, err)
			if !tc.wantScan {
				assert.Empty(t, seen)
				return
			}
			require.Len(t, seen, 1)
			assert.Equal(t, runGit(t, src, "rev-parse", "main"), seen[0].Digest)
		})
	}
}
