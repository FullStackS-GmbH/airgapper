package git

import (
	"fmt"
	nethttp "net/http"
	"os"
	"strings"
	"unicode"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// defaultSSHUser is the login user for SSH remotes whose URL names none, as
// used by GitHub, GitLab, Gitea and Azure Repos.
const defaultSSHUser = "git"

// sshUser picks the SSH login user for the repository at url: the user in the
// URL (ssh://alice@host/repo.git, deploy@nas:repo.git), else the credential's
// username, else "git".
func sshUser(url string, cred *domain.Credential) string {
	if ep, err := transport.NewEndpoint(url); err == nil && ep.User != "" {
		return ep.User
	}
	if cred.Username != "" {
		return cred.Username
	}
	return defaultSSHUser
}

// authorizationPrefix is the optional header name in front of the value held
// by the Azure Repos environment variable.
const authorizationPrefix = "authorization:"

// azureReposAuth builds the auth method for the Azure Repos workaround from
// the environment variable named envVar. The variable holds an Authorization
// header such as "Authorization: Basic <base64(:PAT)>"; the "Authorization:"
// prefix is optional. A bare value without a scheme is taken as a personal
// access token and sent as the basic-auth password. Errors name the variable,
// never its value.
func azureReposAuth(envVar string) (transport.AuthMethod, error) {
	if envVar == "" {
		return nil, fmt.Errorf("azure repos workaround: password must name the environment variable holding the Authorization header")
	}
	value := strings.TrimSpace(os.Getenv(envVar))
	if len(value) >= len(authorizationPrefix) && strings.EqualFold(value[:len(authorizationPrefix)], authorizationPrefix) {
		value = strings.TrimSpace(value[len(authorizationPrefix):])
	}
	if value == "" {
		return nil, fmt.Errorf("azure repos workaround: environment variable %q is not set or empty", envVar)
	}
	if strings.ContainsFunc(value, unicode.IsControl) {
		return nil, fmt.Errorf("azure repos workaround: environment variable %q contains a line break or control character", envVar)
	}
	if !strings.ContainsAny(value, " \t") {
		return &http.BasicAuth{Username: azureReposAuthSentinel, Password: value}, nil
	}
	return &authorizationHeader{value: value, envVar: envVar}, nil
}

// authorizationHeader is a go-git HTTP auth method that sends a preformatted
// Authorization header, e.g. "Basic <base64>" or "Bearer <token>".
type authorizationHeader struct {
	value  string
	envVar string
}

var _ http.AuthMethod = (*authorizationHeader)(nil)

// SetAuth sets the Authorization header of r.
func (a *authorizationHeader) SetAuth(r *nethttp.Request) {
	if a == nil {
		return
	}
	r.Header.Set("Authorization", a.value)
}

// Name is the name of the auth method.
func (a *authorizationHeader) Name() string {
	return "http-authorization-header"
}

// String describes the auth method without revealing the header value.
func (a *authorizationHeader) String() string {
	return fmt.Sprintf("%s - from $%s: *******", a.Name(), a.envVar)
}
