package image

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/scanner"
)

func TestScanArtifactNormalizesTheSource(t *testing.T) {
	t.Parallel()

	pin := "sha256:" + strings.Repeat("0", 64)
	for _, tc := range []struct {
		source         string
		wantRegistry   string
		wantRepository string
	}{
		{source: "ubuntu", wantRegistry: "docker.io", wantRepository: "library/ubuntu"},
		{source: "bitnami/nginx", wantRegistry: "docker.io", wantRepository: "bitnami/nginx"},
		{source: "docker.io/ubuntu", wantRegistry: "docker.io", wantRepository: "library/ubuntu"},
		{source: "index.docker.io/library/ubuntu", wantRegistry: "docker.io", wantRepository: "library/ubuntu"},
		{source: "registry.example.com:5000/team/app", wantRegistry: "registry.example.com:5000", wantRepository: "team/app"},
		{source: "ghcr.io/org/app", wantRegistry: "ghcr.io", wantRepository: "org/app"},
		{source: "localhost/app", wantRegistry: "localhost", wantRepository: "app"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			t.Parallel()
			rc := config.ResourceConfig{Type: "image", Source: tc.source, Destination: "mirror.example.com/app", Tags: []string{"v1"}}

			got, err := scanArtifact(rc.ToResource().Source, "v1", pin)

			require.NoError(t, err)
			assert.Equal(t, domain.ArtifactRef{
				Type: domain.ResourceTypeImage, Registry: tc.wantRegistry, Repository: tc.wantRepository, Version: "v1", Digest: pin,
			}, got)
		})
	}
}

// Regression for the review finding: for the documented example (source
// "ubuntu" with "{registry}/{repository}:{tag}") the scanner received
// "/ubuntu:22.04". The placeholders now name the image the way Docker does.
func TestScannerPlaceholdersForDockerHubShortName(t *testing.T) {
	t.Parallel()

	pin := "sha256:" + strings.Repeat("ab", 32)
	rc := config.ResourceConfig{Type: "image", Source: "ubuntu", Destination: "registry.internal.corp/mirror/ubuntu", Tags: []string{"22.04"}, ScannerRef: "trivy"}
	artifact, err := scanArtifact(rc.ToResource().Source, "22.04", pin)
	require.NoError(t, err)

	result, err := scanner.New("echo", "echo {registry}/{repository}:{tag} {source} {digest}", 0, 10*time.Second).Scan(t.Context(), artifact)

	require.NoError(t, err)
	assert.Equal(t, "docker.io/library/ubuntu:22.04 docker.io/library/ubuntu@"+pin+" "+pin+"\n", result.Output)
}
