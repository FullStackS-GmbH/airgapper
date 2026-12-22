package image

import (
	"context"
	"errors"
	"fmt"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/types"
)

// copySource returns the reference a copy of the pinned source reads.
//
// Without a signature policy that is the digest reference itself, so the copy
// succeeds with the scanned content even if the tag has moved since.
//
// With a policy, the identity a signature must match is taken from the source
// reference. A digest reference would weaken it: the default
// matchRepoDigestOrExact identity accepts any signature for the repository
// once the image is named by digest, so a registry could serve an older signed
// image for the tag, and matchExact would never match. The copy then reads the
// tag, as without pinning, through a reference that refuses to open unless the
// tag still serves the pinned manifest; see pinnedTag.
func copySource(tag, pinned types.ImageReference, pin digest.Digest, policyPath string) types.ImageReference {
	if policyPath == "" {
		return pinned
	}
	return pinnedTag{ImageReference: tag, pin: pin}
}

// errTagMoved reports that a tag no longer serves the manifest it was pinned
// to when the version was scanned.
var errTagMoved = errors.New("tag moved at the source after it was scanned; refusing to copy unscanned content")

// pinnedTag is a tag reference whose image source only opens while the tag
// serves the pinned manifest. The docker image source fetches the tag's
// manifest once and serves every later read from that copy, so everything the
// copy reads derives from the verified manifest, while the source still
// identifies itself by the tag for signature verification.
type pinnedTag struct {
	types.ImageReference
	pin digest.Digest
}

// NewImageSource opens the tag and checks the manifest it serves against the
// pin. The source returned is the transport's own, so no capability of it is
// hidden from the copy.
func (r pinnedTag) NewImageSource(ctx context.Context, sys *types.SystemContext) (types.ImageSource, error) {
	src, err := r.ImageReference.NewImageSource(ctx, sys)
	if err != nil {
		return nil, err
	}
	raw, _, err := src.GetManifest(ctx, nil)
	if err == nil {
		var matches bool
		if matches, err = manifest.MatchesDigest(raw, r.pin); err == nil && !matches {
			err = fmt.Errorf("%s: %w", r.StringWithinTransport(), errTagMoved)
		}
	}
	if err != nil {
		return nil, errors.Join(err, src.Close())
	}
	return src, nil
}
