package integrationtests

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/vcs"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

type deliveryTransport func(*http.Request) (*http.Response, error)

func (f deliveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type deliveryPreviewSandbox struct{}

func (deliveryPreviewSandbox) Diagnose(context.Context, ports.SandboxRequest) (ports.CapabilityDiagnostic, error) {
	return ports.CapabilityDiagnostic{Available: pointer(true)}, nil
}

func (deliveryPreviewSandbox) Prepare(_ context.Context, req ports.SandboxRequest, cmd ports.ExecRequest) (ports.SandboxedExec, error) {
	if req.Role != ports.ProcessPreview || req.Policy.Mode != ports.SandboxWorkspaceWrite ||
		req.Policy.NetworkAccess == nil || *req.Policy.NetworkAccess || cmd.Directory != req.Worktree {
		return ports.SandboxedExec{}, errors.New("unexpected preview isolation request")
	}
	return ports.SandboxedExec{Exec: cmd}, nil
}

type rollbackPreviewWrite struct{ ports.ProjectRepository }
type failPreviewSettlement struct{ ports.ProjectWriteTx }

func (failPreviewSettlement) SettleRequest(ports.PrincipalID, ports.RequestKey, ports.SHA256, ports.JSONDocument) error {
	return errors.New("fixture lost the node effect settlement")
}

func (r rollbackPreviewWrite) DispatchWrite(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	return r.ProjectRepository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		return fn(failPreviewSettlement{tx})
	})
}

func deliveryGitAndPreview(t *testing.T, f *localFixture, app *application.Projects, projectPath, originalIssuePath string, originalIssue ports.Issue,
	raw ports.JSONDocument, base ports.GitOID, previewDone <-chan error, rest func(string, string, string, any) json.RawMessage,
	call func(string, string, string, any, bool) envelope.Result) {
	t.Helper()
	t.Setenv("ATO_TEST_DELIVERY_WEBHOOK_SECRET", "synthetic-delivery-source-key")
	source, err := webhook.LoadAutomationSource("github-fixture", webhook.AutomationSource{
		Project: originalIssue.Project, Rule: "release", Provider: "github", Repository: "fixture/demo", SecretEnv: "ATO_TEST_DELIVERY_WEBHOOK_SECRET",
	})
	must(t, err)
	ingress := webhook.AutomationIngress{Sources: map[string]webhook.AutomationSource{"github-fixture": source}, Receiver: app}
	app.TriggerSourceCurrent = ingress.Binding
	f.cfg.Repositories = f.queries.Repos
	app.TriggerGrantCurrent = host.ProjectTriggerGrant(f.cfg)
	rules := projectPath + "/trigger-rules"
	rule := ports.TriggerRule{ID: "release", Repository: "demo", Source: "github-fixture", Event: "pull_request.opened", State: "active",
		Action: "create", Template: raw, Title: "Release paperwork", Objective: "Collect the approved interface and prepare delivery"}
	rest("POST", rules, "create-release-rule", map[string]any{"expected_version": 0, "rule": rule})
	if rows := decode[ports.ProjectPage[ports.TriggerRule]](t, rest("GET", rules, "", nil)); len(rows.Items) != 1 || rows.Items[0].Version != 1 {
		t.Fatalf("browser rule list lost current revision: %+v", rows)
	}
	post := func(body string, signed bool) *httptest.ResponseRecorder {
		r := request(f.ctx, "POST", webhook.AutomationPath+"github-fixture", body, "")
		r.Header.Set("X-GitHub-Delivery", "release-event")
		r.Header.Set("X-GitHub-Event", "pull_request")
		if signed {
			mac := hmac.New(sha256.New, []byte(os.Getenv("ATO_TEST_DELIVERY_WEBHOOK_SECRET")))
			mac.Write([]byte(body))
			r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		w := httptest.NewRecorder()
		ingress.ServeHTTP(w, r)
		return w
	}
	const event = `{"action":"opened","repository":{"full_name":"fixture/demo"},"sender":{"login":"fixture"}}`
	if got := post(event, false); got.Code != 401 {
		t.Fatalf("unsigned webhook reached admission: %d %s", got.Code, got.Body)
	}
	initial := post(event, true)
	duplicate := post(event, true)
	if initial.Code != 202 || duplicate.Code != 202 || initial.Body.String() != duplicate.Body.String() {
		t.Fatalf("webhook replay split receipts: %d %s / %d %s", initial.Code, initial.Body, duplicate.Code, duplicate.Body)
	}
	if got := post(strings.Replace(event, `"fixture"}`, `"different"}`, 1), true); got.Code != 409 {
		t.Fatalf("changed body reused a delivery: %d %s", got.Code, got.Body)
	}
	must(t, app.AdvanceTriggers(f.ctx))
	deliveries := decode[[]ports.TriggerReceipt](t, rest("GET", rules+"/release/deliveries", "", nil))
	if len(deliveries) != 1 || deliveries[0].Root == "" || deliveries[0].State != "accepted" {
		t.Fatalf("native trigger did not settle: %+v", deliveries)
	}
	delivery := deliveries[0]
	deliveryIssuePath := "/api/v1/issues/" + string(delivery.Issue)
	if linked := decode[[]ports.IssueTaskLink](t, rest("GET", deliveryIssuePath+"/task-links", "", nil)); len(linked) != 1 || linked[0].Root != delivery.Root {
		t.Fatalf("new issue missing its native task link: %+v", linked)
	}
	if other := decode[ports.Issue](t, rest("GET", originalIssuePath, "", nil)); other.Objective != originalIssue.Objective {
		t.Fatalf("restart lost the independently submitted issue: %+v", other)
	}
	remote, err := vcs.NewClient(vcs.Remote{Provider: "github", APIURL: "https://git.delivery.invalid", Repository: "fixture/demo",
		Alias: "demo", Readers: []ports.PrincipalID{"fixture"}, Writers: []ports.PrincipalID{"fixture"}, AllowedBases: []string{"main"}},
		"fixture-read", "fixture-write")
	must(t, err)
	app.Remotes = map[string]application.LegacyVCS{"github": remote}
	subject := ports.VCSSubject{Project: delivery.Project, Issue: delivery.Issue, Root: delivery.Root, Remote: "github",
		Head: "delivery", Commit: base, Base: "main"}
	writes := 0
	description := ""
	remote.HTTP.Transport = deliveryTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		write := func(v any) { must(t, json.NewEncoder(w).Encode(v)) }
		repo := map[string]string{"full_name": "fixture/demo"}
		pull := map[string]any{"number": 4, "html_url": "https://git.delivery.invalid/fixture/demo/pull/4", "body": description,
			"state": "open", "head": map[string]any{"ref": "delivery", "sha": base, "repo": repo},
			"base": map[string]any{"ref": "main", "repo": repo}}
		switch {
		case r.URL.Path == "/repos/fixture/demo/branches/delivery":
			write(map[string]any{"commit": map[string]any{"sha": base}})
		case r.URL.Path == "/repos/fixture/demo/pulls" && r.Method == "POST":
			var q map[string]string
			must(t, json.NewDecoder(r.Body).Decode(&q))
			if !strings.Contains(q["body"], "<!-- ato-vcs:") || r.Header.Get("Authorization") != "Bearer fixture-write" {
				t.Fatalf("wrong Git write contract: %+v", q)
			}
			writes++
			description = q["body"]
			return nil, errors.New("fixture lost the create response")
		case r.URL.Path == "/repos/fixture/demo/pulls":
			if description != "" && r.URL.Query().Get("page") == "1" {
				write([]any{pull})
			} else {
				write([]any{})
			}
		case r.URL.Path == "/repos/fixture/demo/pulls/4":
			pull["state"], pull["merged_at"], pull["merge_commit_sha"] = "closed", "2026-11-30T12:00:00Z", base
			write(pull)
		case r.URL.Path == "/repos/fixture/demo/commits/"+string(base)+"/statuses":
			if r.URL.Query().Get("page") == "1" {
				write([]any{map[string]string{"context": "CI", "state": "success"}})
			} else {
				write([]any{})
			}
		case r.URL.Path == "/repos/fixture/demo/commits/"+string(base)+"/check-runs":
			write(map[string]any{"total_count": 0, "check_runs": []any{}})
		default:
			t.Fatalf("unexpected synthetic Git request: %s %s", r.Method, r.URL)
		}
		return w.Result(), nil
	})
	writeRequest := map[string]any{"subject": subject, "title": "Publish release delivery"}
	first := decode[ports.VCSReceipt](t, rest("POST", "/api/v1/vcs/pull-requests", "git-create", writeRequest))
	if first.State != "unknown" || writes != 1 {
		t.Fatalf("lost write response was misclassified: %+v", first)
	}
	rec := decode[ports.VCSReceipt](t, rest("POST", "/api/v1/vcs/"+string(first.ID)+"/reconcile", "", nil))
	if rec.Fact == nil || rec.Fact.Number != 4 || writes != 1 {
		t.Fatalf("reconciliation duplicated or lost PR: %+v writes=%d", rec, writes)
	}
	refresh := decode[ports.VCSReceipt](t, rest("POST", "/api/v1/vcs/"+string(rec.ID)+"/refresh", "", nil))
	if refresh.Fact == nil || refresh.Fact.State != "merged" || refresh.Fact.Commit != base || refresh.Fact.CIState != "observed" ||
		len(refresh.Fact.CI) != 1 || refresh.Fact.CI[0].State != "success" {
		t.Fatalf("wrong Git delivery facts: %+v", refresh.Fact)
	}
	gitRows := decode[[]ports.VCSReceipt](t, rest("GET", deliveryIssuePath+"/vcs", "", nil))
	if len(gitRows) != 1 || gitRows[0].Fact.State != "merged" {
		t.Fatalf("workbench did not show merged receipt: %+v", gitRows)
	}

	must(t, os.WriteFile(filepath.Join(f.repo.Root, "interface.txt"), []byte("frozen preview bytes"), 0600))
	resources := projectPath + "/resources"
	resource := decode[ports.ProjectResource](t, rest("POST", resources, "capture-release-preview", map[string]any{
		"repo": "demo", "paths": []string{"interface.txt"}, "nodes": []string{"local"}, "preview": "interface"}))
	envPath := resources + "/" + string(resource.ID) + "/environments/" + string(delivery.Root)
	cleaned := false
	t.Cleanup(func() {
		if cleaned {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		caller := f.cfg.Principals["fixture"]
		identity := auth.NetworkCaller(caller, ports.OriginREST, ports.LocalAuthority)
		target := ports.ResourceTarget{Project: delivery.Project, Resource: resource.ID, Task: ports.TaskTarget{TaskID: delivery.Root}, Node: "local"}
		_, err := app.ResourceEnvironment(auth.WithPrincipal(ctx, caller), identity, "cleanup-delivery-fixture", target, ports.ResourceCleanup)
		if err != nil {
			t.Errorf("preview fixture cleanup: %v", err)
		}
	})
	requireReply(t, call("GET", envPath+"/content?node=local", "", nil, true), ports.ErrNotFound)
	prepared := decode[ports.ResourceEnvironment](t, rest("POST", envPath, "prepare-release-preview", map[string]string{"node": "local", "action": "prepare"}))
	if prepared.State != "ready" {
		t.Fatalf("wrong preview preparation state: %+v", prepared)
	}
	trees, err := os.ReadDir(filepath.Join(f.root, "environments", "worktrees"))
	must(t, err)
	if len(trees) != 1 {
		t.Fatalf("preview did not use one isolated worktree: %+v", trees)
	}
	selected, err := os.ReadFile(filepath.Join(f.root, "environments", "worktrees", trees[0].Name(), "interface.txt"))
	must(t, err)
	if string(selected) != "frozen preview bytes" {
		t.Fatalf("preview checkout did not restore captured selection: %q", selected)
	}
	start := map[string]string{"node": "local", "action": "start"}
	repo := app.Repository
	app.Repository = rollbackPreviewWrite{repo}
	firstStart := call("POST", envPath, "start-release-preview", start, true)
	app.Repository = repo
	requireReply(t, firstStart, ports.ErrRequestUnresolved)
	deadline := time.Now().Add(8 * time.Second)
	for {
		result := call("GET", envPath+"/content?node=local", "", nil, true)
		if result.OK {
			content := decode[ports.PreviewContent](t, result.Data)
			if string(content.Data) != "frozen preview bytes" {
				t.Fatalf("unexpected authorized preview content: %q", content.Data)
			}
			break
		}
		env := decode[ports.ResourceEnvironment](t, rest("GET", envPath+"?node=local", "", nil))
		requireReply(t, result, ports.ErrNotFound)
		if env.State == "failed" || env.State == "recovery_required" || time.Now().After(deadline) {
			t.Fatalf("preview never opened: %+v, environment %+v", result.Error, env)
		}
		time.Sleep(25 * time.Millisecond)
	}
	cleanup := map[string]string{"node": "local", "action": "cleanup"}
	app.Repository = rollbackPreviewWrite{repo}
	firstCleanup := call("POST", envPath, "lost-cleanup-receipt", cleanup, true)
	app.Repository = repo
	requireReply(t, firstCleanup, ports.ErrRequestUnresolved)
	if data := decode[map[string]string](t, firstCleanup.Data); data["state"] != "unknown" {
		t.Fatalf("lost preview response did not expose the retained request: %+v", data)
	}
	select {
	case err := <-previewDone:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("node did not clean the first launch before collaboration rollback")
	}
	rest("POST", envPath, "restart-release-preview", map[string]string{"node": "local", "action": "start"})
	rest("POST", envPath, "lost-cleanup-receipt", cleanup)
	for deadline := time.Now().Add(8 * time.Second); ; {
		result := call("GET", envPath+"/content?node=local", "", nil, true)
		if result.OK {
			break
		}
		requireReply(t, result, ports.ErrNotFound)
		if time.Now().After(deadline) {
			t.Fatal("old cleanup replay stopped the new preview")
		}
		time.Sleep(25 * time.Millisecond)
	}
	_, err = os.Stat(filepath.Join(f.root, "environments", "worktrees", trees[0].Name()))
	must(t, err)
	rest("POST", envPath, "cleanup-release-preview", cleanup)
	replayed := decode[ports.ResourceEnvironment](t, rest("POST", envPath, "start-release-preview", start))
	latest := decode[ports.ResourceEnvironment](t, rest("GET", envPath+"?node=local", "", nil))
	if replayed.State != "starting" || latest.State != "cleaned" {
		t.Fatalf("replayed start changed the cleaned environment: receipt=%+v current=%+v", replayed, latest)
	}
	cleaned = true
	requireReply(t, call("GET", envPath+"/content?node=local", "", nil, true), ports.ErrNotFound)
	select {
	case err := <-previewDone:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("preview supervisor did not exit after cleanup")
	}
	command := decode[ports.ProjectPage[ports.TriggerRule]](t, deliveryCLI(t, f, "trigger-rule-list", map[string]any{"project_id": delivery.Project}).Data)
	if len(command.Items) != 1 || command.Items[0].ID != rule.ID {
		t.Fatalf("CLI returned different trigger rules: %+v", command)
	}
	report := rest("GET", deliveryIssuePath+"/insights", "", nil)
	if !bytes.Contains(report, []byte(`"runs":1`)) || !bytes.Contains(report, []byte(`"input_tokens":null`)) {
		t.Fatalf("missing actual run or unknown usage was inferred: %s", report)
	}

}

func deliveryCLI(t *testing.T, f *localFixture, op string, args map[string]any) envelope.Result {
	t.Helper()
	body, err := json.Marshal(args)
	must(t, err)
	var out, stderr bytes.Buffer
	status := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &out, Err: &stderr}, []string{"project", "call", op, string(body)})
	if status != 0 {
		t.Fatalf("CLI %s: code %d %s %s", op, status, &out, &stderr)
	}
	return decode[envelope.Result](t, out.Bytes())
}

func deliveryMCP(t *testing.T, f *localFixture, h http.Handler, name string, args map[string]any) envelope.Result {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ato_" + name, "arguments": args}})
	must(t, err)
	r := request(f.ctx, "POST", "/mcp", string(raw), "")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	got := decode[struct {
		Result struct{ Content []struct{ Text string } }
	}](t, w.Body.Bytes())
	if w.Code != 200 || len(got.Result.Content) != 1 {
		t.Fatalf("MCP %s: %d %s", name, w.Code, w.Body)
	}
	return decode[envelope.Result](t, []byte(got.Result.Content[0].Text))
}
