//go:build unix

package scanner_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/scanner"
)

// On timeout the scanner's whole process group is killed, so a process the
// wrapper script started cannot keep running after Scan returned.
func TestScan_TimeoutKillsProcessesTheScannerStarted(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "survived")
	s := scanner.New("wrapper", `sh -c "(sleep 1; touch `+marker+`) & wait"`, 0, 200*time.Millisecond)

	_, err := s.Scan(context.Background(), domain.ArtifactRef{})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	time.Sleep(1500 * time.Millisecond)
	assert.NoFileExists(t, marker, "a child of the scanner outlived the timeout")
}
