package helm

import (
	"net/http"
	"os"

	"helm.sh/helm/v4/pkg/registry"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// inMemoryAuthOptions makes a Helm registry client authenticate with cred
// alone, scoped to host, without any credentials store.
//
// Helm's Login would persist the credential in plain text to
// $HELM_CONFIG_HOME/registry/config.json (or a native keychain), and fail on
// a read-only file system. Without our own authorizer the client would also
// answer every other host from that file and from ~/.docker/config.json.
// Pointing the credentials file at os.DevNull keeps NewClient from parsing
// the user's Helm registry config, which would otherwise fail on a malformed
// file. A nil cred means anonymous access.
func inMemoryAuthOptions(httpClient *http.Client, host string, cred *domain.Credential) []registry.ClientOption {
	authorizer := auth.Client{
		Client: httpClient,
		Cache:  auth.NewCache(),
	}
	if cred != nil && (cred.Username != "" || cred.Password != "") {
		authorizer.Credential = auth.StaticCredential(host, auth.Credential{
			Username: cred.Username,
			Password: cred.Password,
		})
	}
	return []registry.ClientOption{
		registry.ClientOptCredentialsFile(os.DevNull),
		registry.ClientOptAuthorizer(authorizer),
	}
}
