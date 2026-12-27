package contract

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const MaxAttemptComments = 24
const MaxAttemptCommentBytes = 1500

var unifiedHunk = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)

func ValidAttemptReview(r ports.GraphRepair) bool {
	review := r.Review
	if review == nil {
		return true
	}
	if r.Run == nil || !ValidID(string(*r.Run), "run") || !ValidID(string(review.Run), "run") ||
		!ValidProduct(r.Product) || review.Attempt < 1 || !ValidSHA(review.Artifact) ||
		len(review.Comments) < 1 || len(review.Comments) > MaxAttemptComments {
		return false
	}
	type position struct {
		path string
		side string
		line int
	}
	seen := make(map[position]bool, len(review.Comments))
	for _, c := range review.Comments {
		p := position{c.Path, c.Side, c.Line}
		if seen[p] || len(c.Path) == 0 || len(c.Path) > 4096 || !utf8.ValidString(c.Path) || strings.ContainsRune(c.Path, 0) ||
			c.Line < 1 || c.Side != "before" && c.Side != "after" ||
			len(c.Text) > MaxAttemptCommentBytes || strings.TrimSpace(c.Text) == "" || !utf8.ValidString(c.Text) || strings.ContainsRune(c.Text, 0) {
			return false
		}
		seen[p] = true
	}
	doc, err := json.Marshal(review)
	// Leave room for the existing task-input prefix and criterion labels.
	return err == nil && len(doc)+len(r.Reason) <= 7600
}

// RepairReviewMaterial preserves the immutable selector and original positions
// in the material delivered through the authorized repair.
func RepairReviewMaterial(review *ports.AttemptReview) string {
	if review == nil {
		return ""
	}
	doc, _ := json.Marshal(review)
	return "\nLine review evidence: " + string(doc)
}

func AttemptLineExists(file ports.AttemptDiffFile, side string, line int) bool {
	if file.Gap != "" || line < 1 {
		return false
	}
	var before, after, beforeLeft, afterLeft int
	for row := range strings.SplitSeq(file.Patch, "\n") {
		if strings.HasPrefix(row, "@@ ") {
			hunk := unifiedHunk.FindStringSubmatch(row)
			if hunk == nil || beforeLeft != 0 || afterLeft != 0 {
				return false
			}
			var beforeOK, afterOK bool
			before, beforeLeft, beforeOK = hunkRange(hunk[1], hunk[2])
			after, afterLeft, afterOK = hunkRange(hunk[3], hunk[4])
			if !beforeOK || !afterOK {
				return false
			}
			continue
		}
		if beforeLeft == 0 && afterLeft == 0 || row == `\ No newline at end of file` {
			continue
		}
		switch {
		case row == "" || row[0] == ' ':
			// Older patches can omit the space on empty context lines.
			if beforeLeft == 0 || afterLeft == 0 {
				return false
			}
			before++
			after++
			beforeLeft--
			afterLeft--
		case row[0] == '-' && beforeLeft > 0:
			if side == "before" && line == before {
				return true
			}
			before++
			beforeLeft--
		case row[0] == '+' && afterLeft > 0:
			if side == "after" && line == after {
				return true
			}
			after++
			afterLeft--
		default:
			return false
		}
	}
	return false
}

func hunkRange(start, count string) (line, remaining int, ok bool) {
	line, err := strconv.Atoi(start)
	if err != nil {
		return 0, 0, false
	}
	if count == "" {
		return line, 1, line > 0
	}
	remaining, err = strconv.Atoi(count)
	return line, remaining, err == nil && (remaining == 0 || line > 0)
}
