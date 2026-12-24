package redact

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// net/url splits userinfo from the host at the LAST '@' of the authority, so a
// password may carry a raw '@'. Masking up to the first '@' leaked the rest of
// the password.
func TestURLCredentials_PasswordContainingAt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, input, want string }{
		{"one at sign in password", `clone "https://svc:p@ssw0rd@git.example.com/org/repo.git": authentication required`,
			`clone "https://***@git.example.com/org/repo.git": authentication required`},
		{"several at signs", "https://u@x:p@s@s@host/repo", "https://***@host/repo"},
		{"no path", "https://svc:p@ss@host", "https://***@host"},
		{"port", "ssh://git:p@ss@host:22/repo", "ssh://***@host:22/repo"},
		{"query after host", "https://svc:p@ss@host?x=a@b", "https://***@host?x=a@b"},
		{"fragment after host", "https://svc:p@ss@host#a@b", "https://***@host#a@b"},
		{"path at sign keeps userinfo split", "https://u:p@ss@host/path@tag", "https://***@host/path@tag"},
		{"path at sign without userinfo", "https://host/a@b/c@d", "https://host/a@b/c@d"},
		{"query at sign without userinfo", "https://host?mail=user@example.com", "https://host?mail=user@example.com"},
		{"two urls on one line", "https://a:b@c@one/x -> oci://d:e@f@two/y", "https://***@one/x -> oci://***@two/y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, URLCredentials(tc.input))
		})
	}
}

// The masked host must be the host net/url would connect to.
func TestURLCredentials_AgreesWithNetURL(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://svc:p@ssw0rd@git.example.com/org/repo.git",
		"https://token@host/repo",
		"https://u:p%40ss@host:8443/x",
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		require.NotNil(t, u.User)
		pw, _ := u.User.Password()

		got := URLCredentials(raw)
		assert.Equal(t, u.Scheme+"://***@"+u.Host+u.EscapedPath(), got)
		if pw != "" {
			assert.NotContains(t, got, pw)
		}
		assert.NotContains(t, got, u.User.Username())
	}
}
