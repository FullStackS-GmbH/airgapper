package helmimages_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/helmimages"
)

// sampleEntries returns extracted images from two charts, including a shared
// tag and a tag that YAML would read as a number if left unquoted.
func sampleEntries() []helmimages.ImageEntry {
	return []helmimages.ImageEntry{
		{
			Registry:   "docker.io",
			Repository: "bitnami/nginx",
			Tags: []helmimages.TagEntry{
				{Tag: "1.27.3-debian-12-r0", Sources: []string{"bitnamicharts/nginx:18.3.5"}},
				{Tag: "1.10", Sources: []string{"bitnamicharts/nginx:18.3.4"}},
			},
		},
		{
			Registry:   "ghcr.io",
			Repository: "org/git",
			Tags: []helmimages.TagEntry{
				{Tag: "2.47.2", Sources: []string{"bitnamicharts/nginx:18.3.5", "bitnamicharts/redis:20.11.3"}},
			},
		},
	}
}

func TestParseTargetRegistry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		{name: "host and project", input: "registry.example.com/demo", want: "registry.example.com/demo"},
		{name: "host only", input: "registry.example.com", want: "registry.example.com"},
		{name: "host with port", input: "localhost:5000", want: "localhost:5000"},
		{name: "nested path", input: "127.0.0.1:5000/a/b", want: "127.0.0.1:5000/a/b"},
		{name: "whitespace and trailing slash trimmed", input: "  registry.example.com/demo/ ", want: "registry.example.com/demo"},
		{name: "empty", input: "  ", wantErr: "empty"},
		{name: "credential name is not a host", input: "demo-harbor", wantErr: "registry host"},
		{name: "bare localhost resolves to docker hub in config", input: "localhost/demo", wantErr: "registry host"},
		{name: "url scheme", input: "https://registry.example.com/demo", wantErr: "URL scheme"},
		{name: "upper-case path", input: "registry.example.com/Demo", wantErr: "not a valid image reference prefix"},
		{name: "tag in prefix", input: "registry.example.com/demo:v1", wantErr: "not a valid image reference prefix"},
		{name: "digest in prefix", input: "registry.example.com/demo@sha256:abc", wantErr: "not a valid image reference prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := helmimages.ParseTargetRegistry(tc.input)
			if tc.wantErr != "" {
				require.ErrorIs(t, err, domain.ErrInvalidConfig)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestBuildSyncConfigYAML(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		target   helmimages.SyncTarget
		wantDest []string
		wantRef  bool
	}{
		{
			name:     "prefix with project and credential ref",
			target:   helmimages.SyncTarget{Registry: "registry.example.com/demo", CredentialsRef: "demo-harbor"},
			wantDest: []string{"registry.example.com/demo/bitnami/nginx", "registry.example.com/demo/org/git"},
			wantRef:  true,
		},
		{
			name:     "credential ref is optional",
			target:   helmimages.SyncTarget{Registry: "registry.internal.corp"},
			wantDest: []string{"registry.internal.corp/bitnami/nginx", "registry.internal.corp/org/git"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := helmimages.BuildSyncConfigYAML(sampleEntries(), tc.target)
			require.NoError(t, err)

			s := string(out)
			for _, dest := range tc.wantDest {
				assert.Contains(t, s, "destination: "+dest+"\n")
			}
			assert.Contains(t, s, "source: docker.io/bitnami/nginx\n")
			assert.Contains(t, s, `"1.10"`, "numeric-looking tags stay quoted strings")
			assert.Contains(t, s, "# from helm: bitnamicharts/nginx:18.3.5, bitnamicharts/redis:20.11.3")
			assert.Equal(t, 1, strings.Count(s, "bitnamicharts/nginx:18.3.4"), "each source label appears once")
			assert.Equal(t, tc.wantRef, strings.Contains(s, "target_credentials_ref: "+tc.target.CredentialsRef))
			if !tc.wantRef {
				assert.NotContains(t, s, "target_credentials_ref")
			}
			assert.NotContains(t, s, "demo-harbor/", "a credential name never becomes a destination")
		})
	}
}

func TestBuildSyncConfigYAML_RequiresTargetRegistry(t *testing.T) {
	t.Parallel()
	_, err := helmimages.BuildSyncConfigYAML(sampleEntries(), helmimages.SyncTarget{CredentialsRef: "demo-harbor"})
	require.ErrorIs(t, err, domain.ErrInvalidConfig)
}

// TestBuildSyncConfigYAML_RoundTripsThroughConfigLoader feeds the generated
// sync config through the same loading, validation and credential checks that
// "airgapper validate" and "airgapper sync" use.
func TestBuildSyncConfigYAML_RoundTripsThroughConfigLoader(t *testing.T) {
	t.Parallel()
	out, err := helmimages.BuildSyncConfigYAML(sampleEntries(), helmimages.SyncTarget{
		Registry:       "registry.example.com/demo",
		CredentialsRef: "demo-harbor",
	})
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "images.config.airgapper.yaml"), out, 0o600))

	cfg, err := config.Load(dir)
	require.NoError(t, err, "folder discovery picks up the generated file")
	require.NoError(t, config.Validate(cfg))

	creds := []domain.Credential{{Name: "demo-harbor", Type: domain.CredentialTypeImage, Username: "u", Password: "p"}}
	require.NoError(t, config.Check(cfg, creds, true), "target_credentials_ref resolves as an image credential")

	require.Len(t, cfg.Resources, 2)
	first := cfg.Resources[0].ToResource()
	assert.Equal(t, domain.ResourceTypeImage, first.Type)
	assert.Equal(t, domain.Endpoint{Registry: "docker.io", Repository: "bitnami/nginx"}, first.Source)
	assert.Equal(t, domain.Endpoint{Registry: "registry.example.com", Repository: "demo/bitnami/nginx"}, first.Destination)
	assert.Equal(t, []string{"1.27.3-debian-12-r0", "1.10"}, first.Versions)
	assert.Equal(t, "demo-harbor", first.TargetCredentialsRef)

	second := cfg.Resources[1].ToResource()
	assert.Equal(t, domain.Endpoint{Registry: "registry.example.com", Repository: "demo/org/git"}, second.Destination)
}

// imageList mirrors the documented extraction-only format.
type imageList struct {
	Images []struct {
		Source string `yaml:"source"`
		Tags   []struct {
			Tag    string   `yaml:"tag"`
			Charts []string `yaml:"charts"`
		} `yaml:"tags"`
	} `yaml:"images"`
}

func TestBuildImageListYAML(t *testing.T) {
	t.Parallel()
	out, err := helmimages.BuildImageListYAML(sampleEntries())
	require.NoError(t, err)

	s := string(out)
	assert.True(t, strings.HasPrefix(s, "# Container images referenced"), "header explains the file")
	assert.Contains(t, s, "NOT an airgapper sync")
	assert.NotContains(t, s, "destination:")
	assert.NotContains(t, s, "resources:")

	var list imageList
	dec := yaml.NewDecoder(strings.NewReader(s))
	dec.KnownFields(true)
	require.NoError(t, dec.Decode(&list))
	require.Len(t, list.Images, 2)
	assert.Equal(t, "docker.io/bitnami/nginx", list.Images[0].Source)
	require.Len(t, list.Images[0].Tags, 2)
	assert.Equal(t, "1.27.3-debian-12-r0", list.Images[0].Tags[0].Tag)
	assert.Equal(t, "1.10", list.Images[0].Tags[1].Tag)
	assert.Equal(t, []string{"bitnamicharts/nginx:18.3.4"}, list.Images[0].Tags[1].Charts)
	assert.Equal(t, "ghcr.io/org/git", list.Images[1].Source)
	assert.Equal(t, []string{"bitnamicharts/nginx:18.3.5", "bitnamicharts/redis:20.11.3"}, list.Images[1].Tags[0].Charts)
}

func TestBuildImageListYAML_IsNotASyncConfig(t *testing.T) {
	t.Parallel()
	out, err := helmimages.BuildImageListYAML(sampleEntries())
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "images.config.airgapper.yaml")
	require.NoError(t, os.WriteFile(path, out, 0o600))

	_, err = config.Load(path)
	require.Error(t, err, "the config loader must reject destination-free output")
	assert.Contains(t, err.Error(), "images")
}

func TestBuildImageListYAML_Empty(t *testing.T) {
	t.Parallel()
	out, err := helmimages.BuildImageListYAML(nil)
	require.NoError(t, err)

	var list imageList
	require.NoError(t, yaml.Unmarshal(out, &list))
	assert.Empty(t, list.Images)
}
