package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	helmregistry "helm.sh/helm/v4/pkg/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/cli"
	"github.com/fullstacks-gmbh/airgapper/internal/sync"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

// These tests run `airgapper sync` the way cmd/airgapper/main.go does —
// NewRootCmd, Execute, ExitCode — against in-process registries, with real
// configuration and credential files on disk.

// runAirgapper executes the root command with args and returns its stdout,
// the exit code main would use and the error Execute returned.
func runAirgapper(t *testing.T, args ...string) (string, int, error) {
	t.Helper()
	cmd := cli.NewRootCmd("test", "none", "unknown")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), cli.ExitCode(err), err
}

// writeTestFile writes content to dir/name and returns the path.
func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// pushTestChart packages a chart with the Helm SDK and pushes it to reg, a
// plain HTTP registry, as `helm push` would.
func pushTestChart(t *testing.T, reg *registrytest.Registry, repo, name, version string) {
	t.Helper()
	path, err := chartutil.Save(&chart.Chart{Metadata: &chart.Metadata{
		APIVersion: chart.APIVersionV2,
		Name:       name,
		Version:    version,
	}}, t.TempDir())
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	client, err := helmregistry.NewClient(
		helmregistry.ClientOptPlainHTTP(),
		helmregistry.ClientOptWriter(io.Discard),
		helmregistry.ClientOptCredentialsFile(filepath.Join(t.TempDir(), "config.json")),
	)
	require.NoError(t, err)
	_, err = client.Push(data, fmt.Sprintf("oci://%s/%s:%s", reg.Host, repo, version))
	require.NoError(t, err)
}

// mirrorFixture is a source and destination pair for images (TLS with basic
// auth, trusted through ca_cert directories) and for charts (plain HTTP on
// loopback), plus configuration and credential folders describing them.
type mirrorFixture struct {
	imageSrc, imageDst *registrytest.Registry
	chartSrc, chartDst *registrytest.Registry
	configDir          string
	credsDir           string
}

func newMirrorFixture(t *testing.T) *mirrorFixture {
	t.Helper()
	f := &mirrorFixture{
		imageSrc:  registrytest.New(t, registrytest.WithBasicAuth("alice", "src-pass")),
		imageDst:  registrytest.New(t, registrytest.WithBasicAuth("bob", "dst-pass")),
		chartSrc:  registrytest.New(t, registrytest.WithPlainHTTP()),
		chartDst:  registrytest.New(t, registrytest.WithPlainHTTP()),
		configDir: t.TempDir(),
		credsDir:  t.TempDir(),
	}
	for _, tag := range []string{"v1.0", "v1.1", "v2.0"} {
		f.imageSrc.PushImage(t, "team/app", tag)
	}
	f.imageSrc.PushIndex(t, "team/multi", "1.0", "linux/amd64", "linux/arm64")
	pushTestChart(t, f.chartSrc, "charts/demo", "demo", "1.2.3")

	writeTestFile(t, f.configDir, "images.config.airgapper.yaml", fmt.Sprintf(`resources:
  - type: image
    source: %[1]s/team/app
    destination: %[2]s/mirror/app
    tags: ['v1\..*']
    source_ca_cert: %[3]s
    destination_ca_cert: %[4]s
    source_credentials_ref: upstream
    target_credentials_ref: mirror
  - type: docker
    source: %[1]s/team/multi
    destination: %[2]s/mirror/multi
    tags: ['1.0']
    platforms: [linux/arm64]
    source_ca_cert: %[3]s
    destination_ca_cert: %[4]s
    source_credentials_ref: upstream
    target_credentials_ref: mirror
`, f.imageSrc.Host, f.imageDst.Host, f.imageSrc.CACertDir, f.imageDst.CACertDir))
	writeTestFile(t, f.configDir, "charts.config.airgapper.yaml", fmt.Sprintf(`resources:
  - type: helm
    source_registry: %s
    source_chart: charts/demo
    destination_registry: %s
    destination_repo: mirror
    versions: ['1.2.3']
`, f.chartSrc.Host, f.chartDst.Host))
	writeTestFile(t, f.credsDir, "images.creds.airgapper.yaml", `image:
  - name: upstream
    username: alice
    password: src-pass
  - name: mirror
    username: bob
    password: dst-pass
`)
	return f
}

func (f *mirrorFixture) destinationWrites() int64 {
	return f.imageDst.Writes() + f.chartDst.Writes()
}

func TestE2ESyncCommandMirrorsRegistries(t *testing.T) {
	t.Parallel()
	f := newMirrorFixture(t)

	out, code, err := runAirgapper(t, "sync", "--config", f.configDir, "--credentials", f.credsDir, "--retry-attempts", "1")

	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "Resources: 3 | Versions: 4 | Synced: 4 | Skipped: 0 | Unchanged: 0 | Failed: 0")
	assert.Contains(t, out, "Operations: read=1 pull=4 push=4 skip=0 unchanged=0 overwrite=0 fail=0", "the tag pattern is expanded with one listing")
	assert.Contains(t, out, "image: 3 versions (3 synced, 0 skipped, 0 unchanged, 0 failed)")
	assert.Contains(t, out, "helm: 1 versions (1 synced, 0 skipped, 0 unchanged, 0 failed)")
	assert.Contains(t, out, fmt.Sprintf("[image] %s/team/app:v1.1 -> %s/mirror/app:v1.1  SYNCED", f.imageSrc.Host, f.imageDst.Host))
	assert.NotContains(t, out, "src-pass")
	assert.NotContains(t, out, "dst-pass")

	assert.Equal(t, []string{"v1.0", "v1.1"}, f.imageDst.Tags(t, "mirror/app"), "only tags matching the pattern")
	assert.Equal(t, f.imageSrc.Digest(t, "team/app", "v1.1"), f.imageDst.Digest(t, "mirror/app", "v1.1"))
	assert.Equal(t, []string{"linux/arm64"}, f.imageDst.IndexPlatforms(t, "mirror/multi", "1.0"))
	assert.Equal(t, []string{"1.2.3"}, f.chartDst.Tags(t, "mirror/demo"))

	// A second run finds everything in place and writes nothing.
	writes := f.destinationWrites()
	out, code, err = runAirgapper(t, "sync", "--config", f.configDir, "--credentials", f.credsDir, "--retry-attempts", "1")
	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "Resources: 3 | Versions: 4 | Synced: 0 | Skipped: 4 | Unchanged: 0 | Failed: 0")
	assert.Equal(t, writes, f.destinationWrites())
}

func TestE2ESyncCommandDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	f := newMirrorFixture(t)
	logPath := filepath.Join(t.TempDir(), "dry-run.log")
	sourceWrites := f.imageSrc.Writes() + f.chartSrc.Writes()

	out, code, err := runAirgapper(t, "sync", "--config", f.configDir, "--credentials", f.credsDir,
		"--dry-run", "--dry-run-log", logPath, "--output", "json", "--retry-attempts", "1")

	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	var report sync.Report
	require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout must be exactly one JSON document")
	assert.Equal(t, 4, report.Summary.Skipped)
	assert.Zero(t, report.Summary.Synced)
	assert.Zero(t, report.Summary.Failed)
	assert.Equal(t, logPath, report.DryRunLog)
	logData, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(logData), "would sync")

	assert.Zero(t, f.destinationWrites(), "a dry run must not write to any destination")
	assert.Equal(t, sourceWrites, f.imageSrc.Writes()+f.chartSrc.Writes(), "nor to a source")
	assert.Empty(t, f.imageDst.Tags(t, "mirror/app"))
	assert.Empty(t, f.chartDst.Tags(t, "mirror/demo"))
}

func TestE2ESyncCommandFailedResourceExitsWithOne(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			src.PushImage(t, "team/app", "v1")
			config := writeTestFile(t, t.TempDir(), "mirror.config.airgapper.yaml", fmt.Sprintf(`resources:
  - type: image
    source: %[1]s/team/gone
    destination: %[2]s/mirror/gone
    tags: [v1]
    source_ca_cert: %[3]s
    destination_ca_cert: %[4]s
  - type: image
    source: %[1]s/team/app
    destination: %[2]s/mirror/app
    tags: [v1]
    source_ca_cert: %[3]s
    destination_ca_cert: %[4]s
`, src.Host, dst.Host, src.CACertDir, dst.CACertDir))

			out, code, err := runAirgapper(t, "sync", "--config", config, "--output", format, "--retry-attempts", "1")

			require.EqualError(t, err, "sync completed with 1 failures")
			assert.Equal(t, 1, code, "a failed resource is a sync failure, not a usage error")
			if format == "json" {
				var report sync.Report
				require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout must be exactly one JSON document")
				assert.Equal(t, 2, report.Summary.Resources)
				assert.Equal(t, 1, report.Summary.Synced)
				assert.Equal(t, 1, report.Summary.Failed)
				require.Len(t, report.Resources, 2)
				assert.Equal(t, "failed", report.Resources[0].Versions[0].Status)
				assert.Equal(t, "synced", report.Resources[1].Versions[0].Status)
			} else {
				assert.Contains(t, out, "Resources: 2 | Versions: 2 | Synced: 1 | Skipped: 0 | Unchanged: 0 | Failed: 1")
				assert.Contains(t, out, fmt.Sprintf("[image] %s/team/gone:v1 -> %s/mirror/gone:v1  FAILED", src.Host, dst.Host))
			}
			// The failing resource does not stop the healthy one.
			assert.Equal(t, []string{"v1"}, dst.Tags(t, "mirror/app"))
			assert.Empty(t, dst.Tags(t, "mirror/gone"))
		})
	}
}

func TestE2ESyncCommandTimeoutStillReports(t *testing.T) {
	t.Parallel()
	// The destination never answers a manifest check, so only --timeout ends
	// the run.
	dst := registrytest.New(t, registrytest.WithMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/manifests/") {
				select {
				case <-r.Context().Done():
				case <-time.After(30 * time.Second):
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	}))
	src := registrytest.New(t)
	src.PushImage(t, "team/app", "v1")
	config := writeTestFile(t, t.TempDir(), "slow.config.airgapper.yaml", fmt.Sprintf(`resources:
  - type: image
    source: %s/team/app
    destination: %s/mirror/app
    tags: [v1]
    source_ca_cert: %s
    destination_ca_cert: %s
`, src.Host, dst.Host, src.CACertDir, dst.CACertDir))

	start := time.Now()
	out, code, err := runAirgapper(t, "sync", "--config", config, "--timeout", "1", "--retry-attempts", "1")

	require.Error(t, err)
	assert.ErrorContains(t, err, "sync run interrupted")
	assert.Equal(t, 1, code)
	assert.Less(t, time.Since(start), 20*time.Second, "--timeout must bound the run")
	assert.Contains(t, out, "Resources: 1 | Versions: 1 | Synced: 0 | Skipped: 0 | Unchanged: 0 | Failed: 1", "the report is printed before exiting")
	assert.Empty(t, dst.Tags(t, "mirror/app"))
}
