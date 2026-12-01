package integrationtests

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestCollaborationDeliveryBrowserReplaysUnconfirmedCreateAfterRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to run the shipped workbench JavaScript")
	}
	f := newIssueWorkbench(t, newLocal(t))
	origin := "https://fixture.invalid"
	login := httptest.NewRequest("POST", origin+"/workbench", strings.NewReader(url.Values{
		"action": {"login"}, "credential": {"fixture-token"},
	}.Encode()))
	login.Header.Set("Origin", origin)
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, login)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("browser sign-in: %d %s", w.Code, w.Body)
	}
	cookie := w.Result().Cookies()[0]
	const script = `
const assert = require("node:assert/strict");
const fs = require("node:fs"), vm = require("node:vm"), readline = require("node:readline");
const lines = readline.createInterface({input: process.stdin})[Symbol.asyncIterator]();
const source = fs.readFileSync("../transport/http/workbench.js", "utf8").replace(/\nrun\(locationScreen\);\s*$/, "");
const storage = new Map();
const doc = {querySelector: () => ({dataset: {write: "true", principal: "fixture"}, addEventListener(){}})};
function page(principal = "fixture") {
  const context = {document: doc, window: {addEventListener(){}}, crypto, TextEncoder,
    sessionStorage: {getItem: k => storage.get(k), setItem: (k,v) => storage.set(k,v), removeItem: k => storage.delete(k)},
    fetch: async (path, request) => {
      console.log(JSON.stringify({path, ...request}));
      const {value} = await lines.next();
      const result = JSON.parse(value);
      if (result.lost) throw new Error("response lost");
      return {status: result.status, headers: new Headers({"content-type": "application/json"}), json: async () => result.body};
    }};
  context.document = {...doc, querySelector: () => ({...doc.querySelector(), dataset: {write:"true", principal}})};
  return vm.runInNewContext(source + "\n({request, pendingRequest})", context);
}
(async () => {
  const path = "/projects/" + process.argv[1] + "/issues";
  const body = {title:"One request", objective:"Fixture output"};
  const first = page();
  await assert.rejects(first.request(path, {method:"POST", body, requestID:"first-id"}), /response lost/);
  const refreshed = page();
  const other = await page("other-principal").pendingRequest("POST", path, JSON.stringify(body), "other-id", false);
  assert.equal(other.id, "other-id");
  const changed = await refreshed.pendingRequest("POST", path, JSON.stringify({...body, objective:"changed"}), "changed-id", false);
  assert.equal(changed.id, "changed-id");
  const otherProject = await refreshed.pendingRequest("POST", path + "-other", JSON.stringify(body), "other-project-id", false);
  assert.equal(otherProject.id, "other-project-id");
  const retry = await refreshed.request(path, {method:"POST", body, requestID:"after-refresh"});
  assert.equal(retry.title, body.title);
  const created = await refreshed.request(path, {method:"POST", body, requestID:"independent-id", fresh:true});
  assert.notEqual(created.id, retry.id);
  lines.return();
})().catch(err => { console.error(err); process.exitCode = 1; lines.return(); });
`
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "-e", script, string(f.project.ID))
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	defer cmd.Process.Kill()
	scanner := bufio.NewScanner(out)
	keys := []string{"first-id", "first-id", "independent-id"}
	var issueIDs []ports.IssueID
	for i, key := range keys {
		if !scanner.Scan() {
			in.Close()
			_ = cmd.Wait()
			t.Fatalf("browser request %d missing: %s", i, &diagnostics)
		}
		message := decode[struct {
			Path, Method, Body string
			Headers            map[string]string
		}](t, scanner.Bytes())
		if message.Headers["Idempotency-Key"] != key {
			t.Fatalf("browser request %d used %q", i, message.Headers["Idempotency-Key"])
		}
		req := httptest.NewRequest(message.Method, origin+message.Path, strings.NewReader(message.Body))
		for name, value := range message.Headers {
			req.Header.Set(name, value)
		}
		req.Header.Set("Origin", origin)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		result := decode[envelope.Result](t, rec.Body.Bytes())
		requireReply(t, result, "")
		issueIDs = append(issueIDs, decode[ports.Issue](t, result.Data).ID)
		_, err = fmt.Fprintf(in, "{\"lost\":%t,\"status\":%d,\"body\":%s}\n", i == 0, rec.Code, strings.TrimSpace(rec.Body.String()))
		must(t, err)
	}
	must(t, in.Close())
	if err := cmd.Wait(); err != nil {
		t.Fatalf("workbench JavaScript: %v %s", err, &diagnostics)
	}
	if issueIDs[0] != issueIDs[1] || issueIDs[1] == issueIDs[2] {
		t.Fatalf("incorrect stored issue IDs: %+v", issueIDs)
	}
	issues := f.call(t, "GET", "/api/v1/issues?project_id="+string(f.project.ID), "", nil)
	requireReply(t, issues, "")
	if got := decode[ports.ProjectPage[ports.Issue]](t, issues.Data); len(got.Items) != 2 {
		t.Fatalf("expected exactly two stored issues: %+v", got.Items)
	}
}
