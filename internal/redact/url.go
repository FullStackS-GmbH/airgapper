// Package redact masks credentials at human-readable output boundaries.
package redact

import "regexp"

// urlUserinfo matches a URL scheme followed by userinfo. The userinfo runs up
// to the LAST '@' before the authority ends at '/', '?', '#' or whitespace —
// the same split net/url makes — so a password containing a raw '@'
// ("https://svc:p@ss@host/") is masked whole instead of leaking its tail. An
// '@' in the path, query or fragment is not userinfo and is left alone.
var urlUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/?#\s]+@`)

// URLCredentials replaces URL userinfo in arbitrary text, preserving the
// scheme, hostname and path so diagnostics remain useful.
func URLCredentials(text string) string {
	return urlUserinfo.ReplaceAllString(text, "${1}***@")
}
