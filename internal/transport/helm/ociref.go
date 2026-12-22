package helm

import (
	"errors"
	"fmt"
	"strings"

	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/types"
)

// parseOCIRef parses "host[:port]/path[:tag]" into a containers/image docker
// reference whose registry is exactly the leading host.
//
// Helm OCI references always name their registry, so Docker's short-name
// normalization does not apply: ParseNormalizedNamed would turn a single-label
// host such as "nexus" or "harbor" into a Docker Hub namespace
// ("docker.io/nexus/..."), sending the destination check and its credentials
// to Docker Hub while the push goes to the configured host. A missing tag
// becomes "latest", which tag listing ignores.
func parseOCIRef(s string) (types.ImageReference, error) {
	parsed, err := reference.Parse(s)
	if err != nil {
		return nil, err
	}
	named, ok := parsed.(reference.Named)
	if !ok {
		return nil, errors.New("no repository name")
	}
	host, _, _ := strings.Cut(s, "/")
	if reference.Domain(named) != host {
		return nil, fmt.Errorf("%q is not a valid registry host", host)
	}
	return docker.NewReference(reference.TagNameOnly(named))
}
