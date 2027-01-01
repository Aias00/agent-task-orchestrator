package record

import (
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestActionableNoticeEvidenceParentCheckpoint(t *testing.T) {
	run := ports.RunID("run-fixture")
	for _, tc := range []struct {
		name       string
		receipt    ports.RunID
		generation ports.Generation
		outcome    string
		want       bool
	}{
		{"bound", run, 1, "blocked", true},
		{"bad optional field", run, 1, "blocked", false},
		{"missing generation", run, 1, "blocked", false},
		{"retry", "run-old", 1, "blocked", false},
		{"replaced member", run, 0, "blocked", false},
		{"recovery", run, 1, "stopped", false},
	} {
		node := Object{"state": Document(`"blocked"`), "error": Document(`"WORKER_BLOCKED"`), "generation": Document("1"),
			"run_id": Document(`"run-fixture"`), "run_error": Document(`"WORKER_BLOCKED"`)}
		if err := node.Set("run_outcome", tc.outcome); err != nil {
			t.Fatal(err)
		}
		if err := node.Set("notice_evidence", map[string]any{"run_id": tc.receipt, "generation": tc.generation,
			"facts": map[string]any{"reason": "WORKER_BLOCKED", "worker": "postgres_evidence", "checks": "private-body"}}); err != nil {
			t.Fatal(err)
		}
		if tc.name == "missing generation" {
			node["generation"] = Document("null")
		}
		if tc.name == "bad optional field" {
			node["notice_evidence"] = Document(strings.Replace(string(node["notice_evidence"]), `"checks":"private-body"`, `"checks":[]`, 1))
		}
		p := Parent{Backend: "cluster", ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "root", Owner: "fixture"}, Status: "blocked", Epoch: 2},
			State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{"verify": node}}
		p.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "child", ChildName: "verify"}, State: "blocked", RunID: &run, Generation: 1}}
		p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final", ChildName: Final}, State: "invalidated"}
		p.CaptureParentNotifications(nil, time.Now())
		if len(p.Notifications) != 1 {
			t.Fatalf("%s: missing authority notice", tc.name)
		}
		for _, n := range p.Notifications {
			body := n.Notice.Body
			if strings.Contains(body, "PostgreSQL") != tc.want || !strings.Contains(body, "verify") || strings.Contains(body, "private-body") ||
				strings.Contains(body, "00000000-0000-0000-0000-000000000001") || !tc.want && !strings.Contains(body, "未知") {
				t.Fatalf("%s: wrong checkpoint diagnostics %q", tc.name, body)
			}
		}
	}
}

func TestActionableNoticeEvidenceClusterDecision(t *testing.T) {
	for _, phase := range []string{"waiting_input", "blocked", "awaiting_acceptance"} {
		t.Run(phase, func(t *testing.T) {
			run := ports.RunID("run-current")
			now := time.Now().UTC()
			epoch := ports.Generation(1)
			node := Object{}
			put := func(k string, v any) {
				t.Helper()
				if err := node.Set(k, v); err != nil {
					t.Fatal(err)
				}
			}
			q := ports.RequestID("request-" + strings.Repeat("a", 32))
			ch := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "child", ChildName: "verify"}, State: phase, Generation: epoch, RunID: &run}
			p := Parent{Backend: "cluster", ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "root", Owner: "fixture"}, Status: "blocked", Epoch: 1},
				State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{"verify": node}}
			p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final", ChildName: Final}, State: "invalidated"}
			put("run_id", run)
			put("generation", epoch)
			put("state", phase)
			put("run_outcome", phase)
			obs := ports.ActionObservation{RunID: &run, Generation: &epoch, ObservedAt: &now, Questions: []ports.RequestID{q}}
			want := "安装器"
			switch phase {
			case "blocked":
				want = "需要你"
				code := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
				put("error", code)
				put("run_error", code)
				put("notice_evidence", map[string]any{"run_id": run, "generation": epoch, "facts": ports.NoticeEvidence{Reason: code, ReviewBudget: true, Checks: "passed"}})
				obs.ReviewBudgetID = q
			case "waiting_input":
				put("notice_topic", "installer")
			case "awaiting_acceptance":
				want = "人工验收"
				ch.Artifact = &ports.DependencyProduct{ProductID: "proof", RunID: run, Generation: epoch, TaskID: ch.Task.ID}
				ch.Manifest = &ports.IntegrationManifest{Digest: "input"}
			}
			put("action_items", obs)
			if phase != "blocked" {
				p.Status = "waiting_input"
			}
			p.Children = []ports.ChildSnapshot{ch}
			p.CaptureParentNotifications(nil, now)
			if len(p.Notifications) != 1 {
				t.Fatalf("missing %s notice", phase)
			}
			for id, row := range p.Notifications {
				if !strings.Contains(row.Notice.Body, want) || !p.noticeCurrent(row, now) {
					t.Fatalf("inactive decision: %+v", row)
				}

				store := &activityNoticeStore{parent: &p, now: now, allow: true}
				outbox := ParentOutbox{Store: store}
				claim, err := outbox.Claim(t.Context(), row.Notice)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v %v", claim, err)
				}
				inbox := p
				inbox.Notifications = nil
				target := "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
				inbox.State = Object{}
				if err := inbox.State.Set("origin", []string{"dsh", target}); err != nil {
					t.Fatal(err)
				}
				inbox.CaptureParentNotifications(nil, now)
				caller := ports.Caller{Principal: p.Task.Owner, Origin: ports.OriginMCP, DSHSession: ports.DSHSessionID(target)}
				assertInbox := func(current bool) {
					t.Helper()
					rows := inbox.ReadNoticeInbox(caller)
					if len(rows) != 1 || rows[0].Current != current || strings.Contains(rows[0].Body, want) != current {
						t.Fatalf("inbox current=%t: %+v", current, rows)
					}
				}
				assertInbox(true)
				if phase == "awaiting_acceptance" {
					p.Children[0].Approval = &ports.AcceptanceBinding{ProductID: "proof", RunID: run, Generation: epoch, InputSHA256: "input"}
				} else {
					// A subsequent node sample still reports a paused run after answering.
					delete(node, "action_items")
				}
				assertInbox(false)
				intent, err := outbox.Begin(t.Context(), *claim, nil)
				if err != nil || intent != nil || p.Notifications[id].Notice.State != ports.NoticeCancelled {
					t.Fatalf("stale decision crossed send fence: %+v %v", intent, err)
				}
				if p.noticeCurrent(row, now) {
					t.Fatalf("stale %s decision remained eligible", phase)
				}
				p.CaptureParentNotifications(nil, now.Add(time.Second))
				if current := p.Notifications[id]; p.noticeCurrent(current, now.Add(time.Second)) && strings.Contains(current.Notice.Body, want) {
					t.Fatalf("resampling restored the prompt: %s", current.Notice.Body)
				}
			}
		})
	}
}

func TestActionableNoticeEvidenceParentObservation(t *testing.T) {
	for _, tc := range []struct {
		state  string
		reason ports.ErrorCode
		extra  string
		want   string
	}{
		{"invalidated", ports.ErrProductChanged, "{}", "产物与绑定版本"},
		{"blocked", ports.ErrInvalidEvidence, `{"revalidation":{"failures":3,"last_step":"export"}}`, "复核读取"},
		{"blocked", ports.ErrBindingChanged, `{"revalidation":{"failures":1,"last_step":"binding"}}`, "复核绑定"},
		{"invalidating", ports.ErrCleanupBlocked, "{}", "清理受阻"},
		{"invalidating", ports.ErrCleanupBlocked, `{"stop_recovery_pending":true}`, "停止恢复"},
		{"resetting", ports.ErrCleanupBlocked, "{}", "重置清理"},
		{"unknown", "MUTATION_VIOLATION", "{}", "违规变更"},
		{"blocked", "MUTATION_VIOLATION", "{}", "审阅期间"},
		{"blocked", ports.ErrInputPending, "{}", "未覆盖的输入"},
	} {
		node, err := Decode[Object](tc.extra)
		if err != nil {
			t.Fatal(err)
		}
		if err = node.Set("state", tc.state); err != nil {
			t.Fatal(err)
		}
		if err = node.Set("error", tc.reason); err != nil {
			t.Fatal(err)
		}
		raw, err := JSON(node)
		if err != nil {
			t.Fatal(err)
		}
		run := ports.RunID("run-current")
		p := Parent{Backend: "cluster", ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "root", Owner: "fixture"}, Status: "blocked", Epoch: 1},
			State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{"verify": node}}
		p.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "child", ChildName: "verify"}, State: tc.state, RunID: &run, Document: Document(raw)}}
		p.Final = ports.ChildSnapshot{State: "pending"}
		p.CaptureParentNotifications(nil, time.Now())
		if len(p.Notifications) != 1 {
			t.Fatalf("missing %s observation", tc.state)
		}
		for _, row := range p.Notifications {
			if !strings.Contains(row.Notice.Body, tc.want) || strings.Contains(row.Notice.Body, "Worker") {
				t.Fatalf("%s: got %q", tc.state, row.Notice.Body)
			}
		}
	}
}
