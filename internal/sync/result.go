package sync

import (
	"fmt"
	"strings"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/redact"
)

// OperationCounts aggregates counts by operation type.
type OperationCounts struct {
	Read      int
	Pull      int
	Push      int
	Skip      int
	Unchanged int
	Overwrite int
	Fail      int
}

// ResourceTypeSummary provides per-resource-type breakdown.
type ResourceTypeSummary struct {
	Type       domain.ResourceType
	Versions   int
	Synced     int
	Skipped    int
	Unchanged  int
	Failed     int
	Operations OperationCounts
}

// Summary aggregates counts across multiple SyncResults, providing a
// high-level overview of the sync run outcome.
type Summary struct {
	// TotalResources is the number of resources processed.
	TotalResources int

	// TotalVersions is the total number of versions across all resources.
	TotalVersions int

	// Synced is the number of versions successfully copied.
	Synced int

	// Skipped is the number of versions skipped (already present or dry-run).
	Skipped int

	// Unchanged is the number of versions whose destination already matched
	// the source (push_mode update).
	Unchanged int

	// Failed is the number of versions that failed to sync.
	Failed int

	// Operations aggregates counts by operation type across all resources.
	Operations OperationCounts

	// ByType provides a per-resource-type breakdown.
	ByType map[domain.ResourceType]ResourceTypeSummary
}

// Summarize calculates aggregate counts from a slice of SyncResults.
func Summarize(results []domain.SyncResult) Summary {
	s := Summary{
		TotalResources: len(results),
		ByType:         make(map[domain.ResourceType]ResourceTypeSummary),
	}

	for _, r := range results {
		s.TotalVersions += r.TotalCount()
		s.Synced += len(r.Synced)
		s.Skipped += len(r.Skipped)
		s.Unchanged += len(r.Unchanged)
		s.Failed += len(r.Failed)

		// Aggregate operation counts.
		for _, op := range r.Operations {
			addOp(&s.Operations, op.Operation)
		}

		// Per-type breakdown.
		rt := r.Resource.Type
		ts := s.ByType[rt]
		ts.Type = rt
		ts.Versions += r.TotalCount()
		ts.Synced += len(r.Synced)
		ts.Skipped += len(r.Skipped)
		ts.Unchanged += len(r.Unchanged)
		ts.Failed += len(r.Failed)
		for _, op := range r.Operations {
			addOp(&ts.Operations, op.Operation)
		}
		s.ByType[rt] = ts
	}

	return s
}

// addOp increments the appropriate counter in OperationCounts.
func addOp(c *OperationCounts, op domain.OperationType) {
	switch op {
	case domain.OpRead:
		c.Read++
	case domain.OpPull:
		c.Pull++
	case domain.OpPush:
		c.Push++
	case domain.OpSkip:
		c.Skip++
	case domain.OpUnchanged:
		c.Unchanged++
	case domain.OpOverwrite:
		c.Overwrite++
	case domain.OpFail:
		c.Fail++
	}
}

// FormatResult returns a human-readable line for a single version result.
// The format is: "[type] source:version -> destination:version  STATUS (message)"
func FormatResult(resourceType domain.ResourceType, source, destination string, vr domain.VersionResult) string {
	status := strings.ToUpper(vr.Status.String())

	line := fmt.Sprintf("[%s] %s:%s -> %s:%s  %s",
		resourceType,
		source, vr.Version,
		destination, vr.Version,
		status,
	)

	message := vr.Message
	if message == "" && vr.Error != nil {
		message = vr.Error.Error()
	}
	if message != "" {
		line += fmt.Sprintf(" (%s)", message)
	}

	return redact.URLCredentials(line)
}

// FormatSummary returns a human-readable multi-line summary of the sync run.
func FormatSummary(s Summary) string {
	var b strings.Builder

	b.WriteString("\n=== Sync Summary ===\n")
	fmt.Fprintf(&b, "Resources: %d | Versions: %d | Synced: %d | Skipped: %d | Unchanged: %d | Failed: %d\n",
		s.TotalResources, s.TotalVersions, s.Synced, s.Skipped, s.Unchanged, s.Failed)

	fmt.Fprintf(&b, "Operations: read=%d pull=%d push=%d skip=%d unchanged=%d overwrite=%d fail=%d\n",
		s.Operations.Read, s.Operations.Pull, s.Operations.Push,
		s.Operations.Skip, s.Operations.Unchanged, s.Operations.Overwrite, s.Operations.Fail)

	if len(s.ByType) > 0 {
		b.WriteString("\nBy type:\n")
		for _, rt := range []domain.ResourceType{domain.ResourceTypeImage, domain.ResourceTypeHelm, domain.ResourceTypeGit, domain.ResourceTypeFile} {
			ts, ok := s.ByType[rt]
			if !ok {
				continue
			}
			fmt.Fprintf(&b, "  %s: %d versions (%d synced, %d skipped, %d unchanged, %d failed)\n",
				rt, ts.Versions, ts.Synced, ts.Skipped, ts.Unchanged, ts.Failed)
		}
	}

	return b.String()
}
