package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// The first path segment is a registry host by Docker's rules: it has a dot
// or a port, is "localhost", or has uppercase letters. localhost/app used to
// be read as a Docker Hub image, so a credential named docker.io was offered
// to (and sent to) the registry on localhost.
func TestParseImageEndpoint(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		ref  string
		want domain.Endpoint
	}{
		{"ubuntu", domain.Endpoint{Repository: "ubuntu"}},
		{"library/ubuntu", domain.Endpoint{Repository: "library/ubuntu"}},
		{"bitnami/nginx", domain.Endpoint{Repository: "bitnami/nginx"}},
		{"ghcr.io/org/app", domain.Endpoint{Registry: "ghcr.io", Repository: "org/app"}},
		{"registry:5000/app", domain.Endpoint{Registry: "registry:5000", Repository: "app"}},
		{"localhost/app", domain.Endpoint{Registry: "localhost", Repository: "app"}},
		{"localhost:5000/team/app", domain.Endpoint{Registry: "localhost:5000", Repository: "team/app"}},
		{"Registry/app", domain.Endpoint{Registry: "Registry", Repository: "app"}},
		{"  ghcr.io/org/app  ", domain.Endpoint{Registry: "ghcr.io", Repository: "org/app"}},
		{"", domain.Endpoint{}},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, parseImageEndpoint(tc.ref))
		})
	}
}
