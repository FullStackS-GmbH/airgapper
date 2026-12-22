package registry_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

func TestHostLookupKeys(t *testing.T) {
	t.Parallel()

	img, helm, git := domain.CredentialTypeImage, domain.CredentialTypeHelm, domain.CredentialTypeGit
	for _, tc := range []struct {
		name     string
		key      string
		credType domain.CredentialType
		want     []string
	}{
		{"plain registry", "ghcr.io", img, []string{"ghcr.io"}},
		{"registry with port", "registry.example.com:5000", img, []string{"registry.example.com:5000", "registry.example.com"}},
		{"docker hub short name", "", img, []string{"docker.io", "registry-1.docker.io", "index.docker.io"}},
		{"docker hub alias", "index.docker.io", img, []string{"index.docker.io", "docker.io", "registry-1.docker.io"}},
		{"empty helm key", "", helm, nil},
		{"oci scheme", "oci://ghcr.io", helm, []string{"oci://ghcr.io", "ghcr.io"}},
		{"oci with path and port", "oci://r.corp:5000/charts", helm, []string{"oci://r.corp:5000/charts", "r.corp:5000", "r.corp"}},
		{"https repository", "https://charts.example.com/stable", helm, []string{"https://charts.example.com/stable", "charts.example.com"}},
		{"http repository", "http://localhost:8080", helm, []string{"http://localhost:8080", "localhost:8080", "localhost"}},
		{"host with path", "ghcr.io/org", helm, []string{"ghcr.io/org", "ghcr.io"}},
		{"git https", "https://github.com/org/repo.git", git, []string{"https://github.com/org/repo.git", "github.com"}},
		{"git https with userinfo", "https://user:p@ss@github.com/org/repo.git", git, []string{"https://user:p@ss@github.com/org/repo.git", "github.com"}},
		{"git ssh with port", "ssh://git@git.example.com:2222/org/repo.git", git, []string{"ssh://git@git.example.com:2222/org/repo.git", "git.example.com:2222", "git.example.com"}},
		{"git scp-like", "git@github.com:org/repo.git", git, []string{"git@github.com:org/repo.git", "github.com"}},
		{"git scp-like without user", "github.com:org/repo.git", git, []string{"github.com:org/repo.git", "github.com"}},
		{"git local path", "/srv/git/repo.git", git, []string{"/srv/git/repo.git"}},
		{"git file url", "file:///srv/git/repo.git", git, []string{"file:///srv/git/repo.git"}},
		{"ipv6 with port", "oci://[::1]:5000", helm, []string{"oci://[::1]:5000", "[::1]:5000", "::1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, registry.HostLookupKeys(tc.key, tc.credType))
		})
	}
}

// docs/credentials.md promises that a credential named after the hostname is
// used when no reference is set. The lookup key used to be the raw endpoint, so
// "github.com", "ghcr.io" or "docker.io" credentials never matched and the run
// silently went anonymous.
func TestResolveCredentials_ByHostname(t *testing.T) {
	t.Parallel()

	store := credentials.NewFileStore([]domain.Credential{
		{Name: "docker.io", Type: domain.CredentialTypeImage, Username: "hub"},
		{Name: "ghcr.io", Type: domain.CredentialTypeHelm, Username: "ghcr"},
		{Name: "charts.example.com", Type: domain.CredentialTypeHelm, Username: "charts"},
		{Name: "github.com", Type: domain.CredentialTypeGit, Username: "github"},
		{Name: "gitlab.example.com", Type: domain.CredentialTypeGit, Username: "gitlab-ssh", SSHKeyPath: "/keys/id_ed25519"},
		{Name: "git.example.com", Type: domain.CredentialTypeGit, Username: "git-host", SSHKeyPath: "/keys/id_ed25519"},
	})

	for _, tc := range []struct {
		name     string
		rc       config.ResourceConfig
		wantUser string
	}{
		{"docker hub user image", config.ResourceConfig{Type: "image", Source: "bitnami/nginx", Destination: "r.corp/x", Tags: []string{"1"}}, "hub"},
		{"docker hub library image", config.ResourceConfig{Type: "image", Source: "ubuntu", Destination: "r.corp/x", Tags: []string{"1"}}, "hub"},
		{"helm oci", config.ResourceConfig{Type: "helm", SourceRegistry: "oci://ghcr.io", SourceChart: "org/chart", DestinationRegistry: "r.corp", DestinationRepo: "c", Versions: []string{"1"}}, "ghcr"},
		{"helm https repository", config.ResourceConfig{Type: "helm", SourceRegistry: "https://charts.example.com/stable", SourceChart: "app", DestinationRegistry: "r.corp", DestinationRepo: "c", Versions: []string{"1"}}, "charts"},
		{"git https", config.ResourceConfig{Type: "git", SourceRepo: "https://github.com/org/repo.git", DestinationRepo: "https://x/y.git", Refs: []string{"main"}}, "github"},
		{"git scp-like", config.ResourceConfig{Type: "git", SourceRepo: "git@gitlab.example.com:org/repo.git", DestinationRepo: "https://x/y.git", Refs: []string{"main"}}, "gitlab-ssh"},
		{"git ssh with port", config.ResourceConfig{Type: "git", SourceRepo: "ssh://git@git.example.com:2222/org/repo.git", DestinationRepo: "https://x/y.git", Refs: []string{"main"}}, "git-host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := tc.rc.ToResource()
			credType, key := domain.CredentialType(res.Type), res.Source.Registry
			if res.Type == domain.ResourceTypeGit {
				key = res.Source.Repository
			}

			cred, err := registry.ResolveCredentials("", key, credType, store)
			require.NoError(t, err)
			require.NotNil(t, cred, "no credential found for %q", key)
			assert.Equal(t, tc.wantUser, cred.Username)
		})
	}
}

func TestResolveCredentials_FallbackOrder(t *testing.T) {
	t.Parallel()

	both := []domain.Credential{
		{Name: "https://github.com/org/repo.git", Type: domain.CredentialTypeGit, Username: "exact"},
		{Name: "github.com", Type: domain.CredentialTypeGit, Username: "host"},
		{Name: "r.corp:5000", Type: domain.CredentialTypeHelm, Username: "host-port"},
		{Name: "r.corp", Type: domain.CredentialTypeHelm, Username: "bare-host"},
		{Name: "registry-1.docker.io", Type: domain.CredentialTypeImage, Username: "alias"},
		{Name: "index.docker.io", Type: domain.CredentialTypeImage, Username: "last-alias"},
	}
	store := credentials.NewFileStore(both)

	resolve := func(key string, ct domain.CredentialType) string {
		t.Helper()
		cred, err := registry.ResolveCredentials("", key, ct, store)
		require.NoError(t, err)
		if cred == nil {
			return ""
		}
		return cred.Username
	}

	assert.Equal(t, "exact", resolve("https://github.com/org/repo.git", domain.CredentialTypeGit), "an exact name stays first")
	assert.Equal(t, "host", resolve("https://github.com/org/other.git", domain.CredentialTypeGit))
	assert.Equal(t, "host-port", resolve("oci://r.corp:5000/charts", domain.CredentialTypeHelm), "host:port before bare host")
	assert.Equal(t, "bare-host", resolve("oci://r.corp:6000/charts", domain.CredentialTypeHelm))
	assert.Equal(t, "alias", resolve("", domain.CredentialTypeImage), "registry-1.docker.io before index.docker.io")
	assert.Empty(t, resolve("oci://ghcr.io", domain.CredentialTypeHelm), "no match is anonymous access")
	assert.Empty(t, resolve("github.com", domain.CredentialTypeHelm), "credential types never mix")
	assert.Empty(t, resolve("", domain.CredentialTypeHelm), "only images fall back to Docker Hub")
}

func TestResolveCredentials_RefDoesNotFallBack(t *testing.T) {
	t.Parallel()

	store := credentials.NewFileStore([]domain.Credential{{Name: "docker.io", Type: domain.CredentialTypeImage}})
	_, err := registry.ResolveCredentials("missing", "", domain.CredentialTypeImage, store)
	require.ErrorIs(t, err, domain.ErrCredentialNotFound)
}

// erroringStore fails every host lookup.
type erroringStore struct{ calls []string }

func (s *erroringStore) Resolve(host string, _ domain.CredentialType) (*domain.Credential, error) {
	s.calls = append(s.calls, host)
	return nil, errors.New("backend unavailable")
}

func (s *erroringStore) ResolveByRef(string, domain.CredentialType) (*domain.Credential, error) {
	return nil, domain.ErrCredentialNotFound
}

func TestResolveCredentials_StoreErrorDoesNotLeakURLCredentials(t *testing.T) {
	t.Parallel()

	store := &erroringStore{}
	_, err := registry.ResolveCredentials("", "https://svc:s3cr@t@github.com/org/repo.git", domain.CredentialTypeGit, store)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr")
	assert.NotContains(t, err.Error(), "svc")
	assert.Contains(t, err.Error(), "github.com/org/repo.git")
	assert.Len(t, store.calls, 1, "a failing store stops the lookup")
}
