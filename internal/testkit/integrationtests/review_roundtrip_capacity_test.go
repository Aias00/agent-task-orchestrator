package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func TestReviewRoundTripCapacity(t *testing.T) {
	requireGitIntegration(t)
	for _, verificationOnly := range []bool{false, true} {
		name := "known-unrepresentable"
		if verificationOnly {
			name = "verification-only"
		}
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
			if verificationOnly {
				r.run(t, "completed", "")
				r.prepareRecheck(t)
			}
			calls := 0
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				calls++
				f := regressionFinding("R1")
				// The two frozen names fit in required_fix, but cannot be
				// replayed together with even the shortest numbered result.
				f.RequiredFix = "item empty | app.py#handle | x\noriginal " + strings.Repeat("甲", 4090) + "\nvariant " + strings.Repeat("乙", 4045)
				v := regressionVerdict("request_changes", f)
				v.Verdict.CheckedItems = []string{"criterion fixture\nrule handle inputs\noriginal case fail | empty | app.py#handle | seen\nvariant case pass | absent | app.py | ok"}
				raw, err := contract.Encode(contract.ReviewVerdictFields(v.Verdict))
				must(t, err)
				_, err = contract.ValidateReviewVerdict(raw, true)
				must(t, err)
				return v
			}
			reason := ports.ErrorCode("REVIEW_PROMPT_TOO_LARGE")
			if verificationOnly {
				reason = "REVIEW_CHANGES_REQUESTED"
			}
			r.run(t, "blocked", reason)
			checkReviewReworks(t, r)
			if r.workerCalls != 1 || calls != 1 {
				t.Fatalf("unrepresentable recheck was retried: workers=%d reviewers=%d", r.workerCalls, calls)
			}
		})
	}
	t.Run("private-frozen-label", func(t *testing.T) {
		r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
		calls := 0
		r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
			calls++
			f := regressionFinding("R1")
			f.RequiredFix = strings.Replace(f.RequiredFix, "original empty", "original /opt/fixture/tool", 1)
			return regressionVerdict("request_changes", f)
		}
		r.run(t, "blocked", "REVIEW_BLOCKED")
		checkReviewReworks(t, r)
		if calls != 1 || r.workerCalls != 1 {
			t.Fatal("spent a repair or correction on a label that cannot be replayed safely")
		}
	})
	for _, structured := range []bool{false, true} {
		version := map[bool]string{false: "v1", true: "v2"}[structured]
		t.Run(version, func(t *testing.T) {
			room := reviewCapacityRun(t, structured, 58, 0, false)
			// At exact fit a repair is possible. The actual worker facts
			// then exceed the remaining space and must stop the reviewer.
			t.Run("exact-fit", func(t *testing.T) { reviewCapacityRun(t, structured, 58, room, false) })
			t.Run("plus-one", func(t *testing.T) { reviewCapacityRun(t, structured, 58, room+1, true) })
			// The former "exact fit" excluded the evidence path or all
			// command proof sources and dispatched a needless repair.
			missing := 5
			if structured {
				missing = 18 * (316 - 63)
			}
			t.Run("old-false-fit", func(t *testing.T) { reviewCapacityRun(t, structured, 58, room+missing, true) })
		})
		t.Run(version+"-frozen-overflow", func(t *testing.T) { reviewCapacityRun(t, structured, 58, 20*3940, true) })
	}
	t.Run("actual-evidence-overflow", func(t *testing.T) { reviewCapacityRun(t, false, 215, 0, false) })
}

// Record the two bodies at their real call sites, before the executor adds
// protocol instructions. Both calls use the production package renderer.
type capacityMeter struct {
	verification.Packages
	contextBytes, minimumBytes int
	recheck                    ports.ReviewPackage
}

func (p *capacityMeter) FrozenReviewContext(pkg ports.ReviewPackage, structuredWorker bool) (string, error) {
	body, err := p.Packages.FrozenReviewContext(pkg, structuredWorker)
	p.minimumBytes = len(body)
	return body, err
}

func (p *capacityMeter) PrepareReview(ctx context.Context, pkg ports.ReviewPackage) (ports.ReviewRequest, ports.MutationWitness, error) {
	req, before, err := p.Packages.PrepareReview(ctx, pkg)
	p.contextBytes = len(req.Prompt)
	if len(pkg.Previous) != 0 {
		p.recheck = pkg
	}
	return req, before, err
}

func checkReviewReworks(t *testing.T, r *reviewRegression) {
	t.Helper()
	stage := retryStageOf(t, r)
	if stage["review_rework_rounds"] != float64(1) || stage["execution_failures"] != float64(0) {
		t.Fatalf("unexpected charges after one settled rejection: %v", stage)
	}
}

func reviewCapacityRun(t *testing.T, structured bool, observationChars, padding int, frozenOverflow bool) int {
	type row = map[string]any
	// 18 independent causes, 179 paths and two fixed cases per cause.
	var criteria, wireFindings, firstRows, finalRows []row
	var blockers []ports.Finding
	var first, final []string
	for group := 1; group <= 18; group++ {
		id := fmt.Sprintf("R%02d", group)
		criteria = append(criteria, row{"id": id, "kind": "command", "description": "fixture", "checks": [][]string{{"fixture-check"}}})
		f := regressionFinding(id)
		f.Title, f.Evidence = "错误 "+id, "observed "+id+strings.Repeat("证", 85)
		a, b := "原始 "+id+" “空”", "对照 "+id+` "缺失"\角`
		var fixes, failures, results []row
		var lines, failed, passed []string
		count := 10
		if group == 18 {
			count--
		}
		for n := 1; n <= count; n++ {
			key := fmt.Sprintf("%s:%d", id, n)
			condition := fmt.Sprintf("输入 %s-%d", id, n)
			op := fmt.Sprintf("case%d_%d", group, n)
			target := "app.py#" + op
			want := "拒绝 stale state and keep each path independently observable"
			lines = append(lines, "item "+condition+" | "+target+" | "+want)
			failed = append(failed, "case fail | "+condition+" | "+target+" | failed "+key)
			passed = append(passed, fmt.Sprintf("%d pass | %s | %s | checked %s", n, condition, target, key))
			fixes = append(fixes, row{"condition": condition, "file": "app.py", "operation": op, "expected": want})
			failures = append(failures, row{"outcome": "fail", "item_id": key, "observation": "failed " + key})
			results = append(results, row{"item_id": key, "outcome": "pass", "observation": "checked " + key, "exception_id": nil})
		}
		f.RequiredFix = strings.Join(lines, "\n") + "\noriginal " + a + "\nvariant " + b
		blockers = append(blockers, f)
		wireFindings = append(wireFindings, row{"id": id, "severity": f.Severity, "category": f.Category, "file": f.File, "lines": f.Lines, "title": f.Title, "evidence": f.Evidence,
			"required_fix": row{"items": fixes, "original": a, "variant": b}})
		first = append(first, "criterion "+id+"\nrule verify "+id+"\noriginal case pass | fixed | app.py | observed\nvariant "+strings.Join(failed, " || "))
		firstRows = append(firstRows, row{"criterion_id": id, "rule": "verify " + id, "original": []row{{"outcome": "pass", "condition": "fixed", "path": "app.py", "observation": "observed"}}, "variants": failures})
		final = append(final, "recheck "+id+" resolved\nrule "+strings.Join(passed, " || ")+"\noriginal "+a+" | observed\nvariant "+b+" | compared")
		finalRows = append(finalRows, row{"finding_id": id, "disposition": "resolved", "results": results, "original": "observed", "variant": "compared"})
	}
	items := contract.RepairItems(blockers)
	doc, err := contract.Encode(contract.ReviewFindingsFields(blockers))
	must(t, err)
	if len(items) != 215 || len(doc) <= 24<<10 {
		t.Fatalf("items=%d bytes=%d", len(items), len(doc))
	}
	cfg := row{"agent": row{"kind": "codex"}, "max_review_rounds": 2}
	// Hold the number of entries and separators fixed across runs. Each
	// additional ASCII byte costs exactly one byte in both protocols.
	var checklist []string
	left := padding
	for n := range 20 {
		size := min(left, 3940)
		checklist = append(checklist, fmt.Sprintf("case-%d ", n)+strings.Repeat("c", size))
		left -= size
	}
	if left != 0 {
		t.Fatalf("fixture cannot add %d bytes", padding)
	}
	cfg["checklist"] = checklist
	r := newReviewRegression(t, cfg, nil, func(w map[string]any) { w["acceptance"] = criteria })
	meter := &capacityMeter{Packages: r.engine.Packages.(verification.Packages)}
	r.engine.Packages = meter
	checks := make([]ports.WorkerRepairCheck, len(items))
	assignments := contract.RepairAssignments(items)
	for i, item := range items {
		fact := "evidence-" + item.ID + " " + strings.Repeat("验", observationChars)
		if !structured {
			fact = fixtureObservation(item, fact)
		}
		checks[i] = ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "app.py", Lines: "L1", Observation: fact}
		if structured {
			checks[i].Target, _ = assignments[i]["target"].(*ports.RepairTarget)
		}
	}
	workers, reviews, envelopeBytes := 0, 0, 0
	checkPrompt := func(msg string) {
		t.Helper()
		if len(msg) > 128<<10 {
			t.Fatalf("prompt bytes=%d", len(msg))
		}
		for _, c := range checks {
			if strings.Count(msg, "evidence-"+c.ItemID+" ") != 1 {
				t.Fatalf("lost or duplicated observation %s", c.ItemID)
			}
		}
	}
	if structured {
		agentFixture(t, r, func(req ports.ExecRequest, kind string, body json.RawMessage) string {
			t.Logf("model request %s: %d bytes", kind, len(req.Stdin))
			msg := func(kind string, payload row) string {
				doc, err := contract.AgentMessage(kind, payload)
				must(t, err)
				return doc
			}
			switch kind {
			case "worker.dispatch":
				workers++
				must(t, os.WriteFile(filepath.Join(req.Directory, "x"), []byte(strings.Repeat("# evidence\n", 9)), 0600))
				must(t, os.WriteFile(filepath.Join(req.Directory, "app.py"), []byte(strings.Repeat("# changed\n", workers)), 0600))
				if workers == 1 {
					return strings.Replace(agentDone, "fixture", "R01", 1)
				}
				var dispatch struct{ Repair struct{ Items []row } }
				must(t, json.Unmarshal(body, &dispatch))
				if len(dispatch.Repair.Items) != len(items) {
					t.Fatalf("got %d repair items", len(dispatch.Repair.Items))
				}
				var claims []row
				for i, item := range dispatch.Repair.Items {
					if item["item_id"] != items[i].ID || item["requirement"] != assignments[i]["requirement"] {
						t.Fatalf("assignment %d changed", i)
					}
					c := checks[i]
					claims = append(claims, row{"item_id": c.ItemID, "verified": true, "path": c.Path, "lines": c.Lines, "target": item["target"], "observation": c.Observation})
				}
				return msg("worker.result", row{"status": "completed", "summary": "done", "self_checks": []any{row{"criterion_id": "R01", "outcome": "passed"}}, "acceptance_suggestions": []any{}, "repair_checks": claims})
			case "review.request":
				reviews++
				assessment := row{"conclusion": "pass", "summary": "checked"}
				details := row{"requirements": assessment, "code_quality": assessment, "missing_evidence": []any{}}
				out := row{"summary": "review", "assessments": details, "residual_risks": []any{}}
				if reviews == 1 {
					details["requirements"] = row{"conclusion": "fail", "summary": "failures"}
					out["verdict"], out["findings"], out["checked_items"] = "request_changes", wireFindings, firstRows
				} else {
					checkPrompt(string(body))
					var payload map[string]json.RawMessage
					must(t, json.Unmarshal(body, &payload))
					delete(payload, "attachment")
					request, err := contract.AgentMessage(kind, payload)
					must(t, err)
					envelopeBytes = len(request) - meter.contextBytes
					out["verdict"], out["findings"], out["checked_items"] = "approve", []any{}, finalRows
				}
				result := msg("review.verdict", out)
				if reviews == 1 {
					_, _, e := contract.DecodeReviewMessage(ports.ReviewRequest{Structured: true, AssessmentsRequired: true}, []byte(result))
					must(t, e)
				}
				return result
			}
			t.Fatalf("unexpected agent call %s", kind)
			return ""
		})
	} else {
		worker := r.onWorker
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			workers++
			done := worker(req)
			if workers > 1 {
				must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte(strings.Repeat("# evidence\n", 9)), 0600))
				if len(req.RepairItems) != len(items) {
					t.Fatalf("got %d items", len(req.RepairItems))
				}
				for i, item := range items {
					if req.RepairItems[i] != item || !strings.Contains(req.Prompt, item.ID) {
						t.Fatalf("lost %s", item.ID)
					}
				}
				done.RepairChecks = checks
			}
			return done
		}
		r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
			reviews++
			if reviews == 1 {
				out := regressionVerdict("request_changes", blockers...)
				out.Verdict.CheckedItems = first
				return out
			}
			checkPrompt(req.Prompt)
			out := regressionVerdict("approve")
			out.Verdict.CheckedItems = append([]string{}, final...)
			if reviews == 2 {
				request := req.Prompt
				if req.PromptCopy {
					_, request, _ = strings.Cut(request, "\n")
				}
				envelopeBytes = len(request) - meter.contextBytes
				out.Verdict.CheckedItems[17] = strings.Replace(final[17], "原始 R18 “空”", "empty", 1)
			} else if !strings.Contains(req.Prompt, "copy both case names") || !strings.Contains(req.Prompt, "original 原始 R18 “空” | ") || !strings.Contains(req.Prompt, "variant 对照 R18") {
				t.Fatal("format correction lacks exact frozen labels")
			}
			return out
		}
	}
	if frozenOverflow {
		r.run(t, "blocked", "REVIEW_PROMPT_TOO_LARGE")
		checkReviewReworks(t, r)
		if reviews != 1 || workers != 1 {
			t.Fatalf("dispatched despite frozen overflow: workers=%d reviews=%d", workers, reviews)
		}
		return 0
	}
	if observationChars == 215 || padding != 0 {
		r.run(t, "blocked", "REVIEW_PROMPT_TOO_LARGE")
		checkReviewReworks(t, r)
		if reviews != 1 || workers != 2 {
			t.Fatalf("unexpected late retry: workers=%d reviews=%d", workers, reviews)
		}
		return 0
	}
	r.run(t, "completed", "")
	checkReviewReworks(t, r)
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if workers != 2 || reviews != map[bool]int{true: 2, false: 3}[structured] || len(history.Items) != 2 {
		t.Fatalf("workers=%d reviews=%d settled=%d", workers, reviews, len(history.Items))
	}
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	var rounds, formats []int
	coverage := 0
	for _, e := range events {
		switch e.Kind {
		case "verification_dispatch_open":
			var d struct {
				Source string
				Round  int
				Format int `json:"format_attempt"`
			}
			must(t, json.Unmarshal(e.Detail, &d))
			if d.Source == "reviewer" {
				rounds = append(rounds, d.Round)
				formats = append(formats, d.Format)
			}
		case "worker_repair_coverage":
			var proof struct {
				Complete bool
				Checks   []ports.WorkerRepairCheck `json:"repair_checks"`
			}
			must(t, json.Unmarshal(e.Detail, &proof))
			if !proof.Complete || len(proof.Checks) != len(checks) {
				t.Fatal("partial worker proof")
			}
			for i, c := range proof.Checks {
				if c.ItemID != checks[i].ItemID || c.Observation != checks[i].Observation || !ports.Equal(c.Target, checks[i].Target) {
					t.Fatalf("changed repair check %s", c.ItemID)
				}
			}
			coverage++
		}
	}
	if coverage != 1 || fmt.Sprint(rounds) != map[bool]string{false: "[1 2 2]", true: "[1 2]"}[structured] || fmt.Sprint(formats) != map[bool]string{false: "[0 0 1]", true: "[0 0]"}[structured] {
		t.Fatalf("coverage=%d rounds=%v formats=%v", coverage, rounds, formats)
	}
	id := decode[struct {
		ID int64 `json:"review_id"`
	}](t, history.Items[1]).ID
	reply := panelsCLI(t, r, "project", "reviews", string(taskOne), "--review-id", fmt.Sprint(id), "--section", "checked_items", "--limit", "20")
	requireReply(t, reply, "")
	page := decode[struct{ Items []string }](t, reply.Data)
	if len(page.Items) != len(final) {
		t.Fatalf("persisted checks=%d", len(page.Items))
	}
	for i, check := range page.Items {
		if check != final[i] {
			t.Fatalf("recheck %d lost a name or frozen path: %s", i, check)
		}
	}
	comparePreparedRecheck(t, r, meter.Packages, meter.recheck)
	room := (128 << 10) - 2 - meter.minimumBytes - envelopeBytes
	if meter.minimumBytes <= 0 || envelopeBytes <= 0 || room <= 0 {
		t.Fatalf("invalid sizes: minimum=%d envelope=%d room=%d", meter.minimumBytes, envelopeBytes, room)
	}
	t.Logf("minimum=%d envelope=%d remaining=%d", meter.minimumBytes, envelopeBytes, room)
	return room
}

// Retain the real check receipts from the successful recheck. Only minimize
// the observations, then verify the entire set against the repair contract.
func comparePreparedRecheck(t *testing.T, r *reviewRegression, p verification.Packages, pkg ports.ReviewPackage) {
	t.Helper()
	if len(pkg.Checks) != 18 || len(pkg.WorkerChecks) != 215 {
		t.Fatalf("incomplete live recheck: receipts=%d checks=%d", len(pkg.Checks), len(pkg.WorkerChecks))
	}
	structured := pkg.Structured
	cfg := *pkg.Contract.Reviewer
	cfg.Checklist = []string{"临界\"\\<>&"}
	pkg.Contract.Reviewer = &cfg
	pkg.Diff = ports.DiffView{}
	items, checks := pkg.RepairItems, pkg.WorkerChecks
	pkg.WorkerChecks = nil
	for i, check := range checks {
		check.Lines = fmt.Sprintf("L%d", i/25+1)
		check.Observation = string(rune('a' + i%25))
		if structured {
			check.Path = "x"
		} else {
			check.Observation = strings.TrimSuffix(fixtureObservation(items[i], check.Observation), items[i].ID)
		}
		if !contract.RepairEvidenceComplete(check) {
			t.Fatalf("invalid minimum observation for %s", check.ItemID)
		}
		pkg.WorkerChecks = append(pkg.WorkerChecks, check)
	}
	if _, problem := contract.RepairCoverage(items, pkg.WorkerChecks, func(c ports.WorkerRepairCheck) bool {
		return c.Path == "app.py" && !structured || c.Path == "x" && structured
	}); problem != "" {
		t.Fatal(problem)
	}
	base, err := p.FrozenReviewContext(pkg, structured)
	must(t, err)
	if len(base) >= 125<<10 {
		t.Fatalf("minimum already exceeds boundary fixture: %d", len(base))
	}
	cfg.Checklist[0] += strings.Repeat("a", (125<<10)-len(base))
	req, _, err := p.PrepareReview(r.ctx, pkg)
	must(t, err)
	required := req.Prompt
	if structured {
		// Only the product summary, collection gaps and optional verified
		// paths are unknown. Keep the live evidence keys and inspect text.
		var data map[string]any
		must(t, json.Unmarshal([]byte(required), &data))
		delete(data, "verified_repair_paths")
		evidence, ok := data["evidence"].(map[string]any)
		if !ok {
			t.Fatal("structured recheck missing mandatory evidence")
		}
		rows := evidence["criterion_evidence"].([]any)
		if len(rows) != len(pkg.Checks) {
			t.Fatalf("missing command rows: %d", len(rows))
		}
		for _, raw := range rows {
			row := raw.(map[string]any)
			if row["state"] != "passed" || row["source"] == nil {
				t.Fatalf("expected bound receipt for %v", row["criterion_id"])
			}
		}
		evidence["diff_summary"] = nil
		evidence["gaps"] = []string{"diff_unavailable"}
		doc, err := json.Marshal(data)
		must(t, err)
		required = string(doc)
	}
	frozen, err := p.FrozenReviewContext(pkg, structured)
	must(t, err)
	if want := len(required); len(frozen) != want {
		t.Fatalf("v2=%v: frozen %d, mandatory bytes in real package %d", structured, len(frozen), want)
	}
}
