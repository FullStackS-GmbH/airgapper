package helm

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/types"
	"helm.sh/helm/v4/pkg/registry"
	orasretry "oras.land/oras-go/v2/registry/remote/retry"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport"
	transportregistry "github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// Transporter handles synchronization of Helm charts between registries. It
// supports both OCI-compliant registries (using the Helm registry client) and
// legacy HTTP chart repositories.
type Transporter struct {
	logger *slog.Logger
	retry  retry.Policy
}

// WithRetry sets the retry policy for registry and repository calls and
// returns t. OCI pulls and pushes use the default ORAS HTTP retry policy;
// this policy covers lookups and legacy HTTP repositories.
func (t *Transporter) WithRetry(p retry.Policy) *Transporter {
	t.retry = p
	return t
}

// New creates a new Helm chart Transporter with the given logger.
func New(logger *slog.Logger) *Transporter {
	return &Transporter{logger: logger}
}

// Type returns domain.ResourceTypeHelm.
func (t *Transporter) Type() domain.ResourceType {
	return domain.ResourceTypeHelm
}

// Sync copies Helm charts from source to destination for each version listed
// in the resource. It respects the PushMode and DryRun settings.
func (t *Transporter) Sync(ctx context.Context, resource domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
	logger := opts.Logger
	if logger == nil {
		logger = t.logger
	}

	// Each version derives its destination from the configured one, since the
	// chart name can differ between versions. The result reports the
	// destination repository the last pulled chart resolved to.
	reported := resource
	result := transport.SyncVersions(resource.Versions, func(version string) (domain.VersionResult, []domain.OperationRecord) {
		vr, ops, repository := t.syncVersion(ctx, resource, version, opts, logger)
		if repository != "" {
			reported.Destination.Repository = repository
		}
		return vr, ops
	})
	result.Resource = reported

	return result, nil
}

// syncVersion handles the sync logic for a single chart version. Besides the
// outcome it returns the destination repository the pulled chart resolved to,
// or "" when the chart was not pulled.
func (t *Transporter) syncVersion(ctx context.Context, resource domain.Resource, version string, opts domain.SyncOptions, logger *slog.Logger) (domain.VersionResult, []domain.OperationRecord, string) {
	destination := resource.Destination
	destination.Repository = destinationChartRepository(resource.Destination.Repository, resource.Source.Repository, resource.DestinationChart)

	srcRef := chartRef(resource.Source, version)
	dstRef := NormalizeOCIRef(destination.Registry, destination.Repository, version)

	logger = logger.With("version", version, "src", srcRef)

	op := func(operation domain.OperationType, msg string) domain.OperationRecord {
		return domain.OperationRecord{
			ResourceType: domain.ResourceTypeHelm,
			Operation:    operation,
			Source:       srcRef,
			Destination:  dstRef,
			Version:      version,
			Message:      msg,
		}
	}
	// failed reports err after the operations already done.
	failed := func(err error, done ...domain.OperationRecord) (domain.VersionResult, []domain.OperationRecord, string) {
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()},
			append(done, op(domain.OpFail, err.Error())), ""
	}

	// Resolve credentials.
	srcCred, err := transportregistry.ResolveCredentials(resource.SourceCredentialsRef, resource.Source.Registry, domain.CredentialTypeHelm, opts.Credentials)
	if err != nil {
		return failed(fmt.Errorf("resolve source credentials: %w", err))
	}

	dstCred, err := transportregistry.ResolveCredentials(resource.TargetCredentialsRef, resource.Destination.Registry, domain.CredentialTypeHelm, opts.Credentials)
	if err != nil {
		return failed(fmt.Errorf("resolve target credentials: %w", err))
	}

	// sourceDigest resolves the digest of the source chart archive, at most
	// once per version and only when push_mode update needs it.
	var srcDigest string
	sourceDigest := func() (string, error) {
		if srcDigest != "" {
			return srcDigest, nil
		}
		d, err := t.ChartDigest(ctx, resource.Source, version, srcCred, opts.Credentials)
		if err != nil {
			return "", fmt.Errorf("resolve source digest: %w", err)
		}
		srcDigest = d
		return d, nil
	}

	// decide checks the destination and plans what to do with the version
	// there.
	decide := func(dest domain.Endpoint) (transport.Action, error) {
		// Helm destinations are OCI registries. Force OCI handling for private
		// registry hostnames that are not part of the source auto-detection list.
		if !IsOCIRegistry(dest.Registry) {
			dest.Registry = "oci://" + dest.Registry
		}
		exists, err := t.Exists(ctx, dest, version, dstCred)
		if err != nil {
			return transport.ActionSkip, fmt.Errorf("check destination: %w", err)
		}
		action, err := transport.Plan(resource.PushMode, exists, func() (bool, error) {
			want, err := sourceDigest()
			if err != nil {
				return false, err
			}
			have, err := t.recordedSourceDigest(ctx, dest, version, dstCred)
			if err != nil {
				return false, fmt.Errorf("read destination manifest: %w", err)
			}
			logger.Debug("comparing chart digests", "src_digest", want, "dst_recorded_digest", have)
			return have == want, nil
		})
		if err != nil {
			return action, fmt.Errorf("compare with source: %w", err)
		}
		return action, nil
	}

	// Decide before downloading, using the destination name known from the
	// configuration, so repeat runs and dry runs do not fetch every chart.
	action, err := decide(destination)
	if err != nil {
		return failed(err)
	}
	if !action.Writes() || opts.DryRun {
		// A dry run decides from the destination alone. With a scanner it
		// also scans what it would write, without downloading an OCI chart.
		if action.Writes() && opts.Scan != nil {
			pin, err := t.sourcePin(ctx, resource.Source, version, srcCred, opts.Credentials)
			if err != nil {
				return failed(fmt.Errorf("resolve source digest: %w", err))
			}
			if err := opts.ScanArtifact(ctx, chartArtifact(resource.Source, version, pin)); err != nil {
				return failed(err)
			}
		}
		vr, ops, _ := transport.Settle(action, opts.DryRun, version, logger, op)
		return vr, ops, ""
	}

	// Pull the chart pinned to a digest; the scan and the push below both use
	// exactly this content.
	logger.Info("pulling chart from source")
	chartData, pin, err := t.pullPinnedChart(ctx, resource.Source, version, srcCred, opts.Credentials)
	if err != nil {
		logger.Error("failed to pull chart", "error", err)
		return failed(fmt.Errorf("pull chart: %w", err))
	}
	pulled := op(domain.OpPull, "pulled from source at "+pin)
	// Record what was actually pulled, so the next update run compares against
	// the content that landed at the destination.
	pulledDigest := digest.FromBytes(chartData)

	chartData, targetChart, err := prepareChartArchive(chartData, resource.DestinationChart)
	if err != nil {
		logger.Error("failed to prepare chart", "error", err)
		return failed(fmt.Errorf("prepare chart: %w", err), pulled)
	}

	checkedRef := dstRef
	destination.Repository = destinationChartRepository(resource.Destination.Repository, resource.Source.Repository, targetChart)
	dstRef = NormalizeOCIRef(destination.Registry, destination.Repository, version)
	pulled.Destination = dstRef
	logger = logger.With("dst", dstRef, "chart_name", targetChart, "digest", pin)

	// The chart's own name can differ from the one assumed above; check again
	// only when the destination actually changed.
	if dstRef != checkedRef {
		if action, err = decide(destination); err != nil {
			vr, ops, _ := failed(err, pulled)
			return vr, ops, destination.Repository
		}
		if !action.Writes() {
			vr, ops, _ := transport.Settle(action, false, version, logger, op)
			return vr, append([]domain.OperationRecord{pulled}, ops...), destination.Repository
		}
	}

	if err := opts.ScanArtifact(ctx, chartArtifact(resource.Source, version, pin)); err != nil {
		vr, ops, _ := failed(err, pulled)
		return vr, ops, destination.Repository
	}

	// Include the OCI media type in the manifest body and push the final tag
	// directly, avoiding Helm's digest-upload/GET/tag compatibility failure.
	logger.Info("pushing chart to destination")
	err = pushChart(ctx, chartData, destination, version, dstCred, pulledDigest)
	if err != nil {
		logger.Error("failed to push chart", "error", err)
		vr, ops, _ := failed(fmt.Errorf("push chart: %w", err), pulled)
		return vr, ops, destination.Repository
	}

	logger.Info("chart synced successfully")

	vr, written := transport.Written(action, version, "copied", op)
	return vr, []domain.OperationRecord{pulled, written}, destination.Repository
}

// PullChartBytes pulls a Helm chart and returns its raw tarball bytes.
// It supports both OCI and legacy HTTP chart repositories.
func (t *Transporter) PullChartBytes(ctx context.Context, resource domain.Resource, version string, credStore domain.CredentialStore) ([]byte, error) {
	srcCred, err := transportregistry.ResolveCredentials(resource.SourceCredentialsRef, resource.Source.Registry, domain.CredentialTypeHelm, credStore)
	if err != nil {
		return nil, fmt.Errorf("resolve source credentials: %w", err)
	}

	data, _, err := t.pullSourceChart(ctx, resource.Source, version, srcCred, credStore)
	return data, err
}

func (t *Transporter) pullSourceChart(ctx context.Context, source domain.Endpoint, version string, cred *domain.Credential, store domain.CredentialStore) ([]byte, string, error) {
	if !IsOCIRegistry(source.Registry) {
		return t.pullLegacyChart(ctx, source, version, cred, store)
	}

	ref := chartRef(source, version)
	data, err := pullOCIChart(ctx, source, ref, cred)
	return data, ref, err
}

func pullOCIChart(ctx context.Context, source domain.Endpoint, ref string, cred *domain.Credential) ([]byte, error) {
	host, err := registry.GetRegistryHost(ref)
	if err != nil {
		return nil, fmt.Errorf("resolve OCI chart registry: %w", err)
	}
	// The credential stays in memory, scoped to the chart's registry host:
	// no Helm Login, which would write it to the user's Helm registry config.
	client, err := newRegistryClient(ctx, source, host, cred)
	if err != nil {
		return nil, fmt.Errorf("create registry client: %w", err)
	}

	result, err := client.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("pull OCI chart: %w", err)
	}
	return result.Chart.Data, nil
}

// Exists checks whether a specific chart version exists at the given endpoint.
// For OCI registries it looks up the manifest; for legacy repositories it
// fetches index.yaml and searches for the chart version.
func (t *Transporter) Exists(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (bool, error) {
	if !IsOCIRegistry(endpoint.Registry) {
		return t.legacyChartExists(ctx, endpoint, version, creds)
	}

	ref, err := ociManifestRef(endpoint, version)
	if err != nil {
		return false, err
	}

	var exists bool
	err = t.retry.Do(ctx, t.logger, "check manifest", func() (err error) {
		exists, err = transportregistry.ManifestExists(ctx, registrySystemContext(creds, endpoint), ref, t.logger)
		return err
	})
	return exists, err
}

// ListVersions returns all available versions for a chart at the given
// endpoint. For OCI registries, it lists tags using crane. For legacy
// repositories, it parses index.yaml.
func (t *Transporter) ListVersions(ctx context.Context, endpoint domain.Endpoint, creds *domain.Credential) ([]string, error) {
	if !IsOCIRegistry(endpoint.Registry) {
		return t.listLegacyVersions(ctx, endpoint, creds)
	}

	repo := fmt.Sprintf("%s/%s", extractHost(endpoint.Registry), endpoint.Repository)
	ref, err := parseOCIRef(repo)
	if err != nil {
		return nil, fmt.Errorf("parse repo %q: %w", repo, err)
	}

	sys := registrySystemContext(creds, endpoint)
	var tags []string
	err = t.retry.Do(ctx, t.logger, "list tags", func() (err error) {
		tags, err = docker.GetRepositoryTags(ctx, sys, ref)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list tags for %q: %w", repo, err)
	}

	for i := range tags {
		tags[i] = strings.ReplaceAll(tags[i], "_", "+")
	}

	return tags, nil
}

// registrySystemContext builds the containers/image context for lookups against
// an OCI endpoint. Local and http:// registries are plain HTTP, as in
// newRegistryClient, so lookups must not insist on TLS for them.
func registrySystemContext(creds *domain.Credential, endpoint domain.Endpoint) *types.SystemContext {
	return transportregistry.SystemContext(creds, endpoint.Insecure || needsPlainHTTP(endpoint.Registry), endpoint.CACertPath)
}

// newRegistryClient builds a Helm registry client for the OCI registry host
// of endpoint. cred (nil for anonymous) is used for host only and never
// stored, see inMemoryAuthOptions. All of its requests follow ctx, see
// ctxTransport.
func newRegistryClient(ctx context.Context, endpoint domain.Endpoint, host string, cred *domain.Credential) (*registry.Client, error) {
	base, err := ociTransport(endpoint)
	if err != nil {
		return nil, fmt.Errorf("configure registry client CA cert: %w", err)
	}

	httpClient := &http.Client{Transport: ctxTransport{base: orasretry.NewTransport(base), ctx: ctx}}
	opts := []registry.ClientOption{
		registry.ClientOptWriter(io.Discard),
		registry.ClientOptHTTPClient(httpClient),
	}
	opts = append(opts, inMemoryAuthOptions(httpClient, host, cred)...)
	if usePlainHTTP(ctx, endpoint, host, base) {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}
	return registry.NewClient(opts...)
}

func chartRef(endpoint domain.Endpoint, version string) string {
	if IsOCIRegistry(endpoint.Registry) {
		return NormalizeOCIRef(endpoint.Registry, endpoint.Repository, version)
	}

	base := legacyRepoBaseURL(endpoint.Registry)
	if version == "" {
		return fmt.Sprintf("%s/%s", base, endpoint.Repository)
	}
	return fmt.Sprintf("%s/%s:%s", base, endpoint.Repository, version)
}

func destinationChartRepository(destinationRepo, sourceChart, destinationChart string) string {
	repo := strings.Trim(destinationRepo, "/")
	name := strings.Trim(destinationChart, "/")
	if name == "" {
		name = chartName(sourceChart)
	}
	if name == "" {
		return repo
	}
	if repo == "" {
		return name
	}
	if chartName(repo) == name {
		return repo
	}
	return repo + "/" + name
}

func chartName(repository string) string {
	repository = strings.Trim(repository, "/")
	if repository == "" {
		return ""
	}
	if idx := strings.LastIndex(repository, "/"); idx != -1 {
		return repository[idx+1:]
	}
	return repository
}

func ociTag(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

// extractHost removes the "oci://", "http://" and "https://" prefixes and any
// trailing slashes from a registry string, returning the hostname, optional
// port and optional path. Unlike hostOf it keeps the port, since it feeds
// registry references. A scheme left in place would make the reference
// unparsable ("oci://http://host" for an http:// destination).
func extractHost(registry string) string {
	return stripRegistryScheme(registry)
}
