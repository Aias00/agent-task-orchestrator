package contract

import (
	"regexp"
	"strings"
)

var remoteDeliveryBranch = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,199}$`)

// ValidRemoteDeliveryRef accepts a literal full branch ref. The restricted
// alphabet also excludes revision, fetch refspec, and option syntax.
func ValidRemoteDeliveryRef(ref string) bool {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || !remoteDeliveryBranch.MatchString(branch) || strings.Contains(branch, "..") || strings.HasSuffix(branch, ".") {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
