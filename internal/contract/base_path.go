package contract

import (
	"errors"
	"regexp"
	"strings"
)

const MaxBasePathSegmentLen = 64

var basePathSegment = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// NormalizeBasePath validates a mount path and removes its optional trailing slash.
func NormalizeBasePath(path string) (string, error) {
	if path == "" || path == "/" {
		return "", nil
	}
	segment, ok := strings.CutPrefix(strings.TrimSuffix(path, "/"), "/")
	if !ok || len(segment) > MaxBasePathSegmentLen || segment == "." || segment == ".." || !basePathSegment.MatchString(segment) {
		return "", errors.New("base path must be / or a single URL path segment (<=64 chars) using letters, digits, '.', '_', '~', or '-'")
	}
	return "/" + segment, nil
}
