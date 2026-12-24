package helm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/types"
	"helm.sh/helm/v4/pkg/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	transportregistry "github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

// sourceDigestAnnotation records, on every chart manifest airgapper pushes, the
// digest of the source chart archive it was built from.
//
// The pushed chart cannot be compared with the source directly: the archive is
// repackaged before the push (to apply destination_chart and to normalize its
// top-level directory), so its digest never equals the source's. Re-deriving
// the expected digest would mean downloading every chart on every run, and
// would still break whenever Helm's or Go's archive encoding changes. The
// digest of the source archive is stable, so push_mode update compares it with
// this annotation instead.
const sourceDigestAnnotation = "com.github.fullstacks-gmbh.airgapper.source.digest"

// ChartDigest returns the digest ("sha256:...") of the chart archive that
// version names at a source endpoint: the identity push_mode update compares,
// independent of how the chart is distributed.
//
// For an OCI registry it is the digest of the chart layer, read from the
// manifest without downloading the chart. For an HTTP repository it is the
// digest index.yaml publishes for the version; when the index has none, the
// chart is downloaded and hashed. A version that does not exist yields an
// error wrapping domain.ErrNotFound.
func (t *Transporter) ChartDigest(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential, store domain.CredentialStore) (string, error) {
	if IsOCIRegistry(endpoint.Registry) {
		return t.ociChartDigest(ctx, endpoint, version, creds)
	}

	entries, err := t.legacyChartVersions(ctx, endpoint, creds)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.Version != version {
			continue
		}
		if d, ok := indexDigest(entry.Digest); ok {
			return d.String(), nil
		}
		data, _, err := t.pullLegacyChart(ctx, endpoint, version, creds, store)
		if err != nil {
			return "", err
		}
		return digest.FromBytes(data).String(), nil
	}
	return "", fmt.Errorf("chart %q version %q: %w", endpoint.Repository, version, domain.ErrNotFound)
}

// indexDigest parses the digest index.yaml lists for a chart version. Helm
// writes the bare hex SHA-256 of the archive; a value with an algorithm prefix
// is accepted too. ok is false when the entry has no usable digest.
func indexDigest(value string) (digest.Digest, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if !strings.Contains(value, ":") {
		value = digest.SHA256.String() + ":" + strings.ToLower(value)
	}
	d, err := digest.Parse(value)
	return d, err == nil
}

// ociChartDigest reads the chart layer digest from the manifest of an OCI
// chart.
func (t *Transporter) ociChartDigest(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (string, error) {
	m, err := t.fetchChartManifest(ctx, endpoint, version, creds)
	if err != nil {
		return "", err
	}
	for _, layer := range m.Layers {
		if layer.MediaType == registry.ChartLayerMediaType || layer.MediaType == registry.LegacyChartLayerMediaType {
			return layer.Digest.String(), nil
		}
	}
	return "", fmt.Errorf("chart %s version %q: manifest has no chart layer", endpoint.Repository, version)
}

// recordedSourceDigest returns the source chart digest recorded on the chart
// manifest at an OCI destination (see sourceDigestAnnotation), or "" when the
// manifest carries none because airgapper did not push it or predates the
// annotation.
func (t *Transporter) recordedSourceDigest(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (string, error) {
	m, err := t.fetchChartManifest(ctx, endpoint, version, creds)
	if err != nil {
		return "", err
	}
	return m.Annotations[sourceDigestAnnotation], nil
}

// fetchChartManifest fetches and decodes the OCI manifest of a chart version.
func (t *Transporter) fetchChartManifest(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (*ocispec.Manifest, error) {
	ref, err := ociManifestRef(endpoint, version)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = t.retry.Do(ctx, t.logger, "fetch chart manifest", func() (err error) {
		raw, _, err = transportregistry.FetchManifest(ctx, registrySystemContext(creds, endpoint), ref)
		return err
	})
	if err != nil {
		return nil, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode chart manifest: %w", err)
	}
	return &m, nil
}

// ociManifestRef builds the containers/image reference of a chart version in an
// OCI registry. OCI tags cannot hold "+", so SemVer build metadata uses "_".
func ociManifestRef(endpoint domain.Endpoint, version string) (types.ImageReference, error) {
	refStr := fmt.Sprintf("%s/%s:%s", extractHost(endpoint.Registry), endpoint.Repository, ociTag(version))
	ref, err := parseOCIRef(refStr)
	if err != nil {
		return nil, fmt.Errorf("parse reference %q: %w", refStr, err)
	}
	return ref, nil
}

// sourcePin resolves a source chart version to the digest that pins its
// content: the manifest digest of an OCI chart, read without downloading it,
// or the archive digest of a chart in an HTTP repository (see ChartDigest).
func (t *Transporter) sourcePin(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential, store domain.CredentialStore) (string, error) {
	if IsOCIRegistry(endpoint.Registry) {
		return t.ociManifestDigest(ctx, endpoint, version, creds)
	}
	return t.ChartDigest(ctx, endpoint, version, creds, store)
}

// pullPinnedChart downloads a source chart version once and returns the
// archive with the digest that pins it. An OCI chart is resolved to its
// manifest digest first and pulled by that digest, so a tag that moves
// meanwhile cannot change what is pulled. An HTTP repository has no such
// reference; the pin is the digest of the downloaded archive, which is the
// archive that is then scanned and pushed.
func (t *Transporter) pullPinnedChart(ctx context.Context, source domain.Endpoint, version string, creds *domain.Credential, store domain.CredentialStore) ([]byte, string, error) {
	if !IsOCIRegistry(source.Registry) {
		data, _, err := t.pullLegacyChart(ctx, source, version, creds, store)
		if err != nil {
			return nil, "", err
		}
		return data, digest.FromBytes(data).String(), nil
	}

	pin, err := t.ociManifestDigest(ctx, source, version, creds)
	if err != nil {
		return nil, "", fmt.Errorf("resolve source digest: %w", err)
	}
	data, err := pullOCIChart(ctx, source, pinnedChartRef(source, pin), creds)
	if err != nil {
		return nil, "", err
	}
	return data, pin, nil
}

// ociManifestDigest returns the manifest digest a chart version's tag points
// to in an OCI registry.
func (t *Transporter) ociManifestDigest(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (string, error) {
	ref, err := ociManifestRef(endpoint, version)
	if err != nil {
		return "", err
	}
	var d digest.Digest
	err = t.retry.Do(ctx, t.logger, "resolve chart digest", func() (err error) {
		d, err = transportregistry.ManifestDigest(ctx, registrySystemContext(creds, endpoint), ref)
		return err
	})
	if err != nil {
		return "", err
	}
	return d.String(), nil
}

// pinnedChartRef references the chart manifest with the given digest in an
// OCI registry, in the oci:// form the Helm client pulls.
func pinnedChartRef(endpoint domain.Endpoint, pin string) string {
	return NormalizeOCIRef(endpoint.Registry, endpoint.Repository, "") + "@" + pin
}

// chartArtifact describes a source chart version pinned to pin for a scanner.
func chartArtifact(source domain.Endpoint, version, pin string) domain.ArtifactRef {
	return domain.ArtifactRef{
		Type:       domain.ResourceTypeHelm,
		Registry:   source.Registry,
		Repository: source.Repository,
		Version:    version,
		Digest:     pin,
	}
}
