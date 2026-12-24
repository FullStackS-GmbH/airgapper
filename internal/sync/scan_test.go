package sync_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/sync"
)

// writingTransporter behaves like the real transporters in skip mode: a
// version in existing is skipped without a scan; every other version is
// scanned through SyncOptions.Scan, pinned to a fake digest, and written only
// if the scan passes.
func writingTransporter(existing map[string]bool) *mockTransporter {
	return &mockTransporter{
		typeFn: func() domain.ResourceType { return domain.ResourceTypeImage },
		syncFn: func(ctx context.Context, r domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
			res := &domain.SyncResult{Resource: r}
			for _, v := range r.Versions {
				if existing[v] {
					res.Skipped = append(res.Skipped, domain.VersionResult{Version: v, Status: domain.SyncStatusSkipped, Message: "already exists"})
					continue
				}
				artifact := domain.ArtifactRef{Type: r.Type, Registry: r.Source.Registry, Repository: r.Source.Repository, Version: v, Digest: "sha256:" + v}
				if err := opts.ScanArtifact(ctx, artifact); err != nil {
					res.Failed = append(res.Failed, domain.VersionResult{Version: v, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()})
					continue
				}
				res.Synced = append(res.Synced, domain.VersionResult{Version: v, Status: domain.SyncStatusSynced})
			}
			return res, nil
		},
		listVersionsFn: func(context.Context, domain.Endpoint, *domain.Credential) ([]string, error) { return nil, nil },
		existsFn:       func(context.Context, domain.Endpoint, string, *domain.Credential) (bool, error) { return false, nil },
	}
}

func scanResource(versions ...string) domain.Resource {
	return domain.Resource{
		Type:        domain.ResourceTypeImage,
		Source:      domain.Endpoint{Registry: "src.io", Repository: "app"},
		Destination: domain.Endpoint{Registry: "dst.io", Repository: "app"},
		Versions:    versions,
		PushMode:    domain.PushModeSkip,
		ScannerRef:  "trivy",
	}
}

// Regression for the review finding: the engine used to scan every expanded
// version before the existence check, so an already-mirrored version failed
// the run (exit 1) as soon as a new CVE was published for it, although
// nothing would have been pushed. Only versions that are written are scanned.
func TestEngine_ScansOnlyVersionsThatAreWritten(t *testing.T) {
	t.Parallel()

	var scanned []domain.ArtifactRef
	rejectAll := &mockScanner{name: "trivy", scanFn: func(_ context.Context, a domain.ArtifactRef) (*domain.ScanResult, error) {
		scanned = append(scanned, a)
		return &domain.ScanResult{Passed: false, ExitCode: 1}, nil // a CVE published since the mirror
	}}
	engine := sync.NewEngine([]domain.Transporter{writingTransporter(map[string]bool{"1.0.0": true})},
		map[string]domain.Scanner{"trivy": rejectAll}, discardLogger())

	results, err := engine.Run(t.Context(), []domain.Resource{scanResource("1.0.0", "2.0.0")}, domain.SyncOptions{Logger: discardLogger()})

	require.NoError(t, err)
	require.Len(t, scanned, 1, "the already-mirrored version must not be scanned")
	assert.Equal(t, "2.0.0", scanned[0].Version)
	assert.Equal(t, "sha256:2.0.0", scanned[0].Digest, "the scanner sees the transporter's pinned artifact unchanged")
	require.Len(t, results[0].Skipped, 1)
	assert.Equal(t, "1.0.0", results[0].Skipped[0].Version, "the existing version is skipped, not failed")
	require.Len(t, results[0].Failed, 1)
	assert.Equal(t, "2.0.0", results[0].Failed[0].Version)
	require.ErrorIs(t, results[0].Failed[0].Error, domain.ErrScanFailed)
	assert.Equal(t, `scanner "trivy" rejected the artifact (exit code 1): scan failed`, results[0].Failed[0].Message)
}

// Port of the review repro: in skip mode, with every version mirrored, a
// rejecting scanner is never run and the run succeeds.
func TestEngine_ScannerNotRunWhenEverythingIsMirrored(t *testing.T) {
	t.Parallel()

	scans := 0
	rejectAll := &mockScanner{name: "trivy", scanFn: func(context.Context, domain.ArtifactRef) (*domain.ScanResult, error) {
		scans++
		return &domain.ScanResult{Passed: false, ExitCode: 1}, nil
	}}
	engine := sync.NewEngine([]domain.Transporter{writingTransporter(map[string]bool{"1.0.0": true})},
		map[string]domain.Scanner{"trivy": rejectAll}, discardLogger())

	results, err := engine.Run(t.Context(), []domain.Resource{scanResource("1.0.0")}, domain.SyncOptions{Logger: discardLogger()})

	require.NoError(t, err)
	assert.Zero(t, scans, "existing version in skip mode was scanned")
	assert.False(t, results[0].HasFailures(), "already-mirrored version reported as failed: %+v", results[0].Failed)
}

func TestEngine_ScanHookVerdicts(t *testing.T) {
	t.Parallel()

	execErr := errors.New(`exec: "trivy": executable file not found in $PATH`)
	for _, tc := range []struct {
		name        string
		result      *domain.ScanResult
		err         error
		wantErr     error
		wantMessage string
	}{
		{name: "pass", result: &domain.ScanResult{Passed: true}},
		{
			name: "rejection", result: &domain.ScanResult{Passed: false, ExitCode: 3, ErrorOutput: "CVE-2026-0001"},
			wantErr: domain.ErrScanFailed, wantMessage: `scanner "trivy" rejected the artifact (exit code 3): scan failed`,
		},
		{
			name: "scanner cannot run", err: execErr,
			wantErr: execErr, wantMessage: `scanner "trivy" could not run: exec: "trivy": executable file not found in $PATH`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			scanner := &mockScanner{name: "trivy", scanFn: func(context.Context, domain.ArtifactRef) (*domain.ScanResult, error) {
				return tc.result, tc.err
			}}
			engine := sync.NewEngine([]domain.Transporter{writingTransporter(nil)}, map[string]domain.Scanner{"trivy": scanner}, discardLogger())

			results, err := engine.Run(t.Context(), []domain.Resource{scanResource("v1")}, domain.SyncOptions{Logger: discardLogger()})

			require.NoError(t, err)
			if tc.wantErr == nil {
				require.Len(t, results[0].Synced, 1)
				assert.Empty(t, results[0].Failed)
				return
			}
			assert.Empty(t, results[0].Synced, "a version that did not pass its scan must not be written")
			require.Len(t, results[0].Failed, 1)
			require.ErrorIs(t, results[0].Failed[0].Error, tc.wantErr)
			assert.Equal(t, tc.wantMessage, results[0].Failed[0].Message)
		})
	}
}

func TestEngine_NoScanHookWithoutScanner(t *testing.T) {
	t.Parallel()

	var hooked bool
	mt := writingTransporter(nil)
	inner := mt.syncFn
	mt.syncFn = func(ctx context.Context, r domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
		hooked = opts.Scan != nil
		return inner(ctx, r, opts)
	}
	resource := scanResource("v1")
	resource.ScannerRef = ""

	results, err := sync.NewEngine([]domain.Transporter{mt}, nil, discardLogger()).
		Run(t.Context(), []domain.Resource{resource}, domain.SyncOptions{Logger: discardLogger()})

	require.NoError(t, err)
	assert.False(t, hooked)
	assert.Len(t, results[0].Synced, 1)
}

// A transporter that writes a version without asking the scanner must not
// get away with it: the version is reported as failed, so the run exits 1.
func TestEngine_UnscannedWriteFailsTheVersion(t *testing.T) {
	t.Parallel()

	ignoresScanner := &mockTransporter{
		typeFn: func() domain.ResourceType { return domain.ResourceTypeImage },
		syncFn: func(_ context.Context, r domain.Resource, _ domain.SyncOptions) (*domain.SyncResult, error) {
			return &domain.SyncResult{Resource: r, Synced: []domain.VersionResult{{Version: "v1", Status: domain.SyncStatusSynced}}}, nil
		},
		listVersionsFn: func(context.Context, domain.Endpoint, *domain.Credential) ([]string, error) { return nil, nil },
		existsFn:       func(context.Context, domain.Endpoint, string, *domain.Credential) (bool, error) { return false, nil },
	}
	passAll := &mockScanner{name: "trivy", scanFn: func(context.Context, domain.ArtifactRef) (*domain.ScanResult, error) {
		return &domain.ScanResult{Passed: true}, nil
	}}

	results, err := sync.NewEngine([]domain.Transporter{ignoresScanner}, map[string]domain.Scanner{"trivy": passAll}, discardLogger()).
		Run(t.Context(), []domain.Resource{scanResource("v1")}, domain.SyncOptions{Logger: discardLogger()})

	require.NoError(t, err)
	assert.Empty(t, results[0].Synced)
	require.Len(t, results[0].Failed, 1)
	require.ErrorIs(t, results[0].Failed[0].Error, domain.ErrScanFailed)
	assert.Contains(t, results[0].Failed[0].Message, "written without a passing scan")
	require.NotEmpty(t, results[0].Operations)
	assert.Equal(t, domain.OpFail, results[0].Operations[len(results[0].Operations)-1].Operation)
}

func TestEngine_UnknownScannerFailsTheResource(t *testing.T) {
	t.Parallel()

	var synced bool
	mt := writingTransporter(nil)
	inner := mt.syncFn
	mt.syncFn = func(ctx context.Context, r domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
		synced = true
		return inner(ctx, r, opts)
	}

	results, err := sync.NewEngine([]domain.Transporter{mt}, nil, discardLogger()).
		Run(t.Context(), []domain.Resource{scanResource("v1")}, domain.SyncOptions{Logger: discardLogger()})

	require.NoError(t, err)
	assert.False(t, synced, "nothing may be copied without the configured scanner")
	require.Len(t, results[0].Failed, 1)
	assert.Contains(t, results[0].Failed[0].Message, `scanner "trivy" not found`)
}
