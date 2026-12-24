# GitHub Actions Integration

Universal Airgapper provides a reusable workflow that you can call from any GitHub Actions pipeline.

## Reusable Workflow

The workflow is located at `.github/workflows/universal-airgapper.yml` in this repository.
It runs the airgapper container image, checks out your repository, writes credentials from a secret, and executes the sync.

## How to Use

Call the reusable workflow from your repository's workflow file:

```yaml
name: Sync Artifacts

on:
  workflow_dispatch:           # Manual trigger
  schedule:
    - cron: "0 0,12 * * *"    # Twice daily

jobs:
  sync:
    uses: fullstacks-gmbh/airgapper/.github/workflows/universal-airgapper.yml@main
    with:
      config-folder: ${{ github.workspace }}/configs
    secrets:
      GHCR_PAT: ${{ secrets.GHCR_PAT }}
      AIRGAPPER_CREDENTIALS: ${{ secrets.UNIVERSAL_AIRGAPPER_CREDS }}
```

## Inputs

All inputs are optional and have sensible defaults.

| Input                      | Type    | Default                      | Description                                                      |
| -------------------------- | ------- | ---------------------------- | ---------------------------------------------------------------- |
| `job-name`                 | string  | `airgapper`                  | Display name for the job in the Actions UI                       |
| `image_registry`           | string  | `ghcr.io`                    | Container registry hosting the airgapper image                   |
| `image_name`               | string  | `fullstacks-gmbh/airgapper`  | Image name (without registry or tag)                             |
| `image_tag`                | string  | `latest`                     | Image tag to use                                                 |
| `image_pull_policy`        | string  | `always`                     | `docker create --pull` value: `always`, `missing`, or `never`    |
| `config-folder`            | string  | (workspace)                  | Path to folder containing `*.config.airgapper.yaml` files        |
| `debug`                    | string  | `""`                         | Set to `--debug` to enable debug logging                         |
| `credentials-secret-name`  | string  | `UNIVERSAL_AIRGAPPER_CREDS`  | Legacy secret lookup when `AIRGAPPER_CREDENTIALS` is not mapped  |

## Secrets

| Secret                   | Required  | Description                                                                                             |
| ------------------------ | --------- | ------------------------------------------------------------------------------------------------------- |
| `GHCR_PAT`               | yes       | Personal access token with `read:packages` scope, used to pull the airgapper container image from GHCR  |
| `AIRGAPPER_CREDENTIALS`  | yes       | Full airgapper credential YAML; the job fails without it unless the legacy secret below is inherited    |

Map the repository secret containing the credential YAML to the reusable workflow's `AIRGAPPER_CREDENTIALS` secret, as shown in the examples.

The workflow declares `AIRGAPPER_CREDENTIALS` as optional only for backward compatibility.
When it is not passed, the workflow falls back to the caller's secret named by `credentials-secret-name` (default `UNIVERSAL_AIRGAPPER_CREDS`), which a reusable workflow can only see when the caller uses `secrets: inherit`.
If neither provides a value, the job stops with `The airgapper credentials secret is empty` and exit code `2`.
If your resources need no credentials, pass a credential YAML without entries, such as `image: []`.

## How It Works

1. The job runs on `ubuntu-24.04` inside the airgapper container image.
2. It checks out your repository (so config files in the repo are available).
3. It validates and lists the matching config files without printing their contents.
4. It writes the credential secret to a permission-restricted temporary file.
5. It runs `/airgapper sync` with the provided config folder and credentials file.

## Examples

### Minimal

```yaml
jobs:
  sync:
    uses: fullstacks-gmbh/airgapper/.github/workflows/universal-airgapper.yml@main
    secrets:
      GHCR_PAT: ${{ secrets.GHCR_PAT }}
      AIRGAPPER_CREDENTIALS: ${{ secrets.UNIVERSAL_AIRGAPPER_CREDS }}
```

Config files are expected at the repository root (`*.config.airgapper.yaml`).
Credentials are read from the `UNIVERSAL_AIRGAPPER_CREDS` secret.

### With Custom Config Folder and Debug

```yaml
jobs:
  sync:
    uses: fullstacks-gmbh/airgapper/.github/workflows/universal-airgapper.yml@main
    with:
      config-folder: ${{ github.workspace }}/airgapper-configs
      debug: "--debug"
    secrets:
      GHCR_PAT: ${{ secrets.GHCR_PAT }}
      AIRGAPPER_CREDENTIALS: ${{ secrets.UNIVERSAL_AIRGAPPER_CREDS }}
```

### With Custom Image Tag

Pin to a specific release instead of `latest`:

```yaml
jobs:
  sync:
    uses: fullstacks-gmbh/airgapper/.github/workflows/universal-airgapper.yml@main
    with:
      image_tag: "1.0.0"
    secrets:
      GHCR_PAT: ${{ secrets.GHCR_PAT }}
      AIRGAPPER_CREDENTIALS: ${{ secrets.UNIVERSAL_AIRGAPPER_CREDS }}
```

### With a Different Credentials Secret

If your credential YAML is stored in a differently named secret:

```yaml
jobs:
  sync:
    uses: fullstacks-gmbh/airgapper/.github/workflows/universal-airgapper.yml@main
    secrets:
      GHCR_PAT: ${{ secrets.GHCR_PAT }}
      AIRGAPPER_CREDENTIALS: ${{ secrets.MY_AIRGAPPER_CREDS }}
```

## Setting Up Secrets

### GHCR_PAT

Create a personal access token with `read:packages` scope at [GitHub Settings > Developer settings > Personal access tokens](https://github.com/settings/tokens).
Add it as a repository secret named `GHCR_PAT`.

### UNIVERSAL_AIRGAPPER_CREDS

Store your credential YAML as a repository secret.
The full YAML content goes into the secret value:

```yaml
image:
  - name: registry.example.com
    username: myuser
    password: mytoken
helm:
  - name: chart-registry.example.com
    username: helmuser
    password: helmpass
git:
  - name: github.com
    username: git
    password: ghp_xxxxxxxxxxxx
```

Go to **Settings > Secrets and variables > Actions > New repository secret**, name it `UNIVERSAL_AIRGAPPER_CREDS`, and paste the YAML content.

## Pull request container images

The repository's `ci.yml` publishes a multi-architecture preview image to
`ghcr.io/fullstacks-gmbh/airgapper` after lint, tests, and the binary build pass
for a pull request targeting `main`. Publishing runs for branches in this
repository; fork and Dependabot PRs keep the existing checks but skip publishing.
The job uses `GITHUB_TOKEN` with job-scoped `packages: write` permission.

Each build checks out the PR head commit and publishes three tags:

- `pr-<number>` follows the latest successful build of that PR.
- `pr-<number>-<full-head-commit-sha>` identifies the build's source commit.
- `pr-<number>-<full-head-commit-sha>-run-<run-id>-<attempt>` retains the identity
  of each workflow attempt, so reruns remain attributable for cleanup.

For example, set `image_tag: pr-123` when using the reusable GitHub workflow or
the GitLab CI component to run `ghcr.io/fullstacks-gmbh/airgapper:pr-123`. Images support `linux/amd64` and `linux/arm64`.
Preview images are unsigned; signing remains part of the release workflow.
PR publishing does not change version tags or `latest`.


### Automatic cleanup when a PR closes

`cleanup-pr-images.yml` handles closed PRs targeting `main`, including merged
PRs. It runs `scripts/cleanup_pr_images.py` from the trusted base commit using
`pull_request_target`; it never executes the PR head or downloads PR artifacts.
The workflow must be present on `main` to become active.

Cleanup enumerates every package-version page, selects this PR's exact preview
tags (including commit and run tags), inspects the OCI/Docker manifest graph,
and deletes the matching versions plus their exclusively owned, untagged platform
and attestation manifests. It preserves versions with release/other-PR tags and
manifests referenced by any retained version. Unrelated untagged images are left
alone. If reference inspection fails, no deletions begin. Tags are rechecked
before each deletion to preserve versions promoted after the initial listing.
GHCR handles garbage collection of container layers.

Publishing and cleanup share a per-PR concurrency lock. A publisher queued after
cleanup rechecks the PR state and skips pushing once the PR has closed. Cleanup
also rechecks PR state, so reopening a PR before cleanup starts prevents deletion.
Reopening a PR triggers the normal CI workflow and can publish a fresh preview.

The job uses `GITHUB_TOKEN` with `packages: write`, plus read access to repository
contents and PRs. The repository needs admin access to its GHCR package (normally
granted when publishing through `GITHUB_TOKEN`). No PAT is required. GitHub may
refuse deletion of public versions with over 5,000 downloads; API failures fail
the workflow. See [GitHub's package deletion documentation](https://docs.github.com/en/packages/learn-github-packages/deleting-and-restoring-a-package).

PR tags are temporary. Switch downstream pipelines to a release image before
closing their PR; a pipeline still referencing `pr-48` cannot pull it after cleanup.
Cleanup affects GHCR only, not copies already mirrored to Harbor or Artifactory,
Actions caches, or workflow artifacts.

Run the cleanup regression tests without contacting GitHub or GHCR:

```sh
python3 -B -m unittest discover -s scripts -p 'test_*.py' -v
```
