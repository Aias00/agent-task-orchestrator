package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func panelsCLI(t *testing.T, r *reviewRegression, argv ...string) envelope.Result {
	t.Helper()
	var out, stderr bytes.Buffer
	opts := cli.Options{Gateway: r.gw, Host: &host.Services{App: r.app}, Out: &out, Err: &stderr}
	code := cli.Run(r.ctx, opts, argv)
	reply := decode[envelope.Result](t, out.Bytes())
	want := 0
	if reply.Error != nil {
		want = envelope.ExitCode(reply.Error.Code)
	}
	if code != want {
		t.Fatalf("command %v: exit %d, want %d, stderr %s", argv, code, want, stderr.String())
	}
	return reply
}

func usePanelsLauncher(r *reviewRegression) {
	r.app.Worktrees = r.engine.Worktrees
	r.app.Launcher = launchFunc{launch: func(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		// The fixture models launch and execution in-process, after preparation
		// and using the same independently read durable run.
		if err := r.engine.Execute(context.WithoutCancel(ctx), prep); err != nil {
			return ports.LaunchReceipt{}, err
		}
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
}

func panelStatus(t *testing.T, r *reviewRegression) (panelPublicStatus, json.RawMessage) {
	t.Helper()
	reply := replyFrom(t, r.handler(), request(r.ctx, http.MethodGet, "/api/v1/tasks/"+string(taskOne), "", ""))
	requireReply(t, reply, "")
	out := decode[struct {
		Panel  panelPublicStatus `json:"review_panel"`
		Review json.RawMessage
	}](t, reply.Data)
	return out.Panel, out.Review
}

func TestPanelsWorkerQuestionAnswerAndResume(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 1 {
			return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "Use tabs or spaces?", Blocker: "style choice"}
		}
		if !strings.Contains(req.Prompt, "Use 4 spaces") {
			t.Fatal("worker resumed without the recorded human answer")
		}
		return worker(req)
	}
	usePanelsLauncher(r)
	r.run(t, "waiting_input", "NEEDS_INPUT")
	inbox := panelsCLI(t, r, "inbox")
	requireReply(t, inbox, "")
	page := decode[struct {
		Count    int
		Requests []struct {
			ID string `json:"request_id"`
		}
	}](t, inbox.Data)
	if page.Count != 1 || len(page.Requests) != 1 || page.Requests[0].ID == "" {
		t.Fatalf("missing pending question: %s", inbox.Data)
	}
	requireReply(t, panelsCLI(t, r, "resume", string(taskOne), "--foreground"), ports.ErrNotResumable)
	if r.workerCalls != 1 {
		t.Fatal("unanswered question launched a worker")
	}
	q := page.Requests[0].ID
	answer := panelsCLI(t, r, "answer", q, "--answer", "Use 4 spaces")
	requireReply(t, answer, "")
	detail := decode[struct{ Detail struct{ State string } }](t, answer.Data).Detail
	if detail.State != "answered" {
		t.Fatalf("answer receipt lost decision state: %s", answer.Data)
	}
	requireReply(t, reviewMCP(t, r.localFixture, r.handler(), "fixture-token", "ato_answer",
		map[string]any{"question_id": q, "answer": "Use 4 spaces", "request_id": "taskless-answer"}), ports.ErrUsage)
	stored, err := r.store.Question(r.ctx, ports.RequestID(q))
	must(t, err)
	if stored.State != "answered" || stored.Answer == nil || *stored.Answer != "Use 4 spaces" {
		t.Fatalf("answer was lost: %+v", stored)
	}
	requireReply(t, panelsCLI(t, r, "answer", q, "--answer", "Use tabs"), ports.ErrDecisionConflict)
	requireReply(t, panelsCLI(t, r, "resume", string(taskOne), "--foreground"), "")
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if row.Summary.State != "completed" || r.workerCalls != 2 {
		t.Fatalf("resumed state %s with %d worker calls", row.Summary.State, r.workerCalls)
	}
	update := panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--kind", "codex", "--effort", "high")
	requireReply(t, update, "")
	binding := panelsCLI(t, r, "agent", "binding", string(taskOne))
	requireReply(t, binding, "")
	for _, response := range []envelope.Result{update, binding} {
		reviewer := decode[struct {
			Reviewer struct{ Agent struct{ Kind, Effort string } }
		}](t, response.Data).Reviewer.Agent
		if reviewer.Kind != "codex" || reviewer.Effort != "high" {
			t.Fatalf("binding lost selected reviewer: %s", response.Data)
		}
	}
}

func TestPanelsRepairSessionAndLocalFormatRetry(t *testing.T) {
	t.Run("repair", func(t *testing.T) {
		cfg := regressionGroup(false)
		cfg["max_review_rounds"] = 2
		for _, m := range cfg["members"].([]map[string]any) {
			m["session_mode"] = "resume_if_supported"
		}
		r := newReviewRegression(t, cfg, nil)
		evidence := "member's original blocker"
		worker := r.onWorker
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			if r.workerCalls == 2 && !strings.Contains(req.Prompt, evidence) {
				t.Fatal("worker lost review feedback on repair")
			}
			return worker(req)
		}
		var calls []string
		dirs := map[string]bool{}
		r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
			id := *req.Binding.MemberID
			sid := id + "-session"
			calls = append(calls, fmt.Sprintf("%d/%s", req.Binding.Round, id))
			dirs[req.RuntimeDir] = true
			if strings.Count(req.Prompt, "shared review obligation") != 1 ||
				strings.Count(req.Prompt, id+" private obligation") != 1 ||
				strings.Count(req.Prompt, "private obligation") != 1 {
				t.Fatal("member package mixed shared and private checklists")
			}
			if req.Binding.Round == 1 {
				if req.ResumeSessionID != nil || strings.Contains(req.Prompt, evidence) {
					t.Fatal("initial reviewer saw another member's result")
				}
				if id == "first" {
					f := regressionFinding("F1")
					f.Evidence = evidence
					result := regressionVerdict("request_changes", f)
					result.SessionID = &sid
					return result
				}
			} else if req.ResumeSessionID == nil || *req.ResumeSessionID != sid || !strings.Contains(req.Prompt, evidence) {
				t.Fatal("repaired review did not receive its own session and prior findings")
			}
			result := regressionVerdict("approve")
			result.SessionID = &sid
			return result
		}
		r.run(t, "completed", "")
		view, legacy := panelStatus(t, r)
		if !view.Approved || r.workerCalls != 2 || len(dirs) != 4 ||
			!slices.Equal(calls, []string{"1/first", "1/second", "2/first", "2/second"}) ||
			len(legacy) != 0 && string(legacy) != "null" {
			t.Fatalf("incomplete repair sequence: %v, %d, %+v, %s", calls, r.workerCalls, view, legacy)
		}
		page, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{})
		must(t, err)
		if page.Total == nil || *page.Total != 2 {
			t.Fatal("repair rounds were not retained")
		}
	})
	t.Run("format-and-collision", func(t *testing.T) {
		r := newReviewRegression(t, regressionGroup(false), nil)
		dirs := map[string]bool{}
		var order []string
		r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
			id := *req.Binding.MemberID
			dirs[req.RuntimeDir] = true
			order = append(order, id)
			if req.ResumeSessionID != nil {
				t.Fatal("fresh reviewer used prior session")
			}
			if len(order) == 1 {
				return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "Missing verdict", SessionID: new("first-bad-session")}
			}
			if strings.Contains(req.Prompt, "Missing verdict") != (id == "first") {
				t.Fatal("format feedback was lost or leaked to another reviewer")
			}
			out := regressionVerdict("approve")
			out.SessionID = new("shared-session")
			return out
		}
		r.run(t, "blocked", "SESSION_MISMATCH")
		if !slices.Equal(order, []string{"first", "first", "second"}) || len(dirs) != 3 || panelGroup(t, r).Verdict != nil {
			t.Fatalf("incorrect format retry or collision result: %v, %v", order, dirs)
		}
	})
}

func TestPanelsReviewEditRevisionAndOwnerFences(t *testing.T) {
	t.Run("revision", func(t *testing.T) {
		r := newReviewRegression(t, regressionGroup(false), nil)
		row := r.run(t, "completed", "")
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET revision=revision+1 WHERE id=?", taskOne)
		requireCode(t, r.store.SetReviewer(r.ctx, row, *row.Reviewer), ports.ErrBusy)
		requireReply(t, panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--reviewer-id", "first", "--kind", "codex_acpx", "--model", "not-allowed"), ports.ErrInvalidSpec)
		after, err := r.store.Task(r.ctx, taskOne)
		must(t, err)
		if !reflect.DeepEqual(after.Reviewer, row.Reviewer) {
			t.Fatal("invalid edits changed frozen reviewer")
		}
	})
	t.Run("owner", func(t *testing.T) {
		r := newReviewRegression(t, regressionGroup(false), nil)
		calls := 0
		r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
			calls++
			requireReply(t, panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--reviewer-id", "first", "--kind", "agy"), ports.ErrBusy)
			fixtureSQL(t, r.localFixture, "UPDATE runs SET pid_identity='stolen-owner' WHERE id=?", r.prep.RunID)
			return regressionVerdict("approve")
		}
		requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrBindingChanged)
		row, err := r.store.Task(r.ctx, taskOne)
		must(t, err)
		view, _ := panelStatus(t, r)
		if calls != 1 || row.Summary.State == "completed" || view.Approved || panelGroup(t, r).Verdict != nil {
			t.Fatalf("stale owner settled approval: %d, %+v", calls, view)
		}
	})
}

func TestPanelsReviewerCrossOptInAndConfigurationEdit(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	base := decode[map[string]any](t, raw)
	codec := f.app.Codec
	normalize := func(cfg map[string]any) (ports.FrozenSpec, error) {
		t.Helper()
		base["reviewer"] = cfg
		doc, err := json.Marshal(base)
		must(t, err)
		return codec.NormalizeTask(f.ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: doc}})
	}
	cfg := regressionGroup(false)
	for i := 2; i < 8; i++ {
		cfg["members"] = append(cfg["members"].([]map[string]any), map[string]any{"id": fmt.Sprintf("member-%d", i), "agent": map[string]string{"kind": "codex"}})
	}
	delete(cfg, "cross_review")
	omitted, err := normalize(cfg)
	must(t, err)
	cfg["cross_review"] = false
	disabled, err := normalize(cfg)
	must(t, err)
	if omitted.Digest != disabled.Digest || !bytes.Equal(omitted.Document, disabled.Document) {
		t.Fatal("disabled cross-review changed a legacy panel digest")
	}
	same := regressionGroup(false)
	same["cross_review"] = true
	three := regressionGroup(true)
	three["members"] = append(three["members"].([]map[string]any), cfg["members"].([]map[string]any)[2])
	numeric := regressionGroup(true)
	numeric["cross_review"] = 1
	invalid := []map[string]any{same, three, numeric, {"agent": map[string]string{"kind": "agy"}, "cross_review": true}}
	for _, kind := range []string{"codex_acpx", "claude"} {
		bad := regressionGroup(true)
		bad["members"].([]map[string]any)[1]["agent"] = map[string]string{"kind": kind}
		invalid = append(invalid, bad)
	}
	for _, bad := range invalid {
		_, err := normalize(bad)
		requireCode(t, err, ports.ErrInvalidSpec)
	}
	cross := regressionGroup(true)
	slices.Reverse(cross["members"].([]map[string]any))
	reversed, err := normalize(cross)
	must(t, err)
	if !reversed.Reviewer.CrossReview || reversed.Reviewer.Members[0].Agent.Kind != ports.ProviderCodex || reversed.Reviewer.Members[1].Agent.Kind != ports.ProviderAGY {
		t.Fatal("valid reversed pair changed order")
	}
	r := newReviewRegression(t, cross, nil)
	before := r.run(t, "completed", "")
	requireReply(t, panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--reviewer-id", "first", "--kind", "codex"), ports.ErrInvalidSpec)
	after, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if after.Revision != before.Revision || !reflect.DeepEqual(after.Reviewer, before.Reviewer) {
		t.Fatal("invalid pair edit affected durable configuration")
	}
}

func TestPanelsRecheckRejectsStaleConfigurationProductAndRun(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(false), nil)
	r.run(t, "completed", "")
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "completed", "")
	usePanelsLauncher(r)
	requireReply(t, panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--kind", "agy"), ports.ErrUsage)
	requireReply(t, panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--reviewer-id", "first", "--kind", "codex", "--model", "new-model"), "")
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if row.Summary.Blocker == nil || *row.Summary.Blocker != "REVIEW_REQUIRED" {
		t.Fatalf("reviewer edit did not revoke prior approval: %+v", row.Summary)
	}
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	r.prep.ChecksOnly = false
	var reviews []string
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		reviews = append(reviews, *req.Binding.MemberID)
		return regressionVerdict("approve")
	}
	r.prepareRecheck(t)
	r.run(t, "completed", "")
	if !slices.Equal(reviews, []string{"first", "second"}) {
		t.Fatal("full recheck omitted a reviewer")
	}
	prior := r.prep.RunID
	fixtureSQL(t, r.localFixture, "UPDATE runs SET outcome='blocked' WHERE id=?", prior)
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	r.prep.ChecksOnly = false
	r.prepareRecheck(t)
	r.run(t, "completed", "")
	must(t, os.WriteFile(filepath.Join(r.prep.Worktree.Path, "app.py"), []byte("changed after review"), 0600))
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	if r.workerCalls != 1 {
		t.Fatal("verification-only recheck launched a worker")
	}
}

type panelsFingerprintProducts struct {
	ports.Products
	witness func()
}

func (p panelsFingerprintProducts) Snapshot(ctx context.Context, wt ports.Worktree) (ports.Product, error) {
	p.witness()
	return p.Products.Snapshot(ctx, wt)
}

type panelsFingerprintPackages struct {
	ports.ReviewPackages
	witness func()
}

func (p panelsFingerprintPackages) VerifyReadOnly(ctx context.Context, wt ports.Worktree, before ports.MutationWitness) (ports.MutationWitness, error) {
	p.witness()
	return p.ReviewPackages.VerifyReadOnly(ctx, wt, before)
}

func TestPanelsFingerprintsRunOutsideWriter(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(true), nil)
	fixtureSQL(t, r.localFixture, "CREATE TABLE synthetic_fingerprint_probe (seen INTEGER)")
	snapshots, reviews := 0, 0
	r.engine.Products = panelsFingerprintProducts{r.engine.Products, func() {
		snapshots++
		fixtureSQL(t, r.localFixture, "INSERT INTO synthetic_fingerprint_probe VALUES (1)")
	}}
	r.engine.Packages = panelsFingerprintPackages{r.engine.Packages, func() {
		reviews++
		fixtureSQL(t, r.localFixture, "INSERT INTO synthetic_fingerprint_probe VALUES (2)")
	}}
	r.run(t, "completed", "")
	if snapshots < 3 || reviews != 5 {
		t.Fatalf("missed product or panel-wide mutation observation: %d, %d", snapshots, reviews)
	}
}

func TestPanelsFrozenDesignAndPublicRedaction(t *testing.T) {
	cfg := regressionGroup(false)
	cfg["design_docs"] = []string{"README.md"}
	cfg["max_review_rounds"] = 1
	r := newPanelReviewRegression(t, cfg, nil, false, true)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		if !strings.Contains(req.Prompt, "Frozen design document README.md\n# Demo design") {
			t.Fatal("review package lost frozen design document")
		}
		f := regressionFinding("F1")
		sid := *req.Binding.MemberID + "-private-session"
		f.Evidence = req.RuntimeDir + " bearer fake-token " + sid
		out := regressionVerdict("request_changes", f)
		out.SessionID = &sid
		return out
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	g := panelGroup(t, r)
	view := panelsCLI(t, r, "project", "reviews", string(taskOne), "--group-id", fmt.Sprint(g.ID), "--member-id", "first", "--section", "findings")
	requireReply(t, view, "")
	for _, private := range []string{r.root, "fake-token", "private-session"} {
		if strings.Contains(string(view.Data), private) {
			t.Fatalf("public member history exposed %q", private)
		}
	}
	items := decode[struct{ Items []struct{ Evidence string } }](t, view.Data).Items
	if len(items) != 1 || !strings.Contains(items[0].Evidence, "[host-path] bearer [redacted] [redacted]") {
		t.Fatalf("public history lost selected review evidence: %s", view.Data)
	}
}
