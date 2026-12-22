package retry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/docker/distribution/registry/api/errcode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/types"
)

// A large --retry-delay used to overflow the shift in backoff, and rand.N then
// panicked on a non-positive bound inside a sync goroutine.
func TestBackoffDoesNotOverflow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		base    time.Duration
		wantMin time.Duration
	}{
		{name: "large CLI delay", base: 9007200 * time.Second, wantMin: maxDelay / 2},
		{name: "largest duration", base: math.MaxInt64, wantMin: maxDelay / 2},
		{name: "just below the cap", base: maxDelay - 1, wantMin: (maxDelay - 1) / 2},
		{name: "zero", base: 0},
		{name: "negative", base: -time.Second},
		{name: "most negative", base: math.MinInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := Policy{Attempts: 100, BaseDelay: tc.base}
			for _, attempt := range []int{1, 2, 3, 11, 12, 33, 64, 65, 99, math.MaxInt32} {
				var d time.Duration
				require.NotPanics(t, func() { d = p.backoff(attempt) }, "attempt %d", attempt)
				assert.GreaterOrEqual(t, d, tc.wantMin, "attempt %d", attempt)
				assert.LessOrEqual(t, d, maxDelay, "attempt %d", attempt)
			}
		})
	}
}

func TestBackoffDoublesPerAttempt(t *testing.T) {
	t.Parallel()

	p := Policy{BaseDelay: time.Second}
	for attempt, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 5: 16 * time.Second, 6: maxDelay, 40: maxDelay} {
		d := p.backoff(attempt)
		assert.GreaterOrEqual(t, d, want/2, "attempt %d", attempt)
		assert.LessOrEqual(t, d, want, "attempt %d", attempt)
	}
}

// registryBodyError is what the registry library makes of a 4xx response with
// a JSON error body.
func registryBodyError(t *testing.T, body string) error {
	t.Helper()
	var errs errcode.Errors
	require.NoError(t, json.Unmarshal([]byte(body), &errs))
	return errs
}

func TestIsTransientRegistryErrorCodes(t *testing.T) {
	t.Parallel()

	rateLimit := errcode.ErrorCodeTooManyRequests.WithMessage("You have reached your pull rate limit.")
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"rate limit code", rateLimit, true},
		{"rate limit code wrapped", fmt.Errorf("reading manifest v1: %w", rateLimit), true},
		{"rate limit with default message, as the library rewords it", fmt.Errorf("%s%.0w", errcode.ErrorCodeTooManyRequests.Message(), errcode.ErrorCodeTooManyRequests.WithMessage(errcode.ErrorCodeTooManyRequests.Message())), true},
		{"rate limit JSON body", registryBodyError(t, `{"errors":[{"code":"TOOMANYREQUESTS","message":"slow down"}]}`), true},
		{"unavailable", errcode.ErrorCodeUnavailable.WithMessage("maintenance"), true},
		{"bare error code", fmt.Errorf("x: %w", errcode.ErrorCodeTooManyRequests), true},
		{"first of several codes decides", errcode.Errors{errcode.ErrorCodeDenied.WithMessage("no"), rateLimit}, false},
		{"unauthorized", errcode.ErrorCodeUnauthorized.WithMessage("authentication required"), false},
		{"denied", errcode.ErrorCodeDenied.WithMessage("requested access to the resource is denied"), false},
		{"unsupported", errcode.ErrorCodeUnsupported.WithMessage("nope"), false},
		{"unknown code is not a server error", registryBodyError(t, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`), false},
		{"empty list", errcode.Errors{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsTransient(tc.err))
		})
	}
}

// Docker Hub answers a rate-limited manifest GET with 429 and a JSON body; the
// registry library turns that into an error code, which must count as
// transient so --retry-attempts applies.
func TestIsTransientRateLimitedManifestGet(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "0") // skip the library's own 429 backoff
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"errors":[{"code":"TOOMANYREQUESTS","message":"You have reached your pull rate limit."}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ref, err := docker.ParseReference("//" + srv.Listener.Addr().String() + "/src/app:v1")
	require.NoError(t, err)
	sys := &types.SystemContext{DockerInsecureSkipTLSVerify: types.OptionalBoolTrue}
	// Opening the source already fetches the manifest.
	src, err := ref.NewImageSource(context.Background(), sys)
	if err == nil {
		defer func() { _ = src.Close() }()
		_, _, err = src.GetManifest(context.Background(), nil)
	}
	require.Error(t, err)
	assert.False(t, errors.Is(err, docker.ErrTooManyRequests), "precondition: the library does not use its sentinel here")
	assert.True(t, IsTransient(err), "HTTP 429 must be transient: %v", err)
}
