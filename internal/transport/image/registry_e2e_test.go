package image_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/image"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// These tests drive the image transporter end to end against two in-process
// registries speaking the real distribution protocol over TLS, so the
// containers/image copy, existence check and tag listing are exercised as in
// production.

func newE2ETransporter() *image.Transporter {
	return image.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// e2eResource builds an image resource copying repo "app" from src to dst.
func e2eResource(src, dst *registrytest.Registry, pushMode domain.PushMode, versions ...string) domain.Resource {
	return domain.Resource{
		Type:        domain.ResourceTypeImage,
		Source:      src.Endpoint("team/app"),
		Destination: dst.Endpoint("mirror/app"),
		Versions:    versions,
		PushMode:    pushMode,
	}
}

func TestE2ESyncCopiesNewTag(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	digest := src.PushImage(t, "team/app", "v1")

	result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, "v1", result.Synced[0].Version)
	assert.Equal(t, digest, dst.Digest(t, "mirror/app", "v1"), "the copy must be byte-identical")
	assert.Equal(t, []string{"v1"}, dst.Tags(t, "mirror/app"))
	assert.Equal(t, []domain.OperationType{domain.OpPull, domain.OpPush}, operations(result))
}

func TestE2ESyncInsecureEndpointsSkipVerification(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t, registrytest.WithPlainHTTP())
	digest := src.PushImage(t, "team/app", "v1")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	// TLS without the CA on the source, plain HTTP on the destination.
	resource.Source = src.InsecureEndpoint("team/app")

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, digest, dst.Digest(t, "mirror/app", "v1"))
}

func TestE2ESyncUntrustedCertificateFails(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	src.PushImage(t, "team/app", "v1")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	// Neither CA nor insecure: the self-signed certificate must be rejected.
	resource.Destination.CACertPath = ""

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	assert.ErrorContains(t, result.Failed[0].Error, "certificate")
	assert.Zero(t, dst.Writes())
}

func TestE2ESyncDoesNotMixUpEndpointCAs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(r *domain.Resource, src, dst *registrytest.Registry)
	}{
		{name: "destination CA for the source", mutate: func(r *domain.Resource, _, dst *registrytest.Registry) { r.Source.CACertPath = dst.CACertDir }},
		{name: "source CA for the destination", mutate: func(r *domain.Resource, src, _ *registrytest.Registry) { r.Destination.CACertPath = src.CACertDir }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			src.PushImage(t, "team/app", "v1")
			resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
			tc.mutate(&resource, src, dst)

			result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

			require.NoError(t, err)
			require.Len(t, result.Failed, 1)
			assert.ErrorContains(t, result.Failed[0].Error, "certificate")
			assert.Empty(t, dst.Tags(t, "mirror/app"))
		})
	}
}

func TestE2ESyncWithinOneRegistry(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t)
	digest := reg.PushImage(t, "team/app", "v1")
	indexDigest := reg.PushIndex(t, "team/multi", "v1", "linux/amd64", "linux/arm64")
	tr := newE2ETransporter()

	for repo, want := range map[string]string{"app": digest, "multi": indexDigest} {
		resource := domain.Resource{
			Type:        domain.ResourceTypeImage,
			Source:      reg.Endpoint("team/" + repo),
			Destination: reg.Endpoint("promoted/" + repo),
			Versions:    []string{"v1"},
			PushMode:    domain.PushModeSkip,
		}
		result, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})
		require.NoError(t, err)
		require.Empty(t, result.Failed, repo)
		assert.Equal(t, want, reg.Digest(t, "promoted/"+repo, "v1"), repo)
	}
}

func TestE2ESyncPushModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		pushMode    domain.PushMode
		wantSynced  bool
		wantOps     []domain.OperationType
		wantDigest  func(srcDigest, oldDigest string) string
		wantWritten bool
	}{
		{
			name:       "skip leaves the existing destination image untouched",
			pushMode:   domain.PushModeSkip,
			wantOps:    []domain.OperationType{domain.OpSkip},
			wantDigest: func(_, old string) string { return old },
		},
		{
			name:        "force overwrites the existing destination image",
			pushMode:    domain.PushModeForce,
			wantSynced:  true,
			wantOps:     []domain.OperationType{domain.OpPull, domain.OpOverwrite},
			wantDigest:  func(src, _ string) string { return src },
			wantWritten: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			srcDigest := src.PushImage(t, "team/app", "v1")
			oldDigest := dst.PushImage(t, "mirror/app", "v1")
			require.NotEqual(t, srcDigest, oldDigest)
			writesBefore := dst.Writes()

			result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, tc.pushMode, "v1"), domain.SyncOptions{})

			require.NoError(t, err)
			require.Empty(t, result.Failed)
			if tc.wantSynced {
				assert.Len(t, result.Synced, 1)
			} else {
				require.Len(t, result.Skipped, 1)
				assert.Equal(t, "already exists", result.Skipped[0].Message)
			}
			assert.Equal(t, tc.wantOps, operations(result))
			assert.Equal(t, tc.wantDigest(srcDigest, oldDigest), dst.Digest(t, "mirror/app", "v1"))
			assert.Equal(t, tc.wantWritten, dst.Writes() > writesBefore)
		})
	}
}

func TestE2ESyncIsIdempotent(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	digest := src.PushImage(t, "team/app", "v1")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	tr := newE2ETransporter()

	first, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})
	require.NoError(t, err)
	require.Len(t, first.Synced, 1)
	writes := dst.Writes()

	second, err := tr.Sync(t.Context(), resource, domain.SyncOptions{})
	require.NoError(t, err)
	require.Len(t, second.Skipped, 1, "the second run finds the tag and skips it")
	assert.Equal(t, writes, dst.Writes())
	assert.Equal(t, digest, dst.Digest(t, "mirror/app", "v1"))
}

func TestE2ESyncDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		existing bool
		pushMode domain.PushMode
		wantOp   domain.OperationType
		wantMsg  string
	}{
		{name: "absent", pushMode: domain.PushModeSkip, wantOp: domain.OpPush, wantMsg: "dry-run: would sync"},
		{name: "present, skip", existing: true, pushMode: domain.PushModeSkip, wantOp: domain.OpSkip, wantMsg: "dry-run: would skip (already exists)"},
		{name: "present, force", existing: true, pushMode: domain.PushModeForce, wantOp: domain.OpOverwrite, wantMsg: "dry-run: would overwrite (already exists)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			src.PushImage(t, "team/app", "v1")
			var oldDigest string
			if tc.existing {
				oldDigest = dst.PushImage(t, "mirror/app", "v1")
			}
			srcWrites, dstWrites := src.Writes(), dst.Writes()

			result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, tc.pushMode, "v1"), domain.SyncOptions{DryRun: true})

			require.NoError(t, err)
			require.Len(t, result.Skipped, 1)
			assert.Equal(t, tc.wantMsg, result.Skipped[0].Message)
			assert.Equal(t, []domain.OperationType{tc.wantOp}, operations(result))
			assert.Equal(t, srcWrites, src.Writes(), "dry-run must not write to the source")
			assert.Equal(t, dstWrites, dst.Writes(), "dry-run must not write to the destination")
			if tc.existing {
				assert.Equal(t, oldDigest, dst.Digest(t, "mirror/app", "v1"))
			} else {
				assert.Empty(t, dst.Tags(t, "mirror/app"))
			}
		})
	}
}

func TestE2ESyncPlatformFilter(t *testing.T) {
	t.Parallel()
	all := []string{"linux/amd64", "linux/arm64", "linux/s390x"}
	for _, tc := range []struct {
		name          string
		platforms     []domain.Platform
		wantPlatforms []string
	}{
		{name: "no filter copies the whole index unchanged", wantPlatforms: all},
		{
			name:          "one platform",
			platforms:     []domain.Platform{{OS: "linux", Architecture: "arm64"}},
			wantPlatforms: []string{"linux/arm64"},
		},
		{
			name:          "two platforms",
			platforms:     []domain.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "linux", Architecture: "s390x"}},
			wantPlatforms: []string{"linux/amd64", "linux/s390x"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, dst := registrytest.New(t), registrytest.New(t)
			srcDigest := src.PushIndex(t, "team/app", "v1", all...)
			srcEntries := map[string]string{}
			for _, entry := range src.Index(t, "team/app", "v1") {
				srcEntries[entry.Platform] = entry.Digest
			}
			resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
			resource.Platforms = tc.platforms

			result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

			require.NoError(t, err)
			require.Empty(t, result.Failed)
			require.Len(t, result.Synced, 1)
			assert.Equal(t, tc.wantPlatforms, dst.IndexPlatforms(t, "mirror/app", "v1"))
			for _, entry := range dst.Index(t, "mirror/app", "v1") {
				assert.Equal(t, srcEntries[entry.Platform], entry.Digest, "platform images are copied unchanged")
				assert.True(t, dst.HasManifest(t, "mirror/app", entry.Digest), "the index must only reference pushed manifests")
			}
			if tc.platforms == nil {
				assert.Equal(t, srcDigest, dst.Digest(t, "mirror/app", "v1"))
			} else {
				assert.NotEqual(t, srcDigest, dst.Digest(t, "mirror/app", "v1"), "a reduced index is a new manifest")
				for platform, digest := range srcEntries {
					if !slices.Contains(tc.wantPlatforms, platform) {
						assert.False(t, dst.HasManifest(t, "mirror/app", digest), "%s must not be copied", platform)
					}
				}
			}
		})
	}
}

func TestE2ESyncPlatformFilterSelectsEveryVariant(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	src.PushIndex(t, "team/app", "v1", "linux/amd64", "linux/arm/v6", "linux/arm/v7", "linux/arm64/v8")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	resource.Platforms = []domain.Platform{{OS: "linux", Architecture: "arm"}}

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	assert.Equal(t, []string{"linux/arm/v6", "linux/arm/v7"}, dst.IndexPlatforms(t, "mirror/app", "v1"))
}

func TestE2ESyncPlatformFilterKeepsSinglePlatformImage(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	// PushImage creates a linux/amd64 image without an index.
	digest := src.PushImage(t, "team/app", "v1")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	resource.Platforms = []domain.Platform{{OS: "linux", Architecture: "arm64"}}

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Len(t, result.Synced, 1)
	assert.Equal(t, digest, dst.Digest(t, "mirror/app", "v1"), "a single-platform image is copied unchanged")
}

func TestE2ESyncMissingPlatformFails(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	src.PushIndex(t, "team/app", "v1", "linux/amd64", "linux/arm64")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	resource.Platforms = []domain.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "windows", Architecture: "amd64"}}

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	assert.Empty(t, result.Synced)
	require.Error(t, result.Failed[0].Error)
	assert.False(t, dst.HasManifest(t, "mirror/app", "v1"), "a failed copy must not tag the destination")
}

func TestE2ESyncMissingSourceTagFailsOnlyThatVersion(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	src.PushImage(t, "team/app", "v1")

	result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1", "does-not-exist"), domain.SyncOptions{})

	require.NoError(t, err)
	require.Len(t, result.Synced, 1)
	require.Len(t, result.Failed, 1)
	assert.Equal(t, "does-not-exist", result.Failed[0].Version)
	assert.Equal(t, []string{"v1"}, dst.Tags(t, "mirror/app"))
}

func TestE2ESyncRetriesTransientRegistryErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		method   string // manifest request answered once with 503
		attempts int
		wantErr  string
	}{
		{name: "manifest check without retries fails", method: http.MethodHead, attempts: 1, wantErr: "check destination"},
		{name: "manifest check is retried", method: http.MethodHead, attempts: 3},
		{name: "manifest upload without retries fails", method: http.MethodPut, attempts: 1, wantErr: "copy image"},
		{name: "manifest upload is retried", method: http.MethodPut, attempts: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var failOnce sync.Once
			dst := registrytest.New(t, registrytest.WithMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					unavailable := false
					if r.Method == tc.method && strings.Contains(r.URL.Path, "/manifests/") {
						failOnce.Do(func() { unavailable = true })
					}
					if unavailable {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					next.ServeHTTP(w, r)
				})
			}))
			src := registrytest.New(t)
			digest := src.PushImage(t, "team/app", "v1")
			tr := newE2ETransporter().WithRetry(retry.Policy{Attempts: tc.attempts, BaseDelay: time.Millisecond})

			result, err := tr.Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{})

			require.NoError(t, err)
			if tc.wantErr != "" {
				require.Len(t, result.Failed, 1)
				assert.ErrorContains(t, result.Failed[0].Error, tc.wantErr)
				assert.Empty(t, dst.Tags(t, "mirror/app"))
				return
			}
			require.Empty(t, result.Failed)
			require.Len(t, result.Synced, 1)
			assert.Equal(t, digest, dst.Digest(t, "mirror/app", "v1"))
		})
	}
}

func TestE2EListVersions(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t)
	for _, tag := range []string{"v1.0.0", "v1.1.0", "latest"} {
		reg.PushImage(t, "team/app", tag)
	}
	tr := newE2ETransporter()

	tags, err := tr.ListVersions(t.Context(), reg.Endpoint("team/app"), nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"v1.0.0", "v1.1.0", "latest"}, tags)

	_, err = tr.ListVersions(t.Context(), reg.Endpoint("team/missing"), nil)
	assert.Error(t, err, "an unknown repository is an error, not an empty list")
}

func TestE2EExists(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t)
	reg.PushImage(t, "team/app", "v1")
	tr := newE2ETransporter()

	for _, tc := range []struct {
		name    string
		repo    string
		version string
		want    bool
	}{
		{name: "present tag", repo: "team/app", version: "v1", want: true},
		{name: "absent tag", repo: "team/app", version: "v2"},
		{name: "unknown repository", repo: "team/other", version: "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exists, err := tr.Exists(t.Context(), reg.Endpoint(tc.repo), tc.version, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, exists)
		})
	}
}

// A destination that rejects the credentials must surface as an error, never
// as "absent": reporting false would let push_mode=skip overwrite a tag that
// does exist.
func TestE2EExistsWithRejectedCredentialsIsAnError(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t, registrytest.WithBasicAuth("alice", "s3cret"))
	reg.PushImage(t, "team/app", "v1")
	tr := newE2ETransporter()

	for _, tc := range []struct {
		name string
		cred *domain.Credential
	}{
		{name: "wrong password", cred: &domain.Credential{Username: "alice", Password: "wrong"}},
		{name: "anonymous", cred: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exists, err := tr.Exists(t.Context(), reg.Endpoint("team/app"), "v1", tc.cred)
			require.Error(t, err)
			assert.False(t, exists)
		})
	}

	valid := reg.Credential("", domain.CredentialTypeImage)
	exists, err := tr.Exists(t.Context(), reg.Endpoint("team/app"), "v1", &valid)
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestE2ESyncWithRejectedDestinationCredentialsDoesNotPush(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t)
	dst := registrytest.New(t, registrytest.WithBasicAuth("bob", "hunter2"))
	src.PushImage(t, "team/app", "v1")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	resource.TargetCredentialsRef = "dst"
	store := credentials.NewFileStore([]domain.Credential{
		{Name: "dst", Type: domain.CredentialTypeImage, Username: "bob", Password: "wrong"},
	})

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{Credentials: store})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	assert.ErrorContains(t, result.Failed[0].Error, "check destination")
	assert.Zero(t, dst.Writes(), "nothing may be pushed when the destination check fails")
}

func TestE2ESyncUsesCredentialsFromStore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		srcRef  string
		dstRef  string
		storeFn func(src, dst *registrytest.Registry) []domain.Credential
	}{
		{
			name:   "by reference",
			srcRef: "source-creds",
			dstRef: "target-creds",
			storeFn: func(src, dst *registrytest.Registry) []domain.Credential {
				return []domain.Credential{
					src.Credential("source-creds", domain.CredentialTypeImage),
					dst.Credential("target-creds", domain.CredentialTypeImage),
					// Same names for another type must not be picked.
					{Name: "source-creds", Type: domain.CredentialTypeHelm, Username: "x", Password: "y"},
				}
			},
		},
		{
			name: "by registry host",
			storeFn: func(src, dst *registrytest.Registry) []domain.Credential {
				return []domain.Credential{
					src.Credential(src.Host, domain.CredentialTypeImage),
					dst.Credential(dst.Host, domain.CredentialTypeImage),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := registrytest.New(t, registrytest.WithBasicAuth("alice", "src-pass"))
			dst := registrytest.New(t, registrytest.WithBasicAuth("bob", "dst-pass"))
			digest := src.PushImage(t, "team/app", "v1")
			resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
			resource.SourceCredentialsRef = tc.srcRef
			resource.TargetCredentialsRef = tc.dstRef
			opts := domain.SyncOptions{Credentials: credentials.NewFileStore(tc.storeFn(src, dst))}

			result, err := newE2ETransporter().Sync(t.Context(), resource, opts)

			require.NoError(t, err)
			require.Empty(t, result.Failed)
			require.Len(t, result.Synced, 1)
			assert.Equal(t, digest, dst.Digest(t, "mirror/app", "v1"))
		})
	}
}

func TestE2ESyncWithoutCredentialsAgainstAuthRegistryFails(t *testing.T) {
	t.Parallel()
	src := registrytest.New(t, registrytest.WithBasicAuth("alice", "src-pass"))
	dst := registrytest.New(t)
	src.PushImage(t, "team/app", "v1")

	result, err := newE2ETransporter().Sync(t.Context(), e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{Credentials: credentials.NewFileStore(nil)})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	assert.Empty(t, dst.Tags(t, "mirror/app"))
}

func TestE2ESyncMissingCredentialReferenceFails(t *testing.T) {
	t.Parallel()
	src, dst := registrytest.New(t), registrytest.New(t)
	src.PushImage(t, "team/app", "v1")
	resource := e2eResource(src, dst, domain.PushModeSkip, "v1")
	resource.SourceCredentialsRef = "nope"
	srcRequests := src.Requests()

	result, err := newE2ETransporter().Sync(t.Context(), resource, domain.SyncOptions{Credentials: credentials.NewFileStore(nil)})

	require.NoError(t, err)
	require.Len(t, result.Failed, 1)
	require.ErrorIs(t, result.Failed[0].Error, domain.ErrCredentialNotFound)
	assert.Equal(t, srcRequests, src.Requests(), "an unresolvable credential must fail before any request")
	assert.Zero(t, dst.Requests())
}

func TestE2ESyncCancelledContext(t *testing.T) {
	t.Parallel()

	t.Run("before the run", func(t *testing.T) {
		t.Parallel()
		src, dst := registrytest.New(t), registrytest.New(t)
		src.PushImage(t, "team/app", "v1")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		result, err := newE2ETransporter().Sync(ctx, e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{})

		require.NoError(t, err)
		require.Len(t, result.Failed, 1)
		require.ErrorIs(t, result.Failed[0].Error, context.Canceled)
		assert.Zero(t, dst.Requests(), "a cancelled run must not contact the destination")
	})

	t.Run("during the upload", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var once sync.Once
		// Cancel the run as soon as the first upload reaches the destination
		// and hold that request until the client gives up on it.
		dst := registrytest.New(t, registrytest.WithMiddleware(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet || r.Method == http.MethodHead {
					next.ServeHTTP(w, r)
					return
				}
				once.Do(cancel)
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})
		}))
		src := registrytest.New(t)
		src.PushImage(t, "team/app", "v1")

		result, err := newE2ETransporter().Sync(ctx, e2eResource(src, dst, domain.PushModeSkip, "v1"), domain.SyncOptions{})

		require.NoError(t, err)
		require.Len(t, result.Failed, 1)
		require.ErrorIs(t, result.Failed[0].Error, context.Canceled)
		assert.Empty(t, dst.Tags(t, "mirror/app"), "an interrupted copy must not tag the destination")
	})
}

// operations lists the operation types a sync recorded, in order.
func operations(result *domain.SyncResult) []domain.OperationType {
	ops := make([]domain.OperationType, 0, len(result.Operations))
	for _, op := range result.Operations {
		ops = append(ops, op.Operation)
	}
	return ops
}
