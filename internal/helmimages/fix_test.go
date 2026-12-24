package helmimages_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/helmimages"
)

// chartArchiveFromFiles packs files (paths include the chart directory) into
// a chart archive.
func chartArchiveFromFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		content := files[name]
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content))}))
		_, err := tw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return archive.Bytes()
}

// extractFromArchive serves archive as version 1.0.0 of chart "probe" from a
// legacy chart repository and runs the extractor on it.
func extractFromArchive(t *testing.T, archive []byte) ([]helmimages.ImageEntry, []helmimages.SkippedVersion) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.yaml" {
			_, _ = io.WriteString(w, "entries:\n  probe:\n  - version: 1.0.0\n    urls: [probe-1.0.0.tgz]\n")
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	res := domain.Resource{
		Type:     domain.ResourceTypeHelm,
		Source:   domain.Endpoint{Registry: srv.URL, Repository: "probe"},
		Versions: []string{"1.0.0"},
	}
	entries, skipped, err := helmimages.New(slog.New(slog.NewTextHandler(io.Discard, nil))).Extract(context.Background(), []domain.Resource{res}, nil)
	require.NoError(t, err)
	return entries, skipped
}

func imageNames(entries []helmimages.ImageEntry) []string {
	names := []string{}
	for _, e := range entries {
		for _, tag := range e.Tags {
			names = append(names, e.Registry+"/"+e.Repository+":"+tag.Tag)
		}
	}
	sort.Strings(names)
	return names
}

// Bug: rendered NOTES.txt was parsed as YAML; Bitnami-style notes do not
// parse, so the version was reported as skipped and `helm images` claimed its
// images were missing although they had been extracted.
func TestExtractIgnoresNotesAndPartials(t *testing.T) {
	t.Parallel()

	archive := chartArchiveFromFiles(t, map[string]string{
		"probe/Chart.yaml":                     "apiVersion: v2\nname: probe\nversion: 1.0.0\ndependencies:\n- name: sub\n  version: 0.1.0\n",
		"probe/templates/_helpers.tpl":         "{{- define \"probe.image\" -}}nginx:1.27{{- end -}}\n",
		"probe/templates/pod.yaml":             "image: {{ include \"probe.image\" . }}\n",
		"probe/templates/NOTES.txt":            "CHART NAME: {{ .Chart.Name }}\n\n** Please be patient while the chart is being deployed **\n\n  image: is: not: yaml\n",
		"probe/charts/sub/Chart.yaml":          "apiVersion: v2\nname: sub\nversion: 0.1.0\n",
		"probe/charts/sub/values.yaml":         "image: busybox:1.36\n",
		"probe/charts/sub/templates/a.yaml":    "image: {{ .Values.image }}\n",
		"probe/charts/sub/templates/NOTES.txt": "Sub chart notes: {{ .Values.image }} -- *not* YAML: [\n",
	})

	entries, skipped := extractFromArchive(t, archive)
	assert.Empty(t, skipped, "NOTES.txt is not a manifest and must not mark the version as skipped")
	assert.Equal(t, []string{"docker.io/library/busybox:1.36", "docker.io/library/nginx:1.27"}, imageNames(entries))
}

// Bug: dependencies were not processed before rendering, so subcharts
// disabled by their condition were rendered: a `required` value in one
// skipped the whole version, and their images were added to the output.
func TestExtractSkipsDisabledSubcharts(t *testing.T) {
	t.Parallel()

	archive := chartArchiveFromFiles(t, map[string]string{
		"probe/Chart.yaml": "apiVersion: v2\nname: probe\nversion: 1.0.0\ndependencies:\n" +
			"- name: strict\n  version: 0.1.0\n  condition: strict.enabled\n" +
			"- name: extra\n  version: 0.1.0\n  condition: extra.enabled\n" +
			"- name: tagged\n  version: 0.1.0\n  tags: [optional]\n" +
			"- name: kept\n  version: 0.1.0\n  condition: kept.enabled\n",
		"probe/values.yaml":                      "strict:\n  enabled: false\nextra:\n  enabled: false\nkept:\n  enabled: true\ntags:\n  optional: false\n",
		"probe/templates/pod.yaml":               "image: nginx:1.27\n",
		"probe/charts/strict/Chart.yaml":         "apiVersion: v2\nname: strict\nversion: 0.1.0\n",
		"probe/charts/strict/templates/pod.yaml": "image: {{ required \"strict.image is required\" .Values.image }}\n",
		"probe/charts/extra/Chart.yaml":          "apiVersion: v2\nname: extra\nversion: 0.1.0\n",
		"probe/charts/extra/templates/pod.yaml":  "image: redis:7.4\n",
		"probe/charts/tagged/Chart.yaml":         "apiVersion: v2\nname: tagged\nversion: 0.1.0\n",
		"probe/charts/tagged/templates/pod.yaml": "image: memcached:1.6\n",
		"probe/charts/kept/Chart.yaml":           "apiVersion: v2\nname: kept\nversion: 0.1.0\n",
		"probe/charts/kept/templates/pod.yaml":   "image: busybox:1.36\n",
	})

	entries, skipped := extractFromArchive(t, archive)
	assert.Empty(t, skipped, "a disabled subchart must not be rendered")
	assert.Equal(t, []string{"docker.io/library/busybox:1.36", "docker.io/library/nginx:1.27"}, imageNames(entries))
}

// import-values from a subchart are applied before rendering, as `helm
// template` does, so the parent sees the image the subchart exports.
func TestExtractAppliesImportValues(t *testing.T) {
	t.Parallel()

	archive := chartArchiveFromFiles(t, map[string]string{
		"probe/Chart.yaml": "apiVersion: v2\nname: probe\nversion: 1.0.0\ndependencies:\n" +
			"- name: sub\n  version: 0.1.0\n  import-values:\n  - child: exported\n    parent: imported\n",
		"probe/templates/pod.yaml":     "image: {{ .Values.imported.image }}\n",
		"probe/charts/sub/Chart.yaml":  "apiVersion: v2\nname: sub\nversion: 0.1.0\n",
		"probe/charts/sub/values.yaml": "exported:\n  image: busybox:1.36\n",
	})

	entries, skipped := extractFromArchive(t, archive)
	assert.Empty(t, skipped)
	assert.Equal(t, []string{"docker.io/library/busybox:1.36"}, imageNames(entries))
}
