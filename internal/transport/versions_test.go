package transport_test

import (
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestSyncVersions_BucketsByStatus(t *testing.T) {
	t.Parallel()

	statuses := map[string]domain.SyncStatus{
		"a": domain.SyncStatusSynced,
		"b": domain.SyncStatusSkipped,
		"c": domain.SyncStatusFailed,
		"d": domain.SyncStatusSynced,
		"e": domain.SyncStatusUnchanged,
	}

	result := transport.SyncVersions([]string{"a", "b", "c", "d", "e"}, func(version string) (domain.VersionResult, []domain.OperationRecord) {
		return domain.VersionResult{Version: version, Status: statuses[version]},
			[]domain.OperationRecord{{Version: version, Operation: domain.OpPush}}
	})

	assert.Equal(t, []string{"a", "d"}, versionsOf(result.Synced))
	assert.Equal(t, []string{"b"}, versionsOf(result.Skipped))
	assert.Equal(t, []string{"e"}, versionsOf(result.Unchanged))
	assert.Equal(t, []string{"c"}, versionsOf(result.Failed))
	assert.Len(t, result.Operations, 5, "operations from every version are collected in order")
	assert.Equal(t, 5, result.TotalCount())
}

func TestSyncVersions_NoVersions(t *testing.T) {
	t.Parallel()

	result := transport.SyncVersions(nil, func(string) (domain.VersionResult, []domain.OperationRecord) {
		t.Fatal("syncOne must not be called when there are no versions")
		return domain.VersionResult{}, nil
	})

	require.NotNil(t, result)
	assert.Equal(t, 0, result.TotalCount())
	assert.False(t, result.HasFailures())
}

func TestPlan(t *testing.T) {
	t.Parallel()

	errCompare := errors.New("registry unreachable")
	tests := []struct {
		name        string
		mode        domain.PushMode
		exists      bool
		same        bool
		compareErr  error
		wantAction  transport.Action
		wantCompare bool
		wantErr     error
	}{
		{name: "absent with skip", mode: domain.PushModeSkip, wantAction: transport.ActionCopy},
		{name: "absent with force", mode: domain.PushModeForce, wantAction: transport.ActionCopy},
		{name: "absent with update is copied without comparing", mode: domain.PushModeUpdate, wantAction: transport.ActionCopy},
		{name: "exists with skip", mode: domain.PushModeSkip, exists: true, wantAction: transport.ActionSkip},
		{name: "exists with force", mode: domain.PushModeForce, exists: true, wantAction: transport.ActionOverwrite},
		{name: "exists with unknown mode is skipped", mode: "clobber", exists: true, wantAction: transport.ActionSkip},
		{name: "update, same content", mode: domain.PushModeUpdate, exists: true, same: true, wantAction: transport.ActionUnchanged, wantCompare: true},
		{name: "update, content differs", mode: domain.PushModeUpdate, exists: true, wantAction: transport.ActionUpdate, wantCompare: true},
		{name: "update, comparison fails", mode: domain.PushModeUpdate, exists: true, compareErr: errCompare, wantCompare: true, wantErr: errCompare},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			compared := false
			action, err := transport.Plan(tt.mode, tt.exists, func() (bool, error) {
				compared = true
				return tt.same, tt.compareErr
			})

			assert.Equal(t, tt.wantCompare, compared, "content is compared only for update mode on an existing version")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAction, action)
		})
	}
}

func TestSettle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		action     transport.Action
		dryRun     bool
		wantDone   bool
		wantStatus domain.SyncStatus
		wantOp     domain.OperationType
		wantMsg    string
	}{
		{"copy is written", transport.ActionCopy, false, false, "", "", ""},
		{"overwrite is written", transport.ActionOverwrite, false, false, "", "", ""},
		{"update is written", transport.ActionUpdate, false, false, "", "", ""},
		{"skip", transport.ActionSkip, false, true, domain.SyncStatusSkipped, domain.OpSkip, "already exists"},
		{"unchanged", transport.ActionUnchanged, false, true, domain.SyncStatusUnchanged, domain.OpUnchanged, "content matches source"},
		{"dry-run copy", transport.ActionCopy, true, true, domain.SyncStatusSkipped, domain.OpPush, "dry-run: would sync"},
		{"dry-run skip", transport.ActionSkip, true, true, domain.SyncStatusSkipped, domain.OpSkip, "dry-run: would skip (already exists)"},
		{"dry-run overwrite", transport.ActionOverwrite, true, true, domain.SyncStatusSkipped, domain.OpOverwrite, "dry-run: would overwrite (already exists)"},
		{"dry-run update", transport.ActionUpdate, true, true, domain.SyncStatusSkipped, domain.OpOverwrite, "dry-run: would update (content differs)"},
		{"dry-run unchanged", transport.ActionUnchanged, true, true, domain.SyncStatusUnchanged, domain.OpUnchanged, "dry-run: would skip (unchanged)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			op := func(operation domain.OperationType, msg string) domain.OperationRecord {
				return domain.OperationRecord{Operation: operation, Message: msg}
			}

			vr, ops, done := transport.Settle(tt.action, tt.dryRun, "v1.0.0", discardLogger(), op)

			require.Equal(t, tt.wantDone, done)
			if !done {
				assert.Empty(t, ops)
				return
			}
			assert.Equal(t, tt.wantStatus, vr.Status)
			assert.Equal(t, "v1.0.0", vr.Version)
			assert.Equal(t, tt.wantMsg, vr.Message)
			require.Len(t, ops, 1)
			assert.Equal(t, tt.wantOp, ops[0].Operation)
			assert.Equal(t, tt.wantMsg, ops[0].Message)
		})
	}
}

func TestWritten(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		action  transport.Action
		wantMsg string
		wantOp  domain.OperationType
	}{
		{"new version", transport.ActionCopy, "copied", domain.OpPush},
		{"forced", transport.ActionOverwrite, "copied", domain.OpOverwrite},
		{"updated", transport.ActionUpdate, "updated (content differs)", domain.OpOverwrite},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			op := func(operation domain.OperationType, msg string) domain.OperationRecord {
				return domain.OperationRecord{Operation: operation, Message: msg}
			}

			vr, record := transport.Written(tt.action, "v1", "copied", op)

			assert.Equal(t, domain.VersionResult{Version: "v1", Status: domain.SyncStatusSynced, Message: tt.wantMsg}, vr)
			assert.Equal(t, tt.wantOp, record.Operation)
		})
	}
}

func TestAction_Replaces(t *testing.T) {
	t.Parallel()

	assert.True(t, transport.ActionOverwrite.Replaces())
	assert.True(t, transport.ActionUpdate.Replaces())
	for _, a := range []transport.Action{transport.ActionCopy, transport.ActionSkip, transport.ActionUnchanged} {
		assert.False(t, a.Replaces())
	}
}

func TestAction_Writes(t *testing.T) {
	t.Parallel()

	for _, a := range []transport.Action{transport.ActionCopy, transport.ActionOverwrite, transport.ActionUpdate} {
		assert.True(t, a.Writes())
	}
	for _, a := range []transport.Action{transport.ActionSkip, transport.ActionUnchanged} {
		assert.False(t, a.Writes(), "skipped and unchanged versions are neither written nor scanned")
	}
}

func versionsOf(results []domain.VersionResult) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, r.Version)
	}
	return out
}
