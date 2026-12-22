package image

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/manifest"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

// contentMatches reports whether the destination tag, whose manifest digest is
// dstDigest, already holds what copying the source manifest srcDigest would
// write.
//
// Equal top-level digests always match. Without a platform filter the copy
// preserves the source manifest, so different digests mean different content.
// With a filter the copy strips the index down to the selected platforms, so
// the destination index never has the source digest. The images themselves
// are copied unchanged, though, so the comparison falls back to the instance
// manifests: those the copy selects at the source against all those the
// destination index lists.
func (t *Transporter) contentMatches(ctx context.Context, resource domain.Resource, srcDigest, dstDigest string, srcCred, dstCred *domain.Credential, logger *slog.Logger) (bool, error) {
	logger.Debug("comparing manifest digests", "src_digest", srcDigest, "dst_digest", dstDigest)
	if srcDigest == dstDigest {
		return true, nil
	}
	if len(resource.Platforms) == 0 {
		return false, nil
	}

	src, err := t.instanceDigests(ctx, resource.Source, pinnedRef(resource.Source, srcDigest), srcCred, resource.Platforms)
	if err != nil {
		return false, fmt.Errorf("read source manifest: %w", err)
	}
	dst, err := t.instanceDigests(ctx, resource.Destination, pinnedRef(resource.Destination, dstDigest), dstCred, nil)
	if err != nil {
		return false, fmt.Errorf("read destination manifest: %w", err)
	}
	logger.Debug("comparing platform manifests", "src_instances", src, "dst_instances", dst)
	return slices.Equal(src, dst), nil
}

// instanceDigests fetches the manifest refStr names at endpoint and returns
// the image manifests it stands for; see selectInstances.
func (t *Transporter) instanceDigests(ctx context.Context, endpoint domain.Endpoint, refStr string, creds *domain.Credential, platforms []domain.Platform) ([]digest.Digest, error) {
	ref, err := registry.ParseRef(refStr)
	if err != nil {
		return nil, fmt.Errorf("parse reference %q: %w", refStr, err)
	}

	var (
		raw      []byte
		mimeType string
	)
	err = t.retry.Do(ctx, t.logger, "fetch manifest", func() (err error) {
		raw, mimeType, err = registry.FetchManifest(ctx, registry.SystemContext(creds, endpoint.Insecure, endpoint.CACertPath), ref)
		return err
	})
	if err != nil {
		return nil, err
	}
	return selectInstances(raw, mimeType, platforms)
}

// selectInstances returns, sorted, the digests of the image manifests a
// manifest stands for: the manifest itself when it describes a single image,
// else the entries of the index that match platforms (every entry when
// platforms is empty). Matching follows copy.InstancePlatformFilter: the OS
// and architecture must be equal, any variant matches. A platform without a
// match is an error, as it is for the copy.
func selectInstances(raw []byte, mimeType string, platforms []domain.Platform) ([]digest.Digest, error) {
	if mimeType == "" {
		mimeType = manifest.GuessMIMEType(raw)
	}
	if !manifest.MIMETypeIsMultiImage(mimeType) {
		d, err := manifest.Digest(raw)
		if err != nil {
			return nil, fmt.Errorf("digest manifest: %w", err)
		}
		return []digest.Digest{d}, nil
	}

	list, err := manifest.ListFromBlob(raw, mimeType)
	if err != nil {
		return nil, fmt.Errorf("parse image index: %w", err)
	}
	matched := make(map[domain.Platform]bool, len(platforms))
	var selected []digest.Digest
	for _, instance := range list.Instances() {
		if len(platforms) == 0 {
			selected = append(selected, instance)
			continue
		}
		details, err := list.Instance(instance)
		if err != nil {
			return nil, fmt.Errorf("read index entry %s: %w", instance, err)
		}
		var platform domain.Platform
		if p := details.ReadOnly.Platform; p != nil {
			platform = domain.Platform{OS: p.OS, Architecture: p.Architecture}
		}
		if slices.Contains(platforms, platform) {
			matched[platform] = true
			selected = append(selected, instance)
		}
	}
	for _, p := range platforms {
		if !matched[p] {
			return nil, fmt.Errorf("no instances found for platform %s", p)
		}
	}

	slices.Sort(selected)
	return slices.Compact(selected), nil
}
