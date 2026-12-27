package presentation

import (
	"regexp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

var goalPrivateText = regexp.MustCompile(`[\x00-\x1f\x7f` + "\x60" + `<>|;&$\\/]|(?i)(?:^|\s)--[\w-]+|\b(?:https?|ssh|file):`)

// GoalText emits a bounded excerpt of the frozen objective or criterion label.
// Command arguments, arbitrary receipts, and prompts never enter this DTO.
func GoalText(text string, maxRunes int) string {
	lines := []string{}
	fenced := false
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if line != "" && !fenced && !credential.Contains(line) && !goalPrivateText.MatchString(line) {
			lines = append(lines, line)
		}
	}
	text = strings.Join(lines, "\n")
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-1]) + "…"
	}
	return text
}
