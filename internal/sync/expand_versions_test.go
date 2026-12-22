package sync_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	stdsync "sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/sync"
)

// listingTransporter lists a fixed set of source versions, reports nothing as
// present at the destination, and syncs every version it is handed.
type listingTransporter struct {
	resourceType domain.ResourceType
	listed       []string

	mu        stdsync.Mutex
	synced    []string
	listCreds []*domain.Credential
}

func (l *listingTransporter) Type() domain.ResourceType { return l.resourceType }

// Sync writes every version, calling the scan hook before each write the way
// the real transporters do.
func (l *listingTransporter) Sync(ctx context.Context, r domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.synced = append(l.synced, r.Versions...)
	res := &domain.SyncResult{Resource: r}
	for _, v := range r.Versions {
		artifact := domain.ArtifactRef{Type: r.Type, Registry: r.Source.Registry, Repository: r.Source.Repository, Version: v, Digest: "sha256:" + v}
		if err := opts.ScanArtifact(ctx, artifact); err != nil {
			res.Failed = append(res.Failed, domain.VersionResult{Version: v, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()})
			continue
		}
		res.Synced = append(res.Synced, domain.VersionResult{Version: v, Status: domain.SyncStatusSynced})
	}
	return res, nil
}

func (l *listingTransporter) Exists(context.Context, domain.Endpoint, string, *domain.Credential) (bool, error) {
	return false, nil
}

func (l *listingTransporter) ListVersions(_ context.Context, _ domain.Endpoint, creds *domain.Credential) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listCreds = append(l.listCreds, creds)
	return l.listed, nil
}

// lockedBuffer is a bytes.Buffer safe for the engine's worker goroutines.
type lockedBuffer struct {
	mu  stdsync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) records(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		out = append(out, rec)
	}
	return out
}

func imageResource(versions ...string) domain.Resource {
	return domain.Resource{
		Type:        domain.ResourceTypeImage,
		Source:      domain.Endpoint{Registry: "src.io", Repository: "app"},
		Destination: domain.Endpoint{Registry: "dst.io", Repository: "app"},
		Versions:    versions,
		PushMode:    domain.PushModeForce,
	}
}

// A literal that a pattern also matches, or overlapping patterns, used to sync,
// scan and count the same version more than once.
func TestEngine_ExpandedVersionsAreDeduplicated(t *testing.T) {
	t.Parallel()

	tr := &listingTransporter{resourceType: domain.ResourceTypeImage, listed: []string{"1.0.0", "1.0.1", "2.0.0"}}
	var scanMu stdsync.Mutex
	scanned := map[string]int{}
	scanners := map[string]domain.Scanner{"trivy": &mockScanner{name: "trivy", scanFn: func(_ context.Context, a domain.ArtifactRef) (*domain.ScanResult, error) {
		scanMu.Lock()
		defer scanMu.Unlock()
		scanned[a.Version]++
		return &domain.ScanResult{Passed: true}, nil
	}}}
	engine := sync.NewEngine([]domain.Transporter{tr}, scanners, discardLogger())

	res := imageResource("1.0.0", `1\.0\..*`, "1.0.0", `1\.0\.1|1\.0\.0`)
	res.ScannerRef = "trivy"
	results, err := engine.Run(context.Background(), []domain.Resource{res}, domain.SyncOptions{Logger: discardLogger()})
	require.NoError(t, err)

	assert.Equal(t, []string{"1.0.0", "1.0.1"}, tr.synced, "each version once, in first-seen order")
	assert.Equal(t, map[string]int{"1.0.0": 1, "1.0.1": 1}, scanned, "each version scanned once")
	assert.Equal(t, 2, sync.Summarize(results).TotalVersions)
}

// Git allows ref names such as "fix(ui)" or "feature/c++". Read as regexes they
// matched nothing (and were silently not mirrored) or failed the resource.
func TestEngine_LiteralRefsWithRegexMetaCharacters(t *testing.T) {
	t.Parallel()

	refs := []string{"fix(ui)", "release-1.0+hotfix", "feature/c++"}
	tr := &listingTransporter{resourceType: domain.ResourceTypeGit, listed: append([]string{"main", "fixui"}, refs...)}
	engine := sync.NewEngine([]domain.Transporter{tr}, nil, discardLogger())

	results, err := engine.Run(context.Background(), []domain.Resource{{
		Type:        domain.ResourceTypeGit,
		Source:      domain.Endpoint{Repository: "https://git.example.com/org/repo.git"},
		Destination: domain.Endpoint{Repository: "https://mirror.example.com/org/repo.git"},
		Versions:    refs,
	}}, domain.SyncOptions{Logger: discardLogger()})
	require.NoError(t, err)

	require.Len(t, results, 1)
	assert.False(t, results[0].HasFailures(), "failed: %+v", results[0].Failed)
	assert.Equal(t, refs, tr.synced)
}

// A pattern matching nothing (e.g. a typo) used to leave only a DEBUG line. The
// run still succeeds, as the pattern may match nothing yet, but the operator is
// warned and the read operation says so.
func TestEngine_PatternMatchingNothingWarns(t *testing.T) {
	t.Parallel()

	var logs lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	tr := &listingTransporter{resourceType: domain.ResourceTypeImage, listed: []string{"v1.0.0", "v1.1.0"}}
	engine := sync.NewEngine([]domain.Transporter{tr}, nil, logger)

	results, err := engine.Run(context.Background(), []domain.Resource{imageResource(`V1\..*`, `v1\.0\..*`)}, domain.SyncOptions{Logger: logger})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].HasFailures(), "exit code unchanged: no failure is reported")
	assert.Equal(t, []string{"v1.0.0"}, tr.synced)

	var warnings []map[string]any
	for _, rec := range logs.records(t) {
		if rec["level"] == "WARN" {
			warnings = append(warnings, rec)
		}
	}
	require.Len(t, warnings, 1, "only the pattern matching nothing warns")
	assert.Equal(t, `V1\..*`, warnings[0]["pattern"])
	assert.Equal(t, "image", warnings[0]["resource_type"])
	assert.Equal(t, "src.io/app", warnings[0]["source"])
	assert.EqualValues(t, 2, warnings[0]["available"])

	var reads []string
	for _, op := range results[0].Operations {
		if op.Operation == domain.OpRead {
			reads = append(reads, op.Message)
		}
	}
	assert.Equal(t, []string{
		`listed 2 versions from source for pattern "V1\\..*", none matched`,
		`listed 2 versions from source for pattern "v1\\.0\\..*", 1 matched`,
	}, reads)
}

// Pattern expansion lists versions with the same host-named credential the
// transporters use: docker.io for Docker Hub short names, and the hostname of
// a Git repository URL.
func TestEngine_PatternExpansionResolvesCredentialsByHostname(t *testing.T) {
	t.Parallel()

	store := credentials.NewFileStore([]domain.Credential{
		{Name: "docker.io", Type: domain.CredentialTypeImage, Username: "hub"},
		{Name: "github.com", Type: domain.CredentialTypeGit, Username: "github"},
	})

	for _, tc := range []struct {
		name     string
		rc       config.ResourceConfig
		wantUser string
	}{
		{"docker hub short name", config.ResourceConfig{Type: "image", Source: "ubuntu", Destination: "r.corp/ubuntu", Tags: []string{`22\..*`}}, "hub"},
		{"git repository url", config.ResourceConfig{Type: "git", SourceRepo: "https://github.com/org/repo.git", DestinationRepo: "https://r.corp/repo.git", Refs: []string{"release/.*"}}, "github"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := tc.rc.ToResource()
			tr := &listingTransporter{resourceType: res.Type, listed: []string{"22.04", "release/1"}}
			engine := sync.NewEngine([]domain.Transporter{tr}, nil, discardLogger())

			_, err := engine.Run(context.Background(), []domain.Resource{res}, domain.SyncOptions{Credentials: store, Logger: discardLogger()})
			require.NoError(t, err)

			require.Len(t, tr.listCreds, 1)
			require.NotNil(t, tr.listCreds[0], "listing went anonymous")
			assert.Equal(t, tc.wantUser, tr.listCreds[0].Username)
		})
	}
}
