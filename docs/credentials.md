# Credential Management

This document covers the credential file format, resolution logic, and security recommendations for Universal Airgapper.

## Providing Credentials

Credentials are supplied via the `--credentials` flag (or `AIRGAPPER_CREDENTIALS` env var).
The value can be:

- A **single YAML file**: `--credentials creds.yaml`
- A **folder**: `--credentials ./creds/`

When a folder is provided, all files matching `*.creds.airgapper.yaml` or `*.creds.airgapper.yml` are discovered and merged.
Credentials are optional, if omitted, anonymous access is used for all operations.

## File Format

Credentials are organized by type: `image`, `helm`, `git`, and `file`.

```yaml
image:
  - name: docker-hub
    username: myuser
    password: mytoken
  - name: internal-registry
    username: serviceaccount
    password: s3cret

helm:
  - name: chart-registry
    username: helmuser
    password: helmpass

git:
  - name: github-ssh
    ssh_key_path: /path/to/id_ed25519
  - name: github-https
    username: git
    password: ghp_xxxxxxxxxxxx
  - name: azure-repos
    username: AzureReposAuthnSucks
    password: REPO_AUTH_HEADER
```

### Fields by Type

#### Image Credentials

| Field       | Required  | Description                                                  |
| ----------- | --------- | ------------------------------------------------------------ |
| `name`      | yes       | Unique identifier (used for reference or hostname matching)  |
| `username`  | yes       | Registry username                                            |
| `password`  | yes       | Registry password or token                                   |

#### Helm Credentials

| Field       | Required  | Description                 |
| ----------- | --------- | --------------------------- |
| `name`      | yes       | Unique identifier           |
| `username`  | yes       | Registry username           |
| `password`  | yes       | Registry password or token  |

#### Git Credentials

| Field           | Required  | Description                                             |
| --------------- | --------- | ------------------------------------------------------- |
| `name`          | yes       | Unique identifier                                       |
| `username`      | no        | Git username (for HTTPS auth; SSH user if URL has none) |
| `password`      | no        | Git password or personal access token (for HTTPS auth)  |
| `ssh_key_path`  | no        | Absolute path to SSH private key file                   |

For Git, provide either `username`/`password` (HTTPS) or `ssh_key_path` (SSH), depending on the repository URL protocol.

## Credential Resolution

Resources can reference credentials explicitly, or the tool resolves them automatically by hostname.

### Resolution Order

1. **By explicit reference**: If the resource specifies `source_credentials_ref` or `target_credentials_ref`, the tool looks up the credential by its `name` and resource type.
   The same name can therefore be used for image and Helm credentials.
   If the referenced name does not exist for that type, the operation fails with an error.

2. **By hostname**: If no explicit reference is set, the tool searches for a credential of the resource's type whose `name` matches the endpoint, trying these names in order and using the first that exists:

   1. The endpoint exactly as configured: the registry for images (`ghcr.io`, `registry.example.com:5000`), the registry or repository URL for Helm (`oci://ghcr.io`, `https://charts.example.com/stable`), the repository URL for Git, the URL host (with port) for files.
   2. The host including its port, taken from a URL with any scheme (`oci://`, `https://`, `http://`, `ssh://`, ...), from an scp-like Git address (`git@github.com:org/repo.git`) or from a host followed by a path (`ghcr.io/org`). Any user name or password in the URL is ignored.
   3. That hostname without the port, so `registry.example.com:5000` and `ssh://git@git.example.com:2222/org/repo.git` also try `registry.example.com` and `git.example.com`.
      A credential named with the port is therefore preferred over one named after the bare host.
   4. For images from Docker Hub (a short reference without a registry, such as `ubuntu` or `bitnami/nginx`, or a registry of `docker.io`, `registry-1.docker.io` or `index.docker.io`): `docker.io`, then `registry-1.docker.io`, then `index.docker.io`.

   A name is never tried twice, and credentials of another type are never used.
   For example, a `git` credential named `github.com` is used for `https://github.com/org/repo.git` and `git@github.com:org/repo.git`, a `helm` credential named `ghcr.io` for `oci://ghcr.io`, and an `image` credential named `docker.io` for `ubuntu`.

3. **Anonymous access**: If no credential is found by either method, the operation proceeds without authentication.

### Example

Given this credential file:

```yaml
image:
  - name: registry.example.com
    username: user
    password: pass
  - name: special-reg
    username: admin
    password: token
```

And this resource config:

```yaml
resources:
  # Uses credential "special-reg" by explicit reference
  - type: image
    source: registry.example.com/team/app
    destination: internal.corp/mirror/app
    source_credentials_ref: special-reg
    tags: [ "v1.0" ]

  # Uses credential "registry.example.com" by hostname match
  - type: image
    source: registry.example.com/other/app
    destination: internal.corp/mirror/other
    tags: [ "latest" ]
```

## Azure Repos Workaround

Azure Repos HTTPS authentication requires a special approach because it does not support standard Git credential helpers for all operations.

To authenticate with Azure Repos via HTTPS:

1. Set the `username` to `AzureReposAuthnSucks`.
2. Set the `password` to the **name of an environment variable** that contains the authorization header.

### Setup

```shell
# Create the auth header env var (tr drops the line breaks base64 adds to long input)
export REPO_AUTH_HEADER="Authorization: Basic $(printf ':%s' "$MY_PAT" | base64 | tr -d '\n')"
```

### Credential Config

```yaml
git:
  - name: azure-repos
    username: AzureReposAuthnSucks
    password: REPO_AUTH_HEADER    # Name of the env var, NOT the actual header
```

Under the hood, the git transporter reads the environment variable specified in `password` and sends its value as the HTTP `Authorization` header; the leading `Authorization:` is optional.
If the variable is unset or empty, the resource fails with an error naming the variable.
A value without an authentication scheme (a bare personal access token) is sent as the basic-auth password instead.

> **Note**: This workaround is only supported for pulling from Azure Repos.
> See the [Azure DevOps authentication docs](https://learn.microsoft.com/en-us/azure/devops/repos/git/auth-overview) for background.

## SSH Key Configuration

Git over SSH uses the built-in Go SSH client of go-git, not the `ssh` binary, so most of your OpenSSH setup does not apply.
You need:

- An SSH private key file, referenced by `ssh_key_path` in the `git` credential used for the repository.
  The key must not be protected by a passphrase.
  With `ssh_key_path`, the SSH user is always `git`, whatever user the repository URL names.
- A `known_hosts` file that lists every Git host.
  Host keys are always verified; an unknown host, or no `known_hosts` file at all, fails the connection instead of prompting.

Without an `ssh_key_path` credential, the only fallback is an SSH agent reached through `SSH_AUTH_SOCK`; if that variable is not set, the operation fails.

The SSH login user is taken from the repository URL (`git@github.com:org/repo.git`, `ssh://alice@host/repo.git`).
If the URL names no user, the credential's `username` is used, else `git`.

### Directory Structure

```
.ssh/
  config          # Optional: only HostName and Port are read
  id_ed25519      # Private key, referenced by ssh_key_path
  known_hosts     # Known host fingerprints
```

```yaml
git:
  - name: github-ssh
    ssh_key_path: /home/airgapper/.ssh/id_ed25519
```

### What Is Read From the SSH Configuration

- `known_hosts`: `~/.ssh/known_hosts` and `/etc/ssh/ssh_known_hosts`, or instead the files listed in `SSH_KNOWN_HOSTS` (separated by `:`).
- `~/.ssh/config` and `/etc/ssh/ssh_config`: only `HostName`, and `Port` for a host that also sets `HostName`.
  `IdentityFile`, `User`, `ProxyJump` and all other options are ignored.

```
Host git.internal.corp
    HostName 10.0.0.15
    Port 2222
```

### Generating known_hosts

```shell
ssh-keyscan github.com gitlab.com >> ~/.ssh/known_hosts
```

### Running in a Container

The container image runs as the user `airgapper` (UID 10001, home `/home/airgapper`).
Mount your SSH directory there, make sure UID 10001 can read the files, and point `ssh_key_path` at the mounted key:

```shell
docker run --rm \
  -v $(pwd)/.ssh:/home/airgapper/.ssh:ro \
  -v $(pwd)/configs:/mnt/configs \
  -v $(pwd)/creds:/mnt/creds \
  ghcr.io/fullstacks-gmbh/airgapper:latest \
  /airgapper sync --config /mnt/configs/ --credentials /mnt/creds/
```

In Kubernetes, create a Secret containing the SSH key and `known_hosts`, mount it at `/home/airgapper/.ssh`, and set `ssh_key_path` to the mounted key.

## Multiple Credential Files

For separation of concerns, use a folder with multiple credential files:

```
creds/
  image.creds.airgapper.yaml   # image credentials
  helm.creds.airgapper.yaml    # helm credentials
  git.creds.airgapper.yaml     # git credentials
```

```shell
airgapper sync --config ./configs/ --credentials ./creds/
```

All files are loaded and their credential lists are merged.

## Security Recommendations

- **File permissions**: Set credential files to `600` (owner read/write only).

  ```shell
  chmod 600 creds/*.yaml
  ```

- **Never commit credentials** to version control.
  Add credential paths to `.gitignore`.
- **Rotate credentials** regularly, especially personal access tokens.
- **Use separate credentials** for different environments (dev, staging, production).
- **Prefer SSH keys** over passwords for Git operations.
- **Use short-lived tokens** where possible (e.g., CI/CD pipeline tokens).
- **The tool never logs credential values**, even at DEBUG level.
  Only credential names and file paths appear in logs.

## Generic file endpoints

`file` resources (including the `generic` alias) resolve credentials exclusively
from the `file` section. Use `source_credentials_ref` / `target_credentials_ref`
or name an entry after the URL host (including a port if present; the bare
hostname is tried next, see [Resolution Order](#resolution-order)). Username and
password are sent as HTTP Basic authentication; an Artifactory access token goes
in `password`. Do not put credentials in file URLs.

```yaml
file:
  - name: artifactory
    username: svc-airgapper
    password: YOUR_ACCESS_TOKEN
```
