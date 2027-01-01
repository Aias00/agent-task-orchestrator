package sqlite

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

const noticeInboxSession = "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

func noticeParentWithQuestion(t *testing.T, backend, phase, origin string, run ports.RunID, q ports.RequestID) (record.Parent, ports.Caller) {
	t.Helper()
	c := ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginMCP, DSHSession: noticeInboxSession}
	target := fixtureSession
	if origin == "dsh" {
		target = string(c.DSHSession)
	}
	if backend == "local" {
		c.Authority = ports.LocalAuthority
	}
	spec := parentfixture.Frozen(t, record.Document(`{"repo_alias":"fixture","repo_root":"fixture","repo_key":"fixture","integration_node_id":"node","final_node_id":"node",
		"bindings":{"node":{"root":"/fixture","key":"/fixture/.git"}},"max_parallel":1,
		"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"verify","node_id":"node","spec":{"worker_contract":{"acceptance":[]}}}]}`))
	p, err := record.ParentForCreate(fixtureCodec{}, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: spec}, Request: ports.RequestIntent{Caller: c, Operation: ports.OpSubmit, Key: "notice", Digest: "fixture"},
		Origin: ports.SubmissionOrigin{Kind: origin, SessionID: &target},
	}, "task-00000000000000000000000000000002", backend, "fixture")
	must(t, err)
	generation := ports.Generation(0)
	now := time.Now().UTC()
	node := p.Nodes["verify"]
	obs := ports.ActionObservation{Questions: []ports.RequestID{q}, RunID: &run, Generation: &generation, ObservedAt: &now}
	if backend == "local" {
		must(t, node.Set("task_id", fixtureTask))
	}
	must(t, node.Set("state", phase))
	must(t, node.Set("run_id", run))
	if phase == "blocked" {
		obs.ReviewBudgetID = q
		code := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
		must(t, node.Set("error", code))
		must(t, node.Set("run_error", code))
		must(t, node.Set("run_outcome", phase))
		must(t, node.Set("notice_evidence", map[string]any{"run_id": run, "generation": generation, "facts": ports.NoticeEvidence{Reason: code, ReviewBudget: true}}))
	} else {
		must(t, node.Set("notice_topic", "installer"))
	}
	must(t, node.Set("action_items", obs))
	must(t, p.State.Set("nodes", p.Nodes))
	must(t, p.State.Set("status", "running"))
	p.Status = "running"
	p.Children[0], err = p.Child("verify")
	must(t, err)
	p.CaptureParentNotifications(fixtureCodec{}, now)
	if len(p.Notifications) != 1 {
		t.Fatalf("missing %s notice", phase)
	}
	return p, c
}

func noticeController(t *testing.T) *Controller {
	t.Helper()
	ctx := t.Context()
	s := &Controller{Path: filepath.Join(t.TempDir(), "controller.db"), Cluster: "fixture", Codec: fixtureCodec{},
		Policy: record.Document(`{"nodes":{"node":{"capacity":1,"token_sha256":"fixture"}},"principals":{"fixture":{"scopes":["read","human"],"codex_target_sha256":["` + string(contract.SHA256([]byte(fixtureSession))) + `"],"grants":{"node":["fixture"]},"dsh_session_id":"` + noticeInboxSession + `"}}}`)}
	_, err := s.Initialize(ctx)
	must(t, err)
	must(t, s.Open(ctx))
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

func seedDecisionParent(t *testing.T, s *Controller, p record.Parent) {
	t.Helper()
	doc, err := p.EncodeState()
	must(t, err)
	s.db.execFixture(t, t.Context(), `INSERT INTO workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
		VALUES(?,?,'notice','digest',?,?,?,?,?)`, p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, doc, record.Now(), record.Now())
}

func TestActionableNoticeEvidenceClusterAnswerFence(t *testing.T) {
	for _, phase := range []string{"blocked", "waiting_input"} {
		for _, when := range []string{"before claim", "after claim", "reconciled", "inbox", "late receipt"} {
			t.Run(phase+"/"+when, func(t *testing.T) {
				ctx := t.Context()
				s := noticeController(t)
				origin := "codex"
				if when == "inbox" {
					origin = "dsh"
				}
				run := ports.RunID("run-00000000000000000000000000000001")
				q := ports.RequestID("request-00000000000000000000000000000001")
				p, c := noticeParentWithQuestion(t, "cluster", phase, origin, run, q)
				member := p.Children[0]
				seedDecisionParent(t, s, p)
				args, err := record.JSON(map[string]any{"node_id": "verify", "_generation": member.Generation, "_run_id": run, "_control_epoch": p.Epoch, "question_id": q})
				must(t, err)
				s.db.execFixture(t, ctx, `INSERT INTO workflow_commands(id,workflow_id,operation,principal,arguments) VALUES('answer',?,'answer',?,?)`, p.Task.ID, c.Principal, args)
				lease, err := s.ClaimParent(ctx, "scheduler", nil, time.Minute)
				must(t, err)
				if lease == nil {
					t.Fatal("missing live controller lease")
				}
				f := ports.ParentFence{ParentID: p.Task.ID, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: p.Epoch}
				cmd, err := s.BeginParentCommand(ctx, f)
				must(t, err)
				if cmd == nil {
					t.Fatal("missing answer command")
				}
				box := record.ParentOutbox{Store: s}
				var prompt ports.Notification
				for _, n := range p.Notifications {
					prompt = n.Notice
				}
				want := "安装器"
				if phase == "blocked" {
					want = "追加审阅"
				}
				if !strings.Contains(prompt.Body, want) {
					t.Fatalf("unanswered prompt: %q", prompt.Body)
				}
				read := func(current bool) {
					t.Helper()
					rows, err := s.ReadParentNoticeInbox(ctx, p.Task.ID, c)
					must(t, err)
					if len(rows) != 1 || rows[0].Current != current || strings.Contains(rows[0].Body, want) != current {
						t.Fatalf("inbox current=%v: %+v", current, rows)
					}
				}
				var claim *ports.NoticeClaim
				if when == "inbox" {
					read(true)
				} else if when != "before claim" {
					claim, err = box.Claim(ctx, prompt)
					must(t, err)
					if claim == nil {
						t.Fatal("unanswered question was not claimed")
					}
				}
				var intent *ports.NoticeAttempt
				if when == "reconciled" {
					cmd.State, cmd.Result = ports.ParentCommandUnknown, record.Document(`{"ok":false,"error":{"code":"REQUEST_UNRESOLVED"}}`)
					must(t, s.SettleParentCommand(ctx, f, *cmd))
					cmd, err = s.BeginParentCommand(ctx, f)
					must(t, err)
					if cmd == nil || cmd.State != ports.ParentCommandUnknown {
						t.Fatal("lost the original command on reconciliation")
					}
				}
				if when == "late receipt" {
					intent, err = box.Begin(ctx, *claim, nil)
					must(t, err)
					if intent == nil {
						t.Fatal("unanswered question did not reach intent")
					}
				}
				detail, err := json.Marshal(map[string]any{"request_id": q, "task_id": member.Task.ID, "state": "answered"})
				must(t, err)
				ack := ports.ControlReceipt{Task: member.Task, RunID: &run, State: ports.EffectApplied, Detail: detail}
				cmd.Result, err = json.Marshal(map[string]any{"ok": true, "data": ack})
				must(t, err)
				cmd.State = ports.CommandAcknowledged
				must(t, s.SettleParentCommand(ctx, f, *cmd))
				// No scheduler tick. The 90-second observation still contains q.
				switch when {
				case "inbox":
					read(false)
				case "before claim":
					stale, err := box.Claim(ctx, prompt)
					must(t, err)
					if stale != nil {
						t.Fatal("answered prompt was claimed")
					}
				case "late receipt":
					receipt := ports.QueueReceipt{AttemptID: intent.AttemptID, Binding: intent.Binding, Target: *intent.Notice.Target, MessageID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
					for range 2 {
						ok, err := box.Finish(ctx, *intent, receipt)
						must(t, err)
						if !ok {
							t.Fatal("bound late receipt lost")
						}
					}
				default:
					if when == "reconciled" {
						must(t, s.SettleParentCommand(ctx, f, *cmd))
					}
					stale, err := box.Begin(ctx, *claim, nil)
					must(t, err)
					if stale != nil {
						t.Fatalf("answered prompt reached intent: %s", stale.Notice.Body)
					}
				}
			})
		}
	}
}

func TestActionableNoticeEvidenceLocalInboxAnswer(t *testing.T) {
	for _, phase := range []string{"blocked", "waiting_input"} {
		t.Run(phase, func(t *testing.T) {
			tasks, ctx, run, _, _ := fixtureReviewRun(t, `{}`)
			must(t, InitializeParents(ctx, tasks.path))
			s, err := OpenParents(ctx, tasks.path, fixtureCodec{}, false)
			must(t, err)
			defer s.Close()
			kind, answer := "clarification", "yes"
			if phase == "blocked" {
				kind, answer = ports.ReviewBudgetQuestion, "+2"
			}
			q, err := tasks.OpenQuestion(ctx, ports.Question{TaskID: fixtureTask, Kind: kind, Text: "fixture", Reason: "fixture", RunID: &run.Binding.RunID}, nil)
			must(t, err)
			p, c := noticeParentWithQuestion(t, "local", phase, "dsh", run.Binding.RunID, q.ID)
			doc, err := p.EncodeState()
			must(t, err)
			s.execFixture(t, ctx, `INSERT INTO workflows(id,owner,request_key,request_digest,spec_json,spec_digest,state_json,status,created_at,updated_at)
				VALUES(?,?,'notice','digest',?,?,?,'running',?,?)`, p.Task.ID, c.Principal, string(p.SpecDoc), p.SpecDigest, doc, record.Now(), record.Now())
			read := func(current bool) {
				t.Helper()
				rows, err := s.ReadParentNoticeInbox(ctx, p.Task.ID, c)
				must(t, err)
				if len(rows) != 1 || rows[0].Current != current || strings.Contains(rows[0].Body, "已过期") == current {
					t.Fatalf("current=%v: %+v", current, rows)
				}
			}
			read(true)
			_, err = tasks.RecordAnswer(ctx, fixtureTask, ports.AnswerRequest{QuestionID: q.ID, Answer: answer, Actor: c})
			must(t, err)
			read(false)
		})
	}
}

func TestActionableNoticeEvidenceDamagedDecision(t *testing.T) {
	ctx := t.Context()
	run := ports.RunID("run-00000000000000000000000000000001")
	q := ports.RequestID("request-00000000000000000000000000000001")
	for _, kind := range []string{"codex", "dsh"} {
		t.Run(kind, func(t *testing.T) {
			p, c := noticeParentWithQuestion(t, "cluster", "waiting_input", kind, run, q)
			var id ports.NoticeID
			for key := range p.Notifications {
				id = key
			}
			// Round-trip through the real checkpoint reader, preserving the
			// exact stored message and attempt while damaging only Decision.
			reload := func(bad bool) {
				t.Helper()
				state, err := p.EncodeState()
				must(t, err)
				if bad {
					damaged := strings.Replace(state, `"Decision":"installer"`, `"Decision":[]`, 1)
					if state == damaged {
						t.Fatal("missing installer decision field")
					}
					state = damaged
				}
				p, err = record.DecodeParent(p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, state, false, p.Epoch, record.Now())
				must(t, err)
				must(t, p.Prepare(fixtureCodec{}))
				if len(p.Children) != 1 || p.Children[0].State != "waiting_input" || p.Notifications[id].MemberID != p.Children[0].Task.ID {
					t.Fatal("damaged decision changed workflow binding")
				}
			}
			reload(false)
			if kind == "dsh" {
				if rows := p.ReadNoticeInbox(c); len(rows) != 1 || !rows[0].Current {
					t.Fatal("unanswered item lost")
				}
				reload(true)
				if rows := p.ReadNoticeInbox(c); len(rows) != 1 || rows[0].Current || strings.Contains(rows[0].Body, "安装器") {
					t.Fatalf("corrupt inbox: %+v", rows)
				}
				return
			}
			// Use the durable authority and corrupt only the projection after
			// creating an intent. A receipt's binding remains authoritative.
			s := noticeController(t)
			seedDecisionParent(t, s, p)
			box := record.ParentOutbox{Store: s}
			claim, err := box.Claim(ctx, p.Notifications[id].Notice)
			must(t, err)
			if claim == nil {
				t.Fatal("expected claim")
			}
			a, err := box.Begin(ctx, *claim, nil)
			must(t, err)
			if a == nil {
				t.Fatal("expected intent")
			}
			s.db.execFixture(t, ctx, `UPDATE workflows SET state=replace(state, '"Decision":"installer"', '"Decision":[]') WHERE id=?`, p.Task.ID)
			_, err = s.Parent(ctx, p.Task.ID)
			must(t, err)
			receipt := ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
			for range 2 {
				ok, err := box.Finish(ctx, *a, receipt)
				must(t, err)
				if !ok {
					t.Fatal("dropped bound receipt after Decision damage")
				}
			}
		})
	}
}
