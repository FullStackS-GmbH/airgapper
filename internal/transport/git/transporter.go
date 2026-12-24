package git

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	airtransport "github.com/fullstacks-gmbh/airgapper/internal/transport"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// azureReposAuthSentinel is a magic username signalling the Azure Repos HTTPS
// workaround: the credential's Password field holds the name of an environment
// variable that contains the actual Authorization value.
const azureReposAuthSentinel = "AzureReposAuthnSucks"

// Transporter handles synchronization of Git repositories between remotes. It
// supports HTTPS (with basic auth), SSH (with key files), and Azure Repos
// authentication patterns.
type Transporter struct {
	logger *slog.Logger
	retry  retry.Policy
}

// WithRetry sets the retry policy for network calls and returns t.
func (t *Transporter) WithRetry(p retry.Policy) *Transporter {
	t.retry = p
	return t
}

// New creates a new Git Transporter with the given logger.
func New(logger *slog.Logger) *Transporter {
	return &Transporter{logger: logger}
}

// Type returns domain.ResourceTypeGit.
func (t *Transporter) Type() domain.ResourceType {
	return domain.ResourceTypeGit
}

// Sync copies Git refs from source to destination for each ref listed in the
// resource. It respects the PushMode and DryRun settings.
func (t *Transporter) Sync(ctx context.Context, resource domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
	logger := opts.Logger
	if logger == nil {
		logger = t.logger
	}

	run := &syncRun{}
	defer run.close()

	result := airtransport.SyncVersions(resource.Versions, func(ref string) (domain.VersionResult, []domain.OperationRecord) {
		return t.syncRef(ctx, run, resource, ref, opts, logger)
	})
	result.Resource = resource

	return result, nil
}

// syncRun holds state shared by the refs of one resource: the source ref list
// and a single bare working repository, so the source is not cloned once per
// ref. Objects fetched for one ref are reused by the next.
type syncRun struct {
	srcRefs   []*plumbing.Reference
	srcListed bool
	dir       string
	repo      *gogit.Repository
}

// close removes the working repository, if one was created.
func (r *syncRun) close() {
	if r.dir != "" {
		_ = os.RemoveAll(r.dir)
	}
}

// workRepo returns the working repository, creating it on first use with the
// source as remote "origin" and the destination as remote "target".
func (r *syncRun) workRepo(resource domain.Resource) (*gogit.Repository, error) {
	if r.repo != nil {
		return r.repo, nil
	}
	dir, err := os.MkdirTemp("", "airgapper-git-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	r.dir = dir
	repo, err := gogit.PlainInit(dir, true)
	if err != nil {
		return nil, fmt.Errorf("init working repository: %w", err)
	}
	for name, url := range map[string]string{"origin": resource.Source.Repository, "target": resource.Destination.Repository} {
		if _, err := repo.CreateRemote(&config.RemoteConfig{Name: name, URLs: []string{url}}); err != nil {
			return nil, fmt.Errorf("add %s remote: %w", name, err)
		}
	}
	r.repo = repo
	return repo, nil
}

// resolveRef resolves a configured ref against the source, listing its refs
// once per run. See findRef.
func (r *syncRun) resolveRef(ctx context.Context, t *Transporter, endpoint domain.Endpoint, ref string, creds *domain.Credential) (*plumbing.Reference, error) {
	if !r.srcListed {
		refs, err := t.listRefs(ctx, endpoint, creds)
		if err != nil {
			return nil, fmt.Errorf("list source refs: %w", err)
		}
		r.srcRefs, r.srcListed = refs, true
	}
	found := findRef(r.srcRefs, ref)
	if found == nil {
		return nil, fmt.Errorf("ref %q not found at source: %w", ref, domain.ErrNotFound)
	}
	return found, nil
}

// commit returns the commit a source ref resolves to: the ref's own target, or
// for an annotated tag the commit the tag object points to, as advertised by
// the source ("refs/tags/v1^{}").
func (r *syncRun) commit(ref *plumbing.Reference) plumbing.Hash {
	peeled := ref.Name().String() + "^{}"
	for _, candidate := range r.srcRefs {
		if candidate.Name().String() == peeled {
			return candidate.Hash()
		}
	}
	return ref.Hash()
}

// findRef looks a configured ref up in a remote's advertised refs and returns
// nil when it is not there. Names starting with "refs/" must match exactly. A
// short name such as "main" or "v1.0" resolves to the branch of that name,
// else the tag, as git does.
func findRef(refs []*plumbing.Reference, ref string) *plumbing.Reference {
	candidates := []string{ref}
	if !strings.HasPrefix(ref, "refs/") {
		candidates = []string{"refs/heads/" + ref, "refs/tags/" + ref}
	}
	for _, name := range candidates {
		for _, candidate := range refs {
			if candidate.Name().String() == name {
				return candidate
			}
		}
	}
	return nil
}

// ResolveDigest returns the object ID (hex) that ref currently points to at
// endpoint, resolving short names as Sync does. For a branch or a lightweight
// tag it is the commit; for an annotated tag it is the tag object, which is
// what a push transfers and what push_mode update compares. A ref that does
// not exist yields an error wrapping domain.ErrNotFound.
func (t *Transporter) ResolveDigest(ctx context.Context, endpoint domain.Endpoint, ref string, creds *domain.Credential) (string, error) {
	refs, err := t.listRefs(ctx, endpoint, creds)
	if err != nil {
		return "", err
	}
	found := findRef(refs, ref)
	if found == nil {
		return "", fmt.Errorf("ref %q not found: %w", ref, domain.ErrNotFound)
	}
	return found.Hash().String(), nil
}

// syncRef handles the sync logic for a single git ref.
func (t *Transporter) syncRef(ctx context.Context, run *syncRun, resource domain.Resource, ref string, opts domain.SyncOptions, logger *slog.Logger) (domain.VersionResult, []domain.OperationRecord) {
	logger = logger.With("ref", ref, "src", resource.Source.Repository, "dst", resource.Destination.Repository)

	op := func(operation domain.OperationType, msg string) domain.OperationRecord {
		return domain.OperationRecord{
			ResourceType: domain.ResourceTypeGit,
			Operation:    operation,
			Source:       resource.Source.Repository,
			Destination:  resource.Destination.Repository,
			Version:      ref,
			Message:      msg,
		}
	}

	// Resolve credentials.
	srcCred, err := registry.ResolveCredentials(resource.SourceCredentialsRef, gitHost(resource.Source), domain.CredentialTypeGit, opts.Credentials)
	if err != nil {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: fmt.Errorf("resolve source credentials: %w", err)},
			[]domain.OperationRecord{op(domain.OpFail, "resolve source credentials: "+err.Error())}
	}

	dstCred, err := registry.ResolveCredentials(resource.TargetCredentialsRef, gitHost(resource.Destination), domain.CredentialTypeGit, opts.Credentials)
	if err != nil {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: fmt.Errorf("resolve target credentials: %w", err)},
			[]domain.OperationRecord{op(domain.OpFail, "resolve target credentials: "+err.Error())}
	}

	failed := func(err error) (domain.VersionResult, []domain.OperationRecord) {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()},
			[]domain.OperationRecord{op(domain.OpFail, err.Error())}
	}

	// Resolve short names ("main", "v1.0") to full ref names at the source and
	// pin the ref to the object it points to now: the scan sees that commit and
	// exactly that object is pushed. A dry run resolves the ref the same way,
	// so it reports what a real run would do.
	srcRef, err := run.resolveRef(ctx, t, resource.Source, ref, srcCred)
	if err != nil {
		return failed(err)
	}
	fullRef := srcRef.Name().String()
	commit := run.commit(srcRef)
	logger = logger.With("full_ref", fullRef, "commit", commit.String())

	// Look the ref up at the destination under its full name. Update mode
	// compares what it points to on both sides: the commit, or the tag object
	// of an annotated tag, which is what the push transfers.
	dstRefs, err := t.listRefs(ctx, resource.Destination, dstCred)
	if err != nil {
		return failed(fmt.Errorf("check destination: %w", err))
	}
	dstRef := findRef(dstRefs, fullRef)
	action, err := airtransport.Plan(resource.PushMode, dstRef != nil, func() (bool, error) {
		logger.Debug("comparing ref targets", "src_hash", srcRef.Hash().String(), "dst_hash", dstRef.Hash().String())
		return srcRef.Hash() == dstRef.Hash(), nil
	})
	if err != nil {
		return failed(fmt.Errorf("compare with source: %w", err))
	}
	if action.Writes() {
		artifact := domain.ArtifactRef{Type: domain.ResourceTypeGit, Repository: resource.Source.Repository, Version: ref, Digest: commit.String()}
		if err := opts.ScanArtifact(ctx, artifact); err != nil {
			return failed(err)
		}
	}
	if vr, ops, done := airtransport.Settle(action, opts.DryRun, ref, logger, op); done {
		return vr, ops
	}

	srcAuth, err := credToTransportAuth(srcCred, resource.Source.Repository)
	if err != nil {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: fmt.Errorf("build source auth: %w", err)},
			[]domain.OperationRecord{op(domain.OpFail, "build source auth: "+err.Error())}
	}
	dstAuth, err := credToTransportAuth(dstCred, resource.Destination.Repository)
	if err != nil {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: fmt.Errorf("build destination auth: %w", err)},
			[]domain.OperationRecord{op(domain.OpFail, "build destination auth: "+err.Error())}
	}

	repo, err := run.workRepo(resource)
	if err != nil {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: err},
			[]domain.OperationRecord{op(domain.OpFail, err.Error())}
	}

	// Fetch only the target ref into the shared working repository.
	logger.Info("fetching ref from source repository")
	refSpec := config.RefSpec(fmt.Sprintf("+%s:%s", fullRef, fullRef))
	fetchErr := t.retry.Do(ctx, logger, "fetch ref", func() error {
		err := repo.FetchContext(ctx, &gogit.FetchOptions{
			RemoteName: "origin",
			RefSpecs:   []config.RefSpec{refSpec},
			Auth:       srcAuth,
			Tags:       gogit.NoTags,
		})
		if errors.Is(err, gogit.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	})
	if fetchErr != nil {
		logger.Error("failed to fetch from source", "error", fetchErr)
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: fmt.Errorf("fetch source: %w", fetchErr)},
			[]domain.OperationRecord{op(domain.OpFail, "fetch source: "+fetchErr.Error())}
	}

	if err := pinRef(repo, srcRef, logger); err != nil {
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()},
			[]domain.OperationRecord{op(domain.OpPull, "fetched from source"), op(domain.OpFail, err.Error())}
	}

	// Push the ref to the target remote. Replacing an existing ref, whether
	// forced or updated because it moved at the source, must be forced: the
	// source may have been rewritten, and git never moves a tag otherwise.
	logger.Info("pushing ref to destination")
	pushOpts := &gogit.PushOptions{
		RemoteName: "target",
		RefSpecs:   []config.RefSpec{config.RefSpec(fmt.Sprintf("%s:%s", fullRef, fullRef))},
		Auth:       dstAuth,
		Force:      action.Replaces(),
	}

	// An unchanged ref is not a failure: the destination already holds it.
	pushErr := t.retry.Do(ctx, logger, "push ref", func() error {
		err := repo.PushContext(ctx, pushOpts)
		if errors.Is(err, gogit.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	})
	if err := pushErr; err != nil {
		logger.Error("failed to push to destination", "error", err)
		return domain.VersionResult{Version: ref, Status: domain.SyncStatusFailed, Error: fmt.Errorf("push to destination: %w", err)},
			[]domain.OperationRecord{op(domain.OpPull, "fetched from source"), op(domain.OpFail, "push to destination: "+err.Error())}
	}

	logger.Info("ref synced successfully")

	vr, written := airtransport.Written(action, ref, "pushed", op)
	return vr, []domain.OperationRecord{op(domain.OpPull, "fetched from source at "+srcRef.Hash().String()), written}
}

// pinRef points the working repository's copy of the fetched ref back at the
// object the ref was resolved to before the fetch, the one that was scanned,
// so the push sends exactly that object even if the ref moved at the source
// in between. A ref that moved without keeping the pinned object reachable,
// such as a rewritten branch or a re-created tag, fails instead.
func pinRef(repo *gogit.Repository, pinned *plumbing.Reference, logger *slog.Logger) error {
	name, pin := pinned.Name(), pinned.Hash()
	if fetched, err := repo.Reference(name, false); err == nil && fetched.Hash() != pin {
		logger.Warn("ref moved at the source after it was resolved; pushing the resolved object",
			"resolved", pin.String(), "fetched", fetched.Hash().String())
	}
	if _, err := repo.Storer.EncodedObject(plumbing.AnyObject, pin); err != nil {
		return fmt.Errorf("ref %s moved at the source and %s is no longer reachable from it: %w", name, pin, err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(name, pin)); err != nil {
		return fmt.Errorf("pin ref %s to %s: %w", name, pin, err)
	}
	return nil
}

// listRefs lists the refs of a remote without cloning it.
func (t *Transporter) listRefs(ctx context.Context, endpoint domain.Endpoint, creds *domain.Credential) ([]*plumbing.Reference, error) {
	auth, err := credToTransportAuth(creds, endpoint.Repository)
	if err != nil {
		return nil, fmt.Errorf("build auth: %w", err)
	}

	rem := gogit.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "probe",
		URLs: []string{endpoint.Repository},
	})

	var refs []*plumbing.Reference
	err = t.retry.Do(ctx, t.logger, "list refs", func() (err error) {
		// Peeled entries ("refs/tags/v1^{}") name the commit of an annotated
		// tag; their names never match a configured ref.
		refs, err = rem.ListContext(ctx, &gogit.ListOptions{Auth: auth, PeelingOption: gogit.AppendPeeled})
		return err
	})
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list remote refs: %w", err)
	}
	return refs, nil
}

// Exists checks whether a specific ref exists at the given endpoint by listing
// remote refs without cloning. It returns true if the ref is found.
func (t *Transporter) Exists(ctx context.Context, endpoint domain.Endpoint, version string, creds *domain.Credential) (bool, error) {
	refs, err := t.listRefs(ctx, endpoint, creds)
	if err != nil {
		return false, err
	}

	for _, ref := range refs {
		if ref.Name().String() == version || ref.Name().Short() == version {
			return true, nil
		}
	}

	return false, nil
}

// ListVersions returns the branches and tags available at the given endpoint
// by short name (e.g. "main", "v1.0"), the form used in the configuration. A
// branch and a tag with the same name are listed once; Sync resolves such a
// name to the branch.
func (t *Transporter) ListVersions(ctx context.Context, endpoint domain.Endpoint, creds *domain.Credential) ([]string, error) {
	refs, err := t.listRefs(ctx, endpoint, creds)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool, len(refs))
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		name := ref.Name()
		if !name.IsBranch() && !name.IsTag() || strings.HasSuffix(name.String(), "^{}") {
			continue
		}
		if short := name.Short(); !seen[short] {
			seen[short] = true
			names = append(names, short)
		}
	}

	return names, nil
}

// credToTransportAuth converts a domain Credential to a go-git transport
// AuthMethod for the repository at url. It handles HTTPS basic auth, SSH key
// auth, and the Azure Repos workaround where the username
// "AzureReposAuthnSucks" signals that the password field contains the name of
// an environment variable holding the Authorization header.
func credToTransportAuth(cred *domain.Credential, url string) (transport.AuthMethod, error) {
	if cred == nil {
		return nil, nil
	}

	// SSH key authentication. go-git ignores the user in the URL once an auth
	// method is set, so the login user is chosen here.
	if cred.SSHKeyPath != "" {
		keys, err := gitssh.NewPublicKeysFromFile(sshUser(url, cred), cred.SSHKeyPath, "")
		if err != nil {
			return nil, fmt.Errorf("load SSH key from %q: %w", cred.SSHKeyPath, err)
		}
		return keys, nil
	}

	// Azure Repos workaround: the Password field names an environment
	// variable that holds the Authorization header.
	if cred.Username == azureReposAuthSentinel {
		return azureReposAuth(cred.Password)
	}

	// Standard HTTPS basic auth.
	return &http.BasicAuth{
		Username: cred.Username,
		Password: cred.Password,
	}, nil
}

// gitHost returns the lookup key for host-based credential resolution. For git
// the Registry field is typically empty, so it falls back to the Repository URL.
func gitHost(endpoint domain.Endpoint) string {
	if endpoint.Registry != "" {
		return endpoint.Registry
	}
	return endpoint.Repository
}
