package webhook

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestFeishuNoticeHighlightsReviewRoundCircuitBreaker(t *testing.T) {
	root := ports.TaskID("task-11111111111111111111111111111111")
	route := ports.NotificationRoute{Root: root}
	notice := ports.BoardNotice{
		Kind:         ports.BoardNoticeQuestion,
		TaskID:       root,
		Reason:       "REVIEW_CHANGES_REQUESTED",
		OccurrenceID: "occurrence-" + strings.Repeat("a", 64),
		Responsible:  ports.ResponsibleHuman,
	}
	got := noticeText(route, notice, "https://ato.invalid")
	if !strings.Contains(got, "ATO 待拍板 · 审查已达轮次上限") || !strings.Contains(got, "REVIEW_CHANGES_REQUESTED") || !strings.Contains(got, "occurrence_id=") {
		t.Fatalf("review budget Feishu notice = %q", got)
	}
}
