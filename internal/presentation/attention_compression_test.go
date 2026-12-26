package presentation

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestActiveContextDeskCompactionAndAuthorizedExpansion(t *testing.T) {
	bigLog := strings.Repeat("verbose test output line\n", 80) // ~2000 bytes
	shortNote := "All 42 unit tests passed."
	digest := ports.SHA256(strings.Repeat("d", 64))

	desk := CompactActiveContext([]ports.ContextDeskItem{
		{RefID: "rcpt-short", Kind: "receipt", Summary: shortNote, RawContent: shortNote, Digest: digest, Version: 1},
		{RefID: "rcpt-long", Kind: "receipt", Summary: "Race suite passed with 2 warnings", RawContent: bigLog, Digest: digest, Version: 2},
	}, 256)

	if desk.ArchivedCount != 1 {
		t.Fatalf("archived_count = %d, want 1", desk.ArchivedCount)
	}
	if !(desk.ActiveBytes < desk.TotalRawBytes/4) {
		t.Fatalf("expected active bytes (%d) << total raw bytes (%d)", desk.ActiveBytes, desk.TotalRawBytes)
	}

	// Unauthorized expansion must fail closed.
	if _, err := ExpandArchivedReference(desk, "rcpt-long", false, 2, digest); err == nil {
		t.Fatal("expected unauthorized archive expansion to fail")
	}
	// Stale version or mismatched digest must fail closed.
	if _, err := ExpandArchivedReference(desk, "rcpt-long", true, 1, digest); err == nil {
		t.Fatal("expected stale version archive expansion to fail")
	}
	if _, err := ExpandArchivedReference(desk, "rcpt-long", true, 2, ports.SHA256(strings.Repeat("e", 64))); err == nil {
		t.Fatal("expected mismatched digest archive expansion to fail")
	}
	// Authorized + matching version/digest succeeds.
	got, err := ExpandArchivedReference(desk, "rcpt-long", true, 2, digest)
	if err != nil || got.RawContent != bigLog {
		t.Fatalf("expected authorized expansion to return raw content, err=%v", err)
	}
}

func TestClusterExceptionsAndLayeredSummary(t *testing.T) {
	clusters := ClusterExceptions([]ports.ExceptionSignal{
		{TaskID: "task-1", OccurrenceID: "occ-1", ReasonCode: "CHECK_FAILED", BlockerCategory: "host_check", ScopeOrCriterion: "go-race", Summary: "task-1 race failure", EvidenceRef: "/tasks/task-1"},
		{TaskID: "task-2", OccurrenceID: "occ-2", ReasonCode: "CHECK_FAILED", BlockerCategory: "host_check", ScopeOrCriterion: "go-race", Summary: "task-2 race failure", EvidenceRef: "/tasks/task-2"},
		{TaskID: "task-3", OccurrenceID: "occ-3", ReasonCode: "REVIEW_CHANGES_REQUESTED", BlockerCategory: "review", ScopeOrCriterion: "auth", Summary: "task-3 review blocker", EvidenceRef: "/tasks/task-3"},
	})
	if len(clusters) != 2 {
		t.Fatalf("len(clusters) = %d, want 2", len(clusters))
	}
	if clusters[0].Count != 2 || len(clusters[0].DistinctOccurrences) != 2 || len(clusters[0].AffectedTasks) != 2 {
		t.Fatalf("top cluster = %+v", clusters[0])
	}

	commit := ports.GitOID(strings.Repeat("f", 40))
	layered := BuildLayeredSummary(
		"已完成权限收紧与竞态修复。",
		[]string{"飞书只读成员不再看到宿主机路径", "接口响应延迟降低 30%"},
		"请确认是否按默认配置发布？",
		[]ports.DecisionOptionSummary{
			{Option: "放行发布", Consequence: "按当前构建生效", Recommended: true},
			{Option: "追加一轮深审", Consequence: "延迟 15 分钟并消耗额外 Token"},
		},
		ports.EngineeringEvidenceLayer{
			Commit:        &commit,
			DiffRef:       "diff://task-1",
			CheckReceipts: []string{"rcpt-1", "rcpt-2"},
			TraceRef:      "trace://task-1",
		},
	)
	if len([]rune(layered.Human.IMBrief)) == 0 || len([]rune(layered.Human.IMBrief)) > MaxIMBriefRunes {
		t.Fatalf("unexpected IMBrief length: %q", layered.Human.IMBrief)
	}
	if strings.Contains(layered.Human.IMBrief, "rcpt-1") || strings.Contains(layered.Human.IMBrief, "diff://") {
		t.Fatalf("human IMBrief must not dump raw engineering refs: %q", layered.Human.IMBrief)
	}
	if len(layered.Engineering.CheckReceipts) != 2 || layered.Engineering.Commit == nil {
		t.Fatalf("engineering layer missing receipts/commit: %+v", layered.Engineering)
	}
}
