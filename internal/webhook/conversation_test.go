package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const otherTaskID = "task-ffeeddccbbaa99887766554433221100"

func conversationSettings(t *testing.T) settings {
	t.Helper()
	r := fixtureRoute(t, fixtureSpec)
	return settings{feishu: fixtureFeishu(), feishuSecret: "fake", routes: map[string]route{"oc_example": r, "oc_other": r}}
}

func sendConversation(t *testing.T, h http.Handler, id, chat, parent, root, text string) {
	t.Helper()
	plain := strings.NewReplacer("om_example", id, "oc_example", chat, `"message_type":`,
		fmt.Sprintf(`"parent_id":%q,"root_id":%q,"message_type":`, parent, root)).Replace(fixtureEvent(t, "event-"+id, text))
	if got := sendFixture(h, encryptFixture(t, plain), true); got.Code != 200 {
		t.Fatalf("callback %s returned %d", id, got.Code)
	}
}

func stepFixture(t *testing.T, step func(context.Context) (bool, error)) bool {
	t.Helper()
	worked, err := step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return worked
}

func TestConversationReceiptRacesAndScopedOperations(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	cfg := conversationSettings(t)
	var requests []string
	var inputKeys []string
	ato := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+fixtureBearer {
			t.Error("missing ATO bearer")
		}
		id := strings.Split(strings.TrimPrefix(r.URL.Path, submitPath+"/"), "/")[0]
		if r.Method == http.MethodGet {
			state := "running"
			if id == otherTaskID {
				state = "completed"
			}
			writeJSON(w, envelope.OK(map[string]any{"task_id": id, "repo": "demo", "status": state, "private": "never echo"}))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != submitPath+"/"+fixtureTaskID+"/inputs" {
			t.Errorf("unexpected mutation to %s", r.URL.Path)
			return
		}
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["text"] != "补充内容\n第二行" {
			t.Error("input did not preserve plain bounded text")
		}
		inputKeys = append(inputKeys, r.Header.Get("Idempotency-Key"))
		writeJSON(w, envelope.OK(ports.InputRecord{TaskID: fixtureTaskID, Revision: 7}))
	})
	endpoint := "http://127.0.0.1:8765" + submitPath
	db := openFixtureStore(t, dir, endpoint)
	h := newIngress(db, cfg)
	now := time.Now().Add(time.Minute)
	send := func(id, chat, parent, root, text string) {
		t.Helper()
		sendConversation(t, h, id, chat, parent, root, text)
	}
	send("om_original", "oc_example", "", "", "/ato run one")
	send("om_early", "oc_example", "om_original", "om_original", "状态")
	send("om_chatter", "oc_example", "om_unrelated", "om_unrelated", "ordinary group reply")
	controls := &conversationWorker{store: db, cfg: cfg, ato: newSubmitter(endpoint, fixtureBearer), now: func() time.Time { return now }}
	controls.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		ato.ServeHTTP(w, r)
		return w.Result(), nil
	})
	if !stepFixture(t, controls.step) || len(requests) != 0 || len(statusFixture(t, dir)) != 2 {
		t.Fatal("early status should wait for the source, and unrelated chat should stay outside the queue")
	}
	send("om_other_task", "oc_example", "", "", "/ato run two")
	submit := worker{db, func(_ context.Context, j job) outcome {
		id := fixtureTaskID
		if strings.Contains(string(j.request), `two`) {
			id = otherTaskID
		}
		return outcome{state: submitted, taskID: id}
	}, func() time.Time { return now }}
	if !stepFixture(t, submit.step) || !stepFixture(t, submit.step) {
		t.Fatal("both tasks must settle")
	}
	var replies = map[string]string{}
	controls.send = func(_ context.Context, r replyIntent) (string, string) {
		var state string
		if err := controls.store.db.QueryRowContext(ctx, "SELECT reply_state FROM jobs WHERE key=?", r.key).Scan(&state); err != nil || state != inFlight {
			t.Fatalf("send lacks a durable reservation: %q, %v", state, err)
		}
		replies[r.id] = r.text
		id := r.id + "_receipt"
		if r.id == "om_original" {
			// A client can reply before the Feishu HTTP response supplies the ID.
			send("om_during_send", "oc_example", id, "om_original", "补充内容\n第二行")
		}
		return id, "sent"
	}
	// Simulate restart after submission settlement and before sending either receipt.
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, endpoint)
	h = newIngress(db, cfg)
	controls.store = db
	now = now.Add(2 * time.Second)
	for range 6 {
		stepFixture(t, controls.step)
	}
	send("om_during_send", "oc_example", "om_original_receipt", "om_original", "补充内容\n第二行")
	send("om_cross_chat", "oc_other", "", "", "状态 "+fixtureTaskID)
	send("om_conflicting", "oc_example", "om_original", "om_original", "补充 "+otherTaskID+" 范围错误")
	send("om_terminal", "oc_example", "", "", "补充 "+otherTaskID+" 已完成")
	send("om_other_status", "oc_example", "om_other_task_receipt", "om_other_task", "状态")
	send("om_unresolved", "oc_example", "om_unrelated", "om_unrelated", "/ato run must not submit")
	for range 10 {
		stepFixture(t, controls.step)
	}
	if len(requests) != 5 || len(inputKeys) != 1 || !contract.ValidRequestKey(inputKeys[0]) || !strings.HasPrefix(inputKeys[0], webhookKeyPrefix) {
		t.Fatalf("unexpected downstream calls: %v, input keys %v", requests, inputKeys)
	}
	for id, want := range map[string]string{
		"om_original": fixtureTaskID, "om_other_task": otherTaskID, "om_early": "running",
		"om_during_send": "修订 7。执行端是否收到尚未确认", "om_cross_chat": conversationHelp,
		"om_conflicting": conversationHelp, "om_terminal": "completed，未保存", "om_other_status": "completed",
	} {
		if !strings.Contains(replies[id], want) || strings.Contains(replies[id], "never echo") {
			t.Errorf("reply to %s = %q, expected %q", id, replies[id], want)
		}
	}
	// Restart after the first controls and their replies have been recorded.
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, endpoint)
	h = newIngress(db, cfg)
	controls.store = db
	start := len(requests)
	send("om_nested_input", "oc_example", "om_early_receipt", "om_original", "补充内容\n第二行")
	for range 2 {
		stepFixture(t, controls.step)
	}
	send("om_after_input", "oc_example", "om_nested_input", "om_original", "状态")
	send("om_wrong_root", "oc_example", "om_early_receipt", "om_other_task", "额外材料")
	send("om_rejected_parent", "oc_example", "om_conflicting_receipt", "", "状态")
	send("om_foreign_parent", "oc_other", "om_early_receipt", "", "状态")
	send("om_explicit_again", "oc_example", "", "", "状态 "+fixtureTaskID)
	for range 10 {
		stepFixture(t, controls.step)
	}
	if len(requests)-start != 4 || len(inputKeys) != 2 ||
		!strings.Contains(replies["om_nested_input"], "修订 7") ||
		!strings.Contains(replies["om_after_input"], fixtureTaskID) ||
		!strings.Contains(replies["om_explicit_again"], fixtureTaskID) {
		t.Fatalf("lost multi-turn binding: requests=%v replies=%v", requests[start:], replies)
	}
	for _, id := range []string{"om_wrong_root", "om_rejected_parent", "om_foreign_parent"} {
		if replies[id] != conversationHelp {
			t.Errorf("conflicting or unbound reference %s: %q", id, replies[id])
		}
	}
	for _, row := range statusFixture(t, dir) {
		if row.MessageID == "om_during_send" && (row.Key != inputKeys[0] || row.TaskID != fixtureTaskID || row.ReplyState != "sent" || row.Attempts != 1) {
			t.Fatalf("control settlement: %+v", row)
		}
		if row.MessageID == "om_unresolved" || row.MessageID == "om_chatter" {
			t.Fatalf("unrelated reply admitted: %+v", row)
		}
	}

	// Lose the process after ATO returned the input revision. The next worker
	// must post the exact same input to the frozen task using the same key.
	send("om_reserve_input", "oc_example", "", "", "补充 "+fixtureTaskID+" 补充内容\n第二行")
	c, err := db.dueControl(ctx, now)
	if err != nil || c.id != "om_reserve_input" {
		t.Fatalf("find append to interrupt: %+v, %v", c, err)
	}
	beforeCrash := len(inputKeys)
	c.taskID = fixtureTaskID
	if err := db.reserveInput(ctx, c, now); err != nil {
		t.Fatal(err)
	}
	if result := controls.ato.appendInput(ctx, c); result.code != "input_stored" {
		t.Fatalf("fixture did not store input: %+v", result)
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, endpoint)
	controls.store = db
	for range 3 {
		stepFixture(t, controls.step)
	}
	if len(inputKeys) != beforeCrash+2 || inputKeys[beforeCrash] != c.key || inputKeys[beforeCrash+1] != c.key || inputKeys[0] == c.key ||
		!strings.Contains(replies[c.id], "修订 7") {
		t.Fatalf("interrupted input was not reconciled using its exact key: %v, %q", inputKeys, replies[c.id])
	}

	// A command accepted under a previous config must be checked again before
	// the worker calls ATO or sends a reply.
	h = newIngress(db, cfg)
	send("om_before_route_change", "oc_example", "", "", "状态 "+fixtureTaskID)
	controls.cfg.routes = map[string]route{"oc_example": {repo: "other", senders: map[string]bool{"ou_sender": true}}}
	requestCount := len(requests)
	for range 2 {
		stepFixture(t, controls.step)
	}
	if len(requests) != requestCount || replies["om_before_route_change"] != "" {
		t.Fatal("queued command escaped its current repository scope")
	}
}

func TestV1MigrationAndInterruptedReply(t *testing.T) {
	ctx := context.Background()
	endpoint := "http://127.0.0.1:8765" + submitPath
	dir := filepath.Join(t.TempDir(), "state")
	if err := privateDir(dir, true); err != nil {
		t.Fatal(err)
	}
	legacy, err := openDB(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	if _, err := legacy.ExecContext(ctx, schemaV1); err != nil {
		t.Fatal(err)
	}
	destination, err := contract.Digest([]string{"ato-webhook-destination-v1", endpoint, fixtureBearer})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(ctx, "INSERT INTO destination VALUES (1, ?)", destination); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(ctx, `
INSERT INTO jobs (key,fingerprint,provider,tenant,app,message_id,chat_id,sender_id,request,state,next_at,admitted_at,updated_at,task_id)
VALUES ('legacy-key','legacy-fingerprint','feishu','tenant_example','cli_example','om_legacy','oc_example','ou_sender',
        CAST('{"repo":"demo"}' AS BLOB),'submitted',0,0,0,?)`, fixtureTaskID); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	if rows := statusFixture(t, dir); len(rows) != 1 || rows[0].TaskID != fixtureTaskID {
		t.Fatalf("v1 status: %+v", rows)
	}
	db := openFixtureStore(t, dir, endpoint)
	scope := control{message: message{provider: "feishu", tenant: "tenant_example", app: "cli_example", chat: "oc_example"}, repo: "demo"}
	matches, err := db.bindings(ctx, scope, "om_legacy", false)
	if err != nil || len(matches) != 1 || !matches[0].accepted() || matches[0].replyState != "" {
		t.Fatalf("legacy binding: %+v, %v", matches, err)
	}
	cfg := conversationSettings(t)
	sendConversation(t, newIngress(db, cfg), "om_new", "oc_example", "", "", "/ato run new")
	w := worker{db, func(context.Context, job) outcome { return outcome{state: submitted, taskID: otherTaskID} }, time.Now}
	if !stepFixture(t, w.step) {
		t.Fatal("new task unsettled")
	}
	reply, err := db.dueReply(ctx)
	if err != nil || reply.id != "om_new" {
		t.Fatalf("only the new task should get a reply: %+v, %v", reply, err)
	}
	if err := db.reserveReply(ctx, reply); err != nil {
		t.Fatal(err)
	}
	// The process died without observing the outcome of the reserved Feishu send.
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, endpoint)
	if next, err := db.dueReply(ctx); err != nil || next.key != "" {
		t.Fatalf("interrupted or historical reply could resend: %+v, %v", next, err)
	}
	matches, err = db.bindings(ctx, scope, otherTaskID, true)
	if err != nil || len(matches) != 1 || matches[0].replyState != uncertain || !matches[0].accepted() {
		t.Fatalf("explicit fallback lost after unknown delivery: %+v, %v", matches, err)
	}
	for _, changed := range []control{
		{message: message{provider: "other", tenant: scope.tenant, app: scope.app, chat: scope.chat}, repo: scope.repo},
		{message: message{provider: scope.provider, tenant: "foreign", app: scope.app, chat: scope.chat}, repo: scope.repo},
		{message: message{provider: scope.provider, tenant: scope.tenant, app: "cli_other", chat: scope.chat}, repo: scope.repo},
		{message: scope.message, repo: "other"},
	} {
		if matches, err := db.bindings(ctx, changed, otherTaskID, true); err != nil || len(matches) != 0 {
			t.Fatalf("scope leaked: %+v, %v", matches, err)
		}
	}
}

func TestDirectSenderCanUseUnlistedPrivateChat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, "http://127.0.0.1:8765"+submitPath)
	defer db.close()
	cfg := conversationSettings(t)
	cfg.directRoutes = map[string]route{"ou_sender": cfg.routes["oc_example"]}
	cfg.routes["oc_locked"] = route{repo: "demo", senders: map[string]bool{"ou_other": true}}
	h := newIngress(db, cfg)
	send := func(id, chat, sender, chatType string) {
		t.Helper()
		event := strings.NewReplacer("om_example", id, "oc_example", chat, "ou_sender", sender,
			`"chat_type": "group"`, `"chat_type": "`+chatType+`"`).Replace(fixtureEvent(t, id, "/ato run summarize"))
		if got := sendFixture(h, encryptFixture(t, event), true); got.Code != 200 {
			t.Fatalf("callback %s returned %d", id, got.Code)
		}
	}
	send("om_group", "oc_unlisted", "ou_sender", "group")
	send("om_stranger", "oc_unlisted", "ou_other", "p2p")
	send("om_denied", "oc_locked", "ou_sender", "p2p")
	send("om_private", "oc_unlisted", "ou_sender", "p2p")
	if rows := statusFixture(t, dir); len(rows) != 1 {
		t.Fatalf("wanted one allowed direct submission, got %d", len(rows))
	}
	w := worker{db, func(context.Context, job) outcome {
		return outcome{state: submitted, taskID: fixtureTaskID}
	}, time.Now}
	if !stepFixture(t, w.step) {
		t.Fatal("missing direct submission")
	}
	reply, err := db.dueReply(t.Context())
	if err != nil || reply.id != "om_private" || !reply.direct || !cfg.allows(reply.message, reply.repo) {
		t.Fatalf("private reply lost its route: %+v, %v", reply, err)
	}
	delete(cfg.directRoutes, reply.sender)
	if cfg.allows(reply.message, reply.repo) {
		t.Fatal("revoked sender can still receive a reply")
	}
}

func TestPrivateProjectChoiceKeepsOriginalRequest(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, "http://127.0.0.1:8765"+submitPath)
	cfg := conversationSettings(t)
	first := fixtureRoute(t, fixtureSpec)
	secondSpec := strings.ReplaceAll(fixtureSpec, `"demo"`, `"other"`)
	second, err := compileRoute(routeConfig{SenderOpenIDs: []string{"ou_sender"}, Repo: "other", Spec: json.RawMessage(secondSpec)})
	if err != nil {
		t.Fatal(err)
	}
	group := projectGroup{"demo": first, "other": second}
	cfg.groups = map[string]projectGroup{"ou_sender": group}
	h := newIngress(db, cfg)
	send := func(id, parent, text string) {
		t.Helper()
		event := strings.NewReplacer("om_example", id, "oc_example", "oc_private", `"chat_type": "group"`, `"chat_type": "p2p"`, `"message_type":`, fmt.Sprintf(`"parent_id":%q,"message_type":`, parent)).Replace(fixtureEvent(t, id, text))
		if got := sendFixture(h, encryptFixture(t, event), true); got.Code != 200 {
			t.Fatalf("callback: %d", got.Code)
		}
	}
	send("om_first", "", "比较 demo 和 other 的说明")
	if j, err := db.due(ctx, time.Now()); err != nil || j.key != "" {
		t.Fatalf("ambiguous submission dispatched: %v", err)
	}
	prompt, err := db.dueReply(ctx)
	if err != nil || prompt.id != "om_first" || !strings.Contains(prompt.text, "other") {
		t.Fatalf("missing choice: %+v, %v", prompt, err)
	}
	if err := db.reserveReply(ctx, prompt); err != nil {
		t.Fatal(err)
	}
	if err := db.finishReply(ctx, prompt, inFlight, "sent", "om_question"); err != nil {
		t.Fatal(err)
	}
	send("om_select", "om_question", "other")
	send("om_select", "om_question", "other")
	send("om_late", "om_question", "demo")
	j, err := db.due(ctx, time.Now())
	if err != nil || !strings.Contains(string(j.request), "比较 demo 和 other 的说明") {
		t.Fatalf("missing original task: %v", err)
	}
	var body struct{ Repo string }
	if json.Unmarshal(j.request, &body) != nil || body.Repo != "other" {
		t.Fatalf("wrong project: %s", body.Repo)
	}
	if rows := statusFixture(t, dir); len(rows) != 2 {
		t.Fatalf("choice dispatched more than once: %v", rows)
	}
	m := message{provider: "feishu", tenant: cfg.feishu.tenant, app: cfg.feishu.app, sender: "ou_sender", chat: "oc_private", direct: true, parent: "om_select"}
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if repo, err := groupReference(ctx, tx, m); err != nil || repo != "other" {
		t.Fatalf("follow-up repo: %q, %v", repo, err)
	}
	if r, _, ok := group.selectProject("帮我看一下demo的说明"); !ok || r.repo != "demo" {
		t.Fatal("failed to recognize project")
	}
	if _, _, ok := group.selectProject("other-backup"); ok {
		t.Fatal("matched a partial project name")
	}
}

func TestUnlistedGroupChatPlainTextOptIn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, "http://127.0.0.1:8765"+submitPath)
	cfg := conversationSettings(t)
	cfg.feishu.tenant = ""
	cfg.feishu.openPrivate = true
	cfg.openGroup = projectGroup{"demo": fixtureRoute(t, fixtureSpec)}
	h := newIngress(db, cfg)
	send := func(id, parent, sender, text string) {
		t.Helper()
		event := strings.NewReplacer("om_example", id, "oc_example", "oc_unlisted", "ou_sender", sender,
			`"message_type":`, fmt.Sprintf(`"parent_id":%q,"message_type":`, parent)).Replace(fixtureEvent(t, id, text))
		if got := sendFixture(h, encryptFixture(t, event), true); got.Code != 200 {
			t.Fatalf("callback %s: %d", id, got.Code)
		}
	}
	send("om_disabled", "", "ou_one", "/ato run demo check")
	cfg.feishu.openChats = true
	h = newIngress(db, cfg)
	send("om_plain", "", "ou_one", "demo hello")
	send("om_reply", "om_plain", "ou_two", "ordinary reply")
	if rows := statusFixture(t, dir); len(rows) != 0 {
		t.Fatalf("unexpected admissions: %v", rows)
	}
	cfg.feishu.acceptGroupText = true
	h = newIngress(db, cfg)
	send("om_other_reply", "om_plain", "ou_two", "ordinary reply")
	send("om_request", "", "ou_one", "summarize README")
	p, err := db.dueReply(t.Context())
	if err != nil || p.id != "om_request" || p.direct {
		t.Fatalf("missing group prompt: %+v, %v", p, err)
	}
	send("om_wrong", "om_request", "ou_two", "demo")
	send("om_choice", "om_request", "ou_one", "demo")
	j, err := db.due(t.Context(), time.Now())
	if err != nil || j.repo != "demo" || j.message.direct || !strings.Contains(string(j.request), "summarize README") {
		t.Fatalf("missing group submission: %v", err)
	}
	if rows := statusFixture(t, dir); len(rows) != 2 {
		t.Fatalf("unexpected group records: %v", rows)
	}
}

func TestStandaloneStatusFreezesSendersLatestReceipt(t *testing.T) {
	cfg := conversationSettings(t)
	cfg.routes = nil
	cfg.openGroup = projectGroup{"demo": fixtureRoute(t, fixtureSpec)}
	cfg.feishu.openChats = true
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), "http://127.0.0.1:8765"+submitPath)
	h := newIngress(db, cfg)
	send := func(id, sender, text string) {
		t.Helper()
		e := strings.NewReplacer("om_example", id, "ou_sender", sender).Replace(fixtureEvent(t, id, text))
		if got := sendFixture(h, encryptFixture(t, e), true); got.Code != 200 {
			t.Fatalf("%s: %d", id, got.Code)
		}
	}
	send("om_one", "ou_one", "/ato run demo first")
	w := worker{db, func(context.Context, job) outcome { return outcome{state: submitted, taskID: fixtureTaskID} }, time.Now}
	if !stepFixture(t, w.step) {
		t.Fatal("missing submission")
	}
	send("om_two", "ou_two", "/ato run demo second")
	w.submit = func(context.Context, job) outcome { return outcome{state: submitted, taskID: otherTaskID} }
	if !stepFixture(t, w.step) {
		t.Fatal("missing second submission")
	}
	send("om_query", "ou_one", "状态")
	c, err := db.dueControl(t.Context(), time.Now())
	if err != nil || c.id != "om_query" || c.target != fixtureTaskID || c.repo != "demo" || c.kind != statusCommand {
		t.Fatalf("incorrect status binding: %+v, %v", c, err)
	}
}
