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

// statusOf runs one update-mode sync of ref and returns its single result.
func statusOf(t *testing.T, res domain.Resource, dryRun bool) (domain.VersionResult, []domain.OperationRecord) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	result, err := New(logger).Sync(context.Background(), res, domain.SyncOptions{DryRun: dryRun, Logger: logger})
	require.NoError(t, err)
	all := result.VersionResults()
	require.Len(t, all, 1)
	return all[0], result.Operations
}

func TestSyncUpdateModeFollowsTheSourceBranch(t *testing.T) {
	t.Parallel()
	src, dst := newSourceRepo(t), newBareRepo(t)
	res := syncResource(src, dst, domain.PushModeUpdate, "main")

	vr, ops := statusOf(t, res, false)
	require.Equal(t, domain.SyncStatusSynced, vr.Status, vr.Message)
	assert.Equal(t, domain.OpPush, ops[len(ops)-1].Operation, "an absent ref is copied")

	vr, ops = statusOf(t, res, false)
	assert.Equal(t, domain.SyncStatusUnchanged, vr.Status, vr.Message)
	assert.Equal(t, []domain.OperationType{domain.OpUnchanged}, opTypes(ops), "an unchanged ref is neither fetched nor pushed")

	before := runGit(t, dst, "rev-parse", "refs/heads/main")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "second")

	vr, _ = statusOf(t, res, true)
	assert.Equal(t, domain.SyncStatusSkipped, vr.Status)
	assert.Equal(t, "dry-run: would update (content differs)", vr.Message)
	assert.Equal(t, before, runGit(t, dst, "rev-parse", "refs/heads/main"), "a dry run does not push")

	vr, ops = statusOf(t, res, false)
	assert.Equal(t, domain.SyncStatusSynced, vr.Status, vr.Message)
	assert.Equal(t, "updated (content differs)", vr.Message)
	assert.Equal(t, []domain.OperationType{domain.OpPull, domain.OpOverwrite}, opTypes(ops))
	assert.Equal(t, runGit(t, src, "rev-parse", "refs/heads/main"), runGit(t, dst, "rev-parse", "refs/heads/main"))

	// A rewritten source branch is not a fast-forward; update follows it.
	runGit(t, src, "commit", "-q", "--amend", "--allow-empty", "-m", "rewritten")
	vr, _ = statusOf(t, res, false)
	assert.Equal(t, domain.SyncStatusSynced, vr.Status, vr.Message)
	assert.Equal(t, runGit(t, src, "rev-parse", "refs/heads/main"), runGit(t, dst, "rev-parse", "refs/heads/main"))

	vr, _ = statusOf(t, res, true)
	assert.Equal(t, domain.SyncStatusUnchanged, vr.Status)
	assert.Equal(t, "dry-run: would skip (unchanged)", vr.Message)
}

func TestSyncUpdateModeComparesTagObjects(t *testing.T) {
	t.Parallel()
	src, dst := newSourceRepo(t), newBareRepo(t)
	runGit(t, src, "tag", "-a", "v2", "-m", "release v2")

	for _, tag := range []string{"v1", "v2"} {
		res := syncResource(src, dst, domain.PushModeUpdate, tag)
		vr, _ := statusOf(t, res, false)
		require.Equal(t, domain.SyncStatusSynced, vr.Status, vr.Message)
		vr, _ = statusOf(t, res, false)
		require.Equal(t, domain.SyncStatusUnchanged, vr.Status, vr.Message)
	}

	// Re-tag both on a new commit: a moved lightweight tag and a replaced
	// annotated tag object are both changes, and git only moves tags by force.
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "second")
	runGit(t, src, "tag", "-f", "v1")
	runGit(t, src, "tag", "-f", "-a", "v2", "-m", "release v2, again")

	for _, tag := range []string{"v1", "v2"} {
		vr, _ := statusOf(t, syncResource(src, dst, domain.PushModeUpdate, tag), false)
		assert.Equal(t, domain.SyncStatusSynced, vr.Status, vr.Message)
		assert.Equal(t, runGit(t, src, "rev-parse", "refs/tags/"+tag), runGit(t, dst, "rev-parse", "refs/tags/"+tag),
			"the destination holds the same tag object as the source")
	}
}

func TestResolveDigest(t *testing.T) {
	t.Parallel()
	src := newSourceRepo(t)
	runGit(t, src, "tag", "-a", "v2", "-m", "release v2")
	endpoint := domain.Endpoint{Repository: "file://" + src}
	transporter := New(slog.New(slog.NewTextHandler(io.Discard, nil)))

	for _, tt := range []struct {
		ref, want string
	}{
		{ref: "main", want: runGit(t, src, "rev-parse", "refs/heads/main")},
		{ref: "refs/heads/feature", want: runGit(t, src, "rev-parse", "refs/heads/feature")},
		{ref: "v1", want: runGit(t, src, "rev-parse", "refs/heads/main")},
		{ref: "v2", want: runGit(t, src, "rev-parse", "refs/tags/v2")},
	} {
		got, err := transporter.ResolveDigest(context.Background(), endpoint, tt.ref, nil)
		require.NoError(t, err, tt.ref)
		assert.Equal(t, tt.want, got, tt.ref)
	}
	assert.NotEqual(t, runGit(t, src, "rev-parse", "refs/heads/main"), runGit(t, src, "rev-parse", "refs/tags/v2"),
		"an annotated tag resolves to its tag object, not the commit")

	_, err := transporter.ResolveDigest(context.Background(), endpoint, "nope", nil)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

func opTypes(ops []domain.OperationRecord) []domain.OperationType {
	out := make([]domain.OperationType, 0, len(ops))
	for _, op := range ops {
		out = append(out, op.Operation)
	}
	return out
}
