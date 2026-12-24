// Package sync provides the orchestration engine that drives the artifact
// synchronization workflow. It coordinates transporters, scanners, and
// credential resolution across all configured resources.
package sync

import (
	"context"
	"fmt"
	"log/slog"
	gosync "sync"

	"golang.org/x/sync/errgroup"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/pattern"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

// maxConcurrency is the maximum number of resources processed in parallel.
const maxConcurrency = 4

// Engine orchestrates the sync workflow across all resources. It resolves
// transporters, expands version patterns, runs optional scanners, and
// delegates the actual copy to the appropriate transporter.
type Engine struct {
	// transporters maps each resource type to its transporter.
	transporters map[domain.ResourceType]domain.Transporter

	// scanners maps scanner names to their implementations.
	scanners map[string]domain.Scanner

	// logger is the structured logger for the engine.
	logger *slog.Logger
}

// NewEngine creates a sync engine from the given transporters, scanner map, and
// logger. Each transporter is keyed by its Type(); if two share a type, the
// last one wins.
func NewEngine(transporters []domain.Transporter, scanners map[string]domain.Scanner, logger *slog.Logger) *Engine {
	byType := make(map[domain.ResourceType]domain.Transporter, len(transporters))
	for _, t := range transporters {
		byType[t.Type()] = t
	}
	return &Engine{
		transporters: byType,
		scanners:     scanners,
		logger:       logger,
	}
}

// Run processes all resources and returns aggregated results. Resources are
// processed concurrently using an errgroup with a maximum of 4 goroutines.
// The method returns all collected SyncResults even if individual resources
// encounter errors. A top-level error is returned only if the context is
// cancelled or an unrecoverable infrastructure error occurs.
func (e *Engine) Run(ctx context.Context, resources []domain.Resource, opts domain.SyncOptions) ([]domain.SyncResult, error) {
	// Each goroutine writes only its own slot, so results keep config order.
	results := make([]domain.SyncResult, len(resources))
	var g errgroup.Group

	g.SetLimit(maxConcurrency)

	for i, res := range resources {
		g.Go(func() error {
			result, err := e.processResource(ctx, res, opts)
			if err != nil {
				// A resource-level failure must not abort the rest of the run.
				// An operator mirroring 40 resources needs the other 39 synced
				// and a report naming the one that broke — not a run that stops
				// at the first unreachable registry.
				e.logger.Error("resource failed",
					slog.String("resource_type", res.Type.String()),
					slog.String("source", res.Source.String()),
					slog.String("error", err.Error()),
				)
				result = failedResource(res, err)
			}

			results[i] = *result

			return nil
		})
	}

	// No goroutine returns an error; every failure is recorded as a result.
	_ = g.Wait()

	// A cancelled or timed-out context is a run-level problem: the results
	// gathered so far are still returned, but the caller must not treat the run
	// as complete.
	if err := ctx.Err(); err != nil {
		return results, fmt.Errorf("sync run interrupted: %w", err)
	}

	return results, nil
}

// failedResource converts a resource-level error into a SyncResult so the
// failure is counted and printed like any other, instead of vanishing from the
// totals. Resources that fail before their versions are known are reported
// against their configured version list.
func failedResource(res domain.Resource, err error) *domain.SyncResult {
	versions := res.Versions
	if len(versions) == 0 {
		versions = []string{""}
	}

	result := &domain.SyncResult{Resource: res}
	for _, version := range versions {
		result.Failed = append(result.Failed, domain.VersionResult{
			Version: version,
			Status:  domain.SyncStatusFailed,
			Error:   err,
			Message: err.Error(),
		})
		result.Operations = append(result.Operations, domain.OperationRecord{
			ResourceType: res.Type,
			Operation:    domain.OpFail,
			Source:       res.Source.String(),
			Destination:  res.Destination.String(),
			Version:      version,
			Message:      err.Error(),
		})
	}
	return result
}

// processResource handles the full sync lifecycle for a single resource:
// transporter lookup, version expansion, optional scanning, and sync.
func (e *Engine) processResource(ctx context.Context, res domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
	rLogger := e.logger.With(
		slog.String("resource_type", res.Type.String()),
		slog.String("source", res.Source.String()),
		slog.String("destination", res.Destination.String()),
	)

	// Look up the appropriate transporter for this resource type.
	t, ok := e.transporters[res.Type]
	if !ok {
		return nil, fmt.Errorf("resource %s %s: no transporter for resource type %q: %w",
			res.Type, res.Source, res.Type, domain.ErrUnsupportedTransport)
	}

	// Expand version patterns into concrete version lists.
	expandedVersions, readOps, err := e.expandVersions(ctx, t, res, opts, rLogger)
	if err != nil {
		return nil, fmt.Errorf("resource %s %s: expand versions: %w", res.Type, res.Source, err)
	}

	rLogger.Debug("expanded versions",
		slog.Int("count", len(expandedVersions)),
		slog.Any("versions", expandedVersions),
	)

	// Build a modified resource with the expanded version list.
	expandedRes := res
	expandedRes.Versions = expandedVersions

	// The transporter runs the scanner itself, once it has decided to write a
	// version and pinned it to the content it will copy; see scanGate.
	resOpts := opts
	var gate *scanGate
	if res.ScannerRef != "" {
		s, ok := e.scanners[res.ScannerRef]
		if !ok {
			return nil, fmt.Errorf("scanner %q not found", res.ScannerRef)
		}
		gate = &scanGate{scanner: s, name: res.ScannerRef, logger: rLogger, passed: map[string]bool{}}
		resOpts.Scan = gate.scan
	}

	// Delegate the actual sync to the transporter.
	result, err := t.Sync(ctx, expandedRes, resOpts)
	if err != nil {
		return nil, fmt.Errorf("resource %s %s: sync: %w", res.Type, res.Source, err)
	}
	if gate != nil {
		gate.enforce(result)
	}

	// Prepend the read operations, in the order they happened.
	result.Operations = append(readOps, result.Operations...)

	return result, nil
}

// expandVersions resolves version patterns (regex patterns) into concrete
// version strings by listing available versions and filtering with pattern
// matching. It also returns operation records for each ListVersions call.
//
// The result holds every version once, in the order first seen: a literal
// that a pattern also matches, or two overlapping patterns, would otherwise
// sync, scan and count the same version twice. A pattern entry that names a
// listed version verbatim selects that version (see pattern.Expand). A
// pattern matching nothing is logged as a warning and noted in its read
// operation; it is not an error, as a pattern may legitimately match nothing
// yet.
func (e *Engine) expandVersions(ctx context.Context, t domain.Transporter, res domain.Resource, opts domain.SyncOptions, logger *slog.Logger) ([]string, []domain.OperationRecord, error) {
	var expanded []string
	var ops []domain.OperationRecord
	seen := make(map[string]bool, len(res.Versions))
	add := func(versions ...string) {
		for _, v := range versions {
			if !seen[v] {
				seen[v] = true
				expanded = append(expanded, v)
			}
		}
	}

	for _, version := range res.Versions {
		if !pattern.IsPattern(version) {
			// Literal version, use as-is.
			add(version)
			continue
		}

		// Version is a pattern; list available versions and filter, with the
		// same credential lookup as the transporters.
		creds, err := registry.ResolveCredentials(res.SourceCredentialsRef, sourceCredentialHost(res), credentialTypeForResource(res.Type), opts.Credentials)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve source credentials for pattern expansion: %w", err)
		}

		available, err := t.ListVersions(ctx, res.Source, creds)
		if err != nil {
			return nil, nil, fmt.Errorf("list versions for pattern %q: %w", version, err)
		}

		matched, err := pattern.Expand(version, available)
		if err != nil {
			return nil, nil, fmt.Errorf("match pattern %q: %w", version, err)
		}

		// Record the read operation.
		ops = append(ops, domain.OperationRecord{
			ResourceType: res.Type,
			Operation:    domain.OpRead,
			Source:       res.Source.String(),
			Destination:  res.Destination.String(),
			Message:      fmt.Sprintf("listed %d versions from source for pattern %q, %s", len(available), version, matchedCount(len(matched))),
		})

		if len(matched) == 0 {
			logger.Warn("pattern matched no versions at the source",
				slog.String("pattern", version),
				slog.Int("available", len(available)),
			)
		} else {
			logger.Debug("pattern matched",
				slog.String("pattern", version),
				slog.Int("count", len(matched)),
				slog.Any("matched", matched),
			)
		}

		add(matched...)
	}

	return expanded, ops, nil
}

// matchedCount describes how many versions a pattern matched.
func matchedCount(n int) string {
	if n == 0 {
		return "none matched"
	}
	return fmt.Sprintf("%d matched", n)
}

// sourceCredentialHost returns the host-based credential lookup key for a
// resource's source, the same key its transporter uses: the registry for
// images and Helm charts (empty for Docker Hub short names such as "ubuntu",
// which the lookup maps to docker.io), and the repository URL for Git, which
// has no registry.
func sourceCredentialHost(res domain.Resource) string {
	if res.Source.Registry == "" && res.Type == domain.ResourceTypeGit {
		return res.Source.Repository
	}
	return res.Source.Registry
}

func credentialTypeForResource(resourceType domain.ResourceType) domain.CredentialType {
	switch resourceType {
	case domain.ResourceTypeImage:
		return domain.CredentialTypeImage
	case domain.ResourceTypeHelm:
		return domain.CredentialTypeHelm
	case domain.ResourceTypeGit:
		return domain.CredentialTypeGit
	case domain.ResourceTypeFile:
		return domain.CredentialTypeFile
	default:
		return domain.CredentialType("")
	}
}

// maxLoggedScannerOutput bounds how much scanner stderr one log line carries.
const maxLoggedScannerOutput = 2048

// truncate shortens s to at most n bytes.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}

// scanGate runs a resource's scanner for its transporter, as the
// domain.ScanFunc in SyncOptions.Scan, and remembers which versions passed.
//
// Transporters scan only the versions they are about to write, pinned to the
// content they then copy, so an already-mirrored version is never re-scanned
// and a tag that moves after the scan cannot smuggle unscanned content in.
type scanGate struct {
	scanner domain.Scanner
	name    string
	logger  *slog.Logger

	mu     gosync.Mutex
	passed map[string]bool
}

// scan runs the scanner on one artifact. It returns nil when the scan passed,
// an error wrapping domain.ErrScanFailed when the scanner rejected the
// artifact, and any other error when the scanner could not run at all; the
// transporter reports either error as the version's failure.
func (g *scanGate) scan(ctx context.Context, artifact domain.ArtifactRef) error {
	logger := g.logger.With(
		slog.String("scanner", g.name),
		slog.String("version", artifact.Version),
		slog.String("digest", artifact.Digest),
	)

	result, err := g.scanner.Scan(ctx, artifact)
	if err != nil {
		logger.Error("scanner execution error", slog.String("error", err.Error()))
		return fmt.Errorf("scanner %q could not run: %w", g.name, err)
	}

	if result.ErrorOutput != "" {
		logger.Debug("scanner stderr", slog.String("stderr", truncate(result.ErrorOutput, maxLoggedScannerOutput)))
	}

	if !result.Passed {
		logger.Warn("scan failed, holding back version", slog.Int("exit_code", result.ExitCode))
		return fmt.Errorf("scanner %q rejected the artifact (exit code %d): %w", g.name, result.ExitCode, domain.ErrScanFailed)
	}

	logger.Debug("scan passed")
	g.mu.Lock()
	g.passed[artifact.Version] = true
	g.mu.Unlock()
	return nil
}

// enforce turns every version the transporter reports as written without a
// passing scan into a failure. Transporters scan before they write, so this
// only fires for one that ignored SyncOptions.Scan; the run must then fail
// loudly rather than report unscanned content as synced.
func (g *scanGate) enforce(result *domain.SyncResult) {
	g.mu.Lock()
	defer g.mu.Unlock()

	synced := result.Synced[:0:0]
	for _, vr := range result.Synced {
		if g.passed[vr.Version] {
			synced = append(synced, vr)
			continue
		}
		err := fmt.Errorf("version was written without a passing scan by %q: %w", g.name, domain.ErrScanFailed)
		g.logger.Error("unscanned version written", slog.String("scanner", g.name), slog.String("version", vr.Version))
		result.Failed = append(result.Failed, domain.VersionResult{Version: vr.Version, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()})
		result.Operations = append(result.Operations, domain.OperationRecord{
			ResourceType: result.Resource.Type,
			Operation:    domain.OpFail,
			Source:       result.Resource.Source.String(),
			Destination:  result.Resource.Destination.String(),
			Version:      vr.Version,
			Message:      err.Error(),
		})
	}
	result.Synced = synced
}
