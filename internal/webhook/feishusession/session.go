// Package feishusession defines durable Feishu topic and summary records.
package feishusession

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func ID(key string) string {
	return "conv-" + strings.TrimPrefix(key, "webhook-v1:")
}

func ValidID(id string) bool {
	digest, ok := strings.CutPrefix(id, "conv-")
	return ok && contract.ValidSHA(ports.SHA256(digest))
}

type SummaryItem struct {
	Kind      string `json:"kind"`
	MessageID string `json:"message_id"`
	Label     string `json:"label,omitempty"`
	Text      string `json:"text,omitempty"`
}

// Summarize indexes explicit public decisions, alternatives and actions by
// source. In a shared topic free-form text remains in the original journal.
func Summarize(messageID, text string, private bool) []SummaryItem {
	var out []SummaryItem
	for line := range strings.SplitSeq(text, "\n") {
		label, value, ok := strings.Cut(strings.TrimSpace(line), "：")
		if !ok {
			label, value, ok = strings.Cut(strings.TrimSpace(line), ":")
		}
		value = strings.TrimSpace(value)
		if !ok || value == "" {
			continue
		}
		kind := ""
		switch label {
		case "决定", "已确认", "方案":
			kind = "decision"
		case "备选", "方案一", "方案二", "方案三":
			kind = "alternative"
		case "待办":
			kind = "todo"
		default:
			continue
		}
		item := SummaryItem{Kind: kind, MessageID: messageID, Label: label}
		if private {
			runes := []rune(value)
			item.Text = string(runes[:min(len(runes), 180)])
		}
		out = append(out, item)
		if len(out) == 8 {
			break
		}
	}
	return out
}
