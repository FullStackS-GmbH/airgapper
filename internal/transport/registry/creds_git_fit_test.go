package registry_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

// A Git credential found only by its host name must fit the URL's protocol:
// an SSH key meant for git@github.com:org/mirror.git must not be applied to
// a public https://github.com/... source, which then failed with "invalid auth
// method" instead of being read anonymously.
func TestResolveCredentials_GitHostFallbackMatchesProtocol(t *testing.T) {
	t.Parallel()

	sshKey := domain.Credential{Name: "github.com", Type: domain.CredentialTypeGit, SSHKeyPath: "/keys/id_ed25519"}
	token := domain.Credential{Name: "github.com", Type: domain.CredentialTypeGit, Username: "x-access-token", Password: "t0ken"}

	for _, tc := range []struct {
		name string
		cred domain.Credential
		url  string
		want bool
	}{
		{"ssh key for https url is passed over", sshKey, "https://github.com/org/repo.git", false},
		{"ssh key for scp-like url", sshKey, "git@github.com:org/repo.git", true},
		{"ssh key for ssh url", sshKey, "ssh://git@github.com/org/repo.git", true},
		{"ssh key for git+ssh url", sshKey, "git+ssh://git@github.com/org/repo.git", true},
		{"token for https url", token, "https://github.com/org/repo.git", true},
		{"token for scp-like url is passed over", token, "git@github.com:org/repo.git", false},
		{"token for ssh url is passed over", token, "ssh://git@github.com:22/org/repo.git", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := credentials.NewFileStore([]domain.Credential{tc.cred})

			got, err := registry.ResolveCredentials("", tc.url, domain.CredentialTypeGit, store)
			require.NoError(t, err)
			if tc.want {
				require.NotNil(t, got)
				assert.Equal(t, tc.cred.Name, got.Name)
			} else {
				assert.Nil(t, got, "a credential for the other protocol must not be used")
			}
		})
	}
}

// The protocol check applies only to the host fallback: a credential named
// exactly like the repository URL, or one referenced explicitly, is used as
// configured, as before.
func TestResolveCredentials_GitExactKeyIgnoresProtocolCheck(t *testing.T) {
	t.Parallel()

	const url = "https://git.example.com/org/repo.git"
	exact := domain.Credential{Name: url, Type: domain.CredentialTypeGit, SSHKeyPath: "/keys/id"}
	store := credentials.NewFileStore([]domain.Credential{exact})

	got, err := registry.ResolveCredentials("", url, domain.CredentialTypeGit, store)
	require.NoError(t, err)
	require.NotNil(t, got)

	got, err = registry.ResolveCredentials(url, "", domain.CredentialTypeGit, store)
	require.NoError(t, err)
	require.NotNil(t, got)
}

// A host fallback that does not fit keeps looking: a bare-host token is found
// after an SSH key stored under host:port is passed over.
func TestResolveCredentials_GitFallbackKeepsLooking(t *testing.T) {
	t.Parallel()

	store := credentials.NewFileStore([]domain.Credential{
		{Name: "git.example.com:8443", Type: domain.CredentialTypeGit, SSHKeyPath: "/keys/id"},
		{Name: "git.example.com", Type: domain.CredentialTypeGit, Username: "u", Password: "p"},
	})

	got, err := registry.ResolveCredentials("", "https://git.example.com:8443/org/repo.git", domain.CredentialTypeGit, store)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "git.example.com", got.Name)
}
