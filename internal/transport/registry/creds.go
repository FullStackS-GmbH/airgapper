package registry

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/redact"
)

// dockerHubHosts lists the names Docker Hub is known by, in the order a
// credential name is tried for a Docker Hub image.
var dockerHubHosts = []string{"docker.io", "registry-1.docker.io", "index.docker.io"}

// ResolveCredentials resolves credentials for a transport operation. If credRef
// is non-empty it is looked up by reference; otherwise host is used for a
// host-based lookup (see HostLookupKeys for the names tried, in order). A nil
// store or no matching credential yields nil, nil (anonymous access).
func ResolveCredentials(credRef, host string, credType domain.CredentialType, store domain.CredentialStore) (*domain.Credential, error) {
	if store == nil {
		return nil, nil
	}

	if credRef != "" {
		cred, err := store.ResolveByRef(credRef, credType)
		if err != nil {
			return nil, fmt.Errorf("resolve credential ref %q: %w", credRef, err)
		}
		return cred, nil
	}

	for i, key := range HostLookupKeys(host, credType) {
		cred, err := store.Resolve(key, credType)
		if err != nil {
			return nil, fmt.Errorf("resolve credential for host %q: %w", redact.URLCredentials(host), err)
		}
		if cred == nil {
			continue
		}
		// A credential named exactly like the key is used as configured. One
		// found only by its host name may be meant for the other Git
		// protocol on that host (an SSH key for git@host:org/repo, a token
		// for https://host/...); using it would fail a repository that
		// works anonymously, so it is passed over.
		if i > 0 && credType == domain.CredentialTypeGit && !fitsGitURL(cred, host) {
			continue
		}
		return cred, nil
	}
	return nil, nil
}

// fitsGitURL reports whether cred can authenticate against the Git URL
// rawURL: an SSH key only over SSH (ssh:// or scp-like user@host:path),
// anything else only over HTTP(S).
func fitsGitURL(cred *domain.Credential, rawURL string) bool {
	return (cred.SSHKeyPath != "") == isSSHGitURL(rawURL)
}

// isSSHGitURL reports whether rawURL uses the SSH protocol: an ssh:// (or
// git+ssh://, ssh+git://) URL, or scp-like syntax with a colon before any
// slash.
func isSSHGitURL(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if scheme, _, ok := strings.Cut(rawURL, "://"); ok {
		return strings.Contains(strings.ToLower(scheme), "ssh")
	}
	hostPart, _, ok := strings.Cut(rawURL, ":")
	return ok && !strings.Contains(hostPart, "/")
}

// HostLookupKeys returns the credential names tried, in order, for a
// host-based lookup of the endpoint key a transporter passes (a registry, a
// Helm repository URL, a Git repository URL). The first credential found wins:
//
//  1. the key exactly as given (a registry such as "ghcr.io", or a full URL);
//  2. the host including its port, taken from a URL with a scheme ("oci://",
//     "https://", "http://", "ssh://", ...), from an scp-like Git address
//     ("git@github.com:org/repo.git"), or from a host followed by a path
//     ("ghcr.io/org"), without any userinfo;
//  3. that hostname without its port ("registry.example.com:5000" also tries
//     "registry.example.com");
//  4. for images from Docker Hub (an empty registry, as for "ubuntu" or
//     "bitnami/nginx", or one of its names): "docker.io",
//     "registry-1.docker.io", "index.docker.io".
//
// Names are never tried twice, and an empty name is never tried. Git keys
// without a scheme that are not scp-like (local paths) have no host.
func HostLookupKeys(key string, credType domain.CredentialType) []string {
	var keys []string
	add := func(name string) {
		if name == "" {
			return
		}
		for _, k := range keys {
			if k == name {
				return
			}
		}
		keys = append(keys, name)
	}

	add(key)
	hostPort := hostOfKey(key, credType)
	add(hostPort)
	add(stripPort(hostPort))

	if credType == domain.CredentialTypeImage && (hostPort == "" || isDockerHub(hostPort)) {
		for _, h := range dockerHubHosts {
			add(h)
		}
	}
	return keys
}

// hostOfKey extracts host[:port] from a lookup key. Keys without a scheme are
// taken as scp-like Git addresses for Git credentials ("[user@]host:path") and
// as "host[:port][/path]" otherwise.
func hostOfKey(key string, credType domain.CredentialType) string {
	key = strings.TrimSpace(key)
	if _, rest, ok := strings.Cut(key, "://"); ok {
		if u, err := url.Parse(key); err == nil {
			return u.Host
		}
		// Not a URL net/url accepts (e.g. unescaped characters in the
		// userinfo): take the authority by hand.
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			rest = rest[:i]
		}
		return afterLastAt(rest)
	}

	if credType == domain.CredentialTypeGit {
		// scp-like syntax: a colon before any slash. Anything else without a
		// scheme is a local path and has no host.
		hostPart, _, ok := strings.Cut(key, ":")
		if !ok || strings.Contains(hostPart, "/") {
			return ""
		}
		return afterLastAt(hostPart)
	}

	host, _, _ := strings.Cut(key, "/")
	return afterLastAt(host)
}

// afterLastAt drops any userinfo before the last '@'.
func afterLastAt(s string) string {
	if i := strings.LastIndex(s, "@"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// stripPort returns the hostname of host[:port], without IPv6 brackets.
func stripPort(hostPort string) string {
	if host, _, err := net.SplitHostPort(hostPort); err == nil {
		return host
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostPort, "["), "]")
}

// isDockerHub reports whether host is one of Docker Hub's names.
func isDockerHub(host string) bool {
	for _, h := range dockerHubHosts {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}
