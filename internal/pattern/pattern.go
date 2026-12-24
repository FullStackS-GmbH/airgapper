// Package pattern provides regex-based version and ref matching used across
// all transport types (images, helm charts, git repos) to expand version
// patterns from configuration into concrete version lists.
package pattern

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var semVerWithBuildMetadata = regexp.MustCompile(`^v?[0-9]+(?:\.[0-9]+){1,2}(?:-[0-9A-Za-z.-]+)?\+[0-9A-Za-z.-]+$`)

// metaChars contains the regex metacharacters that indicate a string is a
// pattern rather than a literal version or ref name.
const metaChars = `*+[]{}()\^$|?`

// IsPattern returns true if the string contains regex metacharacters. The
// detected characters are: * + [ ] { } ( ) \ ^ $ | ?
//
// This function is used to distinguish literal versions/tags/refs from regex
// patterns in the configuration file. Literal values are synced directly;
// patterns are expanded against the available versions at the source.
func IsPattern(s string) bool {
	if semVerWithBuildMetadata.MatchString(s) {
		return false
	}
	return strings.ContainsAny(s, metaChars)
}

// Match filters the given candidates against a regex pattern. The pattern is
// anchored with ^ and $ around a non-capturing group, so alternations such as
// "a|b" are matched as a whole. It returns only the
// candidates that fully match the compiled pattern.
//
// An error is returned if the pattern is not a valid regular expression.
func Match(pattern string, candidates []string) ([]string, error) {
	anchored := fmt.Sprintf("^(?:%s)$", pattern)
	re, err := regexp.Compile(anchored)
	if err != nil {
		return nil, fmt.Errorf("compile pattern %q: %w", pattern, err)
	}

	var matched []string
	for _, c := range candidates {
		if re.MatchString(c) {
			matched = append(matched, c)
		}
	}
	return matched, nil
}

// Expand returns the candidates that a pattern-classified version entry
// selects. Git permits ref names such as "fix(ui)", "release-1.0+hotfix" or
// "feature/c++" that contain regex metacharacters but are meant literally, so
// an entry that appears verbatim among the candidates names exactly that
// candidate, and only it. Otherwise the entry is a regular expression and
// Expand behaves like Match.
//
// An error is returned only if the entry is neither one of the candidates nor
// a valid regular expression.
func Expand(entry string, candidates []string) ([]string, error) {
	if slices.Contains(candidates, entry) {
		return []string{entry}, nil
	}
	matched, err := Match(entry, candidates)
	if err != nil {
		return nil, fmt.Errorf("%w (and no version or ref with exactly this name exists)", err)
	}
	return matched, nil
}
