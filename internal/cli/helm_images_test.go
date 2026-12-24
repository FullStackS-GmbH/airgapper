package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// probeManifest is the only template of the test chart. It references a
// Docker Hub short name and a fully qualified image.
const probeManifest = `apiVersion: v1
kind: Pod
metadata:
  name: probe
spec:
  containers:
    - name: web
      image: nginx:1.27
    - name: app
      image: ghcr.io/org/app:v1.2.3
`

// probeChart packs a minimal chart named "probe", version 1.0.0.
func probeChart(t *testing.T) []byte {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, content string }{
		{"probe/Chart.yaml", "apiVersion: v2\nname: probe\nversion: 1.0.0\n"},
		{"probe/templates/pod.yaml", probeManifest},
	} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.content))}))
		_, err := tw.Write([]byte(f.content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return archive.Bytes()
}

// chartRepo serves a legacy (index.yaml) Helm repository holding the probe
// chart. A non-empty user makes it require basic auth. Any request other than
// GET fails the test: extraction must only ever read.
func chartRepo(t *testing.T, user, password string) *httptest.Server {
	t.Helper()
	archive := probeChart(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("chart repository got %s %s; extraction must not write", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if user != "" {
			if u, p, ok := r.BasicAuth(); !ok || u != user || p != password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		switch r.URL.Path {
		case "/index.yaml":
			_, _ = fmt.Fprint(w, "apiVersion: v1\nentries:\n  probe:\n    - name: probe\n      version: 1.0.0\n      urls: [/probe-1.0.0.tgz]\n")
		case "/probe-1.0.0.tgz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// targetRegistry returns a destination prefix backed by a server that counts
// every request it receives, so tests can prove extraction never contacts it.
func targetRegistry(t *testing.T) (prefix string, hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Host + "/demo", hits
}

// helmImagesConfig writes a config with one helm resource for the probe chart
// and returns its path. The resource has no destination: extraction does not
// need one.
func helmImagesConfig(t *testing.T, dir, registry, sourceCredRef string) string {
	t.Helper()
	cfg := fmt.Sprintf("resources:\n  - type: helm\n    source_registry: %s\n    source_chart: probe\n    versions: [\"1.0.0\"]\n", registry)
	if sourceCredRef != "" {
		cfg += "    source_credentials_ref: " + sourceCredRef + "\n"
	}
	return writeFile(t, dir, "charts.config.airgapper.yaml", cfg)
}

// loadSyncConfig loads and validates a generated sync config the same way
// "airgapper sync" does and returns its resources.
func loadSyncConfig(t *testing.T, path string, creds []domain.Credential) []domain.Resource {
	t.Helper()
	cfg, err := config.Load(path)
	require.NoError(t, err)
	require.NoError(t, config.Validate(cfg))
	require.NoError(t, config.Check(cfg, creds, creds != nil))
	resources := make([]domain.Resource, 0, len(cfg.Resources))
	for i := range cfg.Resources {
		resources = append(resources, cfg.Resources[i].ToResource())
	}
	return resources
}

func readOutput(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestHelmImages_ExtractionOnlyNeedsOnlyConfigAndOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := helmImagesConfig(t, dir, chartRepo(t, "", "").URL, "")
	outPath := filepath.Join(dir, "images.yaml")

	stdout, err := runCLI(t, "helm", "images", "--config", cfg, "--output", outPath, "--retry-attempts", "1")

	require.NoError(t, err)
	assert.Contains(t, stdout, "Wrote 2 images")
	assert.Contains(t, stdout, "extraction only")

	out := readOutput(t, outPath)
	assert.Contains(t, out, "images:\n")
	assert.Contains(t, out, "source: docker.io/library/nginx\n")
	assert.Contains(t, out, "source: ghcr.io/org/app\n")
	assert.Contains(t, out, `tag: "1.27"`)
	assert.Contains(t, out, "- probe:1.0.0\n")
	assert.NotContains(t, out, "destination:")
	assert.NotContains(t, out, "target_credentials_ref")

	_, err = config.Load(outPath)
	assert.Error(t, err, "extraction-only output must not load as a sync config")
}

func TestHelmImages_TargetRegistryGeneratesSyncConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := helmImagesConfig(t, dir, chartRepo(t, "", "").URL, "")
	prefix, hits := targetRegistry(t)
	outPath := filepath.Join(dir, "images.config.airgapper.yaml")

	// The referenced credential exists nowhere: no --credentials is passed.
	stdout, err := runCLI(t, "helm", "images", "--config", cfg, "--output", outPath, "--retry-attempts", "1",
		"--target-registry", prefix, "--target-credentials-ref", "demo-harbor")

	require.NoError(t, err)
	assert.Contains(t, stdout, "Wrote 2 image sync resources with destination prefix "+prefix)
	assert.Zero(t, hits.Load(), "extraction must not contact the target registry")

	out := readOutput(t, outPath)
	assert.NotContains(t, out, "demo-harbor/", "a credential name never becomes a destination")

	host, project, _ := strings.Cut(prefix, "/")
	resources := loadSyncConfig(t, outPath, []domain.Credential{{Name: "demo-harbor", Type: domain.CredentialTypeImage}})
	require.Len(t, resources, 2)
	for i, want := range []struct{ source, destination domain.Endpoint }{
		{domain.Endpoint{Registry: "docker.io", Repository: "library/nginx"}, domain.Endpoint{Registry: host, Repository: project + "/library/nginx"}},
		{domain.Endpoint{Registry: "ghcr.io", Repository: "org/app"}, domain.Endpoint{Registry: host, Repository: project + "/org/app"}},
	} {
		assert.Equal(t, domain.ResourceTypeImage, resources[i].Type)
		assert.Equal(t, want.source, resources[i].Source)
		assert.Equal(t, want.destination, resources[i].Destination)
		assert.Equal(t, "demo-harbor", resources[i].TargetCredentialsRef)
	}
	assert.Equal(t, []string{"1.27"}, resources[0].Versions)
	assert.Equal(t, []string{"v1.2.3"}, resources[1].Versions)
}

func TestHelmImages_TargetRegistryWithoutCredentialsRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := helmImagesConfig(t, dir, chartRepo(t, "", "").URL, "")
	outPath := filepath.Join(dir, "images.config.airgapper.yaml")

	_, err := runCLI(t, "helm", "images", "--config", cfg, "--output", outPath, "--retry-attempts", "1",
		"--target-registry", "registry.example.com/demo/")

	require.NoError(t, err)
	assert.NotContains(t, readOutput(t, outPath), "target_credentials_ref")
	resources := loadSyncConfig(t, outPath, nil)
	require.Len(t, resources, 2)
	assert.Equal(t, domain.Endpoint{Registry: "registry.example.com", Repository: "demo/library/nginx"}, resources[0].Destination)
	assert.Empty(t, resources[0].TargetCredentialsRef)
}

func TestHelmImages_TargetRegistryFromEnvironment(t *testing.T) {
	dir := t.TempDir()
	cfg := helmImagesConfig(t, dir, chartRepo(t, "", "").URL, "")
	outPath := filepath.Join(dir, "images.config.airgapper.yaml")
	t.Setenv("AIRGAPPER_HELM_IMAGES_TARGET_REGISTRY", "registry.example.com/env")
	t.Setenv("AIRGAPPER_HELM_IMAGES_TARGET_CREDENTIALS_REF", "demo-harbor")

	_, err := runCLI(t, "helm", "images", "--config", cfg, "--output", outPath, "--retry-attempts", "1")

	require.NoError(t, err)
	resources := loadSyncConfig(t, outPath, []domain.Credential{{Name: "demo-harbor", Type: domain.CredentialTypeImage}})
	require.Len(t, resources, 2)
	assert.Equal(t, domain.Endpoint{Registry: "registry.example.com", Repository: "env/library/nginx"}, resources[0].Destination)
	assert.Equal(t, "demo-harbor", resources[0].TargetCredentialsRef)
}

func TestHelmImages_DeprecatedCredentialsRefAsDestination(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := helmImagesConfig(t, dir, chartRepo(t, "", "").URL, "")
	outPath := filepath.Join(dir, "images.config.airgapper.yaml")

	// The pre-#17 invocation: only --target-credentials-ref, whose value is a
	// registry host. The output keeps its old shape; no credential is needed.
	stdout, err := runCLI(t, "helm", "images", "--config", cfg, "--output", outPath, "--retry-attempts", "1",
		"--target-credentials-ref", "registry.test.local")

	require.NoError(t, err)
	assert.Contains(t, stdout, "DEPRECATED")
	assert.Contains(t, stdout, "--target-registry registry.test.local --target-credentials-ref registry.test.local")

	out := readOutput(t, outPath)
	assert.Contains(t, out, "destination: registry.test.local/library/nginx\n")
	assert.Contains(t, out, "target_credentials_ref: registry.test.local\n")
	resources := loadSyncConfig(t, outPath, []domain.Credential{{Name: "registry.test.local", Type: domain.CredentialTypeImage}})
	require.Len(t, resources, 2)
}

func TestHelmImages_PrivateSourceChart(t *testing.T) {
	t.Parallel()
	repo := chartRepo(t, "svc", "s3cret")

	for _, tc := range []struct {
		name     string
		creds    string
		wantExit int
		wantOut  string
	}{
		{name: "matching credential", creds: "helm:\n  - name: private-charts\n    username: svc\n    password: s3cret\n", wantExit: 0, wantOut: "Wrote 2 images"},
		{name: "wrong password", creds: "helm:\n  - name: private-charts\n    username: svc\n    password: nope\n", wantExit: 1, wantOut: "pull failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			cfg := helmImagesConfig(t, dir, repo.URL, "private-charts")
			creds := writeFile(t, dir, "c.creds.airgapper.yaml", tc.creds)
			outPath := filepath.Join(dir, "images.yaml")

			stdout, err := runCLI(t, "helm", "images", "--config", cfg, "--credentials", creds, "--output", outPath, "--retry-attempts", "1")

			assert.Equal(t, tc.wantExit, ExitCode(err), "error: %v", err)
			assert.Contains(t, stdout, tc.wantOut)
		})
	}
}

func TestHelmImages_UsageErrors(t *testing.T) {
	t.Parallel()
	repoURL := chartRepo(t, "svc", "s3cret").URL

	for _, tc := range []struct {
		name          string
		sourceCredRef string
		creds         string
		args          []string
		wantErr       string
	}{
		{name: "missing output", args: []string{"--output", ""}, wantErr: "--output"},
		{name: "target registry with scheme", args: []string{"--target-registry", "https://registry.example.com/demo"}, wantErr: "URL scheme"},
		{name: "target registry without host", args: []string{"--target-registry", "demo"}, wantErr: "registry host"},
		{name: "credential name alone is no destination", args: []string{"--target-credentials-ref", "demo-harbor"}, wantErr: "--target-registry"},
		{name: "private chart without credentials file", sourceCredRef: "private-charts", wantErr: "--credentials"},
		{name: "unknown source credential", sourceCredRef: "private-charts", creds: "helm:\n  - name: other\n", wantErr: "credential not found"},
		{name: "source credential of the wrong type", sourceCredRef: "private-charts", creds: "image:\n  - name: private-charts\n", wantErr: "credential not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			outPath := filepath.Join(dir, "images.yaml")
			args := []string{"helm", "images", "--config", helmImagesConfig(t, dir, repoURL, tc.sourceCredRef), "--output", outPath}
			if tc.creds != "" {
				args = append(args, "--credentials", writeFile(t, dir, "c.creds.airgapper.yaml", tc.creds))
			}

			_, err := runCLI(t, append(args, tc.args...)...)

			require.Error(t, err)
			assert.Equal(t, 2, ExitCode(err))
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.NoFileExists(t, outPath)
		})
	}
}
