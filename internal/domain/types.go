package domain

import (
	"context"
	"log/slog"
)

// Resource represents a single artifact to synchronize, parsed from the
// configuration file. It is the primary input to the sync engine.
type Resource struct {
	// SHA256 optionally pins the expected content digest for a file resource.
	SHA256 string

	// Type identifies the artifact kind (image, helm, git, file).
	Type ResourceType

	// Source is the origin endpoint from which the artifact is pulled.
	Source Endpoint

	// Destination is the target endpoint to which the artifact is pushed.
	Destination Endpoint

	// DestinationChart optionally overrides the chart name used at the
	// destination for Helm resources. When empty, the source chart name is
	// preserved.
	DestinationChart string

	// Versions lists the tags, chart versions, or git refs to sync.
	// Entries may be literal values or regex patterns.
	Versions []string

	// PushMode controls behaviour when the artifact already exists at the
	// destination: skip, force (alias overwrite), or update.
	PushMode PushMode

	// ScannerRef is the optional name of a scanner to run before syncing.
	ScannerRef string

	// PolicyPath is the optional filesystem path to a containers/image
	// signature verification policy (policy.json). Empty means accept any
	// image unverified, preserving the pre-existing default. Image resources
	// only; ignored for other resource types.
	PolicyPath string

	// Platforms selects which entries of a multi-platform image index are
	// copied. The destination index is reduced to the copied entries. Empty
	// means every platform is copied. Image resources only; single-platform
	// images are copied unchanged.
	Platforms []Platform

	// SourceCredentialsRef is the optional name of the credential entry used
	// to authenticate against the source.
	SourceCredentialsRef string

	// TargetCredentialsRef is the optional name of the credential entry used
	// to authenticate against the destination.
	TargetCredentialsRef string
}

// Platform identifies an image platform by operating system and CPU
// architecture, e.g. linux/amd64. Variants are not distinguished: every
// variant of a matching architecture is selected.
type Platform struct {
	OS           string
	Architecture string
}

// String returns the platform in os/architecture form.
func (p Platform) String() string {
	return p.OS + "/" + p.Architecture
}

// Endpoint represents a registry or repository location.
type Endpoint struct {
	// Registry is the hostname of the registry (e.g. "registry-1.docker.io").
	// For git resources this may be empty; the full URL is stored in Repository.
	Registry string

	// Repository is the path within the registry (e.g. "library/ubuntu") or,
	// for git resources, the full clone URL (HTTPS or SSH).
	Repository string

	// Insecure skips TLS certificate verification (and, for Helm, forces
	// plain HTTP) when talking to this endpoint. Used for private registries
	// behind a self-signed or untrusted CA. Defaults to false. Prefer CACert
	// when possible: it keeps verification on instead of switching it off.
	Insecure bool

	// CACertPath is the filesystem path to a directory containing a "ca.crt"
	// file trusted for this endpoint, in addition to the system pool
	// (following the Docker host-cert-directory convention used by
	// types.SystemContext.DockerCertPath). Used for private registries
	// behind a self-signed or internal CA without disabling verification.
	// Empty means use the system trust store only.
	CACertPath string
}

// String returns a human-readable representation of the endpoint.
func (e Endpoint) String() string {
	if e.Registry == "" {
		return e.Repository
	}
	return e.Registry + "/" + e.Repository
}

// SyncOptions carries runtime settings that apply to all sync operations.
type SyncOptions struct {
	// DryRun disables all write/push operations when set to true.
	DryRun bool

	// Credentials provides access to the credential store for resolving
	// authentication data.
	Credentials CredentialStore

	// Logger is the structured logger for the current sync run.
	Logger *slog.Logger

	// Scan, when set, vets each artifact before it is written; see ScanFunc.
	// The sync engine sets it for resources that reference a scanner.
	Scan ScanFunc
}

// ScanArtifact runs the Scan hook on artifact and returns its verdict. Without
// a hook every artifact passes.
func (o SyncOptions) ScanArtifact(ctx context.Context, artifact ArtifactRef) error {
	if o.Scan == nil {
		return nil
	}
	return o.Scan(ctx, artifact)
}

// SyncResult reports the outcome of syncing a single resource across all its
// versions.
type SyncResult struct {
	// Resource is the resource that was synced.
	Resource Resource

	// Synced contains versions that were successfully copied.
	Synced []VersionResult

	// Skipped contains versions that were skipped (already present or dry-run).
	Skipped []VersionResult

	// Unchanged contains versions whose destination content already matched
	// the source, so nothing was written (push_mode update).
	Unchanged []VersionResult

	// Failed contains versions that failed to sync.
	Failed []VersionResult

	// Operations records every discrete operation performed for this resource.
	Operations []OperationRecord
}

// TotalCount returns the total number of versions processed.
func (sr *SyncResult) TotalCount() int {
	return len(sr.Synced) + len(sr.Skipped) + len(sr.Unchanged) + len(sr.Failed)
}

// VersionResults returns every version result in reporting order: synced,
// skipped, unchanged, then failed.
func (sr *SyncResult) VersionResults() []VersionResult {
	all := make([]VersionResult, 0, sr.TotalCount())
	all = append(all, sr.Synced...)
	all = append(all, sr.Skipped...)
	all = append(all, sr.Unchanged...)
	return append(all, sr.Failed...)
}

// HasFailures returns true if any version failed to sync.
func (sr *SyncResult) HasFailures() bool {
	return len(sr.Failed) > 0
}

// VersionResult represents the outcome of syncing a single version/tag/ref.
type VersionResult struct {
	// Version is the tag, chart version, or git ref that was processed.
	Version string

	// Status is the outcome: synced, skipped, unchanged, or failed.
	Status SyncStatus

	// Error is non-nil only when Status is SyncStatusFailed.
	Error error

	// Message is a human-readable explanation of the outcome.
	Message string
}

// ArtifactRef identifies a specific artifact for scanning. It provides enough
// information for a scanner command to construct its target reference.
type ArtifactRef struct {
	// Type is the resource type (image, helm, git, file).
	Type ResourceType

	// Registry is the hostname of the registry.
	Registry string

	// Repository is the path within the registry.
	Repository string

	// Version is the specific tag, chart version, or git ref.
	Version string

	// Digest pins Version to the exact content that is about to be copied:
	// the manifest digest of an image or OCI chart ("sha256:..."), the
	// SHA-256 of a chart archive from an HTTP repository ("sha256:..."), or
	// the commit ID of a git ref. Empty when no pin is known.
	Digest string
}

// FullRef returns the complete artifact reference string. A pinned artifact
// is referenced by digest ("registry.example.com/repo/image@sha256:..."), so
// a tool that fetches it gets exactly the content that is copied; otherwise
// by version ("registry.example.com/repo/image:v1.0.0").
func (ar ArtifactRef) FullRef() string {
	base := ar.Repository
	if ar.Registry != "" {
		base = ar.Registry + "/" + ar.Repository
	}
	if ar.Digest != "" {
		return base + "@" + ar.Digest
	}
	return base + ":" + ar.Version
}

// ScanResult represents the outcome of a security scan executed by an external
// scanner command.
type ScanResult struct {
	// Passed is true when the scanner exit code matched the configured success code.
	Passed bool

	// Output is the captured stdout of the scanner command.
	Output string

	// ErrorOutput is the captured stderr of the scanner command.
	ErrorOutput string

	// ExitCode is the actual exit code returned by the scanner process.
	ExitCode int
}

// OperationType categorizes individual operations performed during a sync run.
type OperationType string

const (
	// OpRead indicates a list-versions call against the source.
	OpRead OperationType = "read"
	// OpPull indicates an artifact was pulled from the source.
	OpPull OperationType = "pull"
	// OpPush indicates an artifact was pushed to the destination.
	OpPush OperationType = "push"
	// OpSkip indicates a version was skipped (already exists at destination).
	OpSkip OperationType = "skip"
	// OpUnchanged indicates a version was left alone because the destination
	// already holds the same content (push_mode update).
	OpUnchanged OperationType = "unchanged"
	// OpOverwrite indicates an existing artifact was overwritten: by a force
	// push, or by push_mode update because its content differed.
	OpOverwrite OperationType = "overwrite"
	// OpFail indicates an operation failed.
	OpFail OperationType = "fail"
)

// OperationRecord captures a single discrete operation performed during sync.
type OperationRecord struct {
	// ResourceType is the type of artifact involved.
	ResourceType ResourceType
	// Operation is the kind of operation performed.
	Operation OperationType
	// Source is the source reference string.
	Source string
	// Destination is the destination reference string.
	Destination string
	// Version is the tag, chart version, or git ref.
	Version string
	// Message is a human-readable description of what happened.
	Message string
}

// Credential holds authentication data for a registry, repository, or service.
type Credential struct {
	// Name is the credential identifier, used for reference lookups.
	Name string

	// Type identifies the service this credential is for (image, helm, git, file).
	Type CredentialType

	// Username is the authentication username. May be empty for SSH-only auth.
	Username string

	// Password is the authentication password or token. May be empty for
	// SSH-only auth. For Azure Repos HTTPS, this is an environment variable
	// name containing the Authorization header.
	Password string

	// SSHKeyPath is the filesystem path to an SSH private key file. Used for
	// git SSH authentication. Empty when not applicable.
	SSHKeyPath string
}
