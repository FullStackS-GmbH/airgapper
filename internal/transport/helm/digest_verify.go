package helm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// errChartDigestMismatch reports a chart archive whose content does not match
// the digest its repository index.yaml publishes for it.
var errChartDigestMismatch = errors.New("chart archive digest mismatch")

// verifyChartDigest checks data against the "digest" of an index.yaml entry,
// as Helm's chart downloader does: a hex SHA-256 of the archive, optionally
// prefixed with "sha256:". An empty digest is not checked, since index.yaml
// files are not required to carry one.
func verifyChartDigest(data []byte, digest string) error {
	if digest == "" {
		return nil
	}
	hexDigest := digest
	if algorithm, value, found := strings.Cut(digest, ":"); found {
		if !strings.EqualFold(algorithm, "sha256") {
			return fmt.Errorf("unsupported chart digest algorithm %q in index", algorithm)
		}
		hexDigest = value
	}
	want, err := hex.DecodeString(hexDigest)
	if err != nil || len(want) != sha256.Size {
		return fmt.Errorf("invalid chart digest %q in index", digest)
	}
	got := sha256.Sum256(data)
	if !bytes.Equal(got[:], want) {
		return fmt.Errorf("%w: index.yaml lists sha256:%x, downloaded sha256:%x", errChartDigestMismatch, want, got)
	}
	return nil
}
