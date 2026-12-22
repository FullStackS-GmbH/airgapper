package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

// scanFixture mirrors team/app between two registries through a scanner
// script that appends "{source} {digest} {tag}" to a log for every scan and
// fails while a "reject" file exists next to it.
type scanFixture struct {
	src, dst  *registrytest.Registry
	scanDir   string
	configDir string
}

func newScanFixture(t *testing.T) *scanFixture {
	t.Helper()
	f := &scanFixture{src: registrytest.New(t), dst: registrytest.New(t), scanDir: t.TempDir(), configDir: t.TempDir()}
	script := writeTestFile(t, f.scanDir, "scan.sh", `dir=$(dirname "$0")
echo "$1 $2 $3" >> "$dir/scans.log"
test ! -e "$dir/reject"
`)
	writeTestFile(t, f.configDir, "scan.config.airgapper.yaml", fmt.Sprintf(`scanners:
  - name: record
    command: "sh %s {source} {digest} {tag}"
resources:
  - type: image
    source: %s/team/app
    destination: %s/mirror/app
    tags: ['v.*']
    scanner_ref: record
    source_ca_cert: %s
    destination_ca_cert: %s
`, script, f.src.Host, f.dst.Host, f.src.CACertDir, f.dst.CACertDir))
	return f
}

func (f *scanFixture) scans(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.scanDir, "scans.log"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (f *scanFixture) sync(t *testing.T, extra ...string) (string, int) {
	t.Helper()
	out, code, _ := runAirgapper(t, append([]string{"sync", "--config", f.configDir, "--retry-attempts", "1"}, extra...)...)
	return out, code
}

// Issue #43 and the review finding on scanner placement, end to end: the
// scanner sees a digest-pinned {source}, runs only for versions about to be
// written, and an already-mirrored version is never re-scanned, so a scanner
// that starts rejecting it later cannot fail the run.
func TestE2ESyncCommandScansOnlyWhatItWrites(t *testing.T) {
	t.Parallel()
	f := newScanFixture(t)
	v1 := f.src.PushImage(t, "team/app", "v1")

	out, code := f.sync(t)
	require.Equal(t, 0, code, out)
	assert.Equal(t, []string{fmt.Sprintf("%s/team/app@%s %s v1", f.src.Host, v1, v1)}, f.scans(t))
	assert.Equal(t, v1, f.dst.Digest(t, "mirror/app", "v1"))

	// The scanner now rejects everything: v1 is mirrored already and is left
	// alone without a scan; only the new v2 is scanned and held back.
	writeTestFile(t, f.scanDir, "reject", "")
	v2 := f.src.PushImage(t, "team/app", "v2")
	out, code = f.sync(t)
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "Synced: 0 | Skipped: 1 | Unchanged: 0 | Failed: 1")
	assert.Contains(t, out, `scanner "record" rejected the artifact (exit code 1)`)
	assert.Equal(t, fmt.Sprintf("%s/team/app@%s %s v2", f.src.Host, v2, v2), f.scans(t)[1])
	assert.Len(t, f.scans(t), 2, "v1 must not be scanned again")
	assert.Equal(t, []string{"v1"}, f.dst.Tags(t, "mirror/app"), "the rejected version is not mirrored")

	// A dry run scans what it would write, and writes nothing.
	require.NoError(t, os.Remove(filepath.Join(f.scanDir, "reject")))
	writes := f.dst.Writes()
	out, code = f.sync(t, "--dry-run")
	assert.Equal(t, 0, code, out)
	assert.Contains(t, out, "dry-run: would sync")
	assert.Len(t, f.scans(t), 3)
	assert.Equal(t, writes, f.dst.Writes())

	out, code = f.sync(t)
	require.Equal(t, 0, code, out)
	assert.Equal(t, []string{"v1", "v2"}, f.dst.Tags(t, "mirror/app"))
	assert.Equal(t, v2, f.dst.Digest(t, "mirror/app", "v2"))
}
