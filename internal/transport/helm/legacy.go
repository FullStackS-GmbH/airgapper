package helm

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"helm.sh/helm/v4/pkg/registry"
	orasregistry "oras.land/oras-go/v2/registry"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	transportregistry "github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

const (
	maxLegacyIndexSize  = 50 << 20
	maxChartArchiveSize = 512 << 20
)

// newLegacyTransport bounds every legacy-repo request. http.DefaultClient has
// no timeouts at all, so a half-open connection to a chart repository hangs the
// run forever — --timeout is optional and often unset. The limits are on
// connection setup and time-to-first-byte rather than total duration, so a
// large chart on a slow air-gap link still downloads.
func newLegacyTransport(tlsCfg *tls.Config) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		TLSClientConfig:       tlsCfg,
	}
}

var legacyHTTPClient = &http.Client{Transport: newLegacyTransport(nil)}

// insecureLegacyHTTPClient skips TLS certificate verification, for endpoints
// explicitly marked insecure.
var insecureLegacyHTTPClient = &http.Client{
	Transport: newLegacyTransport(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // explicit opt-in via endpoint.Insecure
}

// httpStatusError is a non-2xx response that has no more specific error. It
// carries the status so callers can tell a retryable 503 from a 400.
type httpStatusError struct {
	code   int
	status string
}

func (e *httpStatusError) Error() string { return "unexpected HTTP status " + e.status }

// HTTPStatus returns the HTTP status code of the response.
func (e *httpStatusError) HTTPStatus() int { return e.code }

type legacyIndex struct {
	Entries map[string][]legacyChartVersion `yaml:"entries"`
}

type legacyChartVersion struct {
	Version string   `yaml:"version"`
	URLs    []string `yaml:"urls"`
	// Digest is the SHA-256 of the chart archive, in hex, when the index
	// publishes one. It is verified after download.
	Digest string `yaml:"digest"`
}

func (t *Transporter) listLegacyVersions(ctx context.Context, endpoint domain.Endpoint, creds *domain.Credential) ([]string, error) {
	entries, err := t.legacyChartVersions(ctx, endpoint, creds)
	if err != nil {
		return nil, err
	}

	versions := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Version != "" {
			versions = append(versions, entry.Version)
		}
	}
	return versions, nil
}

func (t *Transporter) legacyChartExists(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (bool, error) {
	entries, err := t.legacyChartVersions(ctx, endpoint, creds)
	if err != nil {
		return false, err
	}

	for _, entry := range entries {
		if entry.Version == version {
			return true, nil
		}
	}
	return false, nil
}

func (t *Transporter) pullLegacyChart(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential, store domain.CredentialStore) ([]byte, string, error) {
	entries, err := t.legacyChartVersions(ctx, endpoint, creds)
	if err != nil {
		return nil, "", err
	}

	var chartURL, chartDigest string
	for _, entry := range entries {
		if entry.Version != version {
			continue
		}
		if len(entry.URLs) == 0 {
			return nil, "", fmt.Errorf("chart %q version %q has no download URLs: %w", endpoint.Repository, version, domain.ErrNotFound)
		}
		chartURL, err = resolveLegacyChartURL(legacyRepoBaseURL(endpoint.Registry), entry.URLs[0])
		if err != nil {
			return nil, "", fmt.Errorf("resolve chart URL for %q version %q: %w", endpoint.Repository, version, err)
		}
		chartDigest = entry.Digest
		break
	}

	if chartURL == "" {
		return nil, "", fmt.Errorf("chart %q version %q: %w", endpoint.Repository, version, domain.ErrNotFound)
	}

	if registry.IsOCI(chartURL) {
		data, err := pullIndexedOCIChart(ctx, endpoint, chartURL, creds, store)
		if err != nil {
			return nil, chartURL, err
		}
		if err := verifyChartDigest(data, chartDigest); err != nil {
			return nil, chartURL, fmt.Errorf("verify chart %q: %w", chartURL, err)
		}
		return data, chartURL, nil
	}

	// index.yaml may point at any host; the repository credentials belong to the
	// repository host only.
	chartCreds := creds
	if !sameHost(legacyRepoBaseURL(endpoint.Registry), chartURL) {
		chartCreds = nil
	}
	var data []byte
	err = t.retry.Do(ctx, t.logger, "download chart", func() (err error) {
		data, err = httpGet(ctx, chartURL, chartCreds, maxChartArchiveSize, endpoint.Insecure, endpoint.CACertPath)
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("download chart %q: %w", chartURL, err)
	}
	// The archive URL may be on another host than the index; the index digest
	// is what ties the bytes to the repository the user configured.
	if err := verifyChartDigest(data, chartDigest); err != nil {
		return nil, "", fmt.Errorf("verify chart %q: %w", chartURL, err)
	}

	return data, chartURL, nil
}

func pullIndexedOCIChart(ctx context.Context, index domain.Endpoint, chartURL string, indexCred *domain.Credential, store domain.CredentialStore) ([]byte, error) {
	ref := chartURL
	if strings.Contains(ref, "@") {
		// Helm's registry client prefers the tag when both are supplied.
		// Pull by digest to preserve the immutable reference from the index.
		parsed, err := orasregistry.ParseReference(strings.TrimPrefix(chartURL, "oci://"))
		if err != nil {
			return nil, fmt.Errorf("parse indexed OCI chart digest: %w", err)
		}
		ref = fmt.Sprintf("oci://%s/%s@%s", parsed.Registry, parsed.Repository, parsed.Reference)
	}

	host, err := registry.GetRegistryHost(ref)
	if err != nil {
		return nil, fmt.Errorf("resolve indexed OCI chart registry: %w", err)
	}
	source := domain.Endpoint{Registry: "oci://" + host}
	origin := "https://" + host
	if needsPlainHTTP(source.Registry) {
		origin = "http://" + host
	}
	if sameHost(legacyRepoBaseURL(index.Registry), origin) {
		source.Insecure = index.Insecure
		source.CACertPath = index.CACertPath
		return pullOCIChart(ctx, source, ref, indexCred)
	}

	// A referenced registry has its own credentials and TLS trust settings.
	cred, err := transportregistry.ResolveCredentials("", host, domain.CredentialTypeHelm, store)
	if err != nil {
		return nil, err
	}
	return pullOCIChart(ctx, source, ref, cred)
}

func (t *Transporter) legacyChartVersions(ctx context.Context, endpoint domain.Endpoint, creds *domain.Credential) ([]legacyChartVersion, error) {
	var idx *legacyIndex
	err := t.retry.Do(ctx, t.logger, "fetch chart index", func() (err error) {
		idx, err = fetchLegacyIndex(ctx, endpoint.Registry, creds, endpoint.Insecure, endpoint.CACertPath)
		return err
	})
	if err != nil {
		return nil, err
	}

	entries, ok := idx.Entries[endpoint.Repository]
	if !ok || len(entries) == 0 {
		return nil, fmt.Errorf("chart %q: %w", endpoint.Repository, domain.ErrNotFound)
	}
	return entries, nil
}

func fetchLegacyIndex(ctx context.Context, registry string, creds *domain.Credential, insecure bool, certPath string) (*legacyIndex, error) {
	indexURL := legacyRepoBaseURL(registry) + "/index.yaml"
	data, err := httpGet(ctx, indexURL, creds, maxLegacyIndexSize, insecure, certPath)
	if err != nil {
		return nil, fmt.Errorf("fetch index %q: %w", indexURL, err)
	}

	var idx legacyIndex
	if err := yaml.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("parse index %q: %w", indexURL, err)
	}
	if idx.Entries == nil {
		idx.Entries = map[string][]legacyChartVersion{}
	}
	return &idx, nil
}

// sameHost reports whether two URLs have the same scheme, host and port.
func sameHost(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Scheme == ub.Scheme && ua.Host == ub.Host
}

func legacyRepoBaseURL(registry string) string {
	base := strings.TrimSpace(registry)
	base = strings.TrimRight(base, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	return base
}

func resolveLegacyChartURL(base, chartURL string) (string, error) {
	parsedChartURL, err := url.Parse(chartURL)
	if err != nil {
		return "", err
	}
	if parsedChartURL.IsAbs() {
		return parsedChartURL.String(), nil
	}

	parsedBase, err := url.Parse(strings.TrimRight(base, "/") + "/")
	if err != nil {
		return "", err
	}
	return parsedBase.ResolveReference(parsedChartURL).String(), nil
}

// legacyClientFor selects the HTTP client to use for a legacy chart repo
// request. Insecure takes precedence over certPath; when neither is set, the
// shared timeout-bounded default client is reused.
func legacyClientFor(insecure bool, certPath string) (*http.Client, error) {
	switch {
	case insecure:
		return insecureLegacyHTTPClient, nil
	case certPath != "":
		pool, err := caCertPool(certPath)
		if err != nil {
			return nil, err
		}
		return &http.Client{Transport: newLegacyTransport(&tls.Config{RootCAs: pool})}, nil
	default:
		return legacyHTTPClient, nil
	}
}

func httpGet(ctx context.Context, rawURL string, creds *domain.Credential, limit int64, insecure bool, certPath string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if creds != nil && (creds.Username != "" || creds.Password != "") {
		req.SetBasicAuth(creds.Username, creds.Password)
	}

	client, err := legacyClientFor(insecure, certPath)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%s: %w", resp.Status, domain.ErrAuthFailed)
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%s: %w", resp.Status, domain.ErrNotFound)
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return nil, &httpStatusError{code: resp.StatusCode, status: resp.Status}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}
