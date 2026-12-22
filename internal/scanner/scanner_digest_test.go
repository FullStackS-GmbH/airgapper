package scanner_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/scanner"
)

// A pinned artifact names the exact content that is copied: {digest} is the
// pin and {source} references it by digest, while {tag} keeps the version.
func TestCommandScanner_DigestPlaceholders(t *testing.T) {
	t.Parallel()

	pin := "sha256:" + strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name     string
		command  string
		artifact domain.ArtifactRef
		want     string
	}{
		{
			name:    "pinned image",
			command: "echo {digest} {source} {tag}",
			artifact: domain.ArtifactRef{
				Type: domain.ResourceTypeImage, Registry: "docker.io", Repository: "library/ubuntu", Version: "22.04", Digest: pin,
			},
			want: pin + " docker.io/library/ubuntu@" + pin + " 22.04\n",
		},
		{
			name:    "tag template keeps working",
			command: "echo {registry}/{repository}:{tag}",
			artifact: domain.ArtifactRef{
				Type: domain.ResourceTypeImage, Registry: "docker.io", Repository: "library/ubuntu", Version: "22.04", Digest: pin,
			},
			want: "docker.io/library/ubuntu:22.04\n",
		},
		{
			name:    "digest template",
			command: "echo {registry}/{repository}@{digest}",
			artifact: domain.ArtifactRef{
				Type: domain.ResourceTypeImage, Registry: "registry.example.com:5000", Repository: "team/app", Version: "v1", Digest: pin,
			},
			want: "registry.example.com:5000/team/app@" + pin + "\n",
		},
		{
			name:     "unpinned artifact",
			command:  "echo [{digest}] {source}",
			artifact: domain.ArtifactRef{Type: domain.ResourceTypeImage, Registry: "registry.example.com", Repository: "app", Version: "v1"},
			want:     "[] registry.example.com/app:v1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result, err := scanner.New("echo", tc.command, 0, 10*time.Second).Scan(t.Context(), tc.artifact)

			require.NoError(t, err)
			require.True(t, result.Passed)
			assert.Equal(t, tc.want, result.Output)
		})
	}
}
