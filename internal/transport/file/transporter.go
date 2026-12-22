// Package file copies arbitrary HTTP files to repositories supporting HTTP PUT.
package file

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	airtransport "github.com/fullstacks-gmbh/airgapper/internal/transport"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/registry"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// Transporter synchronizes exact file URLs, spooling content to disk to bound memory.
type Transporter struct {
	logger *slog.Logger
	retry  retry.Policy
}

var _ domain.Transporter = (*Transporter)(nil)

// New creates a file transporter.
func New(logger *slog.Logger) *Transporter {
	if logger == nil {
		logger = slog.Default()
	}
	return &Transporter{logger: logger}
}

// WithRetry sets the retry policy before concurrent use.
func (t *Transporter) WithRetry(policy retry.Policy) *Transporter { t.retry = policy; return t }

// Type returns the canonical file resource type.
func (t *Transporter) Type() domain.ResourceType { return domain.ResourceTypeFile }

// ListVersions is unsupported: files use exact URLs, without discovery or templates.
func (t *Transporter) ListVersions(context.Context, domain.Endpoint, *domain.Credential) ([]string, error) {
	return nil, fmt.Errorf("file URLs do not support version discovery: %w", domain.ErrUnsupportedTransport)
}

type statusError int

func (s statusError) Error() string   { return fmt.Sprintf("HTTP status %d", s) }
func (s statusError) HTTPStatus() int { return int(s) }

// requestError hides transport error text, which can embed signed redirect URLs
// even inside nested url.Errors. Unwrap preserves timeout, cancellation and
// connection-error classification for retries without rendering the unsafe text.
type requestError struct {
	cause error
}

func (e *requestError) Error() string { return "file HTTP request failed" }
func (e *requestError) Unwrap() error { return e.cause }

func clientFor(endpoint domain.Endpoint) (*http.Client, *http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Preserve artifact bytes even when the source labels them Content-Encoding: gzip.
	transport.DisableCompression = true
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: endpoint.Insecure} // Explicit endpoint opt-in.
	if endpoint.CACertPath != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			return nil, nil, fmt.Errorf("system CA pool: %w", err)
		}
		pem, err := os.ReadFile(filepath.Join(endpoint.CACertPath, "ca.crt"))
		if err != nil {
			return nil, nil, fmt.Errorf("read endpoint CA: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, nil, errors.New("endpoint CA contains no certificates")
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		first := via[0]
		if first.Method != http.MethodGet {
			return http.ErrUseLastResponse
		}
		if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("refusing HTTPS downgrade")
		}
		// Go forwards Authorization to subdomains by default; file credentials must
		// stay on the exact original origin, including its port.
		if req.URL.Scheme != first.URL.Scheme || !strings.EqualFold(req.URL.Host, first.URL.Host) {
			req.Header.Del("Authorization")
		}
		return nil
	}}
	return client, transport, nil
}

func request(ctx context.Context, client *http.Client, method, rawURL string, body io.Reader, size int64, cred *domain.Credential, digest string) (*http.Response, error) {
	if method == http.MethodPut && size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, errors.New("invalid file request URL")
	}
	if cred != nil {
		req.SetBasicAuth(cred.Username, cred.Password)
	}
	if method == http.MethodPut {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(checksumHeader, digest)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &requestError{cause: err}
	}
	return resp, nil
}

// Exists checks a destination with HEAD. Only 404 means missing; auth and server
// errors fail the operation instead of being mistaken for absent files.
func (t *Transporter) Exists(ctx context.Context, endpoint domain.Endpoint, _ string, cred *domain.Credential) (bool, error) {
	exists, _, err := t.stat(ctx, endpoint, cred)
	return exists, err
}

// checksumHeader carries a file's SHA-256 in hex. It is sent with every upload
// and, when the server returns it, checked on the response; servers such as
// Artifactory also report it for stored files, which push_mode update uses.
const checksumHeader = "X-Checksum-Sha256"

// stat checks a file with HEAD, like Exists, and also returns the SHA-256 the
// server reports for it in checksumHeader, lowercased, or "" when it reports
// none.
func (t *Transporter) stat(ctx context.Context, endpoint domain.Endpoint, cred *domain.Credential) (exists bool, checksum string, err error) {
	client, transport, err := clientFor(endpoint)
	if err != nil {
		return false, "", err
	}
	defer transport.CloseIdleConnections()
	err = t.retry.Do(ctx, t.logger, "check file", func() error {
		resp, err := request(ctx, client, http.MethodHead, endpoint.Repository, nil, 0, cred, "")
		if err != nil {
			return err
		}
		// Closing a read-only response cannot change the transfer result.
		defer func() { _ = resp.Body.Close() }()
		switch {
		case resp.StatusCode == http.StatusNotFound:
			exists, checksum = false, ""
			return nil
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			exists, checksum = true, strings.ToLower(strings.TrimSpace(resp.Header.Get(checksumHeader)))
			return nil
		default:
			return statusError(resp.StatusCode)
		}
	})
	return exists, checksum, err
}

// Sync downloads a file, optionally verifies SHA-256, then uploads with PUT.
// Dry runs never download or upload. Existing files follow skip/force
// semantics; push_mode update, which requires a configured sha256, replaces an
// existing file only when the SHA-256 the destination reports differs from it.
// A destination that reports no checksum cannot be shown to match, so its file
// is replaced.
func (t *Transporter) Sync(ctx context.Context, resource domain.Resource, opts domain.SyncOptions) (*domain.SyncResult, error) {
	result := airtransport.SyncVersions(resource.Versions, func(version string) (domain.VersionResult, []domain.OperationRecord) {
		op := func(kind domain.OperationType, msg string) domain.OperationRecord {
			return domain.OperationRecord{ResourceType: domain.ResourceTypeFile, Operation: kind, Source: resource.Source.String(), Destination: resource.Destination.String(), Version: version, Message: msg}
		}
		failed := func(err error) (domain.VersionResult, []domain.OperationRecord) {
			return domain.VersionResult{Version: version, Status: domain.SyncStatusFailed, Error: err, Message: err.Error()}, []domain.OperationRecord{op(domain.OpFail, err.Error())}
		}
		resolve := func(ref string, endpoint domain.Endpoint) (*domain.Credential, error) {
			u, err := url.Parse(endpoint.Repository)
			if err != nil {
				return nil, errors.New("invalid file endpoint")
			}
			return registry.ResolveCredentials(ref, u.Host, domain.CredentialTypeFile, opts.Credentials)
		}
		dstCred, err := resolve(resource.TargetCredentialsRef, resource.Destination)
		if err != nil {
			return failed(err)
		}
		exists, checksum, err := t.stat(ctx, resource.Destination, dstCred)
		if err != nil {
			return failed(fmt.Errorf("check destination: %w", err))
		}
		action, err := airtransport.Plan(resource.PushMode, exists, func() (bool, error) {
			if resource.SHA256 == "" {
				return false, errors.New("push_mode update needs the sha256 of the file")
			}
			if checksum == "" {
				t.logger.Info("destination reports no "+checksumHeader+", replacing the file", "destination", resource.Destination.String())
			}
			return checksum == resource.SHA256, nil
		})
		if err != nil {
			return failed(fmt.Errorf("compare with source: %w", err))
		}
		if vr, ops, done := airtransport.Settle(action, opts.DryRun, version, t.logger, op); done {
			return vr, ops
		}
		srcCred, err := resolve(resource.SourceCredentialsRef, resource.Source)
		if err != nil {
			return failed(err)
		}
		if err := t.copy(ctx, resource, srcCred, dstCred); err != nil {
			return failed(err)
		}
		vr, written := airtransport.Written(action, version, "uploaded", op)
		return vr, []domain.OperationRecord{op(domain.OpPull, "downloaded and verified"), written}
	})
	result.Resource = resource
	return result, nil
}

func (t *Transporter) copy(ctx context.Context, resource domain.Resource, srcCred, dstCred *domain.Credential) (resultErr error) {
	src, srcTransport, err := clientFor(resource.Source)
	if err != nil {
		return err
	}
	defer srcTransport.CloseIdleConnections()
	dst, dstTransport, err := clientFor(resource.Destination)
	if err != nil {
		return err
	}
	defer dstTransport.CloseIdleConnections()
	spool, err := os.CreateTemp("", "airgapper-file-*")
	if err != nil {
		return fmt.Errorf("create file spool: %w", err)
	}
	defer func() {
		if err := spool.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close file spool: %w", err))
		}
		if err := os.Remove(spool.Name()); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove file spool: %w", err))
		}
	}()
	var digest string
	var size int64
	err = t.retry.Do(ctx, t.logger, "download file", func() error {
		if err := spool.Truncate(0); err != nil {
			return err
		}
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			return err
		}
		resp, err := request(ctx, src, http.MethodGet, resource.Source.Repository, nil, 0, srcCred, "")
		if err != nil {
			return err
		}
		// Closing a read-only response cannot change the transfer result.
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return statusError(resp.StatusCode)
		}
		hash := sha256.New()
		size, err = io.Copy(io.MultiWriter(spool, hash), resp.Body)
		if err != nil {
			return err
		}
		digest = fmt.Sprintf("%x", hash.Sum(nil))
		if resource.SHA256 != "" && !strings.EqualFold(digest, resource.SHA256) {
			return errors.New("file SHA-256 mismatch; refusing upload")
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("download file: %w", err)
	}
	err = t.retry.Do(ctx, t.logger, "upload file", func() error {
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			return err
		}
		// The wrapper prevents net/http from closing the shared spool after a try.
		resp, err := request(ctx, dst, http.MethodPut, resource.Destination.Repository, struct{ io.Reader }{spool}, size, dstCred, digest)
		if err != nil {
			return err
		}
		// Closing a read-only response cannot change the transfer result.
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return statusError(resp.StatusCode)
		}
		if reported := resp.Header.Get(checksumHeader); reported != "" && !strings.EqualFold(reported, digest) {
			return errors.New("destination SHA-256 mismatch")
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("upload file: %w", err)
	}
	return nil
}
