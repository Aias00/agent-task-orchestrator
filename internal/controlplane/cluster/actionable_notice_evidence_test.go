package cluster

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
)

func TestActionableNoticeEvidenceClusterManualProof(t *testing.T) {
	run := ports.RunID(boardTestID("run", 1))
	now := time.Now().UTC()
	for _, kind := range []ports.TaskKind{ports.StandaloneTask, ports.ChildTask} {
		t.Run(string(kind), func(t *testing.T) {
			p := ports.ExecutionProductBinding{ExecutionBinding: ports.ExecutionBinding{TaskID: ports.TaskID(boardTestID("task", 1)), RunID: &run},
				ProductID: ports.ProductID("product-" + strings.Repeat("a", 64)), InputSHA: ports.SHA256(strings.Repeat("b", 64))}
			if kind == ports.ChildTask {
				p.Generation = new(ports.Generation(1))
			}
			for _, commands := range []bool{false, true} {
				technical := &ports.ExecutionTechnicalFacts{CommandCriteria: []string{}}
				if commands {
					technical.CommandCriteria = []string{"probe"}
				}
				f := ports.ExecutionPhaseFacts{Kind: kind, RawStatus: "awaiting_acceptance", ManualPending: &p, ExecutionProductBinding: p, Technical: technical}
				boardTechnicalProof(&f, nil, p.InputSHA, &ports.BoardVerifiedProduct{ID: p.ProductID, InputSHA: p.InputSHA, ManifestSHA: p.InputSHA, ChecksPassedAt: &now})
				if f.ChecksPassedAt == nil {
					t.Fatal("fixture lacks settled batch")
				}
				card := execution.ProjectExecutionPhase("", f)
				body := notice.RouteSummary(ports.BoardNoticeAcceptance, "", card.NoticeEvidence)
				if card.DisplayPhase != ports.PhaseAwaitingAcceptance || strings.Contains(body, "宿主检查通过") != commands || !strings.Contains(body, "人工验收") {
					t.Fatalf("commands=%t phase=%q proof=%+v body=%q", commands, card.DisplayPhase, f.Technical, body)
				}
			}
		})
	}
}

func TestActionableNoticeEvidenceClusterSnapshot(t *testing.T) {
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
	row := boardTestTask(1, node, "blocked")
	run := ports.RunID(boardTestID("run", 1))
	const topic = "postgres_evidence"
	for _, tc := range []struct {
		name      string
		witnessed ports.RunID
		stop      bool
		expect    string
	}{
		{"settled", run, false, topic},
		{"prior run", ports.RunID(boardTestID("run", 2)), false, ""},
		{"stopped", run, true, ""},
	} {
		row.Snapshot.Document = json.RawMessage(fmt.Sprintf(
			`{"status":"blocked","reason":"WORKER_BLOCKED","execution":{"state":"idle","verified":true,"stop_requested":%t,"run_id":%q},
    "notice_evidence":{"run_id":%q,"facts":{"reason":"WORKER_BLOCKED","worker":%q}}}`, tc.stop, run, tc.witnessed, topic))
		if tc.name == "settled" {
			valid := row.Snapshot.Document
			row.Snapshot.Document = []byte(strings.Replace(string(valid), `"worker":`, `"checks":{},"worker":`, 1))
			var cp standaloneActionCheckpoint
			if err := json.Unmarshal(row.Snapshot.Document, &cp); err != nil || cp.Execution.RunID == nil || *cp.Execution.RunID != run {
				t.Fatalf("optional detail damaged the action checkpoint: %+v %v", cp, err)
			}
			if got := (boardView{}).standalone(row).Root; got.NoticeEvidence.Worker != "" || got.RawReason != "WORKER_BLOCKED" {
				t.Fatalf("partial observation was used: %+v", got)
			}
			for _, bad := range []string{`"verified":{}`, `"stop_requested":"false"`, `"stop_requested":null`} {
				key := strings.SplitN(bad, ":", 2)[0]
				old := key + ":false"
				if key == `"verified"` {
					old = key + ":true"
				}
				row.Snapshot.Document = []byte(strings.Replace(string(valid), old, bad, 1))
				if err := json.Unmarshal(row.Snapshot.Document, &cp); err != nil || cp.Execution.RunID == nil || *cp.Execution.RunID != run {
					t.Fatalf("optional flags damaged the action checkpoint: %v", err)
				}
				if got := (boardView{}).standalone(row).Root; got.NoticeEvidence.Worker != "" || got.RawReason != "WORKER_BLOCKED" {
					t.Fatalf("malformed verification trusted: %+v", got)
				}
			}
			row.Snapshot.Document = valid
		}
		view := boardView{}
		card := view.standalone(row).Root
		if card.NoticeEvidence.Worker != tc.expect {
			t.Fatalf("%s: got %+v", tc.name, card.NoticeEvidence)
		}
	}
}
