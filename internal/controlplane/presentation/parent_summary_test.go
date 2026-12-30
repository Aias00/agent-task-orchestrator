package presentation

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestParentSummarySampledActivityAndOfflineMembers(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	run, old := ports.RunID("run-current"), ports.RunID("run-old")
	gen := ports.Generation(2)
	count := 2
	p := ports.ParentSnapshot{Status: "running", Updated: at, Task: ports.TaskBinding{ID: "parent"}}
	for _, name := range []string{"checks", "fixtures", "delivery"} {
		id := ports.TaskID(name)
		sample := ports.WorkerActivity{Task: id, Run: run, Generation: &gen, At: at, FullRace: &count}
		doc, err := json.Marshal(map[string]any{"worker_activity": sample})
		if err != nil {
			t.Fatal(err)
		}
		p.Children = append(p.Children, ports.ChildSnapshot{Task: ports.TaskBinding{ID: id, ChildName: name}, State: "running", RunID: &run, Generation: gen, Document: doc})
		p.Definition.Children = append(p.Definition.Children, ports.ChildDefinition{Name: name})
	}
	p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final", ChildName: "__final__", Kind: ports.FinalTask}, State: "pending"}
	v := Overview(p, nil)
	if v.Summary.Primary.Kind != "activity" || v.Counts["completed"] != 0 || v.Summary.Activity == nil ||
		v.Summary.Activity.Members != 3 || v.Summary.Activity.FullRace != 6 || !v.Summary.Activity.Repeated ||
		!strings.Contains(ParentSummaryText(v), "6 observed full race commands") {
		t.Fatalf("running checks disappeared: %+v", v.Summary)
	}
	settled := p.Children[0].Task
	settled.Generation = &gen
	p.Children[0].Observation = &ports.StatusView{Run: &ports.RunRecord{
		Binding: ports.RunBinding{Task: settled, RunID: run}, State: ports.RunSettled,
	}}
	v = OverviewAt(p, nil, at)
	if v.Counts["completed"] != 0 || v.Summary.Activity == nil ||
		v.Summary.Activity.Members != 2 || v.Summary.Activity.FullRace != 4 {
		t.Fatalf("settled checks were counted as current or accepted: %+v", v.Summary)
	}
	p.Children[0].RunID = &old
	p.Children[1].State = "unknown"
	v = Overview(p, nil)
	if v.Summary.Primary.Kind != "unknown" || v.Summary.Activity == nil || v.Summary.Activity.Members != 1 || v.Summary.Activity.FullRace != 2 {
		t.Fatalf("offline or replaced run was counted: %+v", v.Summary)
	}
	v = OverviewAt(p, nil, at.Add(2*time.Minute))
	if v.Summary.Activity != nil {
		t.Fatalf("expired observations became current: %+v", v.Summary)
	}
}

func TestParentSummaryRanksActualDownstreamImpact(t *testing.T) {
	p := ports.ParentSnapshot{Status: "running", Task: ports.TaskBinding{ID: "parent"}}
	add := func(name, state string, deps ...string) {
		p.Children = append(p.Children, ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(name), ChildName: name}, State: state})
		p.Definition.Children = append(p.Definition.Children, ports.ChildDefinition{Name: name, DependsOn: deps})
	}
	add("affected-root", "blocked")
	add("independent-failure", "blocked")
	add("child", "pending", "affected-root")
	add("grandchild", "pending", "child")
	add("unrelated-running", "running")
	p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final", ChildName: "__final__", Kind: ports.FinalTask}, State: "pending"}
	v := Overview(p, nil)
	var got []ports.TaskID
	for _, member := range v.Summary.Primary.Affected {
		got = append(got, member.TaskID)
	}
	if v.Summary.Primary.Member.TaskID != "affected-root" || !slices.Equal(got, []ports.TaskID{"child", "final", "grandchild"}) ||
		len(v.Summary.Other) != 1 || v.Counts["running"] != 1 {
		t.Fatalf("incorrect DAG impact: %+v", v.Summary)
	}
	visible := VisibleParent(p, func(a ports.ActionHint) bool { return a.Target.TaskID != "affected-root" })
	data, _ := json.Marshal(Overview(visible, func(a ports.ActionHint) bool { return a.Target.TaskID != "affected-root" }))
	if strings.Contains(string(data), "affected-root") {
		t.Fatalf("hidden dependency appeared in summary: %s", data)
	}
	p.Stop = true
	if stop := Overview(p, nil).Summary; stop.Primary.Status != "stop_requested" || len(stop.Other) != 0 {
		t.Fatalf("STOP did not take precedence: %+v", stop)
	}
}

func TestParentAcceptanceChildProofAndCurrentFinalVersion(t *testing.T) {
	p := ports.ParentSnapshot{Status: "running", Task: ports.TaskBinding{ID: "parent"}}
	childRun, finalRun, oldRun := ports.RunID("run-child"), ports.RunID("run-final"), ports.RunID("run-old")
	gen, oldGen, event := ports.Generation(3), ports.Generation(2), ports.EventID(12)
	product := ports.ProductID("product-" + strings.Repeat("5", 64))
	base, tree := ports.GitOID(strings.Repeat("a", 40)), ports.GitOID(strings.Repeat("b", 40))
	criterion := ports.Criterion{ID: "test", Kind: ports.CommandCriterion, Description: "Final command"}
	local := ports.Criterion{ID: "focused", Kind: ports.CommandCriterion, CoversParent: []string{"test"}}
	p.Definition.Spec.Contract.Acceptance = []ports.Criterion{criterion}
	p.Definition.Children = []ports.ChildDefinition{{Name: "child", Spec: ports.FrozenSpec{Contract: ports.WorkerContract{Acceptance: []ports.Criterion{local}}}}}
	add := func(id ports.TaskID, run ports.RunID, kind ports.TaskKind, state string, c ports.Criterion) ports.ChildSnapshot {
		b := ports.TaskBinding{ID: id, Kind: kind, ChildName: string(id), Generation: &gen, ParentID: &p.Task.ID}
		m := ports.ChildSnapshot{Task: b, State: state, Generation: gen, RunID: &run,
			Manifest: &ports.IntegrationManifest{Base: base, InputTree: &tree},
			Artifact: &ports.DependencyProduct{TaskID: id, RunID: run, Generation: gen, ProductID: product, Tree: tree}}
		m.Observation = &ports.StatusView{Task: ports.TaskSummary{Task: b}, Run: &ports.RunRecord{Binding: ports.RunBinding{Task: b, RunID: run}},
			Criteria: []ports.CriterionEvidence{{Criterion: c, State: "passed", Source: &ports.ProofRef{Source: ports.ProofHostCheck,
				Event: &ports.EventRef{ID: event, TaskID: id, RunID: &run}, Binding: ports.ProofBinding{TaskID: id, RunID: &run, Generation: &gen, ProductID: &product}}}}}
		return m
	}
	p.Children = []ports.ChildSnapshot{add("child", childRun, ports.ChildTask, "passed", local)}
	p.Final = add("__final__", finalRun, ports.FinalTask, "pending", criterion)
	p.Final.Artifact, p.Final.Observation = nil, nil
	allow := func(ports.ActionHint) bool { return true }
	view := Overview(p, allow)
	detail := AcceptanceDetail(p, allow)
	if view.Summary.Primary.Kind != "final_acceptance" || detail.Requirements[0].State != "child_evidence_final_pending" {
		t.Fatalf("child evidence was confused with final verification: %+v %+v", view.Summary, detail)
	}

	p.Final = add("__final__", finalRun, ports.FinalTask, "passed", criterion)
	oldTree := ports.GitOID(strings.Repeat("c", 40))
	p.Final.Document, _ = contract.Encode(map[string]any{"history": []any{map[string]any{
		"generation": oldGen, "run_id": oldRun, "state": "blocked", "error": "REVIEW_CHANGES_REQUESTED",
		"manifest": map[string]any{"base_commit": base, "input_tree": oldTree},
	}}})
	detail = AcceptanceDetail(p, allow)
	row := detail.Requirements[0]
	if row.State != "passed" || row.Final.EventID == nil || *row.Final.EventID != event || detail.Difference == nil ||
		detail.Previous == nil || detail.Previous.Reason != "REVIEW_CHANGES_REQUESTED" {
		t.Fatalf("current proof or previous revision missing: %+v", detail)
	}
	p.Final.Observation.Criteria[0].Source.Binding.RunID = &oldRun
	detail = AcceptanceDetail(p, func(a ports.ActionHint) bool { return a.Target.TaskID != "child" })
	if detail.Requirements[0].State != "pending" || len(detail.Requirements[0].Children) != 0 {
		t.Fatalf("late proof or private child appeared: %+v", detail)
	}
}

func TestParentPersonalActionsDegradesMissingAndLateSources(t *testing.T) {
	parentID, childID := ports.TaskID("parent"), ports.TaskID("child")
	run, prior := ports.RunID("run-current"), ports.RunID("run-prior")
	generation := ports.Generation(2)
	id := ports.RequestID("request-" + strings.Repeat("a", 32))
	b := ports.TaskBinding{ID: childID, ParentID: &parentID, Generation: &generation}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID}, Children: []ports.ChildSnapshot{{Task: b, RunID: &run, Generation: generation, State: "waiting_input"}}}
	o := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: childID, RunID: &run, Generation: &generation, QuestionID: id})
	item := ports.ActionItem{Type: ports.ActionQuestion, TaskID: childID, ParentID: &parentID, RunID: &run,
		Generation: &generation, ID: string(id), Freshness: "current", Occurrence: &o}
	page := ports.ActionItemsPage{Items: []ports.ActionItem{item}}
	allow := func(ports.ActionHint) bool { return true }
	v := PersonalActions(p, &page, allow)
	if len(v.Items) != 1 || v.Items[0].Operation != "answer" || v.Items[0].Occurrence != o.ID {
		t.Fatalf("bound decision missing: %+v", v)
	}
	page.Items[0].Freshness = "last_known"
	at := time.Unix(123, 0).UTC()
	checkpoint, err := json.Marshal(map[string]any{"state_at": at})
	if err != nil {
		t.Fatal(err)
	}
	p.Children[0].Document = checkpoint
	page.MissingSources = []ports.ActionItemGap{{TaskID: childID, Code: "source_unavailable", ObservedAt: &at}}
	v = PersonalActions(p, &page, allow)
	if v.State != "partial" || len(v.Items) != 1 || v.Items[0].Operation != "inspect" || v.Items[0].Occurrence != "" {
		t.Fatalf("offline command became actionable: %+v", v)
	}
	overview := OverviewAt(ParentSourceStatus(p, &page), allow, at)
	if item := overview.Summary.Primary; item.Status != "unknown" || item.LastKnown == nil ||
		item.LastKnown.Status != "waiting_input" || item.LastKnownAt == nil || !item.LastKnownAt.Equal(at) ||
		overview.Children[0].Status != "unknown" {
		t.Fatalf("offline question lost its last verified status: %+v", item)
	}
	page.Items[0].RunID = &prior
	v = PersonalActions(p, &page, allow)
	if v.State != "partial" || len(v.Items) != 0 {
		t.Fatalf("late question became current: %+v", v)
	}
}

func TestProductChangedInspection(t *testing.T) {
	id, run, gen := ports.TaskID("parent"), ports.RunID("run-current"), ports.Generation(2)
	b := ports.TaskBinding{ID: "child", ParentID: &id, ChildName: "b", Generation: &gen}
	ch := ports.ChildSnapshot{Task: b, RunID: &run, Generation: gen, State: "invalidated", Document: ports.JSONDocument(`{"error":"PRODUCT_CHANGED","invalidated_by":"a"}`)}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Status: "blocked", Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ChildName: "a"}, State: "invalidated"}, ch}}
	if task.ParentProductChanged(p, ch) {
		t.Fatal("duplicate cascade item")
	}
	p.Children[0].State = "passed"
	if !task.ParentProductChanged(p, ch) {
		t.Fatal("missing item after upstream recheck")
	}
	item := task.ProductChangedItem(task.ActionItemBase(b, "demo", &ports.NodeBinding{Node: "east"}, task.ParentActionObservation(ch), "current"), run)
	page := ports.ActionItemsPage{Items: []ports.ActionItem{item}}
	allow := func(h ports.ActionHint) bool { return h.Operation == ports.OpEvidence && h.Target.TaskID == b.ID }
	v := PersonalActions(p, &page, allow)
	if len(v.Items) != 1 || v.Items[0].Operation != "inspect" || v.Items[0].Occurrence != "" || item.Source != "east" {
		t.Fatalf("expected inspection: %+v", v)
	}
	if len(PersonalActions(p, &page, func(ports.ActionHint) bool { return false }).Items) != 0 {
		t.Fatal("unprivileged item")
	}
	p.Stop = true
	if len(PersonalActions(p, &page, allow).Items) != 0 {
		t.Fatal("stopped parent item")
	}
}
