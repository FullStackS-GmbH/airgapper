package pattern_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/pattern"
)

func TestExpand(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		entry      string
		candidates []string
		want       []string
	}{
		// Valid git ref names containing regex metacharacters, meant literally.
		// As regexes they matched nothing (or failed to compile) and the ref
		// was silently not mirrored.
		{"parentheses", "fix(ui)", []string{"main", "fix(ui)", "fixui"}, []string{"fix(ui)"}},
		{"plus", "release-1.0+hotfix", []string{"release-1.0+hotfix", "release-1.00hotfix"}, []string{"release-1.0+hotfix"}},
		{"invalid regex", "feature/c++", []string{"main", "feature/c++"}, []string{"feature/c++"}},
		{"braces and dollar", "deploy-${env}", []string{"deploy-${env}"}, []string{"deploy-${env}"}},
		{"pipe", "a|b", []string{"a", "b", "a|b"}, []string{"a|b"}},

		// Entries not present verbatim stay regular expressions.
		{"regex", `v1\..*`, []string{"v1.0", "v1.1", "v2.0"}, []string{"v1.0", "v1.1"}},
		{"alternation", "a|b", []string{"a", "b", "c"}, []string{"a", "b"}},
		{"no match", `V1\..*`, []string{"v1.0"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := pattern.Expand(tc.entry, tc.candidates)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestExpand_InvalidRegexNotPresentFails(t *testing.T) {
	t.Parallel()

	_, err := pattern.Expand("feature/c++", []string{"main"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `compile pattern "feature/c++"`)
	assert.Contains(t, err.Error(), "no version or ref with exactly this name exists")
}
