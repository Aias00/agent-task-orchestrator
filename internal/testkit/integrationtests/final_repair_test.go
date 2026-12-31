package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type finalRepairAccess struct {
	ports.Authorizer
	hidden ports.TaskID
	deny   map[ports.Operation]bool
}

func (a *finalRepairAccess) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if a.deny[req.Operation] || req.Task != nil && a.hidden != "" && req.Task.TaskID == a.hidden {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return a.Authorizer.Authorize(ctx, req)
}

func setupFinalRepair(f *gitGraphFixture) *finalRepairAccess {
	access := &finalRepairAccess{Authorizer: host.LocalTrust{Rows: f.store, Parents: f.authority, Repos: f.queries.Repos}}
	commands := &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: f.authority, Auth: access}, Engine: f.engine}
	f.app.Parent = commands
	f.app.Authorization, f.queries.Auth, f.gw.Backend.Authorizer = access, access, access
	f.queries.Parent, f.queries.Git = commands, f.repoGit
	backend := f.engine.Backend.(parent.LocalBackend)
	backend.Runtime = historicalChildRuntime{store: f.store, ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}}
	f.engine.Backend = backend
	return access
}

func repairOverview(t *testing.T, f *gitGraphFixture) (*presentation.FinalRepairGuidance, []byte) {
	t.Helper()
	rep := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(f.parentID)+"?overview=true", "", ""))
	requireReply(t, rep, "")
	return decode[presentation.ParentOverview](t, rep.Data).FinalRepair, rep.Data
}

func executeRepairRun(t *testing.T, f *gitGraphFixture, index int, name string) {
	t.Helper()
	if len(f.launched) != index+1 || f.launched[index].Task.ChildName != name ||
		f.launched[index].VerificationOnly != (name == contract.FinalChild) {
		t.Fatalf("expected launch %d for %s, got %+v", index, name, f.launched)
	}
	must(t, f.executor.Execute(f.ctx, f.launched[index]))
}

func acceptRepairRun(t *testing.T, f *gitGraphFixture, ch ports.ChildSnapshot) {
	t.Helper()
	binding := task.MemberAcceptance(ch)
	if ch.State != "awaiting_acceptance" || binding == nil || ch.Approval != nil {
		t.Fatalf("expected a fresh approval gate for %s: %+v", ch.Task.ChildName, ch)
	}
	must(t, f.engine.ControlLocal(f.ctx, f.parentID, parent.Control{Kind: ports.CommandAccept, Actor: "fixture",
		Fence: ports.ParentFence{ChildName: ch.Task.ChildName}, Acceptance: binding, Note: []byte("inspected fixture")}))
}

func TestFinalRejectionSelectiveRebuild(t *testing.T) {
	f := newGitGraphWithManual(t, 1, "grep -Fxq repaired alpha.txt && test -f join.txt", true,
		graphChild{name: "alpha", covers: true, manual: true}, graphChild{name: "beta"},
		graphChild{name: "join", dependsOn: []string{"alpha", "beta"}})
	setupFinalRepair(f)
	f.tick(t)
	executeRepairRun(t, f, 0, "alpha")
	acceptRepairRun(t, f, f.tick(t).Children[0])
	f.tick(t)
	executeRepairRun(t, f, 1, "beta")
	f.tick(t)
	executeRepairRun(t, f, 2, "join")
	f.tick(t)
	executeRepairRun(t, f, 3, contract.FinalChild)
	rejected := f.tick(t)
	repair, _ := repairOverview(t, f)
	if repair == nil || repair.Kind != "checks_failed" || !record.Equal(repair.RunID, rejected.Final.RunID) ||
		len(repair.Failures) != 1 || len(repair.Failures[0].Candidates) != 1 || !repair.Reverify {
		t.Fatalf("final refusal lacked current repair guidance: %+v", repair)
	}
	failure := repair.Failures[0]
	candidate := failure.Candidates[0]
	alpha, beta, join := rejected.Children[0], rejected.Children[1], rejected.Children[2]
	if candidate.Member.TaskID != alpha.Task.ID || len(candidate.Downstream) != 1 || candidate.Downstream[0].TaskID != join.Task.ID ||
		len(candidate.Retained) != 1 || candidate.Retained[0].TaskID != beta.Task.ID ||
		!candidate.CanResume || !candidate.CanAddInput {
		t.Fatalf("incorrect rebuild scope: %+v", candidate)
	}
	check, err := f.store.CurrentChecks(f.ctx, rejected.Final.Task.ID, rejected.Final.RunID)
	must(t, err)
	if len(check) != 1 || check[0].State != "failed" || failure.ReceiptID != check[0].Proof.ReceiptID {
		t.Fatalf("guidance did not cite the failed check: %+v", check)
	}
	var stdout, stderr bytes.Buffer
	runCLI := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &stdout, Err: &stderr}, args); code != 0 {
			t.Fatalf("CLI %v: %d %s %s", args, code, &stdout, &stderr)
		}
		return stdout.String()
	}
	overview := runCLI("status", string(f.parentID), "--overview")
	for _, want := range []string{failure.ReceiptID, "Visible downstream: join", "Passed outside this rebuild: beta", "ato project recheck " + string(f.parentID),
		"ato resume " + string(f.parentID) + " --child-task-id " + string(alpha.Task.ID)} {
		if !strings.Contains(overview, want) {
			t.Fatalf("overview missing %q: %s", want, overview)
		}
	}
	evidence := runCLI("project", "evidence", string(repair.Evidence.TaskID), "--section", string(repair.Evidence.Section))
	if !strings.Contains(evidence, failure.ReceiptID) {
		t.Fatalf("evidence link did not resolve to the current failure: %s", evidence)
	}
	feedback := "Final criterion check failed. Receipt " + failure.ReceiptID + ". Write repaired on its own line in alpha.txt."
	runCLI("resume", string(f.parentID), "--child-task-id", string(candidate.Member.TaskID))
	runCLI("input-add", string(alpha.Task.ID), "--request-id", "final-failure-feedback", "--text", feedback)
	if old, _ := repairOverview(t, f); old != nil {
		t.Fatalf("old failure offered repair during the replacement: %+v", old)
	}
	f.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		result, err := f.worker.RunWorker(ctx, req)
		if err != nil {
			return result, err
		}
		switch req.Dispatch.Run.Task.ChildName {
		case "alpha":
			if !strings.Contains(req.Prompt, feedback) {
				t.Fatal("repair worker did not receive final feedback")
			}
			err = os.WriteFile(filepath.Join(req.Worktree, "alpha.txt"), []byte("repaired\n"), 0600)
		case "join":
			content, readErr := os.ReadFile(filepath.Join(req.Worktree, "alpha.txt"))
			must(t, readErr)
			if string(content) != "repaired\n" {
				t.Fatalf("downstream did not use the replacement: %q", content)
			}
		}
		return result, err
	})
	f.tick(t)
	executeRepairRun(t, f, 4, "alpha")
	waiting := f.tick(t).Children[0]
	if alpha.Approval == nil || waiting.Approval != nil {
		t.Fatal("old approval crossed the replacement boundary")
	}
	requireCode(t, parent.CheckAcceptanceBinding(rejected, &waiting, alpha.Approval, []byte("original"), "old-occurrence"), ports.ErrProductChanged)
	acceptRepairRun(t, f, waiting)
	f.tick(t)
	executeRepairRun(t, f, 5, "join")
	f.tick(t)
	executeRepairRun(t, f, 6, contract.FinalChild)
	acceptRepairRun(t, f, f.tick(t).Final)
	passed := f.tick(t)
	if passed.Status != "completed" || passed.Final.State != "passed" || passed.Final.Artifact == nil ||
		!reflect.DeepEqual(beta.Artifact, passed.Children[1].Artifact) || !record.Equal(beta.RunID, passed.Children[1].RunID) ||
		beta.Generation != passed.Children[1].Generation || !slices.Equal(f.worker.calls, []string{"alpha", "beta", "join", "alpha", "join"}) {
		t.Fatalf("replacement did not complete selectively: %v %s", f.worker.calls, passed.Document)
	}
	for _, pair := range [][2]ports.ChildSnapshot{{alpha, passed.Children[0]}, {join, passed.Children[2]}, {rejected.Final, passed.Final}} {
		old, next := pair[0], pair[1]
		if old.Task.ID != next.Task.ID || next.Generation != old.Generation+1 || record.Equal(old.RunID, next.RunID) {
			t.Fatalf("missing replacement binding for %s", old.Task.ChildName)
		}
	}
	history, err := f.store.CheckHistory(f.ctx, rejected.Final.Task.ID)
	must(t, err)
	if len(history) != 2 || !slices.ContainsFunc(history, func(check ports.CheckReceipt) bool {
		return check.State == "failed" && check.Proof.ReceiptID == failure.ReceiptID
	}) || !slices.ContainsFunc(history, func(check ports.CheckReceipt) bool {
		return check.State == "passed" && record.Equal(check.Proof.Binding.RunID, passed.Final.RunID)
	}) {
		t.Fatalf("expected original failure and new successful receipt: %+v", history)
	}
	if repair, wire := repairOverview(t, f); repair != nil {
		t.Fatalf("repair still advertised after final passed: %+v", repair)
	} else {
		view := decode[presentation.ParentOverview](t, wire)
		h := view.FinalAcceptance.Handoff
		if h == nil || h.Registration == nil || h.Registration.ManifestState != "matched" ||
			h.Base != passed.Final.Manifest.Base || h.Base != passed.Final.Artifact.Commit || h.PinState != "matched" ||
			len(h.Pins) != 3 || len(h.Checks) != 1 || h.Checks[0].Status != "passed" || h.Checks[0].Receipt == failure.ReceiptID ||
			h.Checks[0].Product != passed.Final.Artifact.ProductID || h.Checks[0].Base != passed.Definition.Spec.Base {
			t.Fatalf("final check or registration not bound to replacement: %+v", h)
		}
		if h := view.Children[0].Handoff; h == nil || h.Input == nil || h.Input.Stored != 1 ||
			h.Registration == nil || h.Registration.ManifestState != "matched" || len(h.Checks) != 1 || h.Checks[0].MaterialState != "matched" {
			t.Fatalf("rebuild lost feedback binding: %+v", h)
		}
	}
}

func TestFinalRepairGuidanceVisibility(t *testing.T) {
	t.Run("checks", testFinalRepairCheckVisibility)
	t.Run("review", testFinalRepairReviewVisibility)
	t.Run("integration_conflict", testFinalRepairConflictVisibility)
}

func testFinalRepairCheckVisibility(t *testing.T) {
	f, raw := prepareGitGraph(t, 1, "test -f missing.txt", false,
		graphChild{name: "alpha", covers: true}, graphChild{name: "restricted", covers: true, dependsOn: []string{"alpha"}})
	spec := editableRepairSpec(t, raw)
	parentContract := spec["worker_contract"].(map[string]any)
	criteria := parentContract["acceptance"].([]any)
	check := func(id string, finalOnly bool) map[string]any {
		row := map[string]any{"id": id, "kind": "command", "description": "fixture",
			"checks": [][]string{{"/bin/sh", "-c", "false"}}}
		if finalOnly {
			row["final_only"] = true
		}
		return row
	}
	parentContract["acceptance"] = append(criteria, check("unmapped", false), check("integration-only", true))
	admitRepairFixture(t, f, spec)
	access := setupFinalRepair(f)
	f.tick(t)
	if repair, _ := repairOverview(t, f); repair != nil {
		t.Fatalf("repair advertised before final: %+v", repair)
	}
	executeRepairRun(t, f, 0, "alpha")
	f.tick(t)
	executeRepairRun(t, f, 1, "restricted")
	f.tick(t)
	executeRepairRun(t, f, 2, contract.FinalChild)
	rejected := f.tick(t)
	repair, wire := repairOverview(t, f)
	if repair == nil || len(repair.Failures) != 3 ||
		repair.Failures[0].Mapping != "multiple_visible_candidates" || len(repair.Failures[0].Candidates) != 2 ||
		repair.Failures[1].Mapping != "no_visible_mapping" || len(repair.Failures[1].Candidates) != 0 ||
		repair.Failures[2].Mapping != "final_only" || len(repair.Failures[2].Candidates) != 0 {
		t.Fatalf("wrong mapping or disclosure: %s", wire)
	}
	rep := workflowMCP(t, f.localFixture, f.handler(), "ato_status", map[string]any{"task_id": string(f.parentID), "overview": true})
	requireReply(t, rep, "")
	if !reflect.DeepEqual(decode[presentation.ParentOverview](t, rep.Data).FinalRepair, repair) {
		t.Fatalf("REST and MCP diverged: %s", rep.Data)
	}
	access.hidden = rejected.Children[1].Task.ID
	access.deny = map[ports.Operation]bool{ports.OpResume: true, ports.OpInputAdd: true}
	visible, filtered := repairOverview(t, f)
	if visible == nil || len(visible.Failures) != 3 || visible.Failures[0].Mapping != "visible_candidates" ||
		len(visible.Failures[0].Candidates) != 1 || bytes.Contains(filtered, []byte(access.hidden)) {
		t.Fatalf("restricted child leaked into the overview: %s", filtered)
	}
	candidate := visible.Failures[0].Candidates[0]
	if candidate.Member.ChildKey != "alpha" || candidate.CanResume || candidate.CanAddInput || len(candidate.Downstream) != 0 || len(candidate.Retained) != 0 || visible.CanRecheck {
		t.Fatalf("unauthorized actions or descendants leaked: %+v", visible)
	}
	access.hidden = rejected.Final.Task.ID
	if hidden, _ := repairOverview(t, f); hidden != nil {
		t.Fatalf("hidden final verifier exposed guidance: %+v", hidden)
	}
	access.hidden = ""
	access.deny = map[ports.Operation]bool{ports.OpEvidence: true}
	if hidden, filtered := repairOverview(t, f); hidden != nil || bytes.Contains(filtered, []byte(repair.Failures[0].ReceiptID)) {
		t.Fatalf("unauthorized final evidence: %s", filtered)
	}
	access.deny = nil
	file := filepath.Join(f.launched[2].Worktree.Path, "alpha.txt")
	must(t, os.WriteFile(file, []byte("drifted since verification"), 0600))
	if stale, _ := repairOverview(t, f); stale == nil || len(stale.Failures) != 0 {
		t.Fatalf("stale failure routed to a child: %+v", stale)
	}
	must(t, f.engine.RequestStop(f.ctx, f.parentID))
	if stopped, _ := repairOverview(t, f); stopped != nil {
		t.Fatalf("repair advertised after STOP: %+v", stopped)
	}
}

func testFinalRepairReviewVisibility(t *testing.T) {
	f, raw := prepareGitGraph(t, 1, "true", false, graphChild{name: "alpha", covers: true})
	spec := editableRepairSpec(t, raw)
	spec["reviewer"] = map[string]any{"agent": map[string]any{"kind": "claude"}}
	admitRepairFixture(t, f, spec)
	access := setupFinalRepair(f)
	reviews := 0
	f.executor.Packages = verification.Packages{Git: f.repoGit, Exec: platform.Executor{}, Env: []string{}}
	f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderClaude: fixtureReviewFunc(func(ports.ReviewRequest) ports.ReviewResult {
		reviews++
		finding := regressionFinding("final-finding-" + strconv.Itoa(reviews))
		finding.File = "alpha.txt"
		finding.RequiredFix = "item empty | alpha.txt#handle | Handle missing input" + fixtureCases
		out := regressionVerdict("request_changes", finding)
		out.Verdict.CheckedItems = []string{"criterion check\nrule final integration\noriginal case fail | empty | alpha.txt#handle | change failed\nvariant case pass | retry | alpha.txt | retry worked"}
		return out
	})}
	f.tick(t)
	executeRepairRun(t, f, 0, "alpha")
	f.tick(t)
	executeRepairRun(t, f, 1, contract.FinalChild)
	rejected := f.tick(t)
	firstRun := rejected.Final.RunID
	// Keep enough real reviews to put the current rejection beyond the first page.
	for i := 0; i < 20; i++ {
		must(t, f.engine.RecheckFinalLocal(f.ctx, f.parentID, false))
		f.tick(t)
		executeRepairRun(t, f, i+2, contract.FinalChild)
		rejected = f.tick(t)
	}
	repair, wire := repairOverview(t, f)
	if reviews != 21 || !slices.Equal(f.worker.calls, []string{"alpha"}) || repair == nil ||
		repair.Kind != "review_changes_requested" || len(repair.Failures) != 0 || repair.Evidence.Section != ports.EvidenceReviews ||
		repair.Evidence.TaskID != rejected.Final.Task.ID || !record.Equal(repair.RunID, rejected.Final.RunID) ||
		record.Equal(firstRun, repair.RunID) || repair.ReviewState != "current" || repair.ReviewID < 1 ||
		repair.ReviewSection != ports.ReviewFindings {
		t.Fatalf("review was not routed to its evidence: %s, reviews %d", wire, reviews)
	}
	args := map[string]any{
		"task_id": string(repair.Evidence.TaskID), "section": string(repair.Evidence.Section), "review_section": string(repair.ReviewSection),
		"review_id": strconv.FormatInt(repair.ReviewID, 10),
	}
	evidence := f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpEvidence, args)
	requireReply(t, evidence, "")
	if !bytes.Contains(evidence.Data, []byte(`"final-finding-21"`)) {
		t.Fatalf("review evidence link did not show the rejected run: %s", evidence.Data)
	}
	engine := f.engine.WithRepairEvidence(f.queries, access)
	child := rejected.Children[0]
	source := &ports.FinalRepairSource{FinalRun: rejected.Final.RunID, FinalGeneration: &rejected.Final.Generation,
		ReviewID: strconv.FormatInt(repair.ReviewID, 10), FindingID: "final-finding-1"}
	change := ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: f.parentID, ChildTaskID: &child.Task.ID},
		Epoch: rejected.Epoch, Generation: child.Generation, Run: child.RunID, Product: child.Artifact.ProductID,
		Reason: "Address rejected input handling", Final: source}
	_, err := engine.GraphRepairLocal(f.ctx, auth.LocalCaller(), "old-finding", change, false)
	requireCode(t, err, ports.ErrInvalidEvidence)
	source.FindingID = "final-finding-21"
	preview, err := engine.GraphRepairLocal(f.ctx, auth.LocalCaller(), "current-finding", change, false)
	must(t, err)
	change.Impact = preview.Impact
	file := filepath.Join(f.launched[len(f.launched)-1].Worktree.Path, "alpha.txt")
	must(t, os.WriteFile(file, []byte("drifted after review"), 0600))
	_, err = engine.GraphRepairLocal(f.ctx, auth.LocalCaller(), "drifted-finding", change, true)
	requireCode(t, err, ports.ErrStaleRequest)
	stale, wire := repairOverview(t, f)
	if stale == nil || stale.ReviewState != "unverified" || stale.ReviewID != 0 || stale.ReviewSection != ports.ReviewLegacy ||
		!record.Equal(stale.RunID, rejected.Final.RunID) {
		t.Fatalf("drifted review still linked as current: %s", wire)
	}
	delete(args, "review_id")
	args["review_section"] = string(stale.ReviewSection)
	history := f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpEvidence, args)
	requireReply(t, history, "")
	if !bytes.Contains(history.Data, []byte(*firstRun)) || bytes.Contains(history.Data, []byte(*stale.RunID)) {
		t.Fatalf("unexpected first page of historical reviews: %s", history.Data)
	}
	page := decode[struct {
		NextCursor *int64 `json:"next_cursor"`
	}](t, history.Data)
	if page.NextCursor == nil {
		t.Fatalf("historical review evidence omitted the page cursor: %s", history.Data)
	}
	args["cursor"] = strconv.FormatInt(*page.NextCursor, 10)
	next := f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpEvidence, args)
	requireReply(t, next, "")
	if !bytes.Contains(next.Data, []byte(*stale.RunID)) {
		t.Fatalf("could not find the rejected run in historical evidence: %s", next.Data)
	}
}

func testFinalRepairConflictVisibility(t *testing.T) {
	f := newGitGraph(t, 1, "true", graphChild{name: "alpha"}, graphChild{name: "beta"})
	access := setupFinalRepair(f)
	f.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		result, err := f.worker.RunWorker(ctx, req)
		if err == nil {
			err = os.WriteFile(filepath.Join(req.Worktree, "shared.txt"), []byte(req.Dispatch.Run.Task.ChildName), 0600)
		}
		return result, err
	})
	f.tick(t)
	executeRepairRun(t, f, 0, "alpha")
	f.tick(t)
	executeRepairRun(t, f, 1, "beta")
	conflicted := f.tick(t)
	repair, wire := repairOverview(t, f)
	if len(f.launched) != 2 || repair == nil || repair.Kind != "integration_conflict" || repair.RunID != nil ||
		repair.CanRecheck || repair.Reverify || !repair.CanResolve || len(repair.Failures) != 0 ||
		repair.Evidence.Section != ports.EvidenceManifest || repair.Evidence.TaskID != conflicted.Final.Task.ID {
		t.Fatalf("Git conflict did not route to the integration manifest: %s", wire)
	}
	args := map[string]any{"task_id": string(repair.Evidence.TaskID), "section": string(repair.Evidence.Section)}
	full := f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpEvidence, args)
	requireReply(t, full, "")
	hidden := conflicted.Children[1]
	if hidden.Artifact == nil {
		t.Fatal("conflict fixture has no artifact for the restricted upstream")
	}
	access.hidden = hidden.Task.ID
	visible, _ := repairOverview(t, f)
	if visible == nil || visible.Evidence != repair.Evidence {
		t.Fatalf("final manifest should remain readable: %+v", visible)
	}
	filtered := f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpEvidence, args)
	requireReply(t, filtered, "")
	for _, binding := range []string{hidden.Task.ChildName, string(hidden.Task.ID), string(hidden.Artifact.RunID),
		string(hidden.Artifact.ProductID), string(hidden.Artifact.Commit), string(hidden.Artifact.Tree)} {
		encoded, err := json.Marshal(binding)
		must(t, err)
		if !bytes.Contains(full.Data, encoded) || bytes.Contains(filtered.Data, encoded) {
			t.Fatalf("manifest filtering failed for upstream binding %q: %s", binding, filtered.Data)
		}
	}
	if !bytes.Contains(filtered.Data, []byte(conflicted.Children[0].Task.ID)) {
		t.Fatalf("visible dependency missing from conflict evidence: %s", filtered.Data)
	}
}

func editableRepairSpec(t *testing.T, raw ports.JSONDocument) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var spec map[string]any
	must(t, decoder.Decode(&spec))
	return spec
}

func admitRepairFixture(t *testing.T, f *gitGraphFixture, spec map[string]any) {
	t.Helper()
	raw, err := contract.Encode(spec)
	must(t, err)
	def, err := f.executor.Codec.NormalizeParent(f.ctx, ports.SpecNormalization{
		Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw},
	})
	must(t, err)
	created, err := f.authority.CreateParent(f.ctx, ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{
		Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "repair-graph", Digest: def.Digest,
	}})
	must(t, err)
	f.parentID = created.Task.ID
}
