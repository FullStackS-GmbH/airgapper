// Package helm implements the Helm chart transport layer supporting both
// OCI-compliant registries and legacy HTTP chart repositories.
package helm

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// insecureHTTPClient skips TLS certificate verification for OCI registry
// clients whose endpoint was explicitly marked insecure. Shared across
// requests like legacyHTTPClient in legacy.go.
var insecureHTTPClient = &http.Client{
	Transport: tlsTransport(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // explicit opt-in via endpoint.Insecure
}

// caCertHTTPClient builds an *http.Client that trusts the "ca.crt" file
// inside certDir in addition to the system pool, following Docker's
// host-cert-directory convention.
func caCertHTTPClient(certDir string) (*http.Client, error) {
	pool, err := caCertPool(certDir)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: tlsTransport(&tls.Config{RootCAs: pool})}, nil
}

// tlsTransport returns a copy of http.DefaultTransport with only its TLS
// configuration replaced. Starting from the default keeps HTTPS_PROXY /
// NO_PROXY support, dial and handshake timeouts, and HTTP/2, which a bare
// http.Transport would silently drop.
func tlsTransport(cfg *tls.Config) *http.Transport {
	var t *http.Transport
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		t = def.Clone()
	} else {
		// http.DefaultTransport was replaced by something that cannot be
		// cloned; keep at least the proxy settings from the environment.
		t = &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	}
	t.TLSClientConfig = cfg
	return t
}

// caCertPool loads the system trust store and appends the "ca.crt" file
// inside certDir to it.
func caCertPool(certDir string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	caPath := filepath.Join(filepath.Clean(certDir), "ca.crt")
	pemData, err := os.ReadFile(filepath.Clean(caPath))
	if err != nil {
		return nil, fmt.Errorf("read CA cert %q: %w", caPath, err)
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("no valid certificates found in %q", caPath)
	}
	return pool, nil
}

// knownOCIHosts lists registry hostnames that are known to be OCI-compliant.
// These registries support the OCI distribution spec and can store Helm charts
// as OCI artifacts.
var knownOCIHosts = map[string]bool{
	"docker.io":                  true,
	"registry-1.docker.io":       true,
	"ghcr.io":                    true,
	"gcr.io":                     true,
	"azurecr.io":                 true,
	"public.ecr.aws":             true,
	"gallery.ecr.aws":            true,
	"quay.io":                    true,
	"registry.gitlab.com":        true,
	"harbor.io":                  true,
	"cr.yandex":                  true,
	"lscr.io":                    true,
	"registry.k8s.io":            true,
	"pkg.dev":                    true,
	"nvcr.io":                    true,
	"registry.suse.com":          true,
	"registry.opensuse.org":      true,
	"registry.access.redhat.com": true,
}

// IsOCIRegistry returns true if the registry URL indicates an OCI-compliant
// registry. A registry is considered OCI if it uses the "oci://" scheme or if
// its hostname is in the known OCI hosts list. Additionally, any hostname
// containing common OCI-capable suffixes (e.g. ".azurecr.io", ".pkg.dev") is
// treated as OCI.
func IsOCIRegistry(registryURL string) bool {
	if strings.HasPrefix(registryURL, "oci://") {
		return true
	}

	hasHTTPScheme := strings.HasPrefix(registryURL, "http://") || strings.HasPrefix(registryURL, "https://")

	host := hostOf(registryURL)

	// Direct match.
	if knownOCIHosts[host] {
		return true
	}

	if !hasHTTPScheme && isLocalRegistryHost(host) {
		return true
	}

	// Suffix match for cloud provider registries.
	ociSuffixes := []string{
		".azurecr.io",
		".pkg.dev",
		".gcr.io",
		".ecr.aws",
	}
	for _, suffix := range ociSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}

	return false
}

// hostOf strips the scheme, any path components, and the port from a registry
// string, leaving just the hostname.
func hostOf(registryURL string) string {
	host := registryURL
	if _, after, found := strings.Cut(host, "://"); found {
		host = after
	}
	host, _, _ = strings.Cut(host, "/")
	if idx := strings.LastIndex(host, ":"); idx != -1 {
		host = host[:idx]
	}
	return host
}

func isLocalRegistryHost(host string) bool {
	return host == "localhost" ||
		host == "127.0.0.1" ||
		strings.HasPrefix(host, "127.") ||
		host == "0.0.0.0" ||
		host == "host.docker.internal"
}

// needsPlainHTTP reports whether an OCI registry is always reached over plain
// HTTP: an explicit http:// URL, or a local registry host without an explicit
// https:// URL. The "oci://" prefix is ignored, since destinations are forced
// to it before their check (an "http://host" destination becomes
// "oci://http://host").
func needsPlainHTTP(registryURL string) bool {
	registryURL = strings.TrimPrefix(registryURL, "oci://")
	switch {
	case strings.HasPrefix(registryURL, "http://"):
		return true
	case strings.HasPrefix(registryURL, "https://"):
		return false
	}

	return isLocalRegistryHost(hostOf(registryURL))
}

// NormalizeOCIRef builds an OCI reference string for a Helm chart. The
// returned string has the form "oci://registry/chart:version". If the
// registry already has an "oci://" prefix it is not duplicated, and an
// "http://" or "https://" scheme is dropped, since it is not part of an OCI
// reference.
func NormalizeOCIRef(registry, chart, version string) string {
	base := stripRegistryScheme(registry)

	ref := fmt.Sprintf("oci://%s/%s", base, chart)
	if version != "" {
		ref += ":" + version
	}
	return ref
}
