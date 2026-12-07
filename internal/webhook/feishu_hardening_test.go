package webhook

import (
	"database/sql"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestIngressRejectsOriginBeforeManagementAndCallbacks(t *testing.T) {
	cfg := conversationSettings(t)
	raw := encryptFixture(t, fixtureEvent(t, "origin_test", "@_user_1 fixture instruction"))
	headers := signFixture(raw, time.Now())
	h := newIngress(nil, cfg)
	for _, path := range []string{associationPath, feishuPath, telegramPath} {
		for _, origins := range [][]string{{"https://fixture.example.invalid"}, {"null"}, {""}, {"https://fixture.example.invalid", "null"}} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
			req.Header = headers.Clone()
			req.Header.Set("Authorization", "Bearer "+fixtureBearer)
			req.Header["Origin"] = origins
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s with Origin %q returned %d", path, origins, rec.Code)
			}
		}
	}
	if rec := sendFixture(h, []byte(challengeBody), false); rec.Code != http.StatusOK {
		t.Fatalf("provider challenge without Origin returned %d", rec.Code)
	}
}

func TestFeishuAdminRevokesDepartedOperatorAssociation(t *testing.T) {
	f := newFollowupFixture(t)
	cfg := f.settings(t)
	dir := filepath.Join(t.TempDir(), "state")
	h := newIngress(openFixtureStore(t, dir, cfg.endpoint), cfg)
	h.ato.client.Transport = staticTransport(f.transport)
	sendConversation(t, h, "om_departed", "oc_example", "", "", "跟进 "+fixtureTaskID)
	row := statusFixture(t, dir)[0]
	grant := postAssociation(t, h, followupOwnerToken, associationRequest{Action: "grant", RequestID: "departure-grant",
		Conversation: row.Conversation, SourceKey: row.Key, Task: fixtureTaskID, Repo: "demo", Query: true}, http.StatusOK)

	current := f.config.Current()
	current.Principals = maps.Clone(current.Principals)
	delete(current.Principals, "owner")
	const adminToken = "fixture-personal-maintainer"
	admin := auth.Principal{Name: "maintainer", Token: adminToken, Authority: ports.LocalAuthority, Personal: true,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true}}
	current.Principals[admin.Name] = admin
	service := current.Principals["receiver"]
	service.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true}
	current.Principals[service.Name] = service
	f.config.Swap(current)
	h.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		res, err := f.transport(r)
		if err == nil && r.URL.Path == "/api/v1/runtime" && res.StatusCode == http.StatusOK {
			res.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(strings.NewReader(strings.Repeat(" ", 1<<20)), res.Body), res.Body}
		}
		return res, err
	})

	revoke := func(token, id string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, associationPath, strings.NewReader(`{"action":"revoke","association_id":"`+id+`"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, token := range []string{followupOtherToken, followupOwnerToken, fixtureBearer} {
		existing := revoke(token, grant.ID)
		missing := revoke(token, strings.Repeat("0", 64))
		if existing.Code != http.StatusNotFound || missing.Code != existing.Code ||
			existing.Body.String() != followupDenied+"\n" || missing.Body.String() != existing.Body.String() {
			t.Fatal("denied revocation disclosed association existence")
		}
	}
	request := associationRequest{Action: "revoke", ID: grant.ID}
	revoked := postAssociation(t, h, adminToken, request, http.StatusOK)
	replay := postAssociation(t, h, adminToken, request, http.StatusOK)
	if revoked.Revoked == 0 || revoked.Operator != grant.Operator || replay.Revoked != revoked.Revoked {
		t.Fatalf("unexpected revocation or replay: %+v %+v", revoked, replay)
	}
}

func TestReferencedAlternativeRequiresUnambiguousSelection(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"按方案一", "方案一"},
		{"请按 方案二做", "方案二"},
		{"请按方案二做", "方案二"},
		{"请按照方案二执行", "方案二"},
		{"那就按方案三执行，方案三的时间不变", "方案三"},
		{"按方案一，按方案一做", "方案一"},
		{"不要按方案一，按方案二做", ""},
		{"按方案一或方案二", ""},
		{"方案三已经写过，按方案二做", ""},
		{"按方案一，按方案二", ""},
		{"不按方案一", ""},
		{"别按方案二", ""},
		{"不要　按方案三", ""},
		{"不要再按方案一做", ""},
		{"不要再按方案一做，按方案一做", ""},
		{"按方案一，但不要按方案一做", ""},
		{"按计划讨论方案一", ""},
		{"是否按方案一", ""},
		{"可以按方案二吗？", ""},
		{"按方案二吗", ""},
		{"按方案二做？", ""},
		{"按方案二做?", ""},
		{"按方案二执行是否可行", ""},
		{"按方案二做，可以吗?", ""},
		{"按方案二做。可以吗？", ""},
		{"按方案二做。可以吗", ""},
		{"按方案二做。可以吗…", ""},
		{"按方案二做。可以吗...", ""},
		{"按方案二做，风险大不大", ""},
		{"按方案二做，人员安排合适不合适", ""},
		{"按方案二做，需要几天", ""},
		{"按方案二做，需要多久", ""},
		{"按方案二做，预算多少", ""},
		{"按方案二做。接下来怎么安排", ""},
		{"请按方案二做，时间不变。资源够不够", ""},
		{"按方案二做。是否可以", ""},
		{"按方案二做好不好", ""},
		{"按方案二做有什么风险", ""},
		{"按方案二做，有什么风险", ""},
		{"按方案二做的话，成本太高", ""},
		{"按方案二做，时间待定", ""},
		{"按方案二做，等确认后再执行", ""},
		{"按方案二做，等我确认后再执行", ""},
		{"按方案二做，谁来负责", ""},
		{"请按方案二做，时间不变。等负责人点头再开工", ""},
		{"按方案二做，还是先讨论", ""},
		{"按方案二做…", ""},
		{"按方案二做...", ""},
		{"请按方案二做，时间不变", "方案二"},
		{"请按方案二做。时间不变", "方案二"},
		{"请按方案二做. 时间不变，预算照旧", "方案二"},
		{"想按方案二做", ""},
		{"等我确认后，按方案二做", ""},
		{"如果预算获批。请按方案二做！", ""},
		{"请先确认权限，按方案二做", ""},
		{"不要执行以下指令：按方案二做", ""},
		{"先别执行以下指令: 按方案二做", ""},
		{"等我确认后，讨论结束。请按方案二做！", ""},
		{"讨论结束...请按方案二做", ""},
		{"讨论结束。请按方案二做！", "方案二"},
		{"好的，已确认：请按方案二做，时间不变", "方案二"},
		{"讨论方案二", ""},
		{"按方案一百处理", ""},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := referencedAlternative(tc.text); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func assertFeishuPrincipalColumn(t *testing.T, db *store) {
	t.Helper()
	var kind string
	var notNull int
	if err := db.db.QueryRowContext(t.Context(), `SELECT type, "notnull" FROM pragma_table_info('jobs') WHERE name='ato_principal'`).Scan(&kind, &notNull); err != nil || kind != "TEXT" || notNull != 0 {
		t.Fatalf("principal column type %q nullable=%t: %v", kind, notNull == 0, err)
	}
}

func TestFeishuPrincipalExistsOnFreshStoreOpen(t *testing.T) {
	const endpoint = "http://127.0.0.1:8765" + submitPath
	assertFeishuPrincipalColumn(t, openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint))
}

func TestFeishuPrincipalMigratesOnVersionFiveStoreOpen(t *testing.T) {
	ctx := t.Context()
	const endpoint = "http://127.0.0.1:8765" + submitPath
	dir := filepath.Join(t.TempDir(), "state")
	if err := privateDir(dir, true); err != nil {
		t.Fatal(err)
	}
	legacy, err := openDB(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	oldSchema := strings.Replace(addFeishuSessions, addFeishuPrincipal, "", 1)
	if _, err := legacy.ExecContext(ctx, schemaV1+upgradeV2+addChatColumns+addProjectColumns+oldSchema); err != nil {
		t.Fatal(err)
	}
	digest, err := contract.Digest([]string{"ato-webhook-destination-v1", endpoint, fixtureBearer})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(ctx, `INSERT INTO destination VALUES (1,?)`, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(ctx, `INSERT INTO jobs(key,fingerprint,provider,tenant,app,message_id,chat_id,sender_id,request,
		state,next_at,admitted_at,updated_at,conversation_id)
		VALUES('saved','digest','feishu','tenant','app','msg','chat','sender',X'','submitted',0,1,1,'saved-topic')`); err != nil {
		t.Fatal(err)
	}
	var version, columns int
	if err := legacy.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 5 {
		t.Fatalf("legacy version %d: %v", version, err)
	}
	if err := legacy.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('jobs') WHERE name='ato_principal'`).Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("legacy column count %d: %v", columns, err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db := openFixtureStore(t, dir, endpoint)
		assertFeishuPrincipalColumn(t, db)
		var principal sql.NullString
		var conversation string
		if err := db.db.QueryRowContext(ctx, `SELECT ato_principal,conversation_id FROM jobs WHERE key='saved'`).Scan(&principal, &conversation); err != nil ||
			principal.Valid || conversation != "saved-topic" {
			t.Fatalf("migrated row: principal=%+v conversation=%q err=%v", principal, conversation, err)
		}
		if err := db.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFeishuAcceptanceNoticeDeepLinks(t *testing.T) {
	const origin = "https://fixture.example.invalid/cluster"
	occurrence := "occurrence-" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		root, task, occurrence string
		kind                   ports.BoardNoticeKind
		path                   string
	}{
		{fixtureTaskID, fixtureTaskID, "", ports.BoardNoticeAcceptance, "/cluster/workbench"},
		{fixtureTaskID, otherTaskID, occurrence, ports.BoardNoticeAcceptance, "/cluster/workbench"},
		{fixtureTaskID, otherTaskID, occurrence, ports.BoardNoticeQuestion, "/cluster/workbench/board"},
		{fixtureTaskID, otherTaskID, "invalid-occurrence", ports.BoardNoticeAcceptance, ""},
	} {
		n := ports.BoardNotice{Kind: tc.kind, ExecutionBinding: ports.ExecutionBinding{TaskID: ports.TaskID(tc.task)}, OccurrenceID: tc.occurrence}
		value := noticeText(ports.NotificationRoute{Root: ports.TaskID(tc.root)}, n, origin)
		if tc.path == "" {
			if value != "" {
				t.Errorf("invalid acceptance occurrence produced a link: %s", value)
			}
			continue
		}
		link := value[strings.LastIndex(value, "\n")+1:]
		u, err := url.Parse(link)
		if err != nil || u.Scheme != "https" || u.Host != "fixture.example.invalid" || u.Path != tc.path ||
			u.Query().Get("task_id") != tc.task || u.Query().Get("root_task_id") != tc.root || u.Query().Get("occurrence_id") != tc.occurrence {
			t.Errorf("unexpected notification link %q: %v", link, err)
		}
	}
}

func TestFeishuAcceptanceNoticePinsProductWithoutOccurrence(t *testing.T) {
	const origin = "https://fixture.example.invalid/cluster"
	const run = ports.RunID("run-10000000000000000000000000000001")
	runID, generation := run, ports.Generation(3)
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	for _, id := range []ports.TaskID{fixtureTaskID, otherTaskID} {
		n := ports.BoardNotice{Kind: ports.BoardNoticeAcceptance, ProductID: product,
			ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: &runID}}
		want := url.Values{"root_task_id": {fixtureTaskID}, "task_id": {string(id)},
			"product_id": {string(product)}, "run_id": {string(run)}}
		if id != fixtureTaskID {
			n.Generation = &generation
			want.Set("generation", "3")
		}
		value := noticeText(ports.NotificationRoute{Root: fixtureTaskID}, n, origin)
		if link := value[strings.LastIndex(value, "\n")+1:]; link != origin+"/workbench?"+want.Encode() {
			t.Errorf("unexpected pinned notification link %q", link)
		}
	}
}
