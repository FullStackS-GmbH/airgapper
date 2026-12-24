package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/types"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// ManifestDigest returns the digest of the manifest ref points to, as the
// registry reports it for a HEAD request. It resolves a tag to the immutable
// identity of its current content.
//
// The Docker-Content-Digest header is optional in the OCI distribution spec.
// When a HEAD request succeeds without a usable one, the manifest is fetched
// and its digest computed instead.
//
// A manifest that is genuinely absent (HTTP 404) yields an error wrapping
// domain.ErrNotFound. Every other failure — rejected credentials, rate
// limiting, a 5xx, a network error — is returned as it is, so callers never
// mistake an unreachable registry for a missing tag.
func ManifestDigest(ctx context.Context, sys *types.SystemContext, ref types.ImageReference) (digest.Digest, error) {
	d, err := docker.GetDigest(ctx, sys, ref)
	switch {
	case err == nil:
		return d, nil
	case isNotFound(err):
		return "", fmt.Errorf("manifest %s: %w", ref.StringWithinTransport(), domain.ErrNotFound)
	case !isMissingDigest(err):
		return "", err
	}

	raw, _, err := FetchManifest(ctx, sys, ref)
	if err != nil {
		return "", err
	}
	d, err = manifest.Digest(raw)
	if err != nil {
		return "", fmt.Errorf("digest manifest %s: %w", ref.StringWithinTransport(), err)
	}
	return d, nil
}

// isMissingDigest reports whether err is docker.GetDigest failing to parse the
// Docker-Content-Digest header of a successful HEAD response: the header was
// absent or malformed.
func isMissingDigest(err error) bool {
	return errors.Is(err, digest.ErrDigestInvalidFormat) ||
		errors.Is(err, digest.ErrDigestInvalidLength) ||
		errors.Is(err, digest.ErrDigestUnsupported)
}

// ManifestExists reports whether a manifest is present at ref.
//
// A tag that is genuinely absent (HTTP 404) yields (false, nil), so the caller
// proceeds to copy it. Every other failure — rejected credentials, rate
// limiting, a 5xx, a network error — yields (false, err): reporting those as
// "not present" would let push_mode=skip overwrite a tag that does exist.
func ManifestExists(ctx context.Context, sys *types.SystemContext, ref types.ImageReference, logger *slog.Logger) (bool, error) {
	_, err := ManifestDigest(ctx, sys, ref)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return false, err
	}
	if logger != nil {
		logger.Debug("manifest not found at destination",
			slog.String("ref", ref.StringWithinTransport()),
		)
	}
	return false, nil
}

// FetchManifest returns the manifest ref points to and its MIME type. Callers
// that only need to know whether a manifest exists, or its digest, should use
// the cheaper ManifestDigest.
func FetchManifest(ctx context.Context, sys *types.SystemContext, ref types.ImageReference) (manifest []byte, mimeType string, err error) {
	src, err := ref.NewImageSource(ctx, sys)
	if err != nil {
		return nil, "", fmt.Errorf("open %s: %w", ref.StringWithinTransport(), err)
	}
	defer func() {
		if closeErr := src.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", ref.StringWithinTransport(), closeErr))
		}
	}()
	manifest, mimeType, err = src.GetManifest(ctx, nil)
	if err != nil {
		return nil, "", fmt.Errorf("read manifest %s: %w", ref.StringWithinTransport(), err)
	}
	return manifest, mimeType, nil
}

// isNotFound reports whether err is a registry HTTP 404. A HEAD response has no
// body, so the library returns an unexported error type for it; the only handle
// is the "StatusCode: 404" text it puts in the message.
func isNotFound(err error) bool {
	var status docker.UnexpectedHTTPStatusError
	if errors.As(err, &status) {
		return status.StatusCode == http.StatusNotFound
	}
	return strings.Contains(err.Error(), "StatusCode: 404")
}
