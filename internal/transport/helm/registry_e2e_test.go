package helm_test

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	helmloader "helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	helmregistry "helm.sh/helm/v4/pkg/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/helm"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

// These tests drive the Helm transporter OCI to OCI against two in-process
// registries. Loopback registries are plain HTTP for Helm, so they run without
// TLS, exactly as a configuration naming 127.0.0.1:<port> would.

func newE2EHelmTransporter() *helm.Transporter {
	return helm.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// e2eChartArchive packages a small but complete chart with the Helm SDK.
func e2eChartArchive(t *testing.T, name, version, description string) []byte {
	t.Helper()
	ch := &chart.Chart{
		Metadata: &chart.Metadata{
			APIVersion:  chart.APIVersionV2,
			Name:        name,
			Version:     version,
			AppVersion:  "1.0",
			Description: description,
			Annotations: map[string]string{"org.opencontainers.image.source": "https://example.com/" + name},
		},
		Values: map[string]any{"image": map[string]any{"repository": "nginx", "tag": "1.27"}},
		Templates: []*common.File{{
			Name: "templates/configmap.yaml",
			Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\n"),
		}},
	}
	path, err := chartutil.Save(ch, t.TempDir())
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// e2eHelmClient returns a Helm registry client for reg that keeps its
// credentials in a temporary file, so tests never touch the user's Helm
// configuration. It authenticates if reg requires basic auth.
func e2eHelmClient(t *testing.T, reg *registrytest.Registry) *helmregistry.Client {
	t.Helper()
	opts := []helmregistry.ClientOption{
		helmregistry.ClientOptPlainHTTP(),
		helmregistry.ClientOptWriter(io.Discard),
		helmregistry.ClientOptCredentialsFile(filepath.Join(t.TempDir(), "config.json")),
	}
	if cred := reg.Credential("", domain.CredentialTypeHelm); cred.Username != "" {
		opts = append(opts, helmregistry.ClientOptBasicAuthForHost(reg.Host, cred.Username, cred.Password))
	}
	client, err := helmregistry.NewClient(opts...)
	require.NoError(t, err)
	return client
}

// pushE2EChart pushes a chart archive to repo:version with the Helm SDK, the
// way `helm push` does. The repository's last element need not match the
// chart name. It returns the manifest digest.
func pushE2EChart(t *testing.T, reg *registrytest.Registry, repo string, data []byte) string {
	t.Helper()
	meta, err := helmloader.LoadArchive(bytes.NewReader(data))
	require.NoError(t, err)
	ref := "oci://" + reg.Host + "/" + repo + ":" + meta.Metadata.Version
	_, err = e2eHelmClient(t, reg).Push(data, ref, helmregistry.PushOptStrictMode(false))
	require.NoError(t, err)
	return reg.Digest(t, repo, ociTagOf(meta.Metadata.Version))
}

// pullE2EChart pulls repo:version with the Helm SDK and loads the chart.
func pullE2EChart(t *testing.T, reg *registrytest.Registry, repo, version string) *chart.Chart {
	t.Helper()
	result, err := e2eHelmClient(t, reg).Pull("oci://" + reg.Host + "/" + repo + ":" + version)
	require.NoError(t, err)
	ch, err := helmloader.LoadArchive(bytes.NewReader(result.Chart.Data))
	require.NoError(t, err)
	return ch
}

// ociTagOf mirrors Helm's tag encoding: OCI tags cannot contain "+".
func ociTagOf(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

// e2eHelmResource syncs charts/<chart> from src into the mirror repository of dst.
func e2eHelmResource(src, dst *registrytest.Registry, sourceRepo string, pushMode domain.PushMode, versions ...string) domain.Resource {
	return domain.Resource{
		Type:        domain.ResourceTypeHelm,
		Source:      domain.Endpoint{Registry: src.Host, Repository: sourceRepo},
		Destination: domain.Endpoint{Registry: dst.Host, Repository: "mirror"},
		Versions:    versions,
		PushMode:    pushMode,
	}
}

func helmOperations(result *domain.SyncResult) []domain.OperationType {
	ops := make([]domain.OperationType, 0, len(result.Operations))
	for _, op := range result.Operations {
		ops = append(ops, op.Operation)
	}
	return ops
}

func TestE2EHelmSyncCopiesChart(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "from source"))

	result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3"), domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, []domain.OperationType{domain.OpPull, domain.OpPush}, helmOperations(result))
	assert.Equal(t, "mirror/demo", result.Resource.Destination.Repository, "the chart name is appended to the destination repository")
	assert.Equal(t, []string{"1.2.3"}, dst.Tags(t, "mirror/demo"))

	got := pullE2EChart(t, dst, "mirror/demo", "1.2.3")
	assert.Equal(t, "demo", got.Metadata.Name)
	assert.Equal(t, "1.2.3", got.Metadata.Version)
	assert.Equal(t, "from source", got.Metadata.Description)
	require.Len(t, got.Templates, 1)
	assert.Equal(t, "templates/configmap.yaml", got.Templates[0].Name)
}

func TestE2EHelmSyncPushModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		pushMode        domain.PushMode
		wantDescription string
		wantOps         []domain.OperationType
		wantWrites      bool
	}{
		{
			name:            "skip leaves the existing chart untouched",
			pushMode:        domain.PushModeSkip,
			wantDescription: "already mirrored",
			wantOps:         []domain.OperationType{domain.OpSkip},
		},
		{
			name:            "force overwrites the existing chart",
			pushMode:        domain.PushModeForce,
			wantDescription: "from source",
			wantOps:         []domain.OperationType{domain.OpPull, domain.OpOverwrite},
			wantWrites:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := registrytest.New(t, registrytest.WithPlainHTTP())
			dst := registrytest.New(t, registrytest.WithPlainHTTP())
			pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "from source"))
			oldDigest := pushE2EChart(t, dst, "mirror/demo", e2eChartArchive(t, "demo", "1.2.3", "already mirrored"))
			srcRequests, dstWrites := src.Requests(), dst.Writes()

			result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", tc.pushMode, "1.2.3"), domain.SyncOptions{})

			require.NoError(t, err)
			require.Empty(t, result.Failed)
			assert.Equal(t, tc.wantOps, helmOperations(result))
			assert.Equal(t, tc.wantDescription, pullE2EChart(t, dst, "mirror/demo", "1.2.3").Metadata.Description)
			assert.Equal(t, tc.wantWrites, dst.Writes() > dstWrites)
			if !tc.wantWrites {
				assert.Equal(t, oldDigest, dst.Digest(t, "mirror/demo", "1.2.3"))
				assert.Equal(t, srcRequests, src.Requests(), "a skipped chart is not downloaded")
			}
		})
	}
}

func TestE2EHelmSyncDryRunTouchesNothing(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "from source"))
	srcRequests := src.Requests()

	result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3"), domain.SyncOptions{DryRun: true})

	require.NoError(t, err)
	require.Len(t, result.Skipped, 1)
	assert.Equal(t, "dry-run: would sync", result.Skipped[0].Message)
	assert.Equal(t, srcRequests, src.Requests(), "a dry run decides from the destination alone")
	assert.Zero(t, dst.Writes())
	assert.Empty(t, dst.Tags(t, "mirror/demo"))
}

func TestE2EHelmSyncDestinationChartRename(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "from source"))
	resource := e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3")
	resource.DestinationChart = "renamed"

	result, err := newE2EHelmTransporter().Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, "mirror/renamed", result.Resource.Destination.Repository)
	assert.Empty(t, dst.Tags(t, "mirror/demo"), "the source name must not be pushed")
	got := pullE2EChart(t, dst, "mirror/renamed", "1.2.3")
	assert.Equal(t, "renamed", got.Metadata.Name, "Chart.yaml is rewritten to the new name")
	assert.Equal(t, "from source", got.Metadata.Description)
}

// The source repository path need not end in the chart's name; the name in
// Chart.yaml decides the destination, and the destination is checked again
// once that name is known.
func TestE2EHelmSyncUsesChartNameFromArchive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		existing   bool
		wantOps    []domain.OperationType
		wantSynced bool
	}{
		{name: "absent", wantOps: []domain.OperationType{domain.OpPull, domain.OpPush}, wantSynced: true},
		{name: "present under the real name is skipped", existing: true, wantOps: []domain.OperationType{domain.OpPull, domain.OpSkip}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := registrytest.New(t, registrytest.WithPlainHTTP())
			dst := registrytest.New(t, registrytest.WithPlainHTTP())
			pushE2EChart(t, src, "charts/alias", e2eChartArchive(t, "demo", "1.2.3", "from source"))
			if tc.existing {
				pushE2EChart(t, dst, "mirror/demo", e2eChartArchive(t, "demo", "1.2.3", "already mirrored"))
			}

			result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/alias", domain.PushModeSkip, "1.2.3"), domain.SyncOptions{})

			require.NoError(t, err)
			require.Empty(t, result.Failed)
			assert.Equal(t, tc.wantOps, helmOperations(result))
			assert.Equal(t, tc.wantSynced, len(result.Synced) == 1)
			assert.Equal(t, "mirror/demo", result.Resource.Destination.Repository)
			assert.Empty(t, dst.Tags(t, "mirror/alias"))
			assert.Equal(t, []string{"1.2.3"}, dst.Tags(t, "mirror/demo"))
		})
	}
}

func TestE2EHelmSyncBuildMetadataVersion(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3+build.7", "from source"))
	tr := newE2EHelmTransporter()

	result, err := tr.Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3+build.7"), domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, []string{"1.2.3_build.7"}, dst.Tags(t, "mirror/demo"), "OCI tags encode + as _")
	assert.Equal(t, "1.2.3+build.7", pullE2EChart(t, dst, "mirror/demo", "1.2.3+build.7").Metadata.Version)

	exists, err := tr.Exists(t.Context(), domain.Endpoint{Registry: dst.Host, Repository: "mirror/demo"}, "1.2.3+build.7", nil)
	require.NoError(t, err)
	assert.True(t, exists)

	versions, err := tr.ListVersions(t.Context(), domain.Endpoint{Registry: dst.Host, Repository: "mirror/demo"}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.2.3+build.7"}, versions, "listed tags decode _ back to +")

	again, err := tr.Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3+build.7"), domain.SyncOptions{})
	require.NoError(t, err)
	require.Len(t, again.Skipped, 1, "the encoded tag is found on the next run")
}

func TestE2EHelmListVersionsAndExists(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t, registrytest.WithPlainHTTP())
	for _, version := range []string{"1.0.0", "1.1.0", "2.0.0-rc.1"} {
		pushE2EChart(t, reg, "charts/demo", e2eChartArchive(t, "demo", version, ""))
	}
	tr := newE2EHelmTransporter()
	endpoint := domain.Endpoint{Registry: reg.Host, Repository: "charts/demo"}

	versions, err := tr.ListVersions(t.Context(), endpoint, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"1.0.0", "1.1.0", "2.0.0-rc.1"}, versions)

	for _, tc := range []struct {
		version string
		want    bool
	}{
		{version: "1.1.0", want: true},
		{version: "9.9.9"},
	} {
		exists, err := tr.Exists(t.Context(), endpoint, tc.version, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.want, exists, tc.version)
	}

	// The oci:// scheme is accepted as well.
	exists, err := tr.Exists(t.Context(), domain.Endpoint{Registry: "oci://" + reg.Host, Repository: "charts/demo"}, "1.0.0", nil)
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestE2EHelmSyncMissingSourceVersionFails(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithPlainHTTP())
	dst := registrytest.New(t, registrytest.WithPlainHTTP())
	pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", ""))

	result, err := newE2EHelmTransporter().Sync(t.Context(), e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3", "9.9.9"), domain.SyncOptions{})

	require.NoError(t, err)
	require.Len(t, result.Synced, 1)
	require.Len(t, result.Failed, 1)
	assert.Equal(t, "9.9.9", result.Failed[0].Version)
	assert.ErrorContains(t, result.Failed[0].Error, "pull chart")
	assert.Equal(t, []string{"1.2.3"}, dst.Tags(t, "mirror/demo"))
}

func TestE2EHelmSyncDestinationCredentials(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		password string
		wantOK   bool
	}{
		{name: "valid credentials push the chart", password: "dst-pass", wantOK: true},
		{name: "rejected credentials fail before pushing", password: "wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := registrytest.New(t, registrytest.WithPlainHTTP())
			dst := registrytest.New(t, registrytest.WithPlainHTTP(), registrytest.WithBasicAuth("bob", "dst-pass"))
			pushE2EChart(t, src, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", "from source"))
			resource := e2eHelmResource(src, dst, "charts/demo", domain.PushModeSkip, "1.2.3")
			resource.TargetCredentialsRef = "mirror"
			store := credentials.NewFileStore([]domain.Credential{
				{Name: "mirror", Type: domain.CredentialTypeHelm, Username: "bob", Password: tc.password},
			})
			srcRequests := src.Requests()

			result, err := newE2EHelmTransporter().Sync(t.Context(), resource, domain.SyncOptions{Credentials: store})

			require.NoError(t, err)
			if tc.wantOK {
				require.Empty(t, result.Failed)
				require.Len(t, result.Synced, 1)
				assert.Equal(t, []string{"1.2.3"}, dst.Tags(t, "mirror/demo"))
				return
			}
			require.Len(t, result.Failed, 1)
			assert.ErrorContains(t, result.Failed[0].Error, "check destination")
			assert.Zero(t, dst.Writes())
			assert.Equal(t, srcRequests, src.Requests(), "nothing is downloaded when the destination check fails")
		})
	}
}

func TestE2EHelmExistsWithRejectedCredentialsIsAnError(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t, registrytest.WithPlainHTTP(), registrytest.WithBasicAuth("bob", "dst-pass"))
	pushE2EChart(t, reg, "charts/demo", e2eChartArchive(t, "demo", "1.2.3", ""))
	tr := newE2EHelmTransporter()
	endpoint := domain.Endpoint{Registry: reg.Host, Repository: "charts/demo"}

	exists, err := tr.Exists(t.Context(), endpoint, "1.2.3", &domain.Credential{Username: "bob", Password: "wrong"})
	require.Error(t, err, "rejected credentials must not read as absent")
	assert.False(t, exists)

	valid := reg.Credential("", domain.CredentialTypeHelm)
	exists, err = tr.Exists(t.Context(), endpoint, "1.2.3", &valid)
	require.NoError(t, err)
	assert.True(t, exists)
}
