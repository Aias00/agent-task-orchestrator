package parent

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
)

const builtinRepair = "builtin-text-v1"

type textEdit struct {
	start, end int
	lines      []string
}

func conflictLines(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		return lines[:len(lines)-1]
	}
	return lines
}

func conflictEdit(base, side []string) (textEdit, bool) {
	limit := min(len(base), len(side))
	start, suffix := 0, 0
	for start < limit && base[start] == side[start] {
		start++
	}
	for suffix < limit && base[len(base)-suffix-1] == side[len(side)-suffix-1] {
		suffix++
	}
	// Overlapping unchanged ends admit multiple placements of an insertion
	// or deletion among repeated lines.
	if start+suffix > limit {
		return textEdit{}, false
	}
	return textEdit{start, len(base) - suffix, side[start : len(side)-suffix]}, true
}

func mergeConflictText(file gitops.ConflictFile) (string, bool) {
	switch {
	case file.Ours == file.Theirs || file.Theirs == file.Base:
		return file.Ours, true
	case file.Ours == file.Base:
		return file.Theirs, true
	}
	base := conflictLines(file.Base)
	left, leftOK := conflictEdit(base, conflictLines(file.Ours))
	right, rightOK := conflictEdit(base, conflictLines(file.Theirs))
	if !leftOK || !rightOK {
		return "", false
	}
	if left.start > right.start {
		left, right = right, left
	}
	// Adjacent replacements commute. Overlaps and insertions at a shared
	// boundary leave ordering undefined.
	if left.end > right.start || left.end == right.start && (left.start == left.end || right.start == right.end) {
		return "", false
	}
	merged := slices.Concat(base[:left.start], left.lines, base[left.end:right.start], right.lines, base[right.end:])
	return strings.Join(merged, ""), true
}
