package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

type capacityReviewer struct{ ports.ReviewAdapter }

func (capacityReviewer) AgentProtocol() int { return ports.AgentProtocolV2 }

func TestReviewCapacityBoundaries(t *testing.T) {
	t.Run("frozen body plus minimum evidence and instructions", func(t *testing.T) {
		for _, structured := range []bool{false, true} {
			p := verification.Packages{Git: &gitops.Repository{}, Env: []string{}}
			cfg := &ports.ReviewerConfig{Checklist: []string{"界\"\\<>&"}}
			r := execution{engine: &Executor{Packages: p, Redact: func(s string) string { return s }}, task: ports.TaskRecord{Spec: materialTestSpec(t, "fixture"), Reviewer: cfg}}
			r.task.Spec.Contract.CommitOnCompletion = true
			r.task.Spec.Contract.Acceptance = []ports.Criterion{{ID: "fixture", Kind: ports.ManualCriterion}}
			r.binding.Task = ports.TaskBinding{Kind: ports.StandaloneTask, ID: "fixture"}
			r.wt.Task, r.wt.Base = r.binding.Task, r.task.Spec.Base
			if structured {
				r.engine.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{cfg.Agent.Kind: capacityReviewer{}}
			}
			var lines []string
			for i := range 32 {
				lines = append(lines, fmt.Sprintf("item 空%d | app.go#Run%d | reject", i, i))
			}
			f := ports.Finding{ID: "F", Severity: "blocker", RequiredFix: strings.Join(lines, "\n") + "\noriginal 甲\nvariant 乙"}
			findings := []ports.Finding{f}
			product := ports.ProductID("product-" + strings.Repeat("a", 64))
			if err := r.setReviewRepair(product, findings, nil, 1); err != nil {
				t.Fatal(err)
			}
			spec := r.task.Spec
			spec.Reviewer = cfg
			pkg := ports.ReviewPackage{
				Binding:  ports.ReviewerRequestBinding{Run: r.binding, Product: product, Round: 1, Phase: ports.ReviewInitial},
				Contract: spec, Worktree: r.wt, Structured: structured, Previous: findings,
				RepairItems: r.priorReview.items, FrozenPlan: r.priorReview.plan,
			}
			// The worker determines the mandatory cells even when the
			// reviewer on the other side uses a different protocol.
			var base string
			for _, workerV2 := range []bool{false, true} {
				body, err := p.FrozenReviewContext(pkg, workerV2)
				if err != nil {
					t.Fatal(err)
				}
				if workerV2 == structured {
					base = body
				}
				if structured {
					var context struct {
						Evidence struct {
							Inspect  string
							Criteria []json.RawMessage `json:"criterion_evidence"`
						}
					}
					if json.Unmarshal([]byte(body), &context) != nil || len(context.Evidence.Criteria) != 1 ||
						strings.Count(context.Evidence.Inspect, string(r.wt.Base)) != 2 {
						t.Fatal("missing structured inspection or frozen criterion evidence")
					}
				} else if !strings.Contains(body, "\nInline diff is unavailable") || strings.Count(body, string(r.wt.Base)) < 4 {
					t.Fatal("missing fallback with both baseline references")
				}
				row := `["F:32",true,0,"  ","Run31 |  ",null]`
				if workerV2 {
					row = `["F:32",true,0,"  "," ",{"file":"app.go","operation":"Run31"}]`
				}
				if !strings.Contains(body, row) || !strings.Contains(body, `["F:variant",true,0,"  "," ",null]`) {
					t.Fatalf("lost mandatory cells, structured worker=%v reviewer=%v", workerV2, structured)
				}
			}
			msg, err := inlineReview(base, nil, nil, findings, "", "", structured)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Checklist[0] += strings.Repeat("a", promptLimit-2-len(msg))
			if err := r.checkFrozenReview(structured, 1); err != nil {
				t.Fatalf("rejected exact fit, structured=%v: %v", structured, err)
			}
			// The same exact fit cannot represent the next two-digit round.
			// V2 also carries the attempt, which can advance independently.
			r.binding.Attempt = 9
			if err := r.checkFrozenReview(structured, 10); codeOf(err, "") != "REVIEW_PROMPT_TOO_LARGE" {
				t.Fatalf("missed wider round, structured=%v: %v", structured, err)
			}
			if err := r.checkFrozenReview(structured, 9); (err != nil) != structured || structured && codeOf(err, "") != "REVIEW_PROMPT_TOO_LARGE" {
				t.Fatalf("wrong attempt width, structured=%v: %v", structured, err)
			}
			if r.binding.Attempt != 9 {
				t.Fatal("sizing changed the active run")
			}
			cfg.Checklist[0] += "x"
			err = r.checkFrozenReview(structured, 1)
			if codeOf(err, "") != "REVIEW_PROMPT_TOO_LARGE" {
				t.Fatalf("accepted envelope plus one, structured=%v: %v", structured, err)
			}
			var problem *reviewFormatError
			protocol := map[bool]string{false: "v1", true: "v2"}[structured]
			if !errors.As(err, &problem) || !strings.Contains(problem.detail, protocol) || !strings.Contains(problem.detail, "34 required evidence rows") {
				t.Fatalf("missing protocol or evidence count for %s: %v", protocol, err)
			}
		}
	})
	t.Run("frozen labels and drafts share package policy", func(t *testing.T) {
		p := verification.Packages{Env: []string{}, PrivatePaths: []string{"/fixture/internal"}, ProtectedValues: []string{"protected-value"}}
		r := execution{engine: &Executor{Packages: p, Redact: func(s string) string { return s }}}
		r.wt.Path, r.task.Spec.Repo.Root = "/fixture/tree", "/fixture/repo"
		f := ports.Finding{ID: "F", Severity: "blocker"}
		for _, label := range []string{"/opt/fixture/tool", "TOKEN=private", "/fixture/internal/name", "protected-value"} {
			f.RequiredFix = "item 空 | app.go#Run | fix\noriginal " + label + "\nvariant 乙"
			previous := []ports.Finding{f}
			if err := r.checkFrozenLabels(previous); codeOf(err, "") != "REVIEW_BLOCKED" {
				t.Fatal("unsafe frozen replay accepted")
			}
			detail, err := r.recheckDiagnostic("missing recheck F", previous)
			var format *reviewFormatError
			if !errors.As(err, &format) || detail != "" || strings.Contains(format.detail, label) {
				t.Fatal("unsafe correction or missing delivery diagnostic")
			}
		}
		draft := func(s string) string {
			return r.reviewDraft(ports.ReviewResult{Verdict: &ports.ReviewVerdict{}, Draft: ports.JSONDocument(s)}, ports.ReviewInitial)
		}
		doc := draft(`{"fields":["/fixture\u002finternal/name","/fixture/tree/path","/fixture/repo/file","protected-\u0076alue","保留\"\\"]}`)
		var got struct{ Fields []string }
		if json.Unmarshal([]byte(doc), &got) != nil || len(got.Fields) != 5 ||
			strings.Contains(doc, "/fixture") || strings.Contains(doc, "protected-value") || got.Fields[4] != "保留\"\\" {
			t.Fatal("draft lost structure, public evidence or package redactions")
		}
		if draft(`{"/fixture/internal/key":1,"valid":true}`) != "" {
			t.Fatal("partially replayed an unsafe draft")
		}
	})
	t.Run("warning survives second compaction", testReviewCompactWarning)
	t.Run("feedback includes header", func(t *testing.T) {
		f := ports.Finding{ID: "F", Severity: "blocker", RequiredFix: "legacy text", Evidence: "引号\"\\\n界"}
		send := func() (string, error) { return reviewFeedback([]ports.Finding{f}, nil) }
		base, err := send()
		if err != nil {
			t.Fatal(err)
		}
		f.Evidence += strings.Repeat("a", reviewFeedbackLimit-len(base))
		msg, err := send()
		if err != nil || len(msg) != reviewFeedbackLimit {
			t.Fatalf("bytes=%d err=%v", len(msg), err)
		}
		f.Evidence += "x"
		if msg, err = send(); codeOf(err, "") != "REVIEW_FEEDBACK_TOO_LARGE" || msg != "" {
			t.Fatalf("accepted feedback plus one: %v", err)
		}
	})
	t.Run("ledger characters", func(t *testing.T) {
		f := ports.Finding{ID: "F", Severity: "blocker"}
		const shortest = "recheck F resolved\nrule 1 pass | 空 | file.go#Run | x\noriginal 甲 | x\nvariant 乙 | x"
		for _, extra := range []int{0, 1} {
			label := strings.Repeat("界", 8192-utf8.RuneCountInString(shortest)+extra)
			f.RequiredFix = "item 空 | file.go#Run | x\noriginal 甲" + label + "\nvariant 乙"
			for _, v2 := range []bool{false, true} {
				err := checkRecheckResults([]ports.Finding{f}, v2)
				if (err == nil) != (extra == 0) {
					t.Fatalf("plus %d structured=%v: %v", extra, v2, err)
				}
			}
		}
	})
	t.Run("escaped envelope", func(t *testing.T) {
		for _, v2 := range []bool{false, true} {
			start := func(pad string) string {
				if v2 {
					s, err := contract.AgentMessage("fixture", map[string]string{"text": "中文\"\\\n<>&" + pad})
					if err != nil {
						t.Fatal(err)
					}
					return s
				}
				return "中文\"\\\n<>&" + pad
			}
			initial, err := inlineReview(start(""), nil, nil, nil, "", "", v2)
			if err != nil {
				t.Fatal(err)
			}
			// First-pass coverage can also include an optional method.
			if !v2 {
				initial = strings.TrimPrefix(initial, firstReviewMethod+"\n\n")
			}
			pad := strings.Repeat("a", promptLimit-2-len(initial))
			if got, err := inlineReview(start(pad), nil, nil, nil, "", "", v2); err != nil || len(got) != promptLimit-2 {
				t.Fatalf("v2=%v bytes=%d err=%v", v2, len(got), err)
			}
			if _, err := inlineReview(start(pad+"x"), nil, nil, nil, "", "", v2); codeOf(err, "") != "REVIEW_PROMPT_TOO_LARGE" {
				t.Fatal("accepted one extra byte")
			}
		}
	})
	t.Run("decoded draft", func(t *testing.T) {
		r := execution{engine: &Executor{Redact: func(s string) string { return strings.ReplaceAll(s, "private\"值", "[redacted]") }}}
		doc := ports.JSONDocument(`{"version":2,"payload":{"command":"run \"private\u0022值\" --test \"保留\"","token":"private","sequence":9007199254740993}}`)
		draft := r.reviewDraft(ports.ReviewResult{Verdict: &ports.ReviewVerdict{}, Draft: doc}, ports.ReviewInitial)
		var envelope struct {
			Payload struct {
				Command, Token string
				Sequence       int64
			}
		}
		if json.Unmarshal([]byte(draft), &envelope) != nil || envelope.Payload.Sequence != 9007199254740993 ||
			envelope.Payload.Token != "[redacted]" || envelope.Payload.Command != "run \"[redacted]\" --test \"保留\"" {
			t.Fatal("draft damaged or unredacted")
		}
	})
}

func testReviewCompactWarning(t *testing.T) {
	for _, size := range []int{400, 13000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := ports.Finding{ID: "R", Severity: "blocker", File: "app.py", Title: "Replay", Evidence: "still broken",
				RequiredFix: "item " + strings.Repeat("界", size) + "\noriginal 甲\nvariant 乙"}
			var r execution
			findings := []ports.Finding{f}
			if err := r.setReviewRepair("product", findings, []string{"frozen plan"}, 1); err != nil {
				t.Fatal(err)
			}
			before := r.priorReview.feedback
			r.retry.MaxNoProgress = 3
			r.retry.reviewFailure(findings)
			r.retry.reviewFailure(findings)
			if paused, err := r.repeatedPause(t.Context(), &r.priorReview.feedback); paused || err != nil {
				t.Fatalf("unexpected pause: %v", err)
			}
			warning := strings.TrimPrefix(r.priorReview.feedback, before)
			if !strings.HasPrefix(warning, "\nWARNING: ") {
				t.Fatal("missing repeated rejection warning")
			}
			short, err := checklistFeedback(findings, r.priorReview.items)
			if err != nil || (before == short) != (size == 13000) {
				t.Fatalf("unexpected initial compaction: %v", err)
			}
			const diagnostic = "check failed"
			quoted, err := contract.Encode(diagnostic + "\n" + short + warning + "\n" + r.priorReview.plan)
			if err != nil {
				t.Fatal(err)
			}
			r.binding = ports.RunBinding{Task: ports.TaskBinding{ID: "fixture-task", Kind: ports.StandaloneTask}, RunID: "fixture-run", Attempt: 1}
			ledger := &handoffLedger{}
			ledger.append(r.binding, "task_input_snapshot", nil)
			r.engine = &Executor{Rows: ledger, Runs: ledger, Codec: contract.Codec{}}
			r.inputs = ports.InputSnapshot{Ref: &ledger.events[0].Ref, Digest: contract.SHA256(nil)}
			r.task.Spec = materialTestSpec(t, "fixture")
			base, _, err := r.material(t.Context(), diagnostic)
			if err != nil {
				t.Fatal(err)
			}
			full, _, err := r.priorReview.feedbackSection(diagnostic+"\n"+r.priorReview.feedback+"\n"+r.priorReview.plan, true)
			if err != nil {
				t.Fatal(err)
			}
			want, _, err := r.priorReview.feedbackSection(diagnostic+"\n"+short+warning+"\n"+r.priorReview.plan, true)
			if err != nil {
				t.Fatal(err)
			}
			pad := strings.Repeat("a", promptLimit-len(base)+len(full)-len(want))
			r.task.Spec = materialTestSpec(t, "fixture"+pad)
			prompt, _, err := r.material(t.Context(), diagnostic)
			if err != nil || len(prompt) != promptLimit || !strings.Contains(prompt, string(quoted)) || !strings.Contains(prompt, f.Evidence) {
				t.Fatalf("lost prior warning or evidence at exact fit: bytes=%d err=%v", len(prompt), err)
			}
			r.task.Spec = materialTestSpec(t, "fixture"+pad+"a")
			if _, _, err = r.material(t.Context(), diagnostic); codeOf(err, "") != "WORKER_CONTEXT_TOO_LARGE" {
				t.Fatalf("accepted one extra byte by losing a warning: %v", err)
			}
		})
	}
}
