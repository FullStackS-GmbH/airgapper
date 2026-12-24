package sync_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	syncpkg "github.com/fullstacks-gmbh/airgapper/internal/sync"
)

func TestReportsMaskURLCredentialsAndIncludeErrors(t *testing.T) {
	t.Parallel()
	url := "https://user:s3cret@host/repo"
	vr := domain.VersionResult{Version: "main", Status: domain.SyncStatusFailed, Error: errors.New("fetch " + url)}
	line := syncpkg.FormatResult(domain.ResourceTypeGit, url, url, vr)
	assert.NotContains(t, line, "s3cret")
	assert.Contains(t, line, "fetch https://***@host/repo")
	result := domain.SyncResult{
		Resource:   domain.Resource{Type: domain.ResourceTypeGit, Source: domain.Endpoint{Repository: url}, Destination: domain.Endpoint{Repository: url}},
		Failed:     []domain.VersionResult{vr},
		Operations: []domain.OperationRecord{{Operation: domain.OpFail, Source: url, Destination: url, Message: "fetch " + url}},
	}
	path, err := syncpkg.WriteDryRunLog(filepath.Join(t.TempDir(), "report.log"), []domain.SyncResult{result}, syncpkg.Summarize([]domain.SyncResult{result}))
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "s3cret")
	assert.Contains(t, string(data), "fetch https://***@host/repo")
}

func TestSummarize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		results []domain.SyncResult
		want    syncpkg.Summary
	}{
		{
			name:    "empty results",
			results: nil,
			want: syncpkg.Summary{
				ByType: make(map[domain.ResourceType]syncpkg.ResourceTypeSummary),
			},
		},
		{
			name: "single result all synced",
			results: []domain.SyncResult{
				{
					Resource: domain.Resource{Type: domain.ResourceTypeImage},
					Synced: []domain.VersionResult{
						{Version: "v1.0.0", Status: domain.SyncStatusSynced},
						{Version: "v2.0.0", Status: domain.SyncStatusSynced},
					},
				},
			},
			want: syncpkg.Summary{
				TotalResources: 1,
				TotalVersions:  2,
				Synced:         2,
				ByType: map[domain.ResourceType]syncpkg.ResourceTypeSummary{
					domain.ResourceTypeImage: {
						Type:     domain.ResourceTypeImage,
						Versions: 2,
						Synced:   2,
					},
				},
			},
		},
		{
			name: "mixed results",
			results: []domain.SyncResult{
				{
					Resource: domain.Resource{Type: domain.ResourceTypeImage},
					Synced:   []domain.VersionResult{{Version: "v1.0.0"}},
					Skipped:  []domain.VersionResult{{Version: "v2.0.0"}},
					Failed:   []domain.VersionResult{{Version: "v3.0.0"}},
				},
				{
					Resource: domain.Resource{Type: domain.ResourceTypeHelm},
					Synced:   []domain.VersionResult{{Version: "v4.0.0"}},
				},
			},
			want: syncpkg.Summary{
				TotalResources: 2,
				TotalVersions:  4,
				Synced:         2,
				Skipped:        1,
				Failed:         1,
				ByType: map[domain.ResourceType]syncpkg.ResourceTypeSummary{
					domain.ResourceTypeImage: {
						Type:     domain.ResourceTypeImage,
						Versions: 3,
						Synced:   1,
						Skipped:  1,
						Failed:   1,
					},
					domain.ResourceTypeHelm: {
						Type:     domain.ResourceTypeHelm,
						Versions: 1,
						Synced:   1,
					},
				},
			},
		},
		{
			name: "all failed",
			results: []domain.SyncResult{
				{
					Resource: domain.Resource{Type: domain.ResourceTypeGit},
					Failed: []domain.VersionResult{
						{Version: "v1.0.0"},
						{Version: "v2.0.0"},
					},
				},
			},
			want: syncpkg.Summary{
				TotalResources: 1,
				TotalVersions:  2,
				Failed:         2,
				ByType: map[domain.ResourceType]syncpkg.ResourceTypeSummary{
					domain.ResourceTypeGit: {
						Type:     domain.ResourceTypeGit,
						Versions: 2,
						Failed:   2,
					},
				},
			},
		},
		{
			name: "with operations",
			results: []domain.SyncResult{
				{
					Resource: domain.Resource{Type: domain.ResourceTypeImage},
					Synced:   []domain.VersionResult{{Version: "v1.0.0"}},
					Operations: []domain.OperationRecord{
						{Operation: domain.OpRead},
						{Operation: domain.OpPull},
						{Operation: domain.OpPush},
					},
				},
			},
			want: syncpkg.Summary{
				TotalResources: 1,
				TotalVersions:  1,
				Synced:         1,
				Operations:     syncpkg.OperationCounts{Read: 1, Pull: 1, Push: 1},
				ByType: map[domain.ResourceType]syncpkg.ResourceTypeSummary{
					domain.ResourceTypeImage: {
						Type:       domain.ResourceTypeImage,
						Versions:   1,
						Synced:     1,
						Operations: syncpkg.OperationCounts{Read: 1, Pull: 1, Push: 1},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := syncpkg.Summarize(tt.results)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		resourceType domain.ResourceType
		source       string
		destination  string
		vr           domain.VersionResult
		wantContains []string
		wantMissing  []string
	}{
		{
			name:         "synced with no message",
			resourceType: domain.ResourceTypeImage,
			source:       "docker.io/library/ubuntu",
			destination:  "internal.io/library/ubuntu",
			vr:           domain.VersionResult{Version: "v1.0.0", Status: domain.SyncStatusSynced},
			wantContains: []string{"[image]", "docker.io/library/ubuntu:v1.0.0", "internal.io/library/ubuntu:v1.0.0", "SYNCED"},
		},
		{
			name:         "skipped with message",
			resourceType: domain.ResourceTypeHelm,
			source:       "charts.io/mychart",
			destination:  "internal.io/mychart",
			vr:           domain.VersionResult{Version: "1.0.0", Status: domain.SyncStatusSkipped, Message: "already exists"},
			wantContains: []string{"[helm]", "SKIPPED", "(already exists)"},
		},
		{
			name:         "failed",
			resourceType: domain.ResourceTypeGit,
			source:       "github.com/org/repo",
			destination:  "internal.git/org/repo",
			vr:           domain.VersionResult{Version: "main", Status: domain.SyncStatusFailed, Message: "auth error"},
			wantContains: []string{"[git]", "FAILED", "(auth error)"},
		},
		{
			name:         "failed with error but no message",
			resourceType: domain.ResourceTypeImage,
			source:       "docker.io/library/ubuntu",
			destination:  "internal.io/library/ubuntu",
			vr:           domain.VersionResult{Version: "v1.0.0", Status: domain.SyncStatusFailed, Error: errors.New("load signature policy")},
			wantContains: []string{"FAILED", "(load signature policy)"},
		},
		{
			name:         "credentials in URLs are redacted",
			resourceType: domain.ResourceTypeGit,
			source:       "https://user:s3cret@github.com/org/repo",
			destination:  "https://oauth2:glpat-abc@gitlab.example.com/org/repo",
			vr: domain.VersionResult{Version: "main", Status: domain.SyncStatusFailed,
				Error: errors.New(`clone source: Get "https://user:s3cret@github.com/org/repo/info/refs": EOF`)},
			wantContains: []string{"https://***@github.com/org/repo:main", "https://***@gitlab.example.com/org/repo:main", `"https://***@github.com/org/repo/info/refs"`},
			wantMissing:  []string{"s3cret", "glpat-abc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := syncpkg.FormatResult(tt.resourceType, tt.source, tt.destination, tt.vr)
			for _, want := range tt.wantContains {
				assert.Contains(t, got, want)
			}
			for _, secret := range tt.wantMissing {
				assert.NotContains(t, got, secret)
			}
		})
	}
}

func TestFormatSummary(t *testing.T) {
	t.Parallel()

	s := syncpkg.Summary{
		TotalResources: 3,
		TotalVersions:  10,
		Synced:         7,
		Skipped:        2,
		Failed:         1,
		Operations:     syncpkg.OperationCounts{Read: 3, Pull: 7, Push: 7, Skip: 2, Fail: 1},
		ByType: map[domain.ResourceType]syncpkg.ResourceTypeSummary{
			domain.ResourceTypeImage: {Type: domain.ResourceTypeImage, Versions: 5, Synced: 4, Skipped: 1},
			domain.ResourceTypeHelm:  {Type: domain.ResourceTypeHelm, Versions: 3, Synced: 2, Failed: 1},
			domain.ResourceTypeGit:   {Type: domain.ResourceTypeGit, Versions: 2, Synced: 1, Skipped: 1},
		},
	}

	got := syncpkg.FormatSummary(s)
	assert.Contains(t, got, "Sync Summary")
	assert.Contains(t, got, "Resources: 3")
	assert.Contains(t, got, "Synced: 7")
	assert.Contains(t, got, "read=3")
	assert.Contains(t, got, "pull=7")
	assert.Contains(t, got, "image: 5 versions")
	assert.Contains(t, got, "helm: 3 versions")
	assert.Contains(t, got, "git: 2 versions")
}

func TestSummarizeCountsUnchangedSeparately(t *testing.T) {
	t.Parallel()
	results := []domain.SyncResult{{
		Resource:  domain.Resource{Type: domain.ResourceTypeImage},
		Synced:    []domain.VersionResult{{Version: "latest", Status: domain.SyncStatusSynced}},
		Skipped:   []domain.VersionResult{{Version: "v0", Status: domain.SyncStatusSkipped}},
		Unchanged: []domain.VersionResult{{Version: "v1", Status: domain.SyncStatusUnchanged}, {Version: "v2", Status: domain.SyncStatusUnchanged}},
		Operations: []domain.OperationRecord{
			{Operation: domain.OpPull}, {Operation: domain.OpOverwrite},
			{Operation: domain.OpSkip}, {Operation: domain.OpUnchanged}, {Operation: domain.OpUnchanged},
		},
	}}

	s := syncpkg.Summarize(results)

	assert.Equal(t, 4, s.TotalVersions, "unchanged versions count towards the total")
	assert.Equal(t, 1, s.Synced)
	assert.Equal(t, 1, s.Skipped)
	assert.Equal(t, 2, s.Unchanged)
	assert.Equal(t, 0, s.Failed)
	assert.Equal(t, syncpkg.OperationCounts{Pull: 1, Overwrite: 1, Skip: 1, Unchanged: 2}, s.Operations)
	assert.Equal(t, 2, s.ByType[domain.ResourceTypeImage].Unchanged)

	out := syncpkg.FormatSummary(s)
	assert.Contains(t, out, "Resources: 1 | Versions: 4 | Synced: 1 | Skipped: 1 | Unchanged: 2 | Failed: 0")
	assert.Contains(t, out, "skip=1 unchanged=2 overwrite=1")
	assert.Contains(t, out, "  image: 4 versions (1 synced, 1 skipped, 2 unchanged, 0 failed)\n")

	line := syncpkg.FormatResult(domain.ResourceTypeImage, "src/app", "dst/app", results[0].Unchanged[0])
	assert.Equal(t, "[image] src/app:v1 -> dst/app:v1  UNCHANGED", line)
}

func TestFormatSummaryIncludesFiles(t *testing.T) {
	t.Parallel()
	file := domain.SyncResult{
		Resource: domain.Resource{Type: domain.ResourceTypeFile},
		Synced:   []domain.VersionResult{{Status: domain.SyncStatusSynced}},
	}
	for _, tc := range []struct {
		name    string
		results []domain.SyncResult
		want    string
	}{
		{name: "file only", results: []domain.SyncResult{file}, want: "Resources: 1 | Versions: 1 | Synced: 1"},
		{
			name: "mixed types",
			results: []domain.SyncResult{
				{Resource: domain.Resource{Type: domain.ResourceTypeImage}, Synced: []domain.VersionResult{{Status: domain.SyncStatusSynced}}},
				{Resource: domain.Resource{Type: domain.ResourceTypeHelm}, Skipped: []domain.VersionResult{{Status: domain.SyncStatusSkipped}}},
				{Resource: domain.Resource{Type: domain.ResourceTypeGit}, Failed: []domain.VersionResult{{Status: domain.SyncStatusFailed}}},
				file,
			},
			want: "Resources: 4 | Versions: 4 | Synced: 2 | Skipped: 1 | Unchanged: 0 | Failed: 1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			output := syncpkg.FormatSummary(syncpkg.Summarize(tc.results))
			assert.Contains(t, output, tc.want)
			assert.Contains(t, output, "  file: 1 versions (1 synced, 0 skipped, 0 unchanged, 0 failed)\n")
			if len(tc.results) > 1 {
				assert.Contains(t, output, "  image: 1 versions (1 synced, 0 skipped, 0 unchanged, 0 failed)\n")
				assert.Contains(t, output, "  helm: 1 versions (0 synced, 1 skipped, 0 unchanged, 0 failed)\n")
				assert.Contains(t, output, "  git: 1 versions (0 synced, 0 skipped, 0 unchanged, 1 failed)\n")
			}
		})
	}
}
