package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// writeFile writes content into a fresh temporary directory and returns the
// file's path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

const imageResourceDoc = `resources:
  - type: image
    source: a.example.com/x
    destination: b.example.com/x
    tags: ["1.0"]
`

// A "---" separated second document used to be dropped without a word: its
// resources were never synced and its keys escaped the unknown-key check.
func TestLoad_RejectsMultipleDocuments(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, content string }{
		{"second document with unknown key", imageResourceDoc + "---\nresources:\n  - type: helm\n    bogus_key: 1\n"},
		{"second document with a valid resource", imageResourceDoc + "---\n" + imageResourceDoc},
		{"empty first document", "---\n---\n" + imageResourceDoc},
		{"invalid second document", imageResourceDoc + "---\n: bad: [\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(writeFile(t, "a.config.airgapper.yaml", tc.content))
			require.Error(t, err)
			assert.Nil(t, cfg)
		})
	}
}

func TestLoad_SecondDocumentErrorNamesTheProblem(t *testing.T) {
	t.Parallel()

	_, err := config.Load(writeFile(t, "a.config.airgapper.yaml", imageResourceDoc+"---\n"+imageResourceDoc))
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidConfig))
	assert.Contains(t, err.Error(), "second YAML document")
	assert.Contains(t, err.Error(), "line 7")
}

// A stray "---" (leading, trailing, or an explicit document end) carries no
// content and stays accepted.
func TestLoad_AcceptsEmptyExtraDocuments(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, content string }{
		{"leading separator", "---\n" + imageResourceDoc},
		{"trailing separator", imageResourceDoc + "---\n"},
		{"trailing separators with comment", imageResourceDoc + "---\n# nothing here\n---\n"},
		{"explicit document end", imageResourceDoc + "...\n"},
		{"trailing null document", imageResourceDoc + "---\n~\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(writeFile(t, "a.config.airgapper.yaml", tc.content))
			require.NoError(t, err)
			assert.Len(t, cfg.Resources, 1)
		})
	}
}

// Credentials in a second document were lost, so the run silently fell back to
// anonymous access.
func TestLoadCredentials_RejectsMultipleDocuments(t *testing.T) {
	t.Parallel()

	path := writeFile(t, "a.creds.airgapper.yaml",
		"image:\n  - name: a\n    username: u\n    password: p\n---\ngit:\n  - name: b\n    username: u\n    password: secret-value\n")
	creds, err := config.LoadCredentials(path)
	require.Error(t, err)
	assert.Nil(t, creds)
	assert.Contains(t, err.Error(), "second YAML document")
	assert.NotContains(t, err.Error(), "secret-value", "credential values must never appear in errors")
}

func TestLoadCredentials_AcceptsTrailingSeparator(t *testing.T) {
	t.Parallel()

	creds, err := config.LoadCredentials(writeFile(t, "a.creds.airgapper.yaml", "image:\n  - name: a\n    username: u\n    password: p\n---\n"))
	require.NoError(t, err)
	assert.Len(t, creds, 1)
}
