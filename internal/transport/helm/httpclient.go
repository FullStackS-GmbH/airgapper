package helm

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// ociTransport returns the HTTP transport for requests to an OCI registry
// endpoint. Insecure takes precedence over a CA directory, as for image
// resources. Every choice keeps the proxy settings from the environment.
func ociTransport(endpoint domain.Endpoint) (http.RoundTripper, error) {
	switch {
	case endpoint.Insecure:
		return insecureHTTPClient.Transport, nil
	case endpoint.CACertPath != "":
		client, err := caCertHTTPClient(endpoint.CACertPath)
		if err != nil {
			return nil, err
		}
		return client.Transport, nil
	default:
		return http.DefaultTransport, nil
	}
}

// usePlainHTTP reports whether the OCI registry at host must be reached over
// plain HTTP. Explicit http:// registries and local hosts always are. An
// endpoint marked insecure is probed like containers/image does for image
// resources and for the destination check: HTTPS first, and plain HTTP only
// when HTTPS fails and the registry answers /v2/ over HTTP. Otherwise an
// insecure plain-HTTP registry would pass the existence check and then fail
// the pull or push with "server gave HTTP response to HTTPS client".
func usePlainHTTP(ctx context.Context, endpoint domain.Endpoint, host string, rt http.RoundTripper) bool {
	if needsPlainHTTP(endpoint.Registry) {
		return true
	}
	if !endpoint.Insecure {
		return false
	}
	client := &http.Client{
		Transport: rt,
		// A redirect is not an answer from the registry itself; following one
		// could turn an HTTPS registry into a plain-HTTP one.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if pingRegistry(ctx, client, "https://"+host+"/v2/") {
		return false
	}
	return pingRegistry(ctx, client, "http://"+host+"/v2/")
}

// pingRegistry reports whether url answers like an OCI registry's /v2/
// endpoint: 200, or 401 asking for credentials.
func pingRegistry(ctx context.Context, client *http.Client, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	// Drain a little of the body so the connection can be reused; the probe
	// result does not depend on it, so read errors are irrelevant.
	_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized
}

// registryHost returns the host[:port] of a registry string such as
// "oci://harbor.corp:8443/library", without scheme or path.
func registryHost(registry string) string {
	host, _, _ := strings.Cut(stripRegistryScheme(registry), "/")
	return host
}

// stripRegistryScheme removes an "oci://" prefix, then an "http://" or
// "https://" prefix, and trailing slashes, leaving "host[:port][/path]".
// Destinations are forced to "oci://" before their check, so an
// "http://host" destination arrives here as "oci://http://host".
func stripRegistryScheme(registry string) string {
	s := strings.TrimPrefix(strings.TrimSpace(registry), "oci://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "https://")
	return strings.TrimRight(s, "/")
}
