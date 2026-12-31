package integrationtests

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// Use the documented worker contracts, real temporary Git trees and their
// actual Node checks. Only the worker, reviewer and launch adapters are fake.
func TestExportWorkflowEvidence(t *testing.T) {
	requireGitIntegration(t)
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("the documented export checks require node")
	}
	for _, late := range []bool{false, true} {
		name := "registered"
		if late {
			name = "additional_input_during_review"
		}
		t.Run(name, func(t *testing.T) { runExportWorkflow(t, late) })
	}
}

func TestExportWorkflowRecomputation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the documented export checks require node")
	}
	raw, err := os.ReadFile("../../../docs/zh/noodle-cursor-plugins/export-workflow.json")
	must(t, err)
	spec := decode[struct {
		Worker struct {
			Acceptance []ports.Criterion `json:"acceptance"`
		} `json:"worker_contract"`
	}](t, raw)
	if len(spec.Worker.Acceptance) != 2 || spec.Worker.Acceptance[0].ID != "page-budget" || spec.Worker.Acceptance[1].ID != "integrated" {
		t.Fatalf("expected the two final checks")
	}
	for _, tc := range []struct {
		name, plan, report string
		budget, integrated bool
	}{
		{"current", `{"count":1001,"pageSize":125}`, `{"rows":[1,125,126,1001],"pages":[1,1,2,9]}`, true, true},
		{"wrong_report", `{"count":1001,"pageSize":125}`, `{"rows":[1,125,126,1001],"pages":[1,1,2,8]}`, false, false},
		{"accurate_but_over_budget", `{"count":1001,"pageSize":100}`, `{"rows":[1,100,101,1001],"pages":[1,1,2,11]}`, false, false},
		{"stale_boundaries", `{"count":1001,"pageSize":120}`, `{"rows":[1,125,126,1001],"pages":[1,1,2,9]}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "examples/export-demo")
			must(t, os.MkdirAll(dir, 0700))
			for name, content := range map[string]string{
				"fields": `{"name":"count","unit":"rows"}`, "sample": `{"rows":1001,"oldPageSize":100}`,
				"plan": tc.plan, "report": tc.report,
			} {
				must(t, os.WriteFile(filepath.Join(dir, name+".json"), []byte(content), 0600))
			}
			for _, c := range spec.Worker.Acceptance {
				if len(c.Checks) != 1 || len(c.Checks[0]) != 3 || c.Checks[0][0] != "node" || c.Checks[0][1] != "-e" {
					t.Fatalf("unexpected command for %s", c.ID)
				}
				cmd := exec.CommandContext(t.Context(), node, c.Checks[0][1:]...)
				cmd.Dir, cmd.Env = root, []string{}
				out, err := cmd.CombinedOutput()
				want := tc.integrated
				if c.ID == "page-budget" {
					want = tc.budget
				}
				if want != (err == nil) || err != nil && !bytes.Contains(out, []byte("ERR_ASSERTION")) {
					t.Fatalf("%s: unexpected check result %v: %s", c.ID, err, out)
				}
			}
		})
	}
}

func runExportWorkflow(t *testing.T, late bool) {
	f, _ := prepareGitGraph(t, 2, "true", false)
	raw, err := os.ReadFile("../../../docs/zh/noodle-cursor-plugins/export-workflow.json")
	must(t, err)
	spec := editableRepairSpec(t, raw)
	spec["repo"], spec["base_ref"] = f.repo.Alias, f.base
	admitRepairFixture(t, f, spec)
	setupFinalRepair(f)
	f.app.Worktrees, f.app.Products = f.repoGit, f.repoGit
	f.executor.Proof, f.executor.Publication = f.store, f.store
	f.executor.Packages = verification.Packages{Git: f.repoGit, Exec: platform.Executor{}, Env: []string{}}
	initial, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	preview, err := contract.ParentValidationPreview(initial.Definition)
	must(t, err)
	repeated, err := contract.ParentValidationPreview(initial.Definition)
	must(t, err)
	if !bytes.Equal(preview, repeated) || bytes.Count(preview, []byte(`"relation":"direct"`)) != 2 ||
		bytes.Count(preview, []byte(`"relation":"ancestor"`)) != 1 || bytes.Count(preview, []byte(`"status":"child_mapped"`)) != 1 ||
		bytes.Count(preview, []byte(`"status":"final_only"`)) != 1 || len(f.launched) != 0 {
		t.Fatalf("unexpected planning result: %s", preview)
	}
	byKey := make(map[string]ports.ChildSnapshot)
	for _, child := range initial.Children {
		byKey[child.Task.ChildName] = child
	}
	add := func(name, text string) {
		t.Helper()
		child := byKey[name]
		key := ports.RequestKey(name + "-fixture-" + text)
		_, err := f.authority.AppendParentInput(f.ctx, child.Task,
			ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpInputAdd, Key: key},
			ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: child.Task.ID}, Key: &key}, Text: text})
		must(t, err)
	}
	add("bench", "bench-note")
	add("fix", "fix-note")
	outputs := map[string][2]string{
		"docs":  {"fields", `{"name":"count","unit":"rows"}`},
		"repro": {"sample", `{"rows":1001,"oldPageSize":100}`},
		"fix":   {"plan", `{"count":1001,"pageSize":125}`},
		"bench": {"report", `{"rows":[1,125,126,1001],"pages":[1,1,2,9]}`},
	}
	f.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		name := req.Dispatch.Run.Task.ChildName
		dir := filepath.Join(req.Worktree, "examples/export-demo")
		must(t, os.MkdirAll(dir, 0700))
		if (name == "fix" || name == "bench") && !strings.Contains(req.Prompt, name+"-note") {
			t.Fatalf("missing note for %s", name)
		}
		if name == "bench" {
			for _, source := range []string{"repro", "fix"} {
				file := outputs[source]
				got, err := os.ReadFile(filepath.Join(dir, file[0]+".json"))
				must(t, err)
				if string(got) != file[1] {
					t.Fatalf("bench did not receive %s", source)
				}
			}
		}
		file := outputs[name]
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true},
			os.WriteFile(filepath.Join(dir, file[0]+".json"), []byte(file[1]), 0600)
	})
	overview := func() presentation.ParentOverview {
		t.Helper()
		_, data := repairOverview(t, f)
		return decode[presentation.ParentOverview](t, data)
	}
	reviewed := 0
	f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
		name := req.Binding.Run.Task.ChildName
		reviewed++
		if name == "fix" {
			f.tick(t)
			if len(f.launched) != 3 {
				t.Fatal("downstream started during review")
			}
			if late {
				add("fix", "revision-two")
			}
		}
		for _, def := range initial.Definition.Children {
			if name == def.Name {
				return fixtureCoverage(t, req, def.Spec.Contract.Acceptance, regressionVerdict("approve"))
			}
		}
		t.Fatalf("unexpected reviewer %s", name)
		return ports.ReviewResult{}
	})}
	row := f.tick(t)
	for i, name := range []string{"docs", "repro", "fix", "bench", contract.FinalChild} {
		if len(f.launched) <= i || f.launched[i].Task.ChildName != name || f.launched[i].VerificationOnly != (name == contract.FinalChild) {
			t.Fatalf("unexpected launch at %d for %s, parent %s", i, name, row.Status)
		}
		must(t, f.executor.Execute(f.ctx, f.launched[i]))
		row = f.tick(t)
		if name == "fix" && late {
			view := overview()
			idx := slices.IndexFunc(view.Children, func(m presentation.MemberOverview) bool { return m.TaskID == byKey["fix"].Task.ID })
			if idx < 0 {
				t.Fatal("missing fix in overview after late input")
			}
			member := view.Children[idx]
			h := member.Handoff
			if member.Reason != "INPUT_PENDING" || member.RegistrationGap != "" || h == nil ||
				h.Wait != "input_pending" || h.Input == nil || h.Input.Stored != 2 || h.Registration != nil {
				t.Fatalf("late material misclassified: %+v", member)
			}
			if row.Status != "blocked" || len(f.launched) != 3 || row.Final.RunID != nil {
				t.Fatal("late input passed the dependency gate")
			}
			return
		}
	}
	view := overview()
	if row.Status != "completed" || len(f.launched) != 5 || reviewed != 4 || len(view.Children) != 4 ||
		view.FinalAcceptance == nil || view.FinalAcceptance.Handoff == nil {
		t.Fatalf("unexpected final state: %s, launches %d, reviews %d", row.Status, len(f.launched), reviewed)
	}
	reply := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(f.parentID), "", ""))
	requireReply(t, reply, "")
	status := decode[struct {
		ID         ports.TaskID                        `json:"task_id"`
		Epoch      *ports.Epoch                        `json:"control_epoch"`
		Role       string                              `json:"role"`
		State      string                              `json:"status"`
		Acceptance presentation.ParentAcceptanceDetail `json:"acceptance_detail"`
	}](t, reply.Data)
	detail := status.Acceptance
	version := detail.Version
	if status.ID != f.parentID || status.Role != "parent" || status.Epoch == nil || *status.Epoch != view.ControlEpoch ||
		status.State != view.Status || detail.Final.TaskID != view.FinalAcceptance.TaskID || detail.Final.Status != "passed" ||
		!ports.Equal(version.Run, view.FinalAcceptance.RunID) || version.Generation != view.FinalAcceptance.Generation ||
		version.Product != row.Final.Artifact.ProductID || version.Commit != view.FinalAcceptance.Commit ||
		version.Base != row.Final.Manifest.Base || version.Tree != row.Final.Artifact.Tree ||
		!ports.Equal(version.InputTree, &version.Tree) || len(detail.Requirements) != 2 || len(view.RequirementCoverage) != 2 {
		t.Fatalf("parent status and overview disagree: %+v", detail)
	}
	final := view.FinalAcceptance.Handoff
	if len(final.Pins) != 4 || final.PinState != "matched" || final.Base != view.FinalAcceptance.Commit ||
		final.Registration == nil || final.Registration.ManifestState != "matched" || len(final.Checks) != 2 {
		t.Fatalf("incomplete integrated result: %+v", final)
	}
	if final.Checks[0].Event != final.Checks[1].Event || final.Checks[0].Receipt == final.Checks[1].Receipt {
		t.Fatalf("the host batch should have two distinct receipts: %+v", final.Checks)
	}
	for i, id := range []string{"page-budget", "integrated"} {
		item, coverage := detail.Requirements[i], view.RequirementCoverage[i]
		if item.ID != id || coverage.ID != id || item.State != "passed" || item.Kind != coverage.Kind ||
			item.Final.TaskID != detail.Final.TaskID || item.Final.Criterion != id || item.Final.Source != ports.ProofHostCheck ||
			item.Final.Version == nil || item.Final.Version.Product != version.Product || item.Final.EventID == nil ||
			coverage.FinalEvidence == nil || coverage.FinalEvidence.ReceiptID == "" {
			t.Fatalf("incomplete final proof for %s: %+v", id, item)
		}
		if !slices.ContainsFunc(final.Checks, func(check presentation.HandoffCheck) bool {
			return check.Criterion == id && check.Status == "passed" && check.Base == f.base &&
				check.Event == *item.Final.EventID && check.Receipt == coverage.FinalEvidence.ReceiptID &&
				check.MaterialState == "matched" && check.Product == row.Final.Artifact.ProductID
		}) {
			t.Fatalf("missing current check for %s: %+v", id, final.Checks)
		}
	}
	for _, child := range row.Children {
		byKey[child.Task.ChildName] = child
	}
	for _, member := range view.Children {
		if h := member.Handoff; h == nil || h.Registration == nil || h.Registration.ManifestState != "matched" ||
			h.PinState != "matched" || h.Input == nil || h.Input.Pending || !ports.Equal(h.Input.Covered, &h.Input.Stored) ||
			!ports.Equal(h.Registration.Revision, h.Input.Covered) || h.Registration.Material == nil {
			t.Fatalf("missing member registration: %+v", member)
		}
		if member.ChildKey == "bench" {
			h := member.Handoff
			if h == nil || len(h.Pins) != 1 || h.Pins[0].Key != "fix" || h.PinState != "matched" ||
				h.Input == nil || h.Input.Stored != 1 || h.Input.Selected == nil || *h.Input.Selected != 1 ||
				h.Input.Prepared == nil || *h.Input.Prepared != 1 || h.Input.Covered == nil || *h.Input.Covered != 1 ||
				len(h.Checks) != 1 || h.Checks[0].MaterialState != "matched" {
				t.Fatalf("indirect reference became a direct pin or note lost: %+v", h)
			}
		}
	}
	for _, name := range []string{"bench", "fix"} {
		ch := byKey[name]
		preview, err := f.engine.GraphRepairLocal(f.ctx, auth.LocalCaller(), "preview-"+ports.RequestKey(name), ports.GraphRepair{
			Target: ports.TeamTaskTarget{TaskID: f.parentID, ChildTaskID: &ch.Task.ID}, Expected: ports.Revision(len(row.Graph)),
			Epoch: row.Epoch, Generation: ch.Generation, Run: ch.RunID, Product: ch.Artifact.ProductID, Reason: "inspect scope",
		}, false)
		must(t, err)
		affected := []string{"bench", contract.FinalChild}
		if name == "fix" {
			affected = append([]string{"fix"}, affected...)
		}
		if !slices.Equal(preview.Invalidated, affected) || len(preview.Retained) != 5-len(affected) ||
			!slices.ContainsFunc(preview.Retained, func(p ports.GraphProduct) bool { return p.Child == "docs" }) {
			t.Fatalf("incorrect %s preview: %+v", name, preview)
		}
	}
	after, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	if len(f.launched) != 5 || after.Epoch != row.Epoch || !bytes.Equal(row.Document, after.Document) {
		t.Fatal("overview or repair preview mutated the checkpoint")
	}
}
