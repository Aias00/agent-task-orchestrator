package contract

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var remoteDeliveryBranch = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,199}$`)

// ValidLandingBranchRef accepts full Git branch refs that round-trip through
// the publication journal. These refs can be used as literal Git refspecs.
func ValidLandingBranchRef(ref string) bool {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || !utf8.ValidString(branch) || strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.HasSuffix(branch, ".") || strings.ContainsFunc(branch, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[\\", r)
	}) {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// ValidRemoteDeliveryRef accepts a literal full branch ref. The restricted
// alphabet also excludes revision, fetch refspec, and option syntax.
func ValidRemoteDeliveryRef(ref string) bool {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	return ok && remoteDeliveryBranch.MatchString(branch) && ValidLandingBranchRef(ref)
}
