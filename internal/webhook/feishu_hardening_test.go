package webhook

import (
	"context"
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

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestIngressRejectsOriginBeforeManagementAndCallbacks(t *testing.T) {
	cfg := conversationSettings(t)
	raw := webhooktest.Encrypt(t, webhooktest.Event(t, "origin_test", "@_user_1 fixture instruction"))
	headers := webhooktest.Sign(raw, time.Now())
	h := newIngress(nil, cfg)
	for _, path := range []string{associationPath, feishuPath, telegramPath} {
		for _, origins := range [][]string{{"https://fixture.example.invalid"}, {"null"}, {""}, {"https://fixture.example.invalid", "null"}} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
			req.Header = headers.Clone()
			req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
			req.Header["Origin"] = origins
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s with Origin %q returned %d", path, origins, rec.Code)
			}
		}
	}
	if rec := webhooktest.Send(h, []byte(challengeBody), false); rec.Code != http.StatusOK {
		t.Fatalf("provider challenge without Origin returned %d", rec.Code)
	}
}

func TestFeishuAdminRevokesDepartedOperatorAssociation(t *testing.T) {
	f := webhooktest.NewFollowup(t)
	cfg := followupSettings(t)
	dir := filepath.Join(t.TempDir(), "state")
	h := newIngress(openFixtureStore(t, dir, cfg.endpoint), cfg)
	h.ato.client.Transport = staticTransport(f.RoundTrip)
	webhooktest.SendConversation(t, h, "om_departed", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	row := statusFixture(t, dir)[0]
	grant := postAssociation(t, h, webhooktest.OwnerToken, associationRequest{Action: "grant", RequestID: "departure-grant",
		Conversation: row.Conversation, SourceKey: row.Key, Task: webhooktest.TaskID, Repo: "demo", Query: true}, http.StatusOK)

	current := f.Config.Current()
	current.Principals = maps.Clone(current.Principals)
	delete(current.Principals, "owner")
	const adminToken = "fixture-personal-maintainer"
	admin := auth.Principal{Name: "maintainer", Token: adminToken, Authority: ports.LocalAuthority, Personal: true,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true}}
	current.Principals[admin.Name] = admin
	service := current.Principals["receiver"]
	service.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true}
	current.Principals[service.Name] = service
	f.Config.Swap(current)
	h.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		res, err := f.RoundTrip(r)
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
	for _, token := range []string{webhooktest.OtherToken, webhooktest.OwnerToken, webhooktest.BearerToken} {
		existing := revoke(token, grant.ID)
		missing := revoke(token, strings.Repeat("0", 64))
		if existing.Code != http.StatusNotFound || missing.Code != existing.Code ||
			existing.Body.String() != FollowupDenied+"\n" || missing.Body.String() != existing.Body.String() {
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

type feishuClusterInventory struct{ cluster.ServiceAuthority }

func (feishuClusterInventory) RuntimeInventory(context.Context) (ports.RuntimeReport, error) {
	return ports.RuntimeReport{}, nil
}

func TestFeishuClusterCrossOperatorRevokeRequiresMaintain(t *testing.T) {
	cfg := conversationSettings(t)
	cfg.feishu.acceptGroupText = true
	cfg.endpoint = "http://127.0.0.1:8765" + submitPath
	dir := filepath.Join(t.TempDir(), "state")
	h := newIngress(openFixtureStore(t, dir, cfg.endpoint), cfg)
	webhooktest.SendConversation(t, h, "om_followup", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	row := statusFixture(t, dir)[0]
	grant, err := h.store.saveAssociation(t.Context(), association{
		ID: strings.Repeat("a", 64), Conversation: row.Conversation, SourceKey: row.Key, Task: webhooktest.TaskID,
		Repo: "demo", Operator: "owner", Service: "receiver", Query: true, Created: time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}

	reader := auth.Principal{Name: "reader", Token: webhooktest.OtherToken, Personal: true, Authority: ports.ClusterAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	admin := auth.Principal{Name: "maintainer", Token: "fixture-maintainer", Personal: true, Authority: ports.ClusterAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true}}
	grants := cluster.Grants{Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		reader.Name: {Scopes: reader.Scopes}, admin.Name: {Scopes: admin.Scopes},
	}}
	service := cluster.Service{Auth: grants, Authority: feishuClusterInventory{}}
	controller := &rest.Service{Cluster: true, Ops: catalog.ServerOperations(ports.ClusterAuthority, false),
		Config: auth.Config{Principals: map[ports.PrincipalID]auth.Principal{reader.Name: reader, admin.Name: admin},
			AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, MaxBodyBytes: 1 << 20},
		Gateway: &gateway.Gateway{Backend: gateway.Backend{Authorizer: grants, Queries: service}}}
	f := webhooktest.Followup{Handler: controller.NewHandler()}
	h.ato.client.Transport = staticTransport(f.RoundTrip)

	req := associationRequest{Action: "revoke", ID: grant.ID}
	postAssociation(t, h, reader.Token, req, http.StatusNotFound)
	stored, err := readAssociation(t.Context(), h.store.db, "a.id=?", grant.ID)
	if err != nil || stored.Revoked != 0 {
		t.Fatalf("after read-only revoke: revoked at %d, error %v", stored.Revoked, err)
	}
	if receipt := postAssociation(t, h, admin.Token, req, http.StatusOK); receipt.Revoked == 0 {
		t.Fatal("maintainer did not revoke the association")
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
	if _, err := legacy.ExecContext(ctx, webhookSchema+oldSchema); err != nil {
		t.Fatal(err)
	}
	digest, err := contract.Digest([]string{"ato-webhook-destination-v1", endpoint, webhooktest.BearerToken})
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
		{webhooktest.TaskID, webhooktest.TaskID, "", ports.BoardNoticeAcceptance, "/cluster/workbench"},
		{webhooktest.TaskID, otherTaskID, occurrence, ports.BoardNoticeAcceptance, "/cluster/workbench"},
		{webhooktest.TaskID, otherTaskID, occurrence, ports.BoardNoticeQuestion, "/cluster/workbench/board"},
		{webhooktest.TaskID, otherTaskID, "invalid-occurrence", ports.BoardNoticeAcceptance, ""},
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
	for _, id := range []ports.TaskID{webhooktest.TaskID, otherTaskID} {
		n := ports.BoardNotice{Kind: ports.BoardNoticeAcceptance, ProductID: product,
			ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: &runID}}
		want := url.Values{"root_task_id": {webhooktest.TaskID}, "task_id": {string(id)},
			"product_id": {string(product)}, "run_id": {string(run)}}
		if id != webhooktest.TaskID {
			n.Generation = &generation
			want.Set("generation", "3")
		}
		value := noticeText(ports.NotificationRoute{Root: webhooktest.TaskID}, n, origin)
		if link := value[strings.LastIndex(value, "\n")+1:]; link != origin+"/workbench?"+want.Encode() {
			t.Errorf("unexpected pinned notification link %q", link)
		}
	}
}
