# Configuration Reference

This document covers the full configuration format for Universal Airgapper.

## File Naming and Discovery

Configuration files must match one of these patterns:

- `*.config.airgapper.yaml`
- `*.config.airgapper.yml`

Options that do not apply to a resource type are errors too, for example `policy_path` or `platforms` on a Helm or Git resource, `destination_chart` on an image resource, or `source_insecure` and the `*_ca_cert` options on a Git resource. Run `airgapper validate` to check a configuration, together with its credential references and the files it points to, without syncing.

Keys are checked strictly: an unknown or misspelled key (for example `policy_pth`) is an error, not silently ignored. The same applies to credential files.

Each file holds exactly one YAML document. A second document after a `---` separator is an error rather than silently ignored; put it in a file of its own (or merge it into the first). A stray `---` at the start or end of a file is fine.

When `--config` points to a **folder**, all matching files in that folder are discovered and merged.
When it points to a **single file**, only that file is loaded.

## Multi-File Merging

When multiple config files are found:

- `resources` arrays are **concatenated** across all files.
- `scanners` arrays are **concatenated** too; scanner names must be unique across all files. A name defined twice is a configuration error (exit code `2`).

This allows you to organize configuration by concern:

```
configs/
  images.config.airgapper.yaml      # Container image resources
  helm.config.airgapper.yaml        # Helm chart resources
  git.config.airgapper.yaml         # Git repository resources
  scanners.config.airgapper.yaml    # Scanner definitions
```

## Top-Level Structure

```yaml
# Optional: scanner definitions
scanners:
  - name: <string>
    command: <string>
    success_code: <int>
    timeout: <int>

# Required: resources to synchronize
resources:
  - type: <string>
    # ... type-specific fields
```

## Resource Types

### Image (`type: image` or `type: docker`)

Sync container images between Docker v2-compatible registries.
The type `docker` is accepted as an alias for `image`.

| Field                     | Required  | Description                                                                       |
| ------------------------- | --------- | --------------------------------------------------------------------------------- |
| `type`                    | yes       | `image` or `docker`                                                               |
| `source`                  | yes       | Source image reference (e.g., `ubuntu`, `registry.example.com/repo/image`)        |
| `destination`             | yes       | Destination image reference                                                       |
| `tags`                    | yes       | List of tags to sync (supports regex patterns)                                    |
| `push_mode`               | no        | `skip` (default), `force` or `update` ([Push Modes](#push-modes))                 |
| `scanner_ref`             | no        | Name of a scanner to run before push                                              |
| `source_credentials_ref`  | no        | Name of a credential entry for the source                                         |
| `target_credentials_ref`  | no        | Name of a credential entry for the destination                                    |
| `source_insecure`         | no        | Skip TLS verification against the source registry (default: `false`)              |
| `destination_insecure`    | no        | Skip TLS verification against the destination registry (default: `false`)         |
| `source_ca_cert`          | no        | Directory containing a `ca.crt` trusted for the source registry                   |
| `destination_ca_cert`     | no        | Directory containing a `ca.crt` trusted for the destination registry              |
| `policy_path`             | no        | Path to a signature verification policy.json; unset accepts any image unverified  |
| `platforms`               | no        | `os/architecture` entries to copy from multi-platform images (default: `linux/amd64`); `all` copies every platform |

Prefer `*_ca_cert` over `*_insecure` when the destination uses a private or
self-signed CA: it trusts that CA specifically instead of disabling
verification for the whole connection. `*_insecure` takes precedence when
both are set on the same endpoint.

`policy_path` points at a containers/image signature verification policy
(`policy.json`, the same format used by Skopeo/Podman — e.g. requiring a
cosign/sigstore signature or a trusted GPG key). It is opt-in and off by
default, matching the pre-existing behavior of accepting any image. A
version whose signature fails verification is reported as failed, the same
as a failed scan.

For cosign/sigstore signatures, containers/image only looks up signature
attachments for registries that enable them in `/etc/containers/registries.d/`
(same as Skopeo/Podman). Enable them for the source registry, or every image
fails with "a signature was required, but no signature exists". Enable them
for the destination too, so the signature is copied along with the image:

```yaml
# /etc/containers/registries.d/airgapper.yaml
docker:
  registry.example.com:
    use-sigstore-attachments: true
  internal.example.com:
    use-sigstore-attachments: true
```

`platforms` selects which entries of a multi-platform image (an OCI image
index or Docker manifest list) are copied. By default only `linux/amd64` is
copied. List other `os/architecture` pairs to copy them instead, or set
`platforms: [all]` to copy every platform, which was the behavior before this
option existed. Every variant of a listed architecture is copied (e.g. all
`linux/arm64` variants); variants cannot be selected individually.

- The destination index lists only the copied platforms, so its digest differs
  from the source index. Pull by tag, not by the source index digest.
- A listed platform the image does not provide fails that tag.
- Single-platform images are copied unchanged, whatever their platform.
- An index that carries its own signatures cannot be reduced; use
  `platforms: [all]` for such images.

```yaml
resources:
  - type: image
    source: quay.io/example/app
    destination: internal-registry.corp/mirror/app
    platforms: [linux/amd64, linux/arm64]
    tags: ["1.2.3"]
```

**Image name resolution** follows Docker conventions:

- `ubuntu` resolves to `registry-1.docker.io/library/ubuntu`
- `myrepo/myimage` resolves to `registry-1.docker.io/myrepo/myimage`
- `registry.example.com/myrepo/myimage` is used as-is

```yaml
resources:
  - type: image
    source: registry.example.com/team/app
    destination: internal-registry.corp/mirror/app
    push_mode: skip
    scanner_ref: trivy
    source_credentials_ref: source-reg
    target_credentials_ref: internal-reg
    tags:
      - "v1.0.0"
      - "v1.0.1"
      - "v2\\..*" # Regex: matches all v2.x tags
```

### Helm (`type: helm`)

Sync Helm charts between OCI registries and legacy HTTP chart repositories.

| Field                     | Required  | Description                                                                |
| ------------------------- | --------- | -------------------------------------------------------------------------- |
| `type`                    | yes       | `helm`                                                                     |
| `source_registry`         | yes       | Source registry hostname                                                   |
| `source_chart`            | yes       | Chart name within source registry (e.g., `bitnamicharts/mariadb`)          |
| `destination_registry`    | yes       | Destination registry hostname                                              |
| `destination_repo`        | yes       | Repository path in destination registry                                    |
| `destination_chart`       | no        | Override the destination chart name and chart metadata                     |
| `versions`                | yes       | List of chart versions to sync (supports regex patterns)                   |
| `push_mode`               | no        | `skip` (default), `force` or `update` ([Push Modes](#push-modes))          |
| `source_credentials_ref`  | no        | Name of a credential entry for the source                                  |
| `target_credentials_ref`  | no        | Name of a credential entry for the destination                             |
| `source_insecure`         | no        | Skip TLS verification against the source registry (default: `false`)       |
| `destination_insecure`    | no        | Skip TLS verification against the destination registry (default: `false`)  |
| `source_ca_cert`          | no        | Directory containing a `ca.crt` trusted for the source registry            |
| `destination_ca_cert`     | no        | Directory containing a `ca.crt` trusted for the destination registry       |

Same `*_ca_cert` / `*_insecure` semantics as image resources (see above)
apply here, including to the legacy HTTP chart repository path. As for
images, an insecure OCI registry that does not answer over HTTPS is reached
over plain HTTP.

`source_registry` is classified as follows:

- `oci://host[/path]` is an OCI registry. Use this prefix for every OCI
  source, in particular private registries.
- Without `oci://`, the host (scheme, port and path ignored) is an OCI
  registry only if it is a well-known public registry (`docker.io`,
  `registry-1.docker.io`, `ghcr.io`, `gcr.io`, `quay.io`, `registry.gitlab.com`,
  `registry.k8s.io`, `public.ecr.aws`, and a few more) or ends in
  `.azurecr.io`, `.pkg.dev`, `.gcr.io` or `.ecr.aws`, or if it is a local host
  (`localhost`, `127.*`, `0.0.0.0`, `host.docker.internal`) written without
  `http://` or `https://`.
- Anything else is a legacy HTTP chart repository: `index.yaml` is read from
  `<source_registry>/index.yaml`, with `https://` assumed when no scheme is
  given. A `digest` listed there for a chart version must match the
  downloaded archive.

`destination_registry` is always treated as an OCI registry. The same host
string can therefore be OCI as a destination and an HTTP chart repository as
a source; write `oci://registry.corp` to pull charts back from a private
registry. An `http://` destination, or a local host written without
`https://`, is reached over plain HTTP.

```yaml
resources:
  - type: helm
    source_registry: registry-1.docker.io
    source_chart: bitnamicharts/postgresql
    destination_registry: internal-registry.corp
    destination_repo: charts
    # destination_chart: postgresql
    push_mode: skip
    versions:
      - "16.0.0"
      - "16\\..*" # Regex: matches all 16.x versions
```

The destination OCI artifact name is taken from the pulled chart's `Chart.yaml`, so vendor artifacts whose repository basename differs from the real chart name are corrected automatically:

```yaml
resources:
  - type: helm
    source_registry: registry.suse.com
    source_chart: private-registry/1.2/private-registry-helm
    destination_registry: internal-registry.corp
    destination_repo: platform-charts
    versions:
      - "1.2.1"
```

Set `destination_chart` only to explicitly override the name from `Chart.yaml`.
The override changes the OCI artifact basename, chart metadata, and archive directory together.

### Git (`type: git`)

Sync Git repositories between hosting services via HTTPS or SSH.

| Field                     | Required  | Description                                                           |
| ------------------------- | --------- | --------------------------------------------------------------------- |
| `type`                    | yes       | `git`                                                                 |
| `source_repo`             | yes       | Source repository URL (HTTPS or SSH)                                  |
| `destination_repo`        | yes       | Destination repository URL (HTTPS or SSH)                             |
| `refs`                    | yes       | Branches and tags to sync, by short or full name (supports regex patterns, matched against short names) |
| `push_mode`               | no        | `skip` (default), `force` or `update` ([Push Modes](#push-modes))     |
| `source_credentials_ref`  | no        | Name of a credential entry for the source                             |
| `target_credentials_ref`  | no        | Name of a credential entry for the destination                        |

**Push modes for git:**

| Mode     | Behavior                                                                        |
| -------- | ------------------------------------------------------------------------------- |
| `skip`   | Skip if the ref already exists at the destination                               |
| `force`  | Force push the ref (overwrites the remote ref unconditionally)                  |
| `update` | Force push the ref only when it points to a different object than at the source |

```yaml
resources:
  - type: git
    source_repo: git@github.com:org/project.git
    destination_repo: git@internal-git.corp:mirror/project.git
    push_mode: skip
    source_credentials_ref: github-ssh
    target_credentials_ref: internal-git-ssh
    refs:
      - "main"
      - "release/.*" # Regex: all release branches
      - "v[0-9]+\\..*" # Regex: all version tags
```

## Push Modes

`push_mode` decides what happens to a version that already exists at the destination.
A version that is absent is always copied, whatever the mode.

| Mode                        | Existing version                                                                                      |
| --------------------------- | ----------------------------------------------------------------------------------------------------- |
| `skip` (default)            | Left alone and reported as `skipped`. Its content is not checked.                                     |
| `force` (alias `overwrite`) | Copied again on every run.                                                                            |
| `update`                    | Compared with the source and copied only when the content differs; otherwise reported as `unchanged`. |

`update` keeps mutable tags such as `latest`, and branches that move on, in step with the source without rewriting every artifact on every run.
What it compares depends on the resource type:

| Type    | Compared                                                                                        |
| ------- | ----------------------------------------------------------------------------------------------- |
| `image` | The manifest digest of the tag at source and destination                                        |
| `helm`  | The digest of the chart archive (`.tgz`) at the source with the one recorded at the destination |
| `git`   | The object the ref points to: the commit, or the tag object of an annotated tag                 |
| `file`  | The configured `sha256` with the `X-Checksum-Sha256` the destination reports                    |

Details per type:

- **Images.**
  Without `platforms` filtering, the copy preserves the source manifest, so the digests are compared directly.
  With `platforms` (including the default `linux/amd64`), the destination index lists only the copied platforms and never has the digest of the source index.
  The images themselves are copied unchanged, so `update` then compares the image manifests of the selected platforms at the source with those the destination index lists.
- **Helm charts.**
  The source digest comes from the chart layer of the OCI manifest, or from the `digest` that `index.yaml` lists for the version; a chart without one is downloaded and hashed.
  The pushed chart is repackaged (to apply `destination_chart` and normalize the archive), so its own digest never equals the source's.
  Instead, every chart airgapper pushes records the digest of its source archive in the manifest annotation `com.github.fullstacks-gmbh.airgapper.source.digest`, and `update` compares with that.
  A chart pushed without the annotation, by another tool or an older airgapper, counts as changed and is replaced once.
  A chart that is only re-pushed at the source with new manifest metadata, such as a creation time, counts as unchanged.
- **Git refs.**
  `update` compares what the push transfers: the commit of a branch or lightweight tag, the tag object of an annotated tag.
  A ref that differs is force-pushed, so a rewritten source branch and a moved tag are followed, as with `force`.
- **Files.**
  `update` requires `sha256`, the content the destination is compared with; configuration validation rejects it otherwise.
  The destination's checksum is read from the `X-Checksum-Sha256` header of its HEAD response, as Artifactory sends it.
  A destination that reports no checksum cannot be shown to match, so its file is replaced on every run.

Comparing reads the source with lookups only (a manifest request, `git ls-remote`, or `index.yaml`); nothing is downloaded for it, except a chart whose `index.yaml` entry has no digest.
Images, charts and files are compared only when the version already exists at the destination.

The result reports each version as `synced` (copied, or `updated (content differs)`), `skipped`, `unchanged`, or `failed`, and the summary counts `unchanged` separately.
A dry run reports `dry-run: would sync`, `dry-run: would update (content differs)` or `dry-run: would skip (unchanged)` for each version.
Versions a dry run would write count as `skipped`; versions that are already up to date count as `unchanged`.

```yaml
resources:
  - type: image
    source: docker.io/library/nginx
    destination: registry.internal.corp/mirror/nginx
    push_mode: update   # re-copy "latest" only when it moved upstream
    tags:
      - "latest"
```

## Scanner Configuration

Scanners are external commands that run before an artifact is pushed to the destination.
They are defined in the `scanners` section and referenced by name in resources via `scanner_ref`.

| Field           | Required  | Default  | Description                                     |
| --------------- | --------- | -------- | ----------------------------------------------- |
| `name`          | yes       |          | Unique identifier, referenced by `scanner_ref`  |
| `command`       | yes       |          | Command template with placeholders (no shell)   |
| `success_code`  | no        | `0`      | Exit code that indicates a passing scan         |
| `timeout`       | no        | `300`    | Maximum execution time in seconds               |

The `command` is split into arguments (single and double quotes and backslash escapes group words) and run directly, not through a shell: pipes, `&&`, redirects, globs and `$VAR` are passed to the program literally.
If you need shell features, run a shell explicitly and pass placeholders as positional arguments rather than inside the script, so that a value from the source cannot inject shell code.
The shell's exit code decides the scan, so avoid pipelines that hide the scanner's exit code:

```yaml
command: "sh -c 'trivy image --exit-code 1 \"$1\" > /tmp/trivy-report.txt' sh {source}"
```

On timeout the scanner and every process it started are killed, and the version fails as "could not run" rather than as rejected.

### Command Placeholders

The command string supports placeholders that are substituted with artifact metadata at runtime:

| Placeholder     | Substituted With                                                                                                         |
| --------------- | ------------------------------------------------------------------------------------------------------------------------ |
| `{registry}`    | Registry hostname (e.g., `docker.io`); empty for Git                                                                     |
| `{repository}`  | Repository path (e.g., `library/ubuntu`); the clone URL for Git                                                          |
| `{tag}`         | Tag, version, or ref being synced                                                                                        |
| `{digest}`      | Pin of the version (e.g., `sha256:...`, or a commit ID for Git); see [When a Scanner Runs](#when-a-scanner-runs)         |
| `{source}`      | Source reference pinned to `{digest}`: `{registry}/{repository}@{digest}` (e.g., `docker.io/library/ubuntu@sha256:...`)  |
| `{type}`        | Resource type (`image`, `helm`, `git`)                                                                                   |

Image names are normalized as Docker does: a source of `ubuntu` gives `{registry}` `docker.io` and `{repository}` `library/ubuntu`.
For Helm charts `{registry}` is the configured `source_registry` as written, for example `oci://ghcr.io/org`.

`{source}` used to end in `:{tag}`; it now names the scanned content by digest, a form container tools such as `docker`, `skopeo`, `trivy` and `grype` accept.
For Git it reads `<clone URL>@<commit>`; tools that take the repository and the commit separately get them from `{repository}` and `{digest}`.
Templates built from `{registry}`, `{repository}` and `{tag}` keep working unchanged, but they make the scanner resolve the tag again, which may by then point to other content than the one that is copied.
Prefer `{source}` or `{registry}/{repository}@{digest}`.

### When a Scanner Runs

A scanner runs only for a version that is about to be written: one that is missing at the destination, any existing one with `push_mode: force`, and an existing one whose content differs with `push_mode: update`.
A version that is skipped or unchanged is not scanned, so a CVE published after a version was mirrored does not fail later runs that would not push it again.
A version the scanner rejects, or that it cannot scan at all, is reported as failed and not written.
A dry run scans the versions it would write and reports the scanner's verdict, but writes nothing.

Before the scan, each version is pinned to immutable content, and the copy uses exactly that content, so a tag that moves between the scan and the copy cannot slip unscanned content into the mirror:

| Type                         | Pin (`{digest}`)                                                          | What is copied                                                                                    |
| ---------------------------- | ------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------- |
| Image                        | Manifest digest of the tag (the index digest for a multi-platform image)  | The image by that digest, then tagged at the destination                                          |
| Helm chart, OCI registry     | Manifest digest of the chart version                                      | The chart pulled by that digest                                                                   |
| Helm chart, HTTP repository  | SHA-256 of the chart archive                                              | The same downloaded archive that the digest was computed of                                       |
| Git ref                      | Commit ID (for an annotated tag, the tagged commit)                       | The ref as resolved before the scan; the ref fails if that commit is no longer reachable from it  |

An HTTP chart repository has no reference by digest, so a scanner that downloads the chart itself can compare its SHA-256 with `{digest}`.

An image resource with `policy_path` is copied from its tag rather than by digest, so a signature's identity is still matched against the tag (a digest reference would loosen the default `matchRepoDigestOrExact` identity to the whole repository).
The copy then proceeds only while the tag still serves the scanned digest; if the tag moved after the scan, the version fails and is picked up by the next run.

Versions found by pattern expansion come from the remote and are untrusted; a git ref may contain `$(...)` or `;`.
A placeholder is therefore only substituted if its value consists of letters, digits and `. _ / + @ : % ~ = , -` and does not start with `-`.
Otherwise the version fails as "could not run" and the command is not started.
Each value is also passed to the scanner in an environment variable, whatever it contains: `AIRGAPPER_SCAN_REGISTRY`, `AIRGAPPER_SCAN_REPOSITORY`, `AIRGAPPER_SCAN_TAG`, `AIRGAPPER_SCAN_SOURCE`, `AIRGAPPER_SCAN_DIGEST` and `AIRGAPPER_SCAN_TYPE`.
Use these, double-quoted, when the command runs a shell: `sh -c 'trivy image "$AIRGAPPER_SCAN_SOURCE"'`.

### Examples

```yaml
scanners:
  # Trivy vulnerability scanner
  - name: trivy
    command: "trivy image --exit-code 1 --severity HIGH,CRITICAL {source}"
    success_code: 0
    timeout: 300

  # Snyk container test
  - name: snyk
    command: "snyk container test {source} --severity-threshold=high"
    success_code: 0
    timeout: 600

  # Custom compliance check
  - name: compliance
    command: "/opt/tools/check-policy --image {source} --type {type}"
    success_code: 0
    timeout: 120
```

## Regex Patterns for Tags, Versions, and Refs

A version/tag/ref string is treated as a **regex pattern** if it contains any of these characters: `*`, `+`, `[`, `]`, `{`, `}`, `(`, `)`, `\`, `^`, `$`, `|`, `?`.

SemVer values with build metadata, such as `108.0.1+up2.8.10`, are treated as literal versions even though they contain `+`.

When a pattern is detected:

1. The tool calls `ListVersions()` to get all available versions from the source.
2. If the entry itself is one of the available versions, it is taken literally and selects only that version.
   Git allows ref names such as `fix(ui)`, `release-1.0+hotfix` or `feature/c++` that contain these characters; they are mirrored as written.
3. Otherwise the pattern is compiled as a Go `regexp` (an entry that is neither an available version nor a valid regular expression fails the resource).
4. Only full matches are returned (the pattern is wrapped as `^(?:pattern)$`, so `a|b` matches `a` or `b` as a whole).
5. Matched versions are added to the sync list.

Every version is synced, scanned and counted once, even when a literal entry and a pattern, or two patterns, select it.
A pattern that matches nothing is not an error, since it may legitimately match nothing yet, but it is logged as a warning (with the resource and the pattern) and its `read` entry in the dry-run operation log says `none matched`.

### Examples

| Pattern             | Matches                                                 |
| ------------------- | ------------------------------------------------------- |
| `v1\\..*`           | `v1.0.0`, `v1.2.3`, `v1.99.0`                           |
| `v[0-9]+\\..*`      | Any tag starting with `v` followed by digits and a dot  |
| `release/.*`        | `release/1.0`, `release/hotfix`, etc.                   |
| `main`              | Literal match: only `main`                              |
| `"22.04"`           | Literal match: only `22.04` (no regex metacharacters)   |
| `108.0.1+up2.8.10`  | Literal Helm/SemVer build metadata version              |
| `fix(ui)`           | Literal ref `fix(ui)` if the source has it, else regex  |

## Full Example

```yaml
scanners:
  - name: trivy
    command: "trivy image --exit-code 1 --severity HIGH,CRITICAL {source}"
    success_code: 0
    timeout: 300

resources:
  # Container images
  - type: image
    source: ubuntu
    destination: registry.internal.corp/mirror/ubuntu
    scanner_ref: trivy
    tags:
      - "22.04"
      - "24.04"
      - "latest"

  - type: image
    source: registry.example.com/team/app
    destination: registry.internal.corp/mirror/app
    push_mode: force
    source_credentials_ref: source-reg
    target_credentials_ref: internal-reg
    tags:
      - "v1\\..*"

  # Helm charts
  - type: helm
    source_registry: registry-1.docker.io
    source_chart: bitnamicharts/mariadb
    destination_registry: registry.internal.corp
    destination_repo: charts
    versions:
      - "20.2.1"
      - "20.2.0"
      - "20.1.1"

  - type: helm
    source_registry: neuvector.github.io/neuvector-helm
    source_chart: core
    destination_registry: registry.internal.corp
    destination_repo: charts/neuvector
    versions:
      - "2\\..*"

  # Git repositories
  - type: git
    source_repo: git@github.com:org/project.git
    destination_repo: git@internal-git.corp:mirror/project.git
    push_mode: skip
    refs:
      - "main"
      - "release/.*"
      - "v[0-9]+\\..*"

  - type: git
    source_repo: https://github.com/org/another-project.git
    destination_repo: https://internal-git.corp/mirror/another-project.git
    push_mode: update
    refs:
      - "main"
      - "v.*"
```
