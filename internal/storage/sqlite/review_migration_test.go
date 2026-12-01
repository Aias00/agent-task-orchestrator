package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type panelRegression struct {
	store  *Local
	ctx    context.Context
	run    ports.RunRecord
	group  ports.ReviewGroup
	config *ports.ReviewerConfig
}

func openRegressionPanel(t *testing.T, n int, cross bool) panelRegression {
	t.Helper()
	var members []map[string]any
	for i := range n {
		kind := "codex"
		if cross && i == 0 {
			kind = "agy"
		}
		members = append(members, map[string]any{"id": fmt.Sprintf("member-%d", i), "agent": map[string]string{"kind": kind}})
	}
	cfg := map[string]any{"members": members, "policy": "all", "checklist": []string{}, "design_docs": []string{}, "max_review_rounds": 2}
	if cross {
		cfg["cross_review"] = true
	}
	doc, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, ctx, run, config, _ := fixtureReviewRun(t, string(doc))
	group, err := store.BeginReviewGroup(ctx, ports.ReviewGroup{Binding: ports.ReviewerRequestBinding{Run: run.Binding, Round: 1, Product: "product-fixture", ConfigSHA: config.Digest}, Config: *config})
	if err != nil {
		t.Fatal(err)
	}
	return panelRegression{store, ctx, run, group, config}
}

func (p panelRegression) save(t *testing.T, index int, phase ports.ReviewPhase, result ports.ReviewResult) {
	t.Helper()
	b := p.group.Binding
	b.Run, b.Phase, b.MemberID = p.run.Binding, phase, &p.config.Members[index].ID
	if err := p.store.StartReviewMember(p.ctx, b); err != nil {
		t.Fatal(err)
	}
	tree := ports.SHA256("unchanged-fixture-tree")
	err := p.store.SaveReviewMember(p.ctx, ports.ReviewReceipt{Binding: b, Result: result, Tripwire: &ports.MutationWitness{Before: tree, After: &tree, State: ports.ObservationWitnessed}})
	if err != nil {
		t.Fatal(err)
	}
}

func memberVerdict(decision string, findings ...ports.Finding) ports.ReviewResult {
	return ports.ReviewResult{OK: true, Code: "OK", Verdict: &ports.ReviewVerdict{Verdict: decision, Summary: "synthetic", Findings: findings}}
}

func samplePanelBlocker() ports.Finding {
	return ports.Finding{ID: "F1", File: "app.py", Lines: "L1", Severity: "blocker", Category: "correctness", Title: "Fix condition", Evidence: "Wrong branch", RequiredFix: "Handle the missing case"}
}

type storedAggregate struct {
	Verdict  string
	Findings []struct {
		ID, Evidence, File string
		Sources            []map[string]string
	}
	SourceCount int `json:"source_finding_count"`
}

func (p panelRegression) finish(t *testing.T) storedAggregate {
	t.Helper()
	row, err := p.store.Task(p.ctx, p.run.Binding.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	finish := ports.GroupFinish{Group: p.group, Witness: &ports.ReviewSettlementWitness{ExpectedTaskRevision: row.Revision, Product: ports.Product{ID: p.group.Binding.Product, Base: row.Spec.Base}}}
	group, err := p.store.FinishReviewGroup(p.ctx, finish)
	if err != nil || group.State != "completed" {
		t.Fatalf("settlement: %+v, %v", group, err)
	}
	var raw []byte
	if err := p.store.reader.QueryRowContext(p.ctx, "SELECT verdict_json FROM review_groups WHERE id=? AND task_id=?", group.ID, p.run.Binding.Task.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got storedAggregate
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReviewAggregatePriorityAndExactSources(t *testing.T) {
	a, b, c := samplePanelBlocker(), samplePanelBlocker(), samplePanelBlocker()
	b.Title, b.ID = " Fix   condition ", "renamed"
	c.RequiredFix, c.ID = "Keep the original branch", "F2"
	for _, tc := range []struct{ left, right, want string }{{"request_changes", "request_changes", "request_changes"}, {"blocked", "request_changes", "blocked"}, {"approve", "approve", "approve"}} {
		p := openRegressionPanel(t, 2, false)
		left, right := memberVerdict(tc.left, a), memberVerdict(tc.right, b, c)
		if tc.want == "approve" {
			left, right = memberVerdict("approve"), memberVerdict("approve")
		}
		p.save(t, 0, ports.ReviewInitial, left)
		p.save(t, 1, ports.ReviewInitial, right)
		got := p.finish(t)
		if got.Verdict != tc.want {
			t.Fatalf("expected %s, got %+v", tc.want, got)
		}
		if tc.want != "approve" {
			expected := []map[string]string{{"member_id": "member-0", "finding_id": "F1"}, {"member_id": "member-1", "finding_id": "renamed"}}
			if len(got.Findings) != 2 || got.SourceCount != 3 || !reflect.DeepEqual(got.Findings[0].Sources, expected) || !reflect.DeepEqual(left.Verdict.Findings[0], a) {
				t.Fatalf("lost source or mutated receipt: %+v", got)
			}
		}
	}
}

func TestReviewAggregatePreservesFileSpacingAndFixIndentation(t *testing.T) {
	for _, otherPath := range []string{"a b.py", "a  b.py"} {
		a, b := samplePanelBlocker(), samplePanelBlocker()
		a.File, a.RequiredFix = "a  b.py", "  return x"
		b.File, b.RequiredFix = otherPath, " return x"
		p := openRegressionPanel(t, 2, false)
		p.save(t, 0, ports.ReviewInitial, memberVerdict("request_changes", a))
		p.save(t, 1, ports.ReviewInitial, memberVerdict("request_changes", b))
		if got := p.finish(t); len(got.Findings) != 2 {
			t.Fatalf("merged distinct path or required fix: %+v", got)
		}
	}
}

func TestReviewAggregateFullCapacityKeepsStableIDsAndRequiresAllMembers(t *testing.T) {
	var prior storedAggregate
	for pass := range 2 {
		p := openRegressionPanel(t, 8, false)
		for i := range 8 {
			if i == 7 {
				if _, err := p.store.FinishReviewGroup(p.ctx, ports.GroupFinish{Group: p.group}); !record.Is(err, ports.ErrInvalidEvidence) {
					t.Fatalf("published incomplete review: %v", err)
				}
			}
			var findings []ports.Finding
			for j := range 128 {
				f := samplePanelBlocker()
				f.ID = fmt.Sprintf("F%d", j)
				f.Evidence = fmt.Sprintf("member %d fact %d", i, j)
				findings = append(findings, f)
			}
			p.save(t, i, ports.ReviewInitial, memberVerdict("request_changes", findings...))
		}
		got := p.finish(t)
		ids := map[string]bool{}
		for _, f := range got.Findings {
			ids[f.ID] = true
		}
		if len(got.Findings) != 1024 || len(ids) != 1024 || (pass == 1 && !reflect.DeepEqual(got, prior)) {
			t.Fatal("full panel truncated or unstable")
		}
		prior = got
	}
}

func TestReviewCrossDisagreementRetainsFinalBlocker(t *testing.T) {
	p := openRegressionPanel(t, 2, true)
	blocker := samplePanelBlocker()
	p.save(t, 0, ports.ReviewInitial, memberVerdict("blocked", blocker))
	p.save(t, 1, ports.ReviewInitial, memberVerdict("approve"))
	p.save(t, 0, ports.ReviewResponse, memberVerdict("blocked", blocker))
	reply := memberVerdict("approve")
	reply.Responses = []ports.FindingResponse{{FindingID: blocker.ID, Disposition: "disagree", Rationale: "synthetic disagreement"}}
	p.save(t, 1, ports.ReviewResponse, reply)
	got := p.finish(t)
	if got.Verdict != "blocked" || len(got.Findings) != 1 || got.Findings[0].Evidence != blocker.Evidence {
		t.Fatalf("disagreement hid final blocker: %+v", got)
	}
}
