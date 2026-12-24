// Package transport holds helpers shared by every Transporter implementation.
package transport

import (
	"log/slog"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// OpFunc builds an operation record for the version being synced.
type OpFunc func(operation domain.OperationType, message string) domain.OperationRecord

// SyncVersions runs syncOne for each version and buckets the results by status.
// The caller assigns the Resource field on the returned SyncResult, since some
// transporters resolve the effective destination while syncing.
func SyncVersions(versions []string, syncOne func(version string) (domain.VersionResult, []domain.OperationRecord)) *domain.SyncResult {
	result := &domain.SyncResult{}
	for _, version := range versions {
		vr, ops := syncOne(version)
		result.Operations = append(result.Operations, ops...)
		switch vr.Status {
		case domain.SyncStatusSynced:
			result.Synced = append(result.Synced, vr)
		case domain.SyncStatusSkipped:
			result.Skipped = append(result.Skipped, vr)
		case domain.SyncStatusUnchanged:
			result.Unchanged = append(result.Unchanged, vr)
		case domain.SyncStatusFailed:
			result.Failed = append(result.Failed, vr)
		}
	}
	return result
}

// Action is what a transporter does with one version, as decided by Plan.
type Action int

const (
	// ActionCopy copies a version that is absent at the destination.
	ActionCopy Action = iota
	// ActionSkip leaves an existing version alone without comparing it
	// (push_mode skip).
	ActionSkip
	// ActionOverwrite replaces an existing version unconditionally
	// (push_mode force).
	ActionOverwrite
	// ActionUpdate replaces an existing version whose content differs from
	// the source (push_mode update).
	ActionUpdate
	// ActionUnchanged leaves an existing version alone because its content
	// matches the source (push_mode update).
	ActionUnchanged
)

// Writes reports whether the action writes the version to the destination:
// a copy, an overwrite or an update. Only these versions are scanned.
func (a Action) Writes() bool {
	return a == ActionCopy || a == ActionOverwrite || a == ActionUpdate
}

// Replaces reports whether the action rewrites a version that already exists
// at the destination. Git forces its push for these.
func (a Action) Replaces() bool {
	return a == ActionOverwrite || a == ActionUpdate
}

// Plan decides what to do with one version from the push mode and whether it
// exists at the destination. sameContent is called only for push_mode update
// and only when the version exists (so it may be nil for other modes); it
// reports whether the destination holds the content the source has now. Its
// error is returned unchanged so the caller can report the failed comparison.
// An unknown mode is treated as skip, the mode that never writes over an
// existing artifact.
func Plan(mode domain.PushMode, exists bool, sameContent func() (bool, error)) (Action, error) {
	switch {
	case !exists:
		return ActionCopy, nil
	case mode == domain.PushModeForce:
		return ActionOverwrite, nil
	case mode == domain.PushModeUpdate:
		same, err := sameContent()
		if err != nil {
			return ActionSkip, err
		}
		if same {
			return ActionUnchanged, nil
		}
		return ActionUpdate, nil
	default:
		return ActionSkip, nil
	}
}

// Settle returns the final result for a version that is not written: a
// skipped or unchanged version, and every version of a dry run. done is false
// when the version must be copied; the caller then copies it and reports the
// outcome with Written.
//
// A dry run reports what it would have done. Versions it would write count as
// skipped, since nothing was written; an unchanged version counts as unchanged
// either way, because its destination already matches the source.
func Settle(action Action, dryRun bool, version string, logger *slog.Logger, op OpFunc) (vr domain.VersionResult, ops []domain.OperationRecord, done bool) {
	status := domain.SyncStatusSkipped
	var (
		msg    string
		opType domain.OperationType
	)
	switch {
	case action == ActionUnchanged:
		status, opType, msg = domain.SyncStatusUnchanged, domain.OpUnchanged, "content matches source"
		if dryRun {
			msg = "dry-run: would skip (unchanged)"
		}
	case !dryRun && action == ActionSkip:
		opType, msg = domain.OpSkip, "already exists"
	case !dryRun:
		return domain.VersionResult{}, nil, false
	case action == ActionSkip:
		opType, msg = domain.OpSkip, "dry-run: would skip (already exists)"
	case action == ActionOverwrite:
		opType, msg = domain.OpOverwrite, "dry-run: would overwrite (already exists)"
	case action == ActionUpdate:
		opType, msg = domain.OpOverwrite, "dry-run: would update (content differs)"
	default:
		opType, msg = domain.OpPush, "dry-run: would sync"
	}

	logger.Info(msg, slog.String("status", status.String()))
	return domain.VersionResult{Version: version, Status: status, Message: msg},
		[]domain.OperationRecord{op(opType, msg)}, true
}

// Written reports a version that was copied to the destination by action.
// message describes the copy in the transporter's terms ("copied", "pushed");
// an update reports itself instead, so a refreshed version can be told from a
// new one.
func Written(action Action, version, message string, op OpFunc) (domain.VersionResult, domain.OperationRecord) {
	switch action {
	case ActionUpdate:
		const updated = "updated (content differs)"
		return domain.VersionResult{Version: version, Status: domain.SyncStatusSynced, Message: updated},
			op(domain.OpOverwrite, updated)
	case ActionOverwrite:
		return domain.VersionResult{Version: version, Status: domain.SyncStatusSynced, Message: message},
			op(domain.OpOverwrite, "force pushed (overwritten)")
	default:
		return domain.VersionResult{Version: version, Status: domain.SyncStatusSynced, Message: message},
			op(domain.OpPush, "pushed to destination")
	}
}
