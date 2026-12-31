package integrationtests

import (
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

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func panelResponse(verdict ports.ReviewResult, disposition string, ids ...string) ports.ReviewResult {
	for _, id := range ids {
		verdict.Responses = append(verdict.Responses, ports.FindingResponse{FindingID: id, Disposition: disposition, Rationale: "Checked quoted evidence"})
	}
	return verdict
}

func panelGroup(t *testing.T, r *reviewRegression) *ports.ReviewGroup {
	t.Helper()
	group, err := r.store.ReadReviewGroup(r.ctx, taskOne, nil)
	must(t, err)
	if group == nil {
		t.Fatal("panel group is missing")
	}
	return group
}

func TestPanelsPublishedCrossApprovalRecheck(t *testing.T) {
	r := newPanelReviewRegression(t, regressionGroup(true), nil, true, false)
	r.engine.Publication = r.store
	reviews := 0
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		reviews++
		return regressionVerdict("approve")
	}
	first := r.run(t, "completed", "")
	g := panelGroup(t, r)
	if first.HostGit == nil || first.HostGit.State != ports.EffectApplied || first.Product == nil ||
		g.Verdict == nil || g.Verdict.Verdict != "approve" || first.Product.ID != g.Binding.Product {
		t.Fatalf("missing bound publication: %+v, %+v", first.HostGit, g)
	}
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	after := r.run(t, "completed", "")
	receipt := func(p *ports.Product) json.RawMessage {
		return decode[struct {
			Publication json.RawMessage `json:"host_finalization"`
		}](t, p.Document).Publication
	}
	view, _ := panelStatus(t, r)
	if !view.Approved || after.HostGit == nil || after.HostGit.State != ports.EffectApplied || after.Product == nil ||
		after.Product.ID != first.Product.ID || !slices.Equal(receipt(first.Product), receipt(after.Product)) ||
		panelGroup(t, r).ID != g.ID || r.workerCalls != 1 || reviews != 4 {
		t.Fatalf("recheck changed publication or ran providers: workers %d, reviewers %d, panel %+v", r.workerCalls, reviews, view)
	}
}

func TestPanelsCrossPromptCapacity(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(true), nil)
	var phases []ports.ReviewPhase
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		phases = append(phases, req.Binding.Phase)
		var findings []ports.Finding
		for i := range 9 {
			f := regressionFinding(fmt.Sprintf("F%d", i))
			f.Severity, f.Evidence = "major", strings.Repeat("x", 8192)
			findings = append(findings, f)
		}
		return regressionVerdict("approve", findings...)
	}
	r.run(t, "blocked", "REVIEW_PROMPT_TOO_LARGE")
	g := panelGroup(t, r)
	if !slices.Equal(phases, []ports.ReviewPhase{ports.ReviewInitial, ports.ReviewInitial}) || g.Verdict != nil ||
		g.State != "incomplete" || len(g.Members) != 4 || !g.Members[0].Result.OK || !g.Members[1].Result.OK {
		t.Fatalf("oversized response was dispatched or lost initials: %v %+v", phases, g)
	}
}

func TestPanelsCrossNeedsEvidenceAndDisagreement(t *testing.T) {
	for _, test := range []struct {
		name, disposition string
		initial, revised  string
		state             ports.TaskState
		reason            ports.ErrorCode
	}{
		{"repair", "needs_evidence", "request_changes", "approve", "completed", ""},
		{"blocked", "disagree", "blocked", "blocked", "blocked", "REVIEW_BLOCKED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := regressionGroup(true)
			cfg["max_review_rounds"] = 2
			r := newReviewRegression(t, cfg, nil)
			var turns []string
			first := regressionFinding("A-1")
			first.Evidence = "original blocker evidence"
			added := regressionFinding("A-2")
			added.Severity, added.Evidence = "minor", "separate revised finding"
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if r.workerCalls == 2 && (!strings.Contains(req.Prompt, first.Evidence) || !strings.Contains(req.Prompt, added.Evidence)) {
					t.Fatal("repair prompt lost unresolved original or revised finding")
				}
				return worker(req)
			}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				member := *req.Binding.MemberID
				turns = append(turns, fmt.Sprintf("%d/%s/%s", req.Binding.Round, req.Binding.Phase, member))
				if req.Binding.Round == 2 {
					if !strings.Contains(req.Prompt, first.Evidence) || strings.Contains(req.Prompt, added.Evidence) {
						t.Fatal("second round lost original blocker")
					}
					return regressionVerdict("approve")
				}
				if strings.Contains(req.Prompt, "Targeted re-review") {
					t.Fatal("same-round peer response treated as historical rework")
				}
				if req.Binding.Phase == ports.ReviewInitial {
					if member == "first" {
						return regressionVerdict(test.initial, first)
					}
					return regressionVerdict("approve")
				}
				if member == "second" {
					return panelResponse(regressionVerdict("approve"), test.disposition, first.ID)
				}
				if test.revised == "blocked" {
					return regressionVerdict("blocked", first)
				}
				return regressionVerdict("approve", added)
			}
			r.run(t, test.state, test.reason)
			want := []string{"1/initial/first", "1/initial/second", "1/response/first", "1/response/second"}
			if test.name == "repair" {
				want = append(want, "2/initial/first", "2/initial/second", "2/response/first", "2/response/second")
			}
			if !slices.Equal(turns, want) || r.workerCalls != len(want)/4 {
				t.Fatalf("reviews or workers changed: %v %d", turns, r.workerCalls)
			}
			page, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{})
			must(t, err)
			if len(page.Items) != len(want)/4 {
				t.Fatalf("unexpected history: %+v", page)
			}
			type group struct {
				Verdict   string
				ProductID ports.ProductID `json:"product_id"`
			}
			old := decode[group](t, page.Items[0])
			if test.name == "repair" {
				current := decode[group](t, page.Items[1])
				if old.Verdict != "request_changes" || current.Verdict != "approve" || old.ProductID == current.ProductID {
					t.Fatalf("repair reused prior product or group: %+v %+v", old, current)
				}
			} else {
				g := panelGroup(t, r)
				if old.Verdict != "blocked" || g.Verdict == nil || len(g.Verdict.Findings) != 1 ||
					!g.Members[2].Result.OK || !g.Members[3].Result.OK {
					t.Fatalf("disagreement lost the peer's final blocker: %+v", g)
				}
			}
		})
	}
}

func TestPanelsReviewFailureStopAndMutation(t *testing.T) {
	for _, mode := range []string{"TIMEOUT", "INVALID_PROTOCOL", "ACPX_DELIVERY_UNKNOWN", "CLEANUP_BLOCKED", "STOPPED", "MUTATION_VIOLATION", "stop-between"} {
		t.Run(mode, func(t *testing.T) {
			cfg := regressionGroup(false)
			cfg["members"] = append(cfg["members"].([]map[string]any),
				map[string]any{"id": "third", "agent": map[string]any{"kind": "codex"}})
			r := newReviewRegression(t, cfg, nil)
			wanted := 1
			if mode != "stop-between" && mode != "STOPPED" && mode != "MUTATION_VIOLATION" {
				wanted = 2
			}
			calls := 0
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				calls++
				if calls == 1 && wanted == 2 {
					return regressionVerdict("approve")
				}
				switch mode {
				case "stop-between":
					return regressionVerdict("approve")
				case "STOPPED":
					// Give the verification fence a witnessed synthetic child exit.
					child := ports.ProcessIdentity{PID: 812, Birth: "fixture-child"}
					must(t, req.Hooks.Exec.Started(ports.ProcessGroup{Leader: child, PGID: child.PID}))
					r.process.disposition = ports.ProcessAbsent
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
					return regressionVerdict("approve")
				case "MUTATION_VIOLATION":
					must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte("rogue write"), 0600))
					return ports.ReviewResult{OK: true}
				default:
					return ports.ReviewResult{Code: ports.ErrorCode(mode)}
				}
			}
			if mode == "stop-between" {
				r.engine.Verify = savedPanelMember{r.store, func() {
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
				}}
			}
			state, reason := ports.TaskState("blocked"), ports.ErrorCode(mode)
			if mode == "STOPPED" || mode == "stop-between" {
				state, reason = "stopped", ports.ErrStopped
			}
			r.run(t, state, reason)
			g := panelGroup(t, r)
			expectedCalls := wanted
			if mode == "INVALID_PROTOCOL" {
				expectedCalls += 2
			}
			if calls != expectedCalls || g.State != "incomplete" || g.Verdict != nil {
				t.Fatalf("failure did not stop dispatch or suppress verdict: %d %+v", calls, g)
			}
			page, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{GroupID: &g.ID, Section: new(ports.ReviewMembers)})
			must(t, err)
			states := make([]string, 0, len(page.Items))
			for _, item := range page.Items {
				member := decode[struct {
					State   string
					Verdict *string
				}](t, item)
				if member.State != "completed" && member.Verdict != nil {
					t.Fatal("incomplete member published a verdict")
				}
				states = append(states, member.State)
			}
			expected := []string{"error", "not_run", "not_run"}
			if wanted == 2 {
				expected = []string{"completed", "error", "not_run"}
			} else if mode == "stop-between" {
				expected = []string{"completed", "not_run", "not_run"}
			}
			if !slices.Equal(states, expected) {
				t.Fatalf("member states %v, want %v", states, expected)
			}
		})
	}
}

type savedPanelMember struct {
	ports.VerificationTx
	afterSave func()
}

func (v savedPanelMember) SaveReviewMember(ctx context.Context, receipt ports.ReviewReceipt) error {
	if err := v.VerificationTx.SaveReviewMember(ctx, receipt); err != nil {
		return err
	}
	v.afterSave()
	return nil
}

func TestPanelsLargeFeedbackRetainsAllPagedFindings(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(false), nil)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		findings := make([]ports.Finding, 0, 128)
		for i := range 128 {
			f := regressionFinding(fmt.Sprintf("F%d", i))
			f.RequiredFix = fmt.Sprintf("item input%d | app.py#handle | fix input", i) + fixtureCases
			f.Title, f.Evidence = fmt.Sprintf("Issue %d", i), *req.Binding.MemberID+strings.Repeat("x", 1000)
			findings = append(findings, f)
		}
		return regressionVerdict("request_changes", findings...)
	}
	r.run(t, "blocked", "REVIEW_FEEDBACK_TOO_LARGE")
	g := panelGroup(t, r)
	if r.workerCalls != 1 || g.Verdict == nil || len(g.Verdict.Findings) != 256 {
		t.Fatalf("oversize handling lost findings or relaunched worker: %d %+v", r.workerCalls, g.Verdict)
	}
	h := r.handler()
	path := fmt.Sprintf("/api/v1/tasks/%s/reviews?group_id=%d&section=findings&limit=7", taskOne, g.ID)
	found := make(map[string]bool)
	var cursor int64
	for {
		res := replyFrom(t, h, request(r.ctx, http.MethodGet, fmt.Sprintf("%s&cursor=%d", path, cursor), "", ""))
		requireReply(t, res, "")
		page := decode[struct {
			Total int
			Next  *int64 `json:"next_cursor"`
			Items []struct{ ID string }
		}](t, res.Data)
		if page.Total != 256 || len(page.Items) == 0 || len(page.Items) > 7 {
			t.Fatal("bad public review page")
		}
		for _, f := range page.Items {
			if f.ID == "" || found[f.ID] {
				t.Fatalf("invalid or duplicate finding %q", f.ID)
			}
			found[f.ID] = true
		}
		if page.Next == nil {
			break
		}
		if *page.Next <= cursor {
			t.Fatal("cursor failed to advance")
		}
		cursor = *page.Next
	}
	for _, finding := range g.Verdict.Findings {
		if !found[finding.ID] {
			t.Fatalf("missing durable finding %s", finding.ID)
		}
	}
	if len(found) != 256 {
		t.Fatalf("found %d findings", len(found))
	}
}

func TestPanelsBlindExchangeHistoryAndScope(t *testing.T) {
	cfg := regressionGroup(true)
	members := cfg["members"].([]map[string]any)
	members[0]["session_mode"] = "resume_if_supported"
	members[0]["timeout_seconds"] = 37
	cfg["design_docs"] = []string{"README.md"}
	r := newPanelReviewRegression(t, cfg, nil, false, true)
	r.cfg.Principals["outside"] = auth.Principal{Name: "outside", Token: "outside-token", Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
		Repos: map[ports.RepoAlias]bool{"other": true}, Authority: ports.LocalAuthority}
	h := r.handler()
	var calls []ports.ReviewRequest
	firstFact, secondFact := "first blind initial evidence", "second blind initial evidence"
	firstIDs, secondIDs := []string{"M0-1", "M0-2"}, []string{"M1-1"}
	status := func() panelPublicStatus {
		t.Helper()
		reply := replyFrom(t, h, request(r.ctx, "GET", "/api/v1/tasks/"+string(taskOne), "", ""))
		requireReply(t, reply, "")
		return decode[struct {
			Panel panelPublicStatus `json:"review_panel"`
		}](t, reply.Data).Panel
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls = append(calls, req)
		id := *req.Binding.MemberID
		view := status()
		if view.Current == nil || *view.Current != id || view.Phase != req.Binding.Phase ||
			!strings.Contains(req.Prompt, "Frozen design document README.md\n# Demo design") {
			t.Fatalf("missing live scoped panel progress or design evidence: %+v", view)
		}
		if view.Approved {
			t.Fatal("in-flight review became usable approval")
		}
		sid := "fixture-session-" + id
		if req.Binding.Phase == ports.ReviewInitial {
			if req.ResumeSessionID != nil || strings.Contains(req.Prompt, firstFact) || strings.Contains(req.Prompt, secondFact) ||
				view.Initial != len(calls)-1 || view.Responses != 0 {
				t.Fatal("initial review was not blind or counted before saving evidence")
			}
			result := regressionVerdict("approve")
			fact, ids := secondFact, secondIDs
			if id == "first" {
				result.Verdict.Verdict = "blocked"
				fact, ids = firstFact, firstIDs
			}
			for _, findingID := range ids {
				f := regressionFinding(findingID)
				f.Severity, f.Evidence = "major", fact
				result.Verdict.Findings = append(result.Verdict.Findings, f)
			}
			result.SessionID = &sid
			return result
		}
		if view.Initial != 2 || view.Responses != len(calls)-3 || !strings.Contains(req.Prompt, firstFact) ||
			!strings.Contains(req.Prompt, secondFact) || !strings.Contains(req.Prompt, "as reference data") ||
			strings.Contains(req.Prompt, "Mutual reply sentinel") {
			t.Fatalf("response did not use exactly the frozen blind exchange: %+v", view)
		}
		peers := firstIDs
		if id == "first" {
			if req.ResumeSessionID == nil || *req.ResumeSessionID != sid {
				t.Fatal("response did not resume its own initial session")
			}
			peers = secondIDs
		} else {
			if req.ResumeSessionID != nil {
				t.Fatal("fresh member resumed a native session")
			}
			sid = "fresh-response-session-" + id
		}
		f := regressionFinding("R1")
		f.Severity, f.Evidence = "minor", sid
		out := panelResponse(regressionVerdict("approve", f), "agree", peers...)
		out.SessionID = &sid
		for i := range out.Responses {
			out.Responses[i].Rationale = "Mutual reply sentinel at /opt/private/output.txt with bearer fake-token"
		}
		return out
	}
	r.run(t, "completed", "")
	g := panelGroup(t, r)
	view := status()
	if !view.Approved || view.Initial != 2 || view.Responses != 2 || view.ReplyCount != 3 || len(calls) != 4 {
		t.Fatalf("incorrect final panel status: %+v", view)
	}
	dirs := map[string]bool{}
	for _, call := range calls {
		dirs[call.RuntimeDir] = true
	}
	if len(dirs) != 4 {
		t.Fatal("review turns shared a runtime directory")
	}
	path := fmt.Sprintf("/api/v1/tasks/%s/reviews?group_id=%d", taskOne, g.ID)
	read := func(query string) []byte {
		t.Helper()
		reply := replyFrom(t, h, request(r.ctx, "GET", path+"&"+query, "", ""))
		requireReply(t, reply, "")
		for _, secret := range []string{"/opt/private/output.txt", "fake-token", "fixture-session-", "fresh-response-session-"} {
			if strings.Contains(string(reply.Data), secret) {
				t.Fatalf("public history contains %s", secret)
			}
		}
		return reply.Data
	}
	type replies struct {
		Items []struct {
			ID   string `json:"finding_id"`
			Peer string `json:"peer_member_id"`
		}
		Total int
		Next  *int `json:"next_cursor"`
	}
	firstPage := read("section=responses&limit=1")
	first := decode[replies](t, firstPage)
	if first.Total != 3 || first.Next == nil || *first.Next != 1 || len(first.Items) != 1 ||
		first.Items[0].ID != "M1-1" || first.Items[0].Peer != "second" {
		t.Fatalf("wrong first response and peer reference: %s", firstPage)
	}
	filtered := decode[replies](t, read("section=responses&cursor=1&member_id=second&limit=1"))
	if filtered.Total != 2 || filtered.Next != nil || len(filtered.Items) != 1 || filtered.Items[0].ID != "M0-2" {
		t.Fatalf("cursor applied before member selection: %+v", filtered)
	}
	cliView := panelsCLI(t, r, "project", "reviews", string(taskOne), "--group-id", fmt.Sprint(g.ID), "--section", "responses", "--limit", "1")
	requireReply(t, cliView, "")
	if !reflect.DeepEqual(decode[map[string]any](t, cliView.Data), decode[map[string]any](t, firstPage)) {
		t.Fatalf("CLI and REST history differ: %s, %s", cliView.Data, firstPage)
	}
	args := map[string]any{"task_id": taskOne, "group_id": g.ID, "section": "responses", "member_id": "first"}
	reply := reviewMCP(t, r.localFixture, h, "fixture-token", "ato_reviews", args)
	requireReply(t, reply, "")
	if page := decode[replies](t, reply.Data); len(page.Items) != 1 || page.Items[0].ID != "M1-1" {
		t.Fatalf("MCP lost scoped response: %s", reply.Data)
	}
	requireReply(t, reviewMCP(t, r.localFixture, h, "outside-token", "ato_reviews", args), ports.ErrNotFound)
	denied := request(r.ctx, "GET", path+"&section=responses&member_id=first", "", "")
	denied.Header.Set("Authorization", "Bearer outside-token")
	requireReply(t, replyFrom(t, h, denied), ports.ErrNotFound)
	type findings struct {
		Verdict     string
		Assessments map[string]any
		Items       []struct{ ID, Evidence string }
	}
	initial := decode[findings](t, read("section=findings&member_id=first"))
	if initial.Verdict != "blocked" || len(initial.Assessments) != 3 || len(initial.Items) != 2 ||
		initial.Items[0].ID != firstIDs[0] || initial.Items[1].ID != firstIDs[1] {
		t.Fatalf("incorrect initial verdict page: %+v", initial)
	}
	for _, member := range []string{"first", "second"} {
		revised := decode[findings](t, read("section=revised_findings&member_id="+member))
		if revised.Verdict != "approve" || !reflect.DeepEqual(revised.Assessments, initial.Assessments) ||
			len(revised.Items) != 1 || revised.Items[0].Evidence != "[redacted]" {
			t.Fatalf("incorrect revised verdict page: %+v", revised)
		}
	}
	memberPage := decode[struct{ Items []map[string]json.RawMessage }](t, read("section=members"))
	if len(memberPage.Items) != 2 || !reflect.DeepEqual(decode[map[string]any](t, memberPage.Items[0]["revised_assessments"]), initial.Assessments) {
		t.Fatal("member page lost revised assessments")
	}
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	turn := 0
	for _, event := range events {
		if event.Kind != "review_turn_recorded" {
			continue
		}
		if turn >= len(calls) {
			t.Fatal("extra public turn event")
		}
		want := map[string]any{"group_id": float64(g.ID), "round": float64(1), "member_id": *calls[turn].Binding.MemberID,
			"review_phase": string(calls[turn].Binding.Phase)}
		if got := decode[map[string]any](t, event.Detail); !reflect.DeepEqual(got, want) {
			t.Fatalf("incorrect public turn progress event: %v", got)
		}
		turn++
	}
	if turn != 4 {
		t.Fatalf("expected four durable review events, got %d", turn)
	}
}

type panelPublicStatus struct {
	State      string
	Phase      ports.ReviewPhase
	Current    *string `json:"current_member"`
	Initial    int     `json:"initial_completed"`
	Responses  int     `json:"response_completed"`
	ReplyCount int     `json:"response_count"`
	Approved   bool    `json:"approval_usable"`
}
