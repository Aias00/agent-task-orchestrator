package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestTargetedRepairFromCurrentFinalCheck(t *testing.T) {
	for _, mode := range []string{"confirmed", "new-material", "changed-worktree"} {
		t.Run(mode, func(t *testing.T) {
			g := newGitGraph(t, 1, "grep -Fxq repaired alpha.txt", graphChild{name: "alpha", covers: true}, graphChild{name: "docs"})
			access := setupFinalRepair(g)
			g.tick(t)
			executeRepairRun(t, g, 0, "alpha")
			g.tick(t)
			executeRepairRun(t, g, 1, "docs")
			g.tick(t)
			executeRepairRun(t, g, 2, contract.FinalChild)
			rejected := g.tick(t)
			guidance, _ := repairOverview(t, g)
			if guidance == nil || len(guidance.Failures) != 1 || guidance.Kind != "checks_failed" {
				t.Fatalf("guidance: %+v", guidance)
			}
			f := newIssueWorkbench(t, g.localFixture)
			engine := g.engine.WithRepairEvidence(g.queries, access)
			native := application.NativeProjectTasks{Backend: f.app, Authorizer: access, Queries: f.queries, Commands: f.app}
			f.projects.TeamTasks = application.NativeTeamTasks{NativeProjectTasks: native, Queries: f.queries, Parents: g.authority, Repair: engine.GraphRepairLocal}
			created := f.call(t, "POST", "/api/v1/issues", "targeted-issue", map[string]any{
				"project_id": f.project.ID, "title": "Targeted repair", "objective": "Only replace alpha",
			})
			requireReply(t, created, "")
			issue := decode[ports.Issue](t, created.Data)
			must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
				return tx.PutLink(ports.IssueTaskLink{Issue: issue.ID, Control: f.projects.Repository.Control(), Root: g.parentID, Owner: "fixture", Actor: "fixture", Purpose: "fix final check", Primary: true})
			}))
			path := "/api/v1/issues/" + string(issue.ID) + "/workflow"
			call := func(method, suffix, key string, body any) envelope.Result {
				return f.call(t, method, path+suffix, key, body)
			}
			if mode == "confirmed" {
				call = repairBoardSession(t, f, issue.ID)
				requireReply(t, call("POST", "", "no-handoff", map[string]any{"action": "handoff"}), ports.ErrUsage)
			}
			alpha, docs := rejected.Children[0], rejected.Children[1]
			target := ports.TeamTaskTarget{TaskID: g.parentID, ChildTaskID: &alpha.Task.ID}
			factsReply := call("POST", "/evidence", "", map[string]any{"target": target})
			requireReply(t, factsReply, "")
			facts := decode[ports.TeamTaskFacts](t, factsReply.Data)
			failure := guidance.Failures[0]
			source := &ports.FinalRepairSource{FinalRun: guidance.RunID, FinalGeneration: &guidance.Generation, ParentCriterion: failure.Criterion, ReceiptID: failure.ReceiptID}
			repair := ports.GraphRepair{Target: target, Expected: facts.GraphRevision, Epoch: facts.Epoch, Generation: facts.Generation, Run: facts.Run, Product: facts.Product, Criterion: "check", Final: source}
			props := map[string]any{"action": "propose_repair", "expected_revision": issue.Revision, "reason": "Repair the alpha output", "repair": repair}
			if mode == "confirmed" {
				// A board session may neither originate an ordinary graph action
				// nor approve or cancel one that was opened from another surface.
				plain := repair
				plain.Final = nil
				body := map[string]any{"action": "propose_repair", "expected_revision": issue.Revision, "reason": "Unrelated proposal", "repair": plain}
				requireReply(t, call("POST", "", "board-ordinary", body), ports.ErrUsage)
				pending := f.call(t, "POST", path, "ordinary", body)
				requireReply(t, pending, "")
				ordinary := decode[ports.IssueWorkflow](t, pending.Data)
				requireReply(t, call("GET", "", "", nil), ports.ErrNotFound)
				requireReply(t, call("POST", "", "approve-ordinary", map[string]any{
					"action": "apply_repair", "expected_revision": issue.Revision + 1, "impact_sha256": ordinary.Repair.Preview.Impact, "reason": "Unrelated approval",
				}), ports.ErrStaleRequest)
				cancel := map[string]any{"action": "cancel_repair", "expected_revision": issue.Revision + 1, "reason": "Withdraw ordinary proposal"}
				requireReply(t, call("POST", "", "cancel-ordinary", cancel), ports.ErrStaleRequest)
				requireReply(t, f.call(t, "POST", path, "withdraw", cancel), "")
				issue.Revision += 2
				props["expected_revision"] = issue.Revision
			}
			source.ReceiptID = "unknown-receipt"
			requireReply(t, f.call(t, "POST", path, "fake-failure", props), ports.ErrInvalidEvidence)
			source.ReceiptID = failure.ReceiptID
			proposal := call("POST", "", "propose-targeted", props)
			requireReply(t, proposal, "")
			flow := decode[ports.IssueWorkflow](t, proposal.Data)
			preview := flow.Repair.Preview
			if !slices.Equal(preview.Invalidated, []string{"alpha", contract.FinalChild}) || len(preview.Retained) != 1 || preview.Retained[0].Task != docs.Task.ID ||
				len(preview.Affected) != 2 || preview.Affected[1].Manifest != rejected.Final.Manifest.Digest || !contract.ValidSHA(preview.Impact) {
				t.Fatalf("preview: %+v", preview)
			}
			confirm := map[string]any{"action": "apply_repair", "reason": "Confirmed alpha and final only", "expected_revision": issue.Revision + 1}
			requireReply(t, f.call(t, "POST", path, "missing-preview", confirm), ports.ErrStaleRequest)
			confirm["impact_sha256"] = strings.Repeat("a", 64)
			requireReply(t, f.call(t, "POST", path, "wrong-preview", confirm), ports.ErrStaleRequest)
			before, err := g.authority.Parent(g.ctx, g.parentID)
			must(t, err)
			if !bytes.Equal(rejected.Document, before.Document) || len(g.launched) != 3 {
				t.Fatal("approval without matching preview mutated parent")
			}
			confirm["impact_sha256"] = preview.Impact
			if mode == "confirmed" {
				readLink := func() *ports.IssueRepairLink {
					t.Helper()
					r := f.call(t, "GET", "/api/v1/tasks/"+string(g.parentID)+"/delivery-facts", "", nil)
					requireReply(t, r, "")
					return decode[ports.TaskDeliveryFacts](t, r.Data).Repair
				}
				if link := readLink(); link == nil || link.Issue != issue.ID || link.Revision != issue.Revision+1 || !link.Pending || !link.Owner || !link.Cancel {
					t.Fatalf("missing or incorrect workflow link: %+v", link)
				}
				current := call("GET", "", "", nil)
				requireReply(t, current, "")
				if got := decode[ports.IssueWorkflow](t, current.Data); got.Repair == nil || got.Repair.Preview.Impact != preview.Impact {
					t.Fatal("workflow read lost its preview")
				}
				checkBoardRepairWire(t, f, g.parentID, factsReply, current)
				access.hidden = docs.Task.ID
				if readLink() != nil {
					t.Fatal("delivery facts exposed a proposal after revocation")
				}
				checkHidden := func(method, suffix, key string, body any) {
					t.Helper()
					r := f.call(t, method, "/api/v1/issues/"+string(issue.ID)+suffix, key, body)
					requireReply(t, r, "")
					for _, secret := range []string{string(preview.Impact), string(docs.Task.ID), string(failure.ReceiptID), "Repair the alpha output"} {
						if bytes.Contains(r.Data, []byte(secret)) {
							t.Fatalf("%s leaked repair data after revocation: %q", suffix, secret)
						}
					}
				}
				checkHidden("GET", "/workflow", "", nil)
				checkHidden("GET", "/timeline", "", nil)
				checkHidden("POST", "/workflow", "propose-targeted", props)
				principal := f.cfg.Principals["fixture"]
				inbox, pending, err := f.projects.IssueRepairForInbox(auth.WithPrincipal(f.ctx, principal),
					auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority), issue.ID)
				must(t, err)
				if !pending || inbox != nil {
					t.Fatal("inbox exposed a hidden retained member")
				}
				requireReply(t, f.call(t, "POST", path, "hidden-branch", confirm), ports.ErrForbidden)
				access.hidden = ""
				access.deny = map[ports.Operation]bool{ports.OpEvidence: true}
				checkHidden("GET", "/workflow", "", nil)
				requireReply(t, f.call(t, "POST", path, "hidden-evidence", confirm), ports.ErrForbidden)
				access.deny = map[ports.Operation]bool{ports.OpInputList: true}
				checkHidden("GET", "/workflow", "", nil)
				requireReply(t, f.call(t, "POST", path, "hidden-inputs", confirm), ports.ErrForbidden)
				access.deny = map[ports.Operation]bool{ports.OpResume: true}
				requireReply(t, f.call(t, "POST", path, "no-control", confirm), ports.ErrForbidden)
				access.deny = nil
			}
			switch mode {
			case "new-material":
				key := ports.RequestKey("updated-material")
				_, err := g.authority.AppendParentInput(g.ctx, rejected.Task, ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpInputAdd, Key: key},
					ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: g.parentID}, Key: &key}, Text: "new decision"})
				must(t, err)
			case "changed-worktree":
				must(t, os.WriteFile(filepath.Join(g.launched[2].Worktree.Path, "alpha.txt"), []byte("later change"), 0600))
			}
			reply := call("POST", "", "confirm-targeted", confirm)
			if mode != "confirmed" {
				requireReply(t, reply, ports.ErrStaleRequest)
				row, err := g.authority.Parent(g.ctx, g.parentID)
				must(t, err)
				if len(row.Graph) != 0 || len(g.launched) != 3 || row.Children[0].Generation != alpha.Generation {
					t.Fatal("stale confirmation launched work")
				}
				visible := f.call(t, "GET", path, "", nil)
				requireReply(t, visible, "")
				if !decode[ports.IssueWorkflow](t, visible.Data).Repair.Cancelled {
					t.Fatal("stale proposal remains approved")
				}
				return
			}
			requireReply(t, reply, "")
			again := f.call(t, "POST", path, "confirm-targeted", confirm)
			requireReply(t, again, "")
			settled := decode[ports.IssueWorkflow](t, again.Data)
			if settled.Repair.Receipt == nil || settled.Repair.Receipt.Impact != preview.Impact || settled.Repair.Receipt.InputRevision != 1 {
				t.Fatalf("receipt: %+v", settled.Repair)
			}
			row, err := g.authority.Parent(g.ctx, g.parentID)
			must(t, err)
			if len(row.Graph) != 1 || len(g.launched) != 3 || row.Children[0].Generation != alpha.Generation+1 || row.Final.Generation != rejected.Final.Generation+1 ||
				row.Children[1].Artifact.ProductID != docs.Artifact.ProductID || !record.Equal(row.Children[1].RunID, docs.RunID) {
				t.Fatal("wrong actual repair scope")
			}
			g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
				if req.Dispatch.Run.Task.ChildName != "alpha" || !strings.Contains(req.Prompt, failure.ReceiptID) || !strings.Contains(req.Prompt, "Repair the alpha output") {
					t.Fatal("repair worker lacks confirmed feedback")
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}, os.WriteFile(filepath.Join(req.Worktree, "alpha.txt"), []byte("repaired\n"), 0600)
			})
			g.tick(t)
			executeRepairRun(t, g, 3, "alpha")
			replaced := g.tick(t)
			if len(g.launched) != 5 {
				t.Fatalf("repair stalled: %s alpha=%s docs=%s final=%s", replaced.Status, replaced.Children[0].State, replaced.Children[1].State, replaced.Final.State)
			}
			executeRepairRun(t, g, 4, contract.FinalChild)
			completed := g.tick(t)
			if completed.Final.State != "passed" || len(g.launched) != 5 || completed.Children[1].Artifact.ProductID != docs.Artifact.ProductID {
				t.Fatalf("post-repair verification: %s", completed.Final.State)
			}
		})
	}
}

func repairBoardSession(t *testing.T, f workbenchFixture, id ports.IssueID) func(string, string, string, any) envelope.Result {
	t.Helper()
	const origin = "https://fixture.invalid"
	path := "/workbench/api/v1/board/issues/" + string(id) + "/workflow"
	f.cfg.ExecutionBoardEnabled = true
	f.cfg.ExecutionBoardActions = false
	disabled := f.localFixture.handler()
	req := request(f.ctx, "GET", path, "", "")
	req.Header.Del("Authorization")
	req.Header.Set("Origin", origin)
	req.AddCookie(loginWorkbenchSession(t, disabled, origin, "fixture-token"))
	requireReply(t, replyFrom(t, disabled, req), ports.ErrForbidden)
	f.cfg.ExecutionBoardActions = true
	active := f.localFixture.handler()
	cookie := loginWorkbenchSession(t, active, origin, "fixture-token")
	return func(method, suffix, key string, body any) envelope.Result {
		t.Helper()
		var payload []byte
		if body != nil {
			var err error
			payload, err = json.Marshal(body)
			must(t, err)
		}
		req := request(f.ctx, method, path+suffix, string(payload), key)
		req.Header.Del("Authorization")
		req.Header.Set("Origin", origin)
		req.AddCookie(cookie)
		return replyFrom(t, active, req)
	}
}

// Keep browser fixtures honest by checking the actual task and workflow JSON
// against the client used to enable the confirmation button.
func checkBoardRepairWire(t *testing.T, f workbenchFixture, id ports.TaskID, facts, workflow envelope.Result) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Log("Node unavailable, skipping client projection only")
		return
	}
	path := "/api/v1/tasks/" + string(id)
	status := f.call(t, "GET", path, "", nil)
	overview := f.call(t, "GET", path+"?overview=true", "", nil)
	requireReply(t, status, "")
	requireReply(t, overview, "")
	doc, err := json.Marshal([]json.RawMessage{overview.Data, status.Data, facts.Data, workflow.Data})
	must(t, err)
	cmd := exec.CommandContext(t.Context(), node, "--experimental-strip-types", "--input-type=module", "-e", `
		import assert from 'node:assert/strict';
		import { readFileSync } from 'node:fs';
		import { parentEvidence } from './src/model/parent-delivery.ts';
		import { makeRepairRequest, matchesRepair, repairSources } from './src/data/targeted-repair.ts';
		const [overview, status, facts, { repair }] = JSON.parse(readFileSync(0, 'utf8'));
		const ctx = parentEvidence(overview, status, { task_id: overview.task_id, root_task_id: overview.task_id });
		const [source] = repairSources(ctx);
		const request = makeRepairRequest(ctx, facts.target.child_task_id, source, facts);
		assert.deepEqual(request.final, repair.request.final);
		assert.equal(matchesRepair(ctx, repair), true);
	`)
	cmd.Dir = filepath.Join("..", "..", "..", "web", "workbench")
	cmd.Stdin = bytes.NewReader(doc)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("workbench rejected a current repair: %v\n%s", err, out)
	}
}
