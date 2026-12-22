package image

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
)

func TestCopySource(t *testing.T) {
	t.Parallel()
	srv := newManifestServer(t)
	served := testImageManifest(t, "served")
	srv.put("src/app", "v1", served)
	host := srv.Listener.Addr().String()
	tag, err := registry.ParseRef(host + "/src/app:v1")
	require.NoError(t, err)
	pinned, err := registry.ParseRef(host + "/src/app@" + digest.FromBytes(served).String())
	require.NoError(t, err)
	sys := registry.SystemContext(nil, true, "")

	t.Run("without a policy the digest is copied", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, pinned, copySource(tag, pinned, digest.FromBytes(served), ""))
	})

	t.Run("with a policy the tag identity is kept", func(t *testing.T) {
		t.Parallel()
		ref := copySource(tag, pinned, digest.FromBytes(served), "/etc/containers/policy.json")
		assert.Equal(t, tag.DockerReference().String(), ref.DockerReference().String(), "signatures are matched against the tag")

		src, err := ref.NewImageSource(t.Context(), sys)
		require.NoError(t, err, "the tag still serves the pinned manifest")
		assert.Equal(t, tag.StringWithinTransport(), src.Reference().StringWithinTransport())
		raw, _, err := src.GetManifest(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, served, raw)
		require.NoError(t, src.Close())
	})

	t.Run("with a policy a moved tag is refused", func(t *testing.T) {
		t.Parallel()
		ref := copySource(tag, pinned, digest.FromBytes(testImageManifest(t, "scanned")), "/etc/containers/policy.json")

		_, err := ref.NewImageSource(t.Context(), sys)
		require.ErrorIs(t, err, errTagMoved)
	})
}
