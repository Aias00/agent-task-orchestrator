package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

func TestControllerWakeCatchup(t *testing.T) {
	const parent = "task-00000000000000000000000000000001"
	const child = "task-00000000000000000000000000000002"
	const run = "run-00000000000000000000000000000003"
	notice := func(source, id string) ports.ActionItem {
		r, g, p := ports.RunID(run), ports.Generation(2), ports.TaskID(parent)
		f := &ports.NoticeFollowThrough{ExecutionBinding: ports.ExecutionBinding{TaskID: child, RunID: &r, Generation: &g},
			ID: id, ParentID: &p, Current: true, Responsible: ports.ResponsibleController, State: ports.FollowPending}
		return ports.ActionItem{Type: ports.ActionNoticeFollowThrough, Source: source, TaskID: child, ParentID: &p,
			RunID: &r, Generation: &g, ID: id, FollowThrough: f, Freshness: "current"}
	}
	one, two := strings.Repeat("a", 64), strings.Repeat("b", 64)
	t.Run("handling_binds_to_reconciliation_and_parent_root", func(t *testing.T) {
		for _, phase := range []struct {
			fact ports.FollowThroughState
			want string
		}{{ports.FollowPending, "unclaimed"}, {ports.FollowClaimed, "claimed_waiting_progress"}, {ports.FollowDiagnosing, "diagnosing"}} {
			x := notice("local", one)
			x.Type, x.ID, x.ParentID, x.Generation = ports.ActionReconciliation, run, nil, nil
			f := x.FollowThrough
			f.ParentID, f.Generation, f.State = nil, nil, phase.fact
			if phase.fact != ports.FollowPending {
				f.ClaimedAt = new(time.Now().UTC())
			}
			if phase.fact == ports.FollowDiagnosing {
				f.ProgressAt = new(time.Now().UTC())
			}
			items := presentation.ControllerItems([]presentation.ControllerAction{{ActionItem: x}}, nil, false, time.Now())
			if len(items) != 1 || items[0].ExecutionState != "needs_verification" || items[0].State != phase.want ||
				items[0].Occurrence != one || items[0].FollowThrough != f {
				t.Fatalf("reconciliation lost its handling ledger: %+v", items)
			}
			x.ID = parent
			rows := presentation.ControllerItems([]presentation.ControllerAction{{ActionItem: x}}, nil, false, time.Now())
			if len(rows) != 1 || rows[0].FollowThrough != nil || rows[0].State != "needs_verification" {
				t.Fatalf("foreign run inherited a claim: %+v", rows)
			}
		}
		root := notice("local", two)
		root.TaskID, root.ParentID, root.Generation, root.RunID = parent, nil, nil, nil
		f := root.FollowThrough
		f.TaskID, f.Generation, f.RunID = parent, nil, nil
		got := presentation.ControllerItems([]presentation.ControllerAction{{ActionItem: root}}, nil, true, time.Now())
		if len(got) != 1 || got[0].State != "unclaimed" || got[0].FollowThrough != f || len(got[0].Inspect) != 7 || got[0].Inspect[6] != parent {
			t.Fatalf("lost root binding: %+v", got)
		}
		f.ParentID = new(ports.TaskID(child))
		if got := presentation.ControllerItems([]presentation.ControllerAction{{ActionItem: root}}, nil, true, time.Now()); len(got) != 1 || got[0].FollowThrough != nil {
			t.Fatalf("accepted a foreign workflow: %+v", got)
		}
	})

	t.Run("failed_authority_does_not_truncate_healthy_pages", func(t *testing.T) {
		for _, tc := range []struct {
			sites, perSite int
			limit          int64
		}{{1, 2, 1}, {2, 31, 0}} {
			var set sources.Set
			for site := range tc.sites {
				id := fmt.Sprintf("desk%d", site)
				var items []ports.ActionItem
				for i := range tc.perSite {
					items = append(items, notice("local", fmt.Sprintf("%064x", i+1)))
				}
				reader := sources.ReadFunc(func(_ context.Context, op ports.Operation, args map[string]any) envelope.Result {
					if op != ports.OpActionItems || args["consumer"] != nil {
						t.Fatalf("unexpected operation %s", op)
					}
					return envelope.OK(ports.ActionItemsPage{ViewDigest: contract.SHA256([]byte(id)), Items: items, Count: len(items), MissingSources: []ports.ActionItemGap{}})
				})
				set = append(set, sources.Source{ID: id, Authority: ports.ClusterAuthority, Reader: reader})
			}
			set = append(set, sources.Source{ID: "down", Authority: ports.ClusterAuthority, Reader: unavailable(ports.ErrNodeUnavailable)})
			args := map[string]any{}
			if tc.limit > 0 {
				args["limit"] = tc.limit
			}
			for range 2 {
				res := controllerCatchup(t.Context(), &controllerRegistry{set: set}, args, nil, false)
				var got controllerSnapshot
				if !res.OK || json.Unmarshal(res.Data, &got) != nil || !got.Partial || got.ActionPages != 2 ||
					len(got.SourceErrors) != 1 || got.SourceErrors[0].Source != "down" || len(got.Items) != tc.sites*tc.perSite {
					t.Fatalf("partial source hid healthy rows: %+v / %s", res.Error, res.Data)
				}
				counts := map[string]int{}
				for _, item := range got.Items {
					counts[item.TaskSource]++
				}
				for _, site := range set[:tc.sites] {
					if counts[site.ID] != tc.perSite {
						t.Fatalf("lost source binding: %v", counts)
					}
				}
			}
		}
	})

	left, right := notice("east", one), notice("east", two)
	duplicate := left
	other := notice("west", one)
	old := notice("east", strings.Repeat("c", 64))
	old.FollowThrough.Current, old.FollowThrough.State = false, ports.FollowSuperseded
	closed := notice("east", strings.Repeat("d", 64))
	closed.FollowThrough.State = ports.FollowResolved
	lag := notice("south", strings.Repeat("e", 64))
	lag.Freshness = "last_known"
	unbound := notice("north", strings.Repeat("f", 64))
	unbound.FollowThrough.RunID = new(ports.RunID("run-00000000000000000000000000000004"))
	incomplete := notice("missing", strings.Repeat("0", 64))
	gap := ports.ActionItemGap{TaskID: child, Source: "missing", Code: "source_unavailable"}
	all := []ports.ActionItem{left, right, duplicate, other, old, closed, lag, unbound, incomplete}

	t.Run("authority_occurrence_and_incomplete_observations", func(t *testing.T) {
		calls := 0
		read := sources.ReadFunc(func(_ context.Context, op ports.Operation, args map[string]any) envelope.Result {
			if op != ports.OpActionItems || args["consumer"] != nil || args["questions_only"] != nil {
				t.Fatalf("unexpected read %s %v", op, args)
			}
			after := strings.Repeat("1", 64)
			page := ports.ActionItemsPage{Count: len(all), MissingSources: []ports.ActionItemGap{gap}}
			switch calls {
			case 0:
				if args["cursor"] != nil {
					t.Fatal("snapshot did not start at head")
				}
				page.Items, page.HasMore, page.NextCursor = all[:2], true, &after
			case 1:
				if args["cursor"] != after {
					t.Fatal("continuation is not bound to the action view")
				}
				page.Items = all[2:]
			default:
				t.Fatalf("extra read: %s", op)
			}
			calls++
			return envelope.OK(page)
		})
		result := controllerCatchup(t.Context(), read, map[string]any{}, nil, false)
		var snapshot controllerSnapshot
		if !result.OK || json.Unmarshal(result.Data, &snapshot) != nil || !snapshot.Partial || len(snapshot.MissingSources) != 1 ||
			len(snapshot.Items) != 6 || calls != 2 || snapshot.ActionPages != 2 {
			t.Fatalf("unexpected catchup: %+v %s", result.Error, result.Data)
		}
		for i, item := range snapshot.Items {
			if i < 3 && item.State != "unclaimed" || i >= 3 && item.State != "needs_verification" {
				t.Fatalf("unverified work or lost occurrence: %+v", item)
			}
			if len(item.Inspect) != 5 || item.Inspect[2] != parent || item.Inspect[4] != child {
				t.Fatalf("inspection lost parent binding: %+v", item)
			}
		}
	})

	t.Run("retry_restores_each_stream_from_its_own_authority", func(t *testing.T) {
		var reads []map[string]any
		read := sources.ReadFunc(func(_ context.Context, op ports.Operation, args map[string]any) envelope.Result {
			reads = append(reads, maps.Clone(args))
			switch op {
			case ports.OpReceipts:
				if args["consumer"] != "audit" || args["task_id"] != parent || args["parent_task_id"] != nil {
					t.Fatalf("wrong receipt stream: %v", args)
				}
				cursor := int64(8)
				if args["cursor"] != nil {
					if args["cursor"] != cursor {
						t.Fatalf("wrong receipt continuation: %v", args)
					}
					cursor++
				}
				return envelope.OK(map[string]any{"parent_id": parent, "consumer": "audit", "acknowledged_cursor": 7,
					"has_more": cursor == 8, "next_cursor": cursor, "receipts": []any{map[string]any{
						"cursor": cursor, "receipt_id": "history", "kind": "blocked", "run_id": "retired"}}})
			case ports.OpActionItems:
				if args["cursor"] != nil || args["consumer"] != nil || args["parent_task_id"] != parent {
					t.Fatalf("history position leaked into snapshot: %v", args)
				}
				return envelope.OK(ports.ActionItemsPage{Items: []ports.ActionItem{left}, Count: 1, MissingSources: []ports.ActionItemGap{}})
			default:
				t.Fatalf("unexpected operation %s", op)
				return envelope.Result{}
			}
		})
		actions := map[string]any{"parent_task_id": parent}
		history := map[string]any{"task_id": parent, "consumer": "audit"}
		for range 2 {
			got := controllerCatchup(t.Context(), read, actions, history, false)
			var v controllerSnapshot
			if !got.OK || json.Unmarshal(got.Data, &v) != nil || len(v.Items) != 1 || v.Items[0].Occurrence != one ||
				v.Receipts == nil || v.Receipts.Count != 2 || *v.Receipts.AcknowledgedCursor != 7 || v.Receipts.Last.Cursor != 9 {
				t.Fatalf("history reintroduced or removed live work: %s", got.Data)
			}
		}
		if len(reads) != 6 || reads[0]["cursor"] != nil || reads[3]["cursor"] != nil {
			t.Fatalf("retry skipped the durable consumer position: %v", reads)
		}
	})

	t.Run("authority_isolation_and_stale_observation", func(t *testing.T) {
		now := time.Now()
		decision := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: child,
			RunID: left.RunID, Generation: left.Generation, QuestionID: "request-00000000000000000000000000000043"})
		question := ports.ActionItem{Type: ports.ActionQuestion, ID: string(decision.QuestionID), Occurrence: &decision, Source: "node",
			SourceInstance: "demo-1", TaskID: child, ParentID: left.ParentID, RunID: left.RunID, Generation: left.Generation,
			ObservedAt: &now, Freshness: "current"}
		older := question
		older.ObservedAt = new(now.Add(-ports.ActionObservationTTL - time.Second))
		rows := []presentation.ControllerAction{{TaskSource: "live", ActionItem: question}, {TaskSource: "old", ActionItem: older}}
		items := presentation.ControllerItems(rows, nil, false, now)
		if len(items) != 2 || items[0].State != "waiting_user" || items[1].State != "needs_verification" ||
			items[0].Inspect[2] != "live:"+parent || items[1].Inspect[2] != "old:"+parent {
			t.Fatalf("cross-authority collapse or expired observation: %+v", items)
		}
	})

	t.Run("checkpoint_question_is_not_an_open_decision", func(t *testing.T) {
		member := notice("east", one)
		now := time.Now()
		question := func(key string) ports.ActionItem {
			o := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: child,
				QuestionID: ports.RequestID(key), RunID: member.RunID, Generation: member.Generation})
			return ports.ActionItem{Type: ports.ActionQuestion, ID: key, Occurrence: &o, Source: "east", SourceInstance: "fixture-east",
				TaskID: child, ParentID: member.ParentID, RunID: member.RunID, Generation: member.Generation, Freshness: "current", ObservedAt: &now}
		}
		done := question("request-00000000000000000000000000000041")
		pending := question("request-00000000000000000000000000000042")
		t.Run("open_occurrence_replayed_across_pages", func(t *testing.T) {
			other := question("request-00000000000000000000000000000043")
			checked := map[string]int{}
			next := strings.Repeat("3", 64)
			reader := sources.ReadFunc(func(_ context.Context, op ports.Operation, args map[string]any) envelope.Result {
				switch op {
				case ports.OpActionItems:
					if args["cursor"] == nil {
						return envelope.OK(ports.ActionItemsPage{Items: []ports.ActionItem{pending}, Count: 3, HasMore: true, NextCursor: &next})
					}
					if args["cursor"] != next {
						t.Fatalf("unexpected action cursor: %v", args)
					}
					return envelope.OK(ports.ActionItemsPage{Items: []ports.ActionItem{pending, other}, Count: 3})
				case ports.OpDecisionReceipt:
					checked[args["occurrence_id"].(string)]++
					return envelope.Fail(ports.ErrNotFound, "", nil)
				case ports.OpInbox:
					return envelope.OK(map[string]any{"task_id": parent, "requests": []any{
						map[string]any{"task_id": child, "request_id": pending.ID, "occurrence": pending.Occurrence},
						map[string]any{"task_id": child, "request_id": other.ID, "occurrence": other.Occurrence},
					}})
				default:
					t.Fatalf("unexpected operation %s", op)
					return envelope.Result{}
				}
			})
			res := controllerCatchup(t.Context(), reader, map[string]any{"limit": int64(2)}, nil, true)
			var view controllerSnapshot
			if !res.OK || json.Unmarshal(res.Data, &view) != nil || view.Partial || view.ActionPages != 2 || len(view.Items) != 2 ||
				view.Items[0].Occurrence != pending.Occurrence.ID || view.Items[1].Occurrence != other.Occurrence.ID ||
				view.Items[0].State != "waiting_user" || view.Items[1].State != "waiting_user" ||
				checked[pending.Occurrence.ID] != 1 || checked[other.Occurrence.ID] != 1 {
				t.Fatalf("cross-page replay: %s, decision reads %v", res.Data, checked)
			}
		})
		for _, memberState := range []string{"waiting_input", "running", "unknown", "wrong_generation"} {
			t.Run(memberState, func(t *testing.T) {
				var checks int
				reader := sources.ReadFunc(func(_ context.Context, op ports.Operation, args map[string]any) envelope.Result {
					if args["source"] != nil || args["consumer"] != nil {
						t.Fatalf("misrouted read: %v", args)
					}
					if op == ports.OpActionItems {
						return envelope.OK(ports.ActionItemsPage{Items: []ports.ActionItem{done, done, pending}, Count: 3})
					}
					if args["task_id"] != parent || args["child_task_id"] != child {
						t.Fatalf("lost member binding: %v", args)
					}
					switch op {
					case ports.OpDecisionReceipt:
						checks++
						if args["occurrence_id"] == done.Occurrence.ID {
							return envelope.OK(map[string]any{"version": 1, "state": "recorded", "occurrence": done.Occurrence, "actor_ref": "private-person"})
						}
						if args["occurrence_id"] != pending.Occurrence.ID {
							t.Fatalf("foreign question: %v", args)
						}
						return envelope.Fail(ports.ErrNotFound, "", nil)
					case ports.OpInbox:
						if memberState == "unknown" {
							return envelope.Fail(ports.ErrNodeUnavailable, "", nil)
						}
						live := *pending.Occurrence
						if memberState == "wrong_generation" {
							live.Generation = new(ports.Generation(8))
						}
						return envelope.OK(map[string]any{"task_id": parent, "requests": []any{
							map[string]any{"task_id": child, "request_id": pending.ID, "occurrence": live, "question": "private-body"}}})
					default:
						t.Fatalf("unexpected control: %s", op)
						return envelope.Result{}
					}
				})
				res := controllerCatchup(t.Context(), reader, map[string]any{}, nil, true)
				var got controllerSnapshot
				if !res.OK || json.Unmarshal(res.Data, &got) != nil || len(got.Items) != 1 || got.Items[0].ID != pending.ID ||
					checks != 2 || strings.Contains(string(res.Data), "private-") {
					t.Fatalf("answered question replay, extra decision disclosure or missing evidence: %s", res.Data)
				}
				unconfirmed := memberState == "unknown" || memberState == "wrong_generation"
				if got.Partial != unconfirmed || unconfirmed && got.Items[0].State != "needs_verification" ||
					!unconfirmed && got.Items[0].State != "waiting_user" {
					t.Fatalf("checkpoint promoted without current occurrence: %s", res.Data)
				}
			})
		}
	})

	t.Run("snapshot_drift_discards_all_candidates", func(t *testing.T) {
		read := sources.ReadFunc(func(_ context.Context, op ports.Operation, args map[string]any) envelope.Result {
			if op != ports.OpActionItems {
				t.Fatalf("unexpected operation %s", op)
			}
			if args["cursor"] != nil {
				return envelope.Fail(ports.ErrStaleRequest, "", nil)
			}
			cursor := strings.Repeat("1", 64)
			return envelope.OK(ports.ActionItemsPage{Items: []ports.ActionItem{left}, Count: 2, HasMore: true, NextCursor: &cursor})
		})
		reply := controllerCatchup(t.Context(), read, map[string]any{}, nil, false)
		if reply.OK || reply.Error.Code != ports.ErrStaleRequest || string(reply.Data) != "null" {
			t.Fatalf("mixed snapshots: %s", reply.Data)
		}
	})
}
