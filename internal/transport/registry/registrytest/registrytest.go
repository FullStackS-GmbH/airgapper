// Package registrytest provides an in-process OCI distribution registry for
// tests, in the spirit of net/http/httptest.
//
// A Registry wraps the go-containerregistry reference registry in an
// httptest.Server. By default it serves TLS with its own freshly generated
// self-signed certificate valid for 127.0.0.1; the certificate is written to
// CACertDir as "ca.crt" so tests can point domain.Endpoint.CACertPath at it
// and keep verification on. One registry's CA does not vouch for another.
// WithPlainHTTP serves plain HTTP instead, WithBasicAuth requires HTTP basic
// authentication on every request, and WithMiddleware lets a test inject
// faults or observe traffic.
//
// The helper methods (PushImage, PushIndex, Digest, Tags, Index, ...) talk to
// the registry with go-containerregistry's remote client, which is
// independent of the containers/image and ORAS clients used by the code under
// test, so assertions do not share bugs with the code they check. They take a
// testing.TB and fail the test on unexpected errors. Everything runs in
// process: no network access, Docker daemon or external binary is needed.
package registrytest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// Option configures a Registry created by New.
type Option func(*options)

type options struct {
	plainHTTP  bool
	username   string
	password   string
	middleware []func(http.Handler) http.Handler
}

// WithPlainHTTP serves the registry over plain HTTP instead of TLS. CACertDir
// is then empty and Endpoint marks the endpoint Insecure, which is what the
// image transport needs to fall back to HTTP.
func WithPlainHTTP() Option {
	return func(o *options) { o.plainHTTP = true }
}

// WithBasicAuth makes the registry require HTTP basic authentication with the
// given username and password on every request. Requests without valid
// credentials get 401 with a Basic challenge, like a real registry.
func WithBasicAuth(username, password string) Option {
	return func(o *options) {
		o.username = username
		o.password = password
	}
}

// WithMiddleware wraps the registry handler, outermost first, so a test can
// observe requests or inject faults. Middleware runs before authentication.
func WithMiddleware(mw func(http.Handler) http.Handler) Option {
	return func(o *options) { o.middleware = append(o.middleware, mw) }
}

// Registry is an in-process OCI distribution registry. Create one with New;
// it is shut down automatically when the test ends.
type Registry struct {
	// Server is the underlying test server.
	Server *httptest.Server
	// Host is the registry's host:port, e.g. "127.0.0.1:41234".
	Host string
	// CACertDir is a directory holding the server's certificate as "ca.crt",
	// suitable for domain.Endpoint.CACertPath. Empty for plain HTTP.
	CACertDir string

	opts      options
	requests  atomic.Int64
	writes    atomic.Int64
	transport http.RoundTripper
}

// New starts a registry for the duration of t. Without options it serves TLS
// and allows anonymous access.
func New(t testing.TB, opts ...Option) *Registry {
	t.Helper()

	r := &Registry{}
	for _, opt := range opts {
		opt(&r.opts)
	}

	handler := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	if r.opts.username != "" || r.opts.password != "" {
		handler = r.requireBasicAuth(handler)
	}
	handler = r.count(handler)
	for i := len(r.opts.middleware) - 1; i >= 0; i-- {
		handler = r.opts.middleware[i](handler)
	}

	if r.opts.plainHTTP {
		r.Server = httptest.NewServer(handler)
		r.transport = r.Server.Client().Transport
	} else {
		r.Server = httptest.NewUnstartedServer(handler)
		r.Server.TLS = &tls.Config{Certificates: []tls.Certificate{selfSignedCert(t)}, MinVersion: tls.VersionTLS12}
		r.Server.StartTLS()
		r.CACertDir = writeCACert(t, r.Server)
		// go-containerregistry addresses loopback registries over plain
		// HTTP; force HTTPS so its requests reach the TLS listener.
		r.transport = forceHTTPS{base: r.Server.Client().Transport}
	}
	t.Cleanup(r.Server.Close)
	r.Host = strings.TrimPrefix(strings.TrimPrefix(r.Server.URL, "https://"), "http://")
	return r
}

// selfSignedCert creates a certificate for 127.0.0.1, ::1 and localhost that
// is its own CA. Each registry gets its own, so one registry's CA does not
// vouch for another, unlike httptest's shared certificate.
func selfSignedCert(t testing.TB) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("registrytest: generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		t.Fatalf("registrytest: generate serial: %v", err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "registrytest", Organization: []string{"registrytest"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("registrytest: create certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// writeCACert stores the server's self-signed certificate as ca.crt in a new
// temporary directory and returns that directory.
func writeCACert(t testing.TB, srv *httptest.Server) string {
	t.Helper()
	dir := t.TempDir()
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), block, 0o600); err != nil {
		t.Fatalf("registrytest: write CA certificate: %v", err)
	}
	return dir
}

// forceHTTPS rewrites http:// requests to https://.
type forceHTTPS struct{ base http.RoundTripper }

func (f forceHTTPS) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" {
		req = req.Clone(req.Context())
		req.URL.Scheme = "https"
	}
	return f.base.RoundTrip(req)
}

// count tallies every request and every mutating request.
func (r *Registry) count(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.requests.Add(1)
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			r.writes.Add(1)
		}
		next.ServeHTTP(w, req)
	})
}

// requireBasicAuth rejects requests that lack the configured credentials.
func (r *Registry) requireBasicAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		user, pass, ok := req.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(user), []byte(r.opts.username)) != 1 ||
			subtle.ConstantTimeCompare([]byte(pass), []byte(r.opts.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="registrytest"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// Requests returns how many requests the registry has served, including
// rejected ones.
func (r *Registry) Requests() int64 { return r.requests.Load() }

// Writes returns how many mutating requests (anything but GET and HEAD) the
// registry has received, including rejected ones. A dry run or a skipped
// version must leave it unchanged.
func (r *Registry) Writes() int64 { return r.writes.Load() }

// Ref returns the reference "host:port/repo:tag". A tag starting with
// "sha256:" yields a digest reference "host:port/repo@sha256:...".
func (r *Registry) Ref(repo, tag string) string {
	if strings.HasPrefix(tag, "sha256:") {
		return r.Host + "/" + repo + "@" + tag
	}
	return r.Host + "/" + repo + ":" + tag
}

// Endpoint returns a domain.Endpoint for repo that the transports can reach
// with verification on: CACertPath points at CACertDir for a TLS registry. A
// plain HTTP registry is marked Insecure instead, since that is the only way
// the image transport falls back to HTTP.
func (r *Registry) Endpoint(repo string) domain.Endpoint {
	ep := domain.Endpoint{Registry: r.Host, Repository: repo}
	if r.opts.plainHTTP {
		ep.Insecure = true
	} else {
		ep.CACertPath = r.CACertDir
	}
	return ep
}

// InsecureEndpoint returns a domain.Endpoint for repo with Insecure set and no
// CA, i.e. TLS verification skipped.
func (r *Registry) InsecureEndpoint(repo string) domain.Endpoint {
	return domain.Endpoint{Registry: r.Host, Repository: repo, Insecure: true}
}

// Credential returns a credential carrying the username and password the
// registry was configured with via WithBasicAuth. name and credType label the
// credential for a domain.CredentialStore.
func (r *Registry) Credential(name string, credType domain.CredentialType) domain.Credential {
	return domain.Credential{Name: name, Type: credType, Username: r.opts.username, Password: r.opts.password}
}

// RemoteOptions returns go-containerregistry remote options that reach this
// registry, authenticated if it requires basic auth, bound to ctx.
func (r *Registry) RemoteOptions(ctx context.Context) []remote.Option {
	auth := authn.Anonymous
	if r.opts.username != "" || r.opts.password != "" {
		auth = &authn.Basic{Username: r.opts.username, Password: r.opts.password}
	}
	return []remote.Option{remote.WithTransport(r.transport), remote.WithAuth(auth), remote.WithContext(ctx)}
}

// parse parses a reference to repo:tag (or repo@digest) on this registry.
func (r *Registry) parse(t testing.TB, repo, tag string) name.Reference {
	t.Helper()
	ref, err := name.ParseReference(r.Ref(repo, tag), name.StrictValidation)
	if err != nil {
		t.Fatalf("registrytest: parse reference: %v", err)
	}
	return ref
}

// PushImage pushes a new random single-platform linux/amd64 image (Docker
// schema 2) to repo:tag and returns its manifest digest. Every call produces
// different content, so two pushes to the same tag yield different digests.
func (r *Registry) PushImage(t testing.TB, repo, tag string) string {
	t.Helper()
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatalf("registrytest: random image: %v", err)
	}
	img = withPlatform(t, img, v1.Platform{OS: "linux", Architecture: "amd64"})
	return r.WriteImage(t, repo, tag, img)
}

// WriteImage pushes img to repo:tag and returns its manifest digest.
func (r *Registry) WriteImage(t testing.TB, repo, tag string, img v1.Image) string {
	t.Helper()
	if err := remote.Write(r.parse(t, repo, tag), img, r.RemoteOptions(context.Background())...); err != nil {
		t.Fatalf("registrytest: push image %s:%s: %v", repo, tag, err)
	}
	digest, err := img.Digest()
	if err != nil {
		t.Fatalf("registrytest: image digest: %v", err)
	}
	return digest.String()
}

// PushIndex pushes a new random OCI image index to repo:tag with one OCI
// image per platform, each given as "os/arch" or "os/arch/variant", and
// returns the index digest. Each image's config carries its platform too.
func (r *Registry) PushIndex(t testing.TB, repo, tag string, platforms ...string) string {
	t.Helper()
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, p := range platforms {
		platform, err := v1.ParsePlatform(p)
		if err != nil {
			t.Fatalf("registrytest: parse platform %q: %v", p, err)
		}
		layer, err := random.Layer(256, types.OCILayer)
		if err != nil {
			t.Fatalf("registrytest: random layer: %v", err)
		}
		img, err := mutate.AppendLayers(mutate.MediaType(mutate.ConfigMediaType(empty.Image, types.OCIConfigJSON), types.OCIManifestSchema1), layer)
		if err != nil {
			t.Fatalf("registrytest: build image: %v", err)
		}
		img = withPlatform(t, img, *platform)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add:        img,
			Descriptor: v1.Descriptor{Platform: platform},
		})
	}
	if err := remote.WriteIndex(r.parse(t, repo, tag), idx, r.RemoteOptions(context.Background())...); err != nil {
		t.Fatalf("registrytest: push index %s:%s: %v", repo, tag, err)
	}
	digest, err := idx.Digest()
	if err != nil {
		t.Fatalf("registrytest: index digest: %v", err)
	}
	return digest.String()
}

// withPlatform records platform in img's config file.
func withPlatform(t testing.TB, img v1.Image, platform v1.Platform) v1.Image {
	t.Helper()
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("registrytest: read config: %v", err)
	}
	cfg = cfg.DeepCopy()
	cfg.OS = platform.OS
	cfg.Architecture = platform.Architecture
	cfg.Variant = platform.Variant
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		t.Fatalf("registrytest: set config: %v", err)
	}
	return img
}

// HasManifest reports whether repo:ref (a tag or "sha256:" digest) exists.
// Any failure other than "not found" fails the test.
func (r *Registry) HasManifest(t testing.TB, repo, ref string) bool {
	t.Helper()
	_, err := remote.Head(r.parse(t, repo, ref), r.RemoteOptions(context.Background())...)
	if err == nil {
		return true
	}
	if isNotFound(err) {
		return false
	}
	t.Fatalf("registrytest: head %s:%s: %v", repo, ref, err)
	return false
}

// Digest returns the manifest digest of repo:ref (a tag or "sha256:" digest).
// The manifest must exist.
func (r *Registry) Digest(t testing.TB, repo, ref string) string {
	t.Helper()
	desc, err := remote.Head(r.parse(t, repo, ref), r.RemoteOptions(context.Background())...)
	if err != nil {
		t.Fatalf("registrytest: head %s:%s: %v", repo, ref, err)
	}
	return desc.Digest.String()
}

// Tags returns the sorted tags of repo; an unknown repository has none.
func (r *Registry) Tags(t testing.TB, repo string) []string {
	t.Helper()
	ref, err := name.NewRepository(r.Host+"/"+repo, name.StrictValidation)
	if err != nil {
		t.Fatalf("registrytest: parse repository: %v", err)
	}
	tags, err := remote.List(ref, r.RemoteOptions(context.Background())...)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("registrytest: list tags of %s: %v", repo, err)
	}
	slices.Sort(tags)
	return tags
}

// IndexEntry is one manifest referenced by an image index.
type IndexEntry struct {
	// Platform is "os/arch" or "os/arch/variant"; empty if unset.
	Platform string
	// Digest is the referenced manifest's digest.
	Digest string
}

// Index returns the entries of the image index at repo:ref, in index order.
func (r *Registry) Index(t testing.TB, repo, ref string) []IndexEntry {
	t.Helper()
	idx, err := remote.Index(r.parse(t, repo, ref), r.RemoteOptions(context.Background())...)
	if err != nil {
		t.Fatalf("registrytest: fetch index %s:%s: %v", repo, ref, err)
	}
	manifest, err := idx.IndexManifest()
	if err != nil {
		t.Fatalf("registrytest: parse index %s:%s: %v", repo, ref, err)
	}
	entries := make([]IndexEntry, 0, len(manifest.Manifests))
	for _, desc := range manifest.Manifests {
		entry := IndexEntry{Digest: desc.Digest.String()}
		if desc.Platform != nil {
			entry.Platform = desc.Platform.String()
		}
		entries = append(entries, entry)
	}
	return entries
}

// IndexPlatforms returns the sorted platforms of the image index at repo:ref.
func (r *Registry) IndexPlatforms(t testing.TB, repo, ref string) []string {
	t.Helper()
	var platforms []string
	for _, entry := range r.Index(t, repo, ref) {
		platforms = append(platforms, entry.Platform)
	}
	slices.Sort(platforms)
	return platforms
}

// isNotFound reports whether err is a registry 404.
func isNotFound(err error) bool {
	var terr *transport.Error
	return errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound
}

// String describes the registry for test failure messages.
func (r *Registry) String() string {
	scheme := "https"
	if r.opts.plainHTTP {
		scheme = "http"
	}
	return fmt.Sprintf("registrytest.Registry(%s://%s)", scheme, r.Host)
}
