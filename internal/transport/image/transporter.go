package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/types"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// Transporter handles synchronization of container images between registries.
// It uses the containers/image library (go.podman.io/image/v5) — the same
// library that powers Skopeo/Podman/Buildah — for registry operations.
type Transporter struct {
	logger *slog.Logger
	retry  retry.Policy
}

// WithRetry sets the retry policy for registry calls and returns t.
func (t *Transporter) WithRetry(p retry.Policy) *Transporter {
	t.retry = p
	return t
}

// New creates a new image Transporter with the given logger.
func New(logger *slog.Logger) *Transporter {
	return &Transporter{logger: logger}
}

// Type returns domain.ResourceTypeImage.
func (t *Transporter) Type() domain.ResourceType {
	return domain.ResourceTypeImage
}

// Sync copies container images from source to destination for each version
// listed in the resource. It respects the PushMode and DryRun settings.
func (t *Transporter) Sync(ctx context.Context, resource domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
	logger := opts.Logger
	if logger == nil {
		logger = t.logger
	}

	result := transport.SyncVersions(resource.Versions, func(version string) (domain.VersionResult, []domain.OperationRecord) {
		return t.syncVersion(ctx, resource, version, opts, logger)
	})
	result.Resource = resource

	return result, nil
}

// syncVersion handles the sync logic for a single image version/tag.
func (t *Transporter) syncVersion(ctx context.Context, resource domain.Resource, version string, opts domain.SyncOptions, logger *slog.Logger) (domain.VersionResult, []domain.OperationRecord) {
	srcRefStr := buildRef(resource.Source, version)
	dstRefStr := buildRef(resource.Destination, version)

	logger = logger.With("version", version, "src", srcRefStr, "dst", dstRefStr)

	op := func(operation domain.OperationType, msg string) domain.OperationRecord {
		return domain.OperationRecord{
			ResourceType: domain.ResourceTypeImage,
			Operation:    operation,
			Source:       srcRefStr,
			Destination:  dstRefStr,
			Version:      version,
			Message:      msg,
		}
	}

	srcCred, err := registry.ResolveCredentials(resource.SourceCredentialsRef, resource.Source.Registry, domain.CredentialTypeImage, opts.Credentials)
	if err != nil {
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: fmt.Errorf("resolve source credentials: %w", err)},
			[]domain.OperationRecord{op(domain.OpFail, "resolve source credentials: "+err.Error())}
	}

	dstCred, err := registry.ResolveCredentials(resource.TargetCredentialsRef, resource.Destination.Registry, domain.CredentialTypeImage, opts.Credentials)
	if err != nil {
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: fmt.Errorf("resolve target credentials: %w", err)},
			[]domain.OperationRecord{op(domain.OpFail, "resolve target credentials: "+err.Error())}
	}

	// One HEAD request tells whether the tag exists and, for push_mode update,
	// what it currently holds.
	dstDigest, err := t.ResolveDigest(ctx, resource.Destination, version, dstCred)
	exists := err == nil
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		checkErr := fmt.Errorf("check destination: %w", err)
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: checkErr, Message: checkErr.Error()},
			[]domain.OperationRecord{op(domain.OpFail, checkErr.Error())}
	}

	// pin resolves the source tag to its manifest digest, once. Everything
	// after it, the comparison, the scan and the copy, works on that digest,
	// so a tag that moves meanwhile cannot change what is scanned or copied.
	var srcDigest string
	pin := func() (string, error) {
		if srcDigest == "" {
			d, err := t.ResolveDigest(ctx, resource.Source, version, srcCred)
			if err != nil {
				return "", fmt.Errorf("resolve source digest: %w", err)
			}
			srcDigest = d
		}
		return srcDigest, nil
	}

	action, err := transport.Plan(resource.PushMode, exists, func() (bool, error) {
		src, err := pin()
		if err != nil {
			return false, err
		}
		return t.contentMatches(ctx, resource, src, dstDigest, srcCred, dstCred, logger)
	})
	if err != nil {
		cmpErr := fmt.Errorf("compare with source: %w", err)
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: cmpErr, Message: cmpErr.Error()},
			[]domain.OperationRecord{op(domain.OpFail, cmpErr.Error())}
	}

	// Only a version that will be written is scanned, and the scan sees the
	// digest the copy below reads. A dry run without a scanner decides from
	// the destination alone.
	if action.Writes() && (!opts.DryRun || opts.Scan != nil) {
		if err := t.vet(ctx, resource, version, pin, opts); err != nil {
			return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()},
				[]domain.OperationRecord{op(domain.OpFail, err.Error())}
		}
		logger = logger.With("digest", srcDigest)
	}
	if vr, ops, done := transport.Settle(action, opts.DryRun, version, logger, op); done {
		return vr, ops
	}

	// Copy by digest, then tag the copy at the destination.
	pinned := pinnedRef(resource.Source, srcDigest)
	pinnedSrc, err := registry.ParseRef(pinned)
	if err != nil {
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err},
			[]domain.OperationRecord{op(domain.OpFail, err.Error())}
	}
	tagSrc, err := registry.ParseRef(srcRefStr)
	if err != nil {
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err},
			[]domain.OperationRecord{op(domain.OpFail, err.Error())}
	}
	srcRef := copySource(tagSrc, pinnedSrc, digest.Digest(srcDigest), resource.PolicyPath)
	dstRef, err := registry.ParseRef(dstRefStr)
	if err != nil {
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err},
			[]domain.OperationRecord{op(domain.OpFail, err.Error())}
	}

	logger.Info("copying image", "platforms", platformNames(resource.Platforms))
	err = t.retry.Do(ctx, logger, "copy image", func() error {
		opts := copyOptions(resource.Platforms)
		opts.SourceCtx = registry.SystemContext(srcCred, resource.Source.Insecure, resource.Source.CACertPath)
		opts.DestinationCtx = registry.SystemContext(dstCred, resource.Destination.Insecure, resource.Destination.CACertPath)
		return copyImage(ctx, dstRef, srcRef, resource.PolicyPath, opts)
	})
	if err != nil {
		logger.Error("failed to copy image", "error", err)
		return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err},
			[]domain.OperationRecord{op(domain.OpPull, "pull from source"), op(domain.OpFail, "copy failed: "+err.Error())}
	}

	logger.Info("image copied successfully")

	vr, written := transport.Written(action, version, "copied", op)
	return vr, []domain.OperationRecord{op(domain.OpPull, "pulled "+pinned), written}
}

// vet pins a version that is about to be written and runs the scan hook on
// it, if one is set.
func (t *Transporter) vet(ctx context.Context, resource domain.Resource, version string, pin func() (string, error), opts domain.SyncOptions) error {
	d, err := pin()
	if err != nil {
		return err
	}
	artifact, err := scanArtifact(resource.Source, version, d)
	if err != nil {
		return err
	}
	return opts.ScanArtifact(ctx, artifact)
}

// scanArtifact describes the source image at digest for a scanner. The
// registry and repository are normalized as Docker does, so "ubuntu" becomes
// docker.io and library/ubuntu: a scanner template like
// "{registry}/{repository}:{tag}" then yields a reference every tool accepts.
func scanArtifact(source domain.Endpoint, version, digest string) (domain.ArtifactRef, error) {
	named, err := reference.ParseNormalizedNamed(source.String())
	if err != nil {
		return domain.ArtifactRef{}, fmt.Errorf("parse source %q: %w", source.String(), err)
	}
	return domain.ArtifactRef{
		Type:       domain.ResourceTypeImage,
		Registry:   reference.Domain(named),
		Repository: reference.Path(named),
		Version:    version,
		Digest:     digest,
	}, nil
}

// pinnedRef references the manifest with the given digest in the endpoint's
// repository.
func pinnedRef(ep domain.Endpoint, digest string) string {
	return ep.String() + "@" + digest
}

// copyOptions selects which instances of a multi-platform index are copied.
// No platforms copies the whole index. Otherwise only matching instances are
// copied and the destination index is reduced to them, so it never references
// manifests that were not pushed. A requested platform missing from the index
// fails the copy.
func copyOptions(platforms []domain.Platform) *copy.Options {
	opts := &copy.Options{ImageListSelection: copy.CopyAllImages, ReportWriter: io.Discard}
	if len(platforms) == 0 {
		return opts
	}
	opts.ImageListSelection = copy.CopySpecificImages
	opts.SparseManifestListAction = copy.StripSparseManifestList
	for _, p := range platforms {
		opts.InstancePlatforms = append(opts.InstancePlatforms, copy.InstancePlatformFilter{OS: p.OS, Architecture: p.Architecture})
	}
	return opts
}

// platformNames renders the selected platforms for logging; "all" when unset.
func platformNames(platforms []domain.Platform) []string {
	if len(platforms) == 0 {
		return []string{"all"}
	}
	names := make([]string, 0, len(platforms))
	for _, p := range platforms {
		names = append(names, p.String())
	}
	return names
}

// copyImage owns the policy context for exactly one copy, including cleanup on
// failure. Cleanup errors are joined so neither failure is discarded.
func copyImage(ctx context.Context, dst, src types.ImageReference, policyPath string, opts *copy.Options) (err error) {
	policyCtx, err := registry.PolicyContext(policyPath)
	if err != nil {
		return err
	}
	defer func() {
		if destroyErr := policyCtx.Destroy(); destroyErr != nil {
			err = errors.Join(err, fmt.Errorf("destroy image policy context: %w", destroyErr))
		}
	}()
	if _, err = copy.Image(ctx, policyCtx, dst, src, opts); err != nil {
		return fmt.Errorf("copy image: %w", err)
	}
	return nil
}

// ResolveDigest returns the manifest digest ("sha256:...") that the tag
// version currently points to at endpoint. For a multi-platform image it is the
// digest of the index. It is the identity push_mode update compares, and it
// pins a mutable tag to immutable content. A tag that does not exist yields an
// error wrapping domain.ErrNotFound; any other failure is returned as it is.
func (t *Transporter) ResolveDigest(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (string, error) {
	refStr := buildRef(endpoint, version)
	ref, err := registry.ParseRef(refStr)
	if err != nil {
		return "", fmt.Errorf("parse reference %q: %w", refStr, err)
	}

	var d digest.Digest
	err = t.retry.Do(ctx, t.logger, "resolve digest", func() (err error) {
		d, err = registry.ManifestDigest(ctx, registry.SystemContext(creds, endpoint.Insecure, endpoint.CACertPath), ref)
		return err
	})
	if err != nil {
		return "", err
	}
	return d.String(), nil
}

// Exists checks whether a specific image tag exists at the given endpoint. An
// absent tag yields (false, nil); a credential or rate-limit failure is
// returned so the caller can report it. See registry.ManifestExists.
func (t *Transporter) Exists(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (bool, error) {
	refStr := buildRef(endpoint, version)
	ref, err := registry.ParseRef(refStr)
	if err != nil {
		return false, fmt.Errorf("parse reference %q: %w", refStr, err)
	}

	var exists bool
	err = t.retry.Do(ctx, t.logger, "check manifest", func() (err error) {
		exists, err = registry.ManifestExists(ctx, registry.SystemContext(creds, endpoint.Insecure, endpoint.CACertPath), ref, t.logger)
		return err
	})
	return exists, err
}

// ListVersions returns all tags available at the given endpoint.
func (t *Transporter) ListVersions(ctx context.Context, endpoint domain.Endpoint, creds *domain.Credential) ([]string, error) {
	repo := endpoint.String()
	ref, err := registry.ParseRef(repo)
	if err != nil {
		return nil, fmt.Errorf("parse repo %q: %w", repo, err)
	}

	sys := registry.SystemContext(creds, endpoint.Insecure, endpoint.CACertPath)
	var tags []string
	err = t.retry.Do(ctx, t.logger, "list tags", func() (err error) {
		tags, err = docker.GetRepositoryTags(ctx, sys, ref)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list tags for %q: %w", repo, err)
	}
	return tags, nil
}

// buildRef constructs a full image reference string from an endpoint and version.
// The format is "registry/repository:version".
func buildRef(ep domain.Endpoint, version string) string {
	base := ep.String()
	return base + ":" + version
}
