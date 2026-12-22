package scanner_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/scanner"
)

// A wrapper script whose child keeps the stdout pipe open must not hold Scan
// past the timeout, and a timeout is an error ("could not run"), not a
// rejected artifact.
func TestScan_TimeoutIsEnforcedWhenChildHoldsPipe(t *testing.T) {
	t.Parallel()

	s := scanner.New("slow", `sh -c "sleep 5; true"`, 0, 300*time.Millisecond)

	start := time.Now()
	result, err := s.Scan(context.Background(), domain.ArtifactRef{Version: "v1"})
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "timed out after 300ms")
	assert.Less(t, elapsed, 2*time.Second, "the 300ms scanner timeout was not enforced")
}

func TestScan_CancelledContextIsError(t *testing.T) {
	t.Parallel()

	s := scanner.New("slow", `sh -c "sleep 5; true"`, 0, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)

	start := time.Now()
	result, err := s.Scan(ctx, domain.ArtifactRef{Version: "v1"})

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "interrupted")
	assert.Less(t, time.Since(start), 2*time.Second)
}

// Versions come from remote listings. A git ref such as "release/$(touch X)"
// is valid and must not reach a shell through a template like `sh -c "... {tag}"`.
func TestScan_RejectsUnsafePlaceholderValues(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		template string
		artifact domain.ArtifactRef
		wantName string
	}{
		{name: "command substitution", template: "{tag}", artifact: domain.ArtifactRef{Version: "release/$(touch pwned)"}, wantName: "{tag}"},
		{name: "backticks", template: "{tag}", artifact: domain.ArtifactRef{Version: "a`id`"}, wantName: "{tag}"},
		{name: "command separator", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1;id"}, wantName: "{tag}"},
		{name: "pipe", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1|id"}, wantName: "{tag}"},
		{name: "background", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1&id"}, wantName: "{tag}"},
		{name: "redirect", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1>x"}, wantName: "{tag}"},
		{name: "quote", template: "{tag}", artifact: domain.ArtifactRef{Version: `v1"x`}, wantName: "{tag}"},
		{name: "single quote", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1'x"}, wantName: "{tag}"},
		{name: "space", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1 x"}, wantName: "{tag}"},
		{name: "newline", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1\nid"}, wantName: "{tag}"},
		{name: "variable", template: "{tag}", artifact: domain.ArtifactRef{Version: "${HOME}"}, wantName: "{tag}"},
		{name: "glob", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1*"}, wantName: "{tag}"},
		{name: "leading dash is an option", template: "{tag}", artifact: domain.ArtifactRef{Version: "--output=/etc/passwd"}, wantName: "{tag}"},
		{name: "non-ASCII", template: "{tag}", artifact: domain.ArtifactRef{Version: "v1ä"}, wantName: "{tag}"},
		{name: "through the full reference", template: "{source}", artifact: domain.ArtifactRef{Registry: "r.example", Repository: "app", Version: "v1;id"}, wantName: "{source}"},
		{name: "repository", template: "{repository}", artifact: domain.ArtifactRef{Repository: "app;id"}, wantName: "{repository}"},
		{name: "registry", template: "{registry}", artifact: domain.ArtifactRef{Registry: "r.example`id`"}, wantName: "{registry}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "ran")
			s := scanner.New("sh", `sh -c "touch `+marker+`; echo `+tc.template+`"`, 0, 10*time.Second)

			result, err := s.Scan(context.Background(), tc.artifact)

			require.ErrorIs(t, err, scanner.ErrUnsafeValue)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tc.wantName, "the error must name the placeholder")
			assert.NotContains(t, err.Error(), tc.artifact.Version+tc.artifact.Repository+tc.artifact.Registry, "the error must not echo the untrusted value")
			assert.NoFileExists(t, marker, "the command must not run")
		})
	}
}

func TestScan_AcceptsSafePlaceholderValues(t *testing.T) {
	t.Parallel()

	for _, version := range []string{
		"v1.2.3",
		"108.0.1+up2.8.10",
		"release/1.0",
		"1.0_rc-1",
		"sha256:0123456789abcdef",
		"user@host",
		"My%20Project",
		"scm/~jdoe/app.git",
		"a=b,c",
		"",
	} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			s := scanner.New("printf", "printf %s {source}", 0, 10*time.Second)

			result, err := s.Scan(context.Background(), domain.ArtifactRef{Registry: "registry.example.com:5000", Repository: "team/app", Version: version})
			require.NoError(t, err)
			assert.Equal(t, "registry.example.com:5000/team/app:"+version, result.Output)
		})
	}
}

// The values are also exported as environment variables, the safe way to use
// any value inside `sh -c`. An unsafe value is fine when its placeholder is
// not in the template.
func TestScan_ExportsValuesAsEnvironment(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "pwned")
	version := "release/$(touch " + marker + ");`id`"
	s := scanner.New("env", `sh -c 'printf "%s|%s|%s|%s|%s" "$AIRGAPPER_SCAN_REGISTRY" "$AIRGAPPER_SCAN_REPOSITORY" "$AIRGAPPER_SCAN_TAG" "$AIRGAPPER_SCAN_SOURCE" "$AIRGAPPER_SCAN_TYPE"'`, 0, 10*time.Second)

	result, err := s.Scan(context.Background(), domain.ArtifactRef{
		Type:       domain.ResourceTypeGit,
		Registry:   "git.example.com",
		Repository: "https://git.example.com/x.git",
		Version:    version,
	})
	require.NoError(t, err)
	assert.Equal(t, "git.example.com|https://git.example.com/x.git|"+version+"|git.example.com/https://git.example.com/x.git:"+version+"|git", result.Output)
	assert.NoFileExists(t, marker)
}

func TestScan_ExportsDigestAsEnvironment(t *testing.T) {
	t.Parallel()

	s := scanner.New("env", `sh -c 'printf "%s|%s" "$AIRGAPPER_SCAN_DIGEST" "$AIRGAPPER_SCAN_SOURCE"'`, 0, 10*time.Second)
	result, err := s.Scan(context.Background(), domain.ArtifactRef{
		Type:       domain.ResourceTypeImage,
		Registry:   "docker.io",
		Repository: "library/ubuntu",
		Version:    "22.04",
		Digest:     "sha256:0123456789abcdef",
	})
	require.NoError(t, err)
	assert.Equal(t, "sha256:0123456789abcdef|docker.io/library/ubuntu@sha256:0123456789abcdef", result.Output)
}

func TestScan_EnvironmentKeepsParentVariables(t *testing.T) {
	t.Setenv("AIRGAPPER_TEST_SCANNER_PARENT", "inherited")

	s := scanner.New("env", `sh -c 'printf %s "$AIRGAPPER_TEST_SCANNER_PARENT"'`, 0, 10*time.Second)
	result, err := s.Scan(context.Background(), domain.ArtifactRef{})
	require.NoError(t, err)
	assert.Equal(t, "inherited", result.Output)
	_, ok := os.LookupEnv("AIRGAPPER_SCAN_TAG")
	assert.False(t, ok, "the scan values must not leak into airgapper's own environment")
}
