package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	domain "github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestPRTaskBinding(t *testing.T) {
	task := ports.TaskBinding{ID: "task-demo"}
	run := ports.RunID("run-demo")
	outcome := "completed"
	product := ports.ProductID("product-" + strings.Repeat("b", 64))
	head := strings.Repeat("a", 40)
	v := ports.StatusView{Task: ports.TaskSummary{Task: task, State: "completed"}, Run: &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: run}, State: ports.RunSettled, Outcome: &outcome}}
	base := ports.GitOID(strings.Repeat("d", 40))
	row := ports.TaskRecord{Summary: v.Task, Product: &ports.Product{ID: product, Run: v.Run.Binding, Base: base, Tree: &base}, Reviewer: &ports.ReviewerConfig{}}
	row.Spec.Base = base
	row.Spec.Contract.Acceptance = []ports.Criterion{{ID: "build", Kind: ports.CommandCriterion}}
	check := ports.CheckReceipt{Criterion: "build", State: "passed"}
	check.Proof.Binding = ports.ProofBinding{TaskID: task.ID, RunID: &run, ProductID: &product, Base: &base}
	check.Proof.Source = ports.ProofHostCheck
	previous := check
	previous.Criterion = "unrelated"
	other := ports.ProductID("product-" + strings.Repeat("c", 64))
	previous.Proof.Binding.ProductID = &other
	checks := domain.CriterionEvidence(row.Spec.Contract.Acceptance, domain.CriterionFacts{TaskID: task.ID, RunID: &run, ProductID: &product, Base: base, Checks: []ports.CheckReceipt{check, previous}})
	for _, tc := range []struct{ name, commit, comparison string }{
		{"same", head, "aligned"}, {"different", strings.Repeat("c", 40), "diverged"}, {"tree only", "", "incomparable"}, {"short", head[:8], "incomparable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oid := ports.GitOID(tc.commit)
			row.Product.Commit = &oid
			review, _ := json.Marshal(map[string]any{"product_id": product, "run_id": run, "round": 3, "verdict": "approve", "current": true, "approval_usable": true})
			out := PRTaskEvidence(row, v.Run, nil, checks, review, nil, head)
			if out.Comparison != tc.comparison || out.Round != 3 || out.Product != product || len(out.Checks) != 1 || out.Checks[0].Criterion != "build" {
				t.Fatalf("%+v", out)
			}
			if !out.Accepted {
				t.Fatal("no manual criteria and all gates passed", out)
			}
			if bad := PRTaskEvidence(row, v.Run, nil, checks, nil, nil, head); bad.Accepted {
				t.Fatal("missing required approval", bad)
			}
			for _, state := range []string{"pending", "failed"} {
				changed := checks[0]
				changed.State = state
				if bad := PRTaskEvidence(row, v.Run, nil, []ports.CriterionEvidence{changed}, review, nil, head); bad.Accepted {
					t.Fatal(state, bad)
				}
			}
			if bad := PRTaskEvidence(row, v.Run, nil, nil, review, nil, head); bad.Accepted {
				t.Fatal("missing checks", bad)
			}
			wrong := check
			wrong.Proof.Binding.ProductID = &other
			invalid := domain.CriterionEvidence(row.Spec.Contract.Acceptance, domain.CriterionFacts{TaskID: task.ID, RunID: &run, ProductID: &product, Base: base, Checks: []ports.CheckReceipt{wrong}})
			if bad := PRTaskEvidence(row, v.Run, nil, invalid, review, nil, head); bad.Accepted || bad.Checks[0].State == "passed" {
				t.Fatal("wrong product", bad)
			}
			manual := row
			manual.Spec.Contract.Acceptance = append([]ports.Criterion{checks[0].Criterion}, ports.Criterion{ID: "human", Kind: ports.ManualCriterion})
			criteria := domain.CriterionEvidence(manual.Spec.Contract.Acceptance, domain.CriterionFacts{TaskID: task.ID, RunID: &run, ProductID: &product, Base: base, Checks: []ports.CheckReceipt{check}})
			if got := PRTaskEvidence(manual, v.Run, nil, criteria, review, nil, head); got.Accepted || got.Comparison != "incomparable" || got.Checks[0].State != "passed" {
				t.Fatal("pending manual", got)
			}
			pending := row
			pending.Summary.State = "running"
			if p := PRTaskEvidence(pending, v.Run, nil, checks, review, nil, head); p.Comparison != "incomparable" || p.Accepted {
				t.Fatal(p)
			}
		})
	}
	v.Run.Binding.RunID = "run-replaced"
	if p := PRTaskEvidence(row, v.Run, nil, checks, nil, nil, head); p.Product != "" || p.Round != 0 || p.Comparison != "incomparable" || len(p.Checks) != 0 {
		t.Fatal(p)
	}
}
