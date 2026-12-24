package config_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// Validate promises every problem in one run; a scanner problem used to end the
// check before any resource was looked at.
func TestValidate_ScannerProblemsDoNotHideOtherProblems(t *testing.T) {
	t.Parallel()

	err := config.Validate(&config.Config{
		Scanners: []config.ScannerConfig{
			{Name: "trivy", Command: "x"},
			{Name: "trivy", Command: "y"},
			{Name: " ", Command: "z"},
			{Name: "trivy", Command: "w"},
		},
		Resources: []config.ResourceConfig{
			{Type: "image", Source: "a.io/x", Destination: "b.io/x"}, // no tags
			{Type: "git", SourceRepo: "https://a/x.git"},             // no destination
			{Type: "image", Source: "a.io/y", Destination: "b.io/y", Tags: []string{"1"}, ScannerRef: "grype"},
		},
	})

	require.ErrorIs(t, err, domain.ErrInvalidConfig)
	for _, want := range []string{
		`scanner[1]: duplicate name "trivy"`,
		"scanner[2]: name is required",
		`scanner[3]: duplicate name "trivy"`,
		"resource[0]: at least one tag",
		"resource[1]",
		`resource[2]: scanner_ref "grype" matches no scanner`,
	} {
		assert.Contains(t, err.Error(), want)
	}
}

// A resource referring to a scanner whose name is duplicated still resolves:
// the duplicate is reported once, not again for every resource using it.
func TestValidate_ScannerRefToDuplicatedScannerIsNotReportedTwice(t *testing.T) {
	t.Parallel()

	err := config.Validate(&config.Config{
		Scanners: []config.ScannerConfig{{Name: "trivy", Command: "x"}, {Name: "trivy", Command: "y"}},
		Resources: []config.ResourceConfig{
			{Type: "image", Source: "a.io/x", Destination: "b.io/x", Tags: []string{"1"}, ScannerRef: "trivy"},
		},
	})

	require.ErrorIs(t, err, domain.ErrInvalidConfig)
	assert.Contains(t, err.Error(), "duplicate name")
	assert.NotContains(t, err.Error(), "matches no scanner")
}
