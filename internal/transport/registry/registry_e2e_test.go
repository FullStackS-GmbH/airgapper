package registry_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry/registrytest"
)

func TestManifestExistsAgainstRegistry(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t, registrytest.WithBasicAuth("alice", "s3cret"))
	digest := reg.PushImage(t, "team/app", "v1")
	valid := reg.Credential("", domain.CredentialTypeImage)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	for _, tc := range []struct {
		name       string
		ref        string
		cred       *domain.Credential
		certPath   string
		insecure   bool
		wantExists bool
		wantErr    bool
	}{
		{name: "present tag", ref: reg.Ref("team/app", "v1"), cred: &valid, certPath: reg.CACertDir, wantExists: true},
		{name: "present digest", ref: reg.Ref("team/app", digest), cred: &valid, certPath: reg.CACertDir, wantExists: true},
		{name: "absent tag", ref: reg.Ref("team/app", "v2"), cred: &valid, certPath: reg.CACertDir},
		{name: "unknown repository", ref: reg.Ref("team/other", "v1"), cred: &valid, certPath: reg.CACertDir},
		{name: "insecure skips verification", ref: reg.Ref("team/app", "v1"), cred: &valid, insecure: true, wantExists: true},
		{name: "wrong password is not absence", ref: reg.Ref("team/app", "v1"), cred: &domain.Credential{Username: "alice", Password: "nope"}, certPath: reg.CACertDir, wantErr: true},
		{name: "anonymous is not absence", ref: reg.Ref("team/app", "v1"), certPath: reg.CACertDir, wantErr: true},
		{name: "untrusted certificate is not absence", ref: reg.Ref("team/app", "v1"), cred: &valid, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ref, err := registry.ParseRef(tc.ref)
			require.NoError(t, err)

			exists, err := registry.ManifestExists(t.Context(), registry.SystemContext(tc.cred, tc.insecure, tc.certPath), ref, logger)

			assert.Equal(t, tc.wantExists, exists)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestManifestExistsHonoursCancellation(t *testing.T) {
	t.Parallel()
	reg := registrytest.New(t)
	reg.PushImage(t, "team/app", "v1")
	ref, err := registry.ParseRef(reg.Ref("team/app", "v1"))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	exists, err := registry.ManifestExists(ctx, registry.SystemContext(nil, false, reg.CACertDir), ref, nil)

	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, exists, "a cancelled check must not read as absent")
}

func TestParseRef(t *testing.T) {
	t.Parallel()
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "tag", in: "registry.example.com/team/app:v1", want: "registry.example.com/team/app:v1"},
		{name: "no tag defaults to latest", in: "registry.example.com/team/app", want: "registry.example.com/team/app:latest"},
		{name: "docker hub short name", in: "alpine:3.21", want: "docker.io/library/alpine:3.21"},
		{name: "digest", in: "registry.example.com/team/app@" + digest, want: "registry.example.com/team/app@" + digest},
		{name: "upper case repository is invalid", in: "registry.example.com/Team/App:v1", wantErr: true},
		{name: "tag and digest together are unsupported", in: "registry.example.com/team/app:v1@" + digest, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ref, err := registry.ParseRef(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.in)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, ref.DockerReference().String())
		})
	}
}

// failingStore is a CredentialStore whose lookups fail.
type failingStore struct{ err error }

func (s failingStore) Resolve(string, domain.CredentialType) (*domain.Credential, error) {
	return nil, s.err
}

func (s failingStore) ResolveByRef(string, domain.CredentialType) (*domain.Credential, error) {
	return nil, s.err
}

func TestResolveCredentials(t *testing.T) {
	t.Parallel()
	store := credentials.NewFileStore([]domain.Credential{
		{Name: "upstream", Type: domain.CredentialTypeImage, Username: "by-ref"},
		{Name: "registry.example.com", Type: domain.CredentialTypeImage, Username: "by-host"},
		{Name: "charts.example.com", Type: domain.CredentialTypeHelm, Username: "helm-only"},
	})
	boom := errors.New("vault unreachable")

	for _, tc := range []struct {
		name     string
		store    domain.CredentialStore
		ref      string
		host     string
		credType domain.CredentialType
		wantUser string
		wantNil  bool
		wantErr  error
	}{
		{name: "nil store is anonymous", host: "registry.example.com", credType: domain.CredentialTypeImage, wantNil: true},
		{name: "reference", store: store, ref: "upstream", host: "registry.example.com", credType: domain.CredentialTypeImage, wantUser: "by-ref"},
		{name: "host when no reference", store: store, host: "registry.example.com", credType: domain.CredentialTypeImage, wantUser: "by-host"},
		{name: "unknown host is anonymous", store: store, host: "other.example.com", credType: domain.CredentialTypeImage, wantNil: true},
		{name: "host of another type is anonymous", store: store, host: "charts.example.com", credType: domain.CredentialTypeImage, wantNil: true},
		{name: "unknown reference fails", store: store, ref: "missing", host: "registry.example.com", credType: domain.CredentialTypeImage, wantErr: domain.ErrCredentialNotFound},
		{name: "reference lookup error", store: failingStore{err: boom}, ref: "upstream", credType: domain.CredentialTypeImage, wantErr: boom},
		{name: "host lookup error", store: failingStore{err: boom}, host: "registry.example.com", credType: domain.CredentialTypeImage, wantErr: boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cred, err := registry.ResolveCredentials(tc.ref, tc.host, tc.credType, tc.store)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, cred)
				return
			}
			require.NoError(t, err)
			if tc.wantNil {
				assert.Nil(t, cred)
				return
			}
			require.NotNil(t, cred)
			assert.Equal(t, tc.wantUser, cred.Username)
		})
	}
}
