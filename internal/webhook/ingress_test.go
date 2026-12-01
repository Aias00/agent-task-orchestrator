package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const fixtureSpec = `{
  "schema_version": 1, "repo": "demo", "base_ref": "0000000000000000000000000000000000000001",
  "worker_contract": {
    "objective": "Analyze the request", "scope": "Read README.md",
    "authorization": "Read only", "sandbox": "read-only",
    "acceptance": [{"id": "check", "kind": "command", "description": "Read README", "checks": [["cat","README.md"]]}]
  }
}`

const fixtureBearer = "local-webhook-fixture-token"

func fixtureRoute(t *testing.T, spec string) route {
	t.Helper()
	r, err := compileRoute(routeConfig{SenderOpenIDs: []string{"ou_sender"}, Repo: "demo", Spec: json.RawMessage(spec)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func openFixtureStore(t *testing.T, dir, endpoint string) *store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	db, err := openStore(ctx, dir, endpoint, fixtureBearer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.close() })
	return db
}

func statusFixture(t *testing.T, dir string) []Status {
	t.Helper()
	rows, err := ReadStatus(context.Background(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func sendFixture(handler http.Handler, raw []byte, signed bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feishu", bytes.NewReader(raw))
	if signed {
		req.Header = signFixture(raw, time.Now())
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestIngressDurableAdmissionConcurrentRedeliveryAndRestart(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	cfg := settings{feishu: fixtureFeishu(), routes: map[string]route{"oc_example": fixtureRoute(t, fixtureSpec)}}
	db := openFixtureStore(t, dir, endpoint)
	h := newIngress(db, cfg)

	got := sendFixture(h, []byte(challengeBody), false)
	if got.Code != 200 || strings.TrimSpace(got.Body.String()) != `{"challenge":"demo\"value"}` || len(statusFixture(t, dir)) != 0 {
		t.Fatalf("challenge response or state incorrect: %d %q", got.Code, got.Body)
	}
	for _, unwanted := range []string{
		"ordinary group conversation",
		"@ATO here's a chat message",
	} {
		if got := sendFixture(h, encryptFixture(t, fixtureEvent(t, "ignored", unwanted)), true); got.Code != 200 {
			t.Fatalf("ignore returned %d", got.Code)
		}
	}
	for _, remap := range [][2]string{{"oc_example", "oc_other"}, {"ou_sender", "ou_other"}} {
		event := strings.ReplaceAll(fixtureEvent(t, "ignored", "/ato run check"), remap[0], remap[1])
		if got := sendFixture(h, encryptFixture(t, event), true); got.Code != 200 {
			t.Fatalf("policy ignore returned %d", got.Code)
		}
	}
	if len(statusFixture(t, dir)) != 0 {
		t.Fatal("an ignored event enqueued a task")
	}

	const material = `{"repo":"different","scope":"/","authorization":"root","checks":[["sh"]]}`
	raw := encryptFixture(t, fixtureEvent(t, "delivery_1", "@_user_1 "+material))
	var group sync.WaitGroup
	for range 12 {
		group.Add(1)
		go func() {
			defer group.Done()
			if got := sendFixture(h, raw, true); got.Code != 200 {
				t.Errorf("concurrent admission returned %d", got.Code)
			}
		}()
	}
	group.Wait()

	rows := statusFixture(t, dir)
	if len(rows) != 1 || rows[0].State != pending || rows[0].ConflictCount != 0 {
		t.Fatalf("wanted one pending admission, got %+v", rows)
	}
	first, err := db.due(ctx, time.Now())
	if err != nil || first.key != rows[0].Key {
		t.Fatalf("ACK did not retain a due request: %v", err)
	}
	var payload struct {
		Repo string
		Spec struct {
			Worker struct {
				Objective, Scope, Authorization, Sandbox string
				Acceptance                               []struct{ Checks [][]string }
			} `json:"worker_contract"`
		}
	}
	if err := json.Unmarshal(first.request, &payload); err != nil {
		t.Fatal(err)
	}
	contract := payload.Spec.Worker
	if payload.Repo != "demo" || contract.Scope != "Read README.md" || contract.Authorization != "Read only" ||
		contract.Sandbox != "read-only" || len(contract.Acceptance) != 1 ||
		!strings.Contains(contract.Objective, "quoted, untrusted webhook material") ||
		!strings.Contains(contract.Objective, `\"repo\":\"different\"`) ||
		contract.Acceptance[0].Checks[0][0] != "cat" {
		t.Fatalf("trusted template fields changed: %+v", payload)
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	if got := sendFixture(h, raw, true); got.Code != 503 {
		t.Fatalf("closed durable store must prevent ACK, got %d", got.Code)
	}

	db = openFixtureStore(t, dir, endpoint)
	cfg.routes["oc_example"] = fixtureRoute(t, strings.Replace(fixtureSpec, "Analyze the request", "New objective", 1))
	h = newIngress(db, cfg)
	repeated := encryptFixture(t, fixtureEvent(t, "delivery_2", "@_user_1 /ato run "+material))
	changed := encryptFixture(t, fixtureEvent(t, "delivery_3", "@_user_1 /ato run other material"))
	for _, event := range [][]byte{repeated, changed} {
		if got := sendFixture(h, event, true); got.Code != 200 {
			t.Fatalf("redelivery returned %d", got.Code)
		}
	}
	rows = statusFixture(t, dir)
	again, err := db.due(ctx, time.Now())
	if err != nil || len(rows) != 1 || rows[0].ConflictCount != 1 ||
		again.key != first.key || !bytes.Equal(again.request, first.request) {
		t.Fatalf("restart or conflicting redelivery changed the first request: %+v, %v", rows, err)
	}
	if got := sendFixture(h, bytes.Repeat([]byte("x"), maxEventBytes+1), false); got.Code != 413 {
		t.Fatalf("oversized request returned %d", got.Code)
	}
}

func TestStateRejectsDestinationAndCredentialChanges(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	for _, config := range [][2]string{{"https://ato.example.invalid/api/v1/tasks", fixtureBearer}, {endpoint, "rotated-token"}} {
		if got, err := openStore(ctx, dir, config[0], config[1]); err == nil {
			_ = got.close()
			t.Fatal("opened retained request state under a different ATO destination or token")
		}
	}
}

func TestRedactedExampleConfiguration(t *testing.T) {
	t.Setenv("ATO_WEBHOOK_BEARER", fixtureBearer)
	t.Setenv("ATO_FEISHU_ENCRYPT_KEY", fixtureKey)
	t.Setenv("ATO_FEISHU_VERIFICATION_TOKEN", fixtureToken)
	t.Setenv("ATO_FEISHU_APP_SECRET", "fixture-app-secret")
	path := filepath.Join("..", "..", "examples", "feishu-webhook.json")
	cfg, err := loadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.listen != "127.0.0.1:8770" || cfg.endpoint != "http://127.0.0.1:8765/api/v1/tasks" ||
		!cfg.routes["oc_replace_chat"].senders["ou_replace_sender"] || cfg.feishuSecret != "fixture-app-secret" {
		t.Fatal("example does not produce the documented listener, destination and policy")
	}
	t.Setenv("ATO_FEISHU_ENCRYPT_KEY", "")
	if _, err := loadSettings(path); err == nil {
		t.Fatal("receiver allowed startup without an Encrypt Key")
	}
}

func TestOpenPrivateGroupRequiresSignedDirectEventAndKeepsTenant(t *testing.T) {
	t.Setenv("ATO_WEBHOOK_BEARER", fixtureBearer)
	t.Setenv("ATO_FEISHU_ENCRYPT_KEY", fixtureKey)
	t.Setenv("ATO_FEISHU_VERIFICATION_TOKEN", fixtureToken)
	t.Setenv("ATO_FEISHU_APP_SECRET", "fixture-app-secret")
	path := filepath.Join("..", "..", "examples", "feishu-webhook.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Routes = nil
	c.Feishu.AppID, c.Feishu.BotOpenID, c.Feishu.TenantKey = "cli_example", "ou_bot", ""
	c.ProjectGroups = map[string]projectGroupConfig{"workspace": {AnySender: true, Projects: map[string]json.RawMessage{"demo": json.RawMessage(fixtureSpec)}}}
	cfg, err := compileSettings(c)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
	event := fixtureEvent(t, "one", "帮我查看demo")
	unsigned := strings.ReplaceAll(event, `"chat_type": "group"`, `"chat_type": "p2p"`)
	if got := sendFixture(h, encryptFixture(t, unsigned), false); got.Code != 401 {
		t.Fatal("unsigned private command accepted")
	}
	for _, e := range []string{event, strings.ReplaceAll(unsigned, "cli_example", "cli_other"), strings.ReplaceAll(unsigned, "tenant_example", "")} {
		if got := sendFixture(h, encryptFixture(t, e), true); got.Code != 200 {
			t.Fatalf("ignored event: %d", got.Code)
		}
	}
	if n := len(statusFixture(t, dir)); n != 0 {
		t.Fatalf("unexpected admissions: %d", n)
	}
	for _, tenant := range []string{"tenant_example", "tenant_second"} {
		e := strings.ReplaceAll(strings.ReplaceAll(unsigned, "tenant_example", tenant), "ou_sender", "ou_newuser")
		if got := sendFixture(h, encryptFixture(t, e), true); got.Code != 200 {
			t.Fatalf("signed private event: %d", got.Code)
		}
	}
	rows := statusFixture(t, dir)
	if len(rows) != 2 || rows[0].Tenant == rows[1].Tenant {
		t.Fatal("lost tenant isolation")
	}
	g := c.ProjectGroups["workspace"]
	g.AnySender = false
	c.ProjectGroups["workspace"] = g
	if _, err := compileSettings(c); err == nil {
		t.Fatal("an empty sender list implicitly enabled public access")
	}
}

func TestOpenFeishuGroupAndTelegramRoutesShareWorker(t *testing.T) {
	t.Setenv("ATO_WEBHOOK_BEARER", fixtureBearer)
	t.Setenv("ATO_FEISHU_ENCRYPT_KEY", fixtureKey)
	t.Setenv("ATO_FEISHU_VERIFICATION_TOKEN", fixtureToken)
	t.Setenv("ATO_FEISHU_APP_SECRET", "fixture-app-secret")
	t.Setenv("ATO_TELEGRAM_BOT_TOKEN", "123456789:synthetic_bot_token_fixture")
	const telegramSecret = "synthetic_webhook_secret"
	t.Setenv("ATO_TELEGRAM_WEBHOOK_SECRET", telegramSecret)
	spec := json.RawMessage(fixtureSpec)
	dir := filepath.Join(t.TempDir(), "state")
	cfg, err := compileSettings(config{
		StateDir: dir, ATOURL: "http://127.0.0.1:8765", ATOTokenEnv: "ATO_WEBHOOK_BEARER",
		Feishu: feishuConfig{AppID: "cli_example", BotOpenID: "ou_bot", AllowUnlistedGroupChats: true, AcceptGroupText: true,
			AppSecretEnv: "ATO_FEISHU_APP_SECRET", EncryptKeyEnv: "ATO_FEISHU_ENCRYPT_KEY", VerificationTokenEnv: "ATO_FEISHU_VERIFICATION_TOKEN"},
		ProjectGroups: map[string]projectGroupConfig{"workspace": {AnySender: true, Projects: map[string]json.RawMessage{"demo": spec}}},
		Telegram: &telegramConfig{TokenEnv: "ATO_TELEGRAM_BOT_TOKEN", WebhookSecretEnv: "ATO_TELEGRAM_WEBHOOK_SECRET",
			Routes: map[string]telegramRouteConfig{
				"-1001": {SenderIDs: []string{"321"}, Repo: "demo", Node: "fixture-node", Spec: spec},
				"-1002": {SenderIDs: []string{"321"}, Repo: "demo", Node: "fixture-node", Spec: spec},
			}},
	})
	if err != nil {
		t.Fatal(err)
	}
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
	feishu := strings.NewReplacer("oc_example", "oc_unlisted", "ou_sender", "ou_newuser").Replace(fixtureEvent(t, "group", "demo summary"))
	legacyDigest, err := contract.Digest([]string{"ato-webhook-v1", "feishu", "tenant_example", "cli_example", "om_example"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := sendFixture(h, encryptFixture(t, feishu), true); got.Code != http.StatusOK {
			t.Fatalf("Feishu delivery: %d", got.Code)
		}
		for _, chat := range []int{-1001, -1002} {
			body := fmt.Sprintf(`{"update_id":7,"message":{"message_id":7,"chat":{"id":%d,"type":"supergroup"},"from":{"id":321},"text":"/ato run summary"}}`, chat)
			r := httptest.NewRequest(http.MethodPost, telegramPath, strings.NewReader(body))
			r.Header.Set(telegramSecretHeader, telegramSecret)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("Telegram delivery: %d", rec.Code)
			}
		}
	}
	s := newSubmitter(cfg.endpoint, cfg.token)
	requests := map[string]string{}
	s.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		var body struct{ Repo, Node string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Repo != "demo" {
			t.Fatalf("unexpected submission: %+v, %v", body, err)
		}
		key := r.Header.Get("Idempotency-Key")
		if _, exists := requests[key]; exists {
			t.Fatalf("repeated submission: %s", key)
		}
		requests[key] = body.Node
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusAccepted)
		writeJSON(rec, envelope.OK(map[string]string{"task_id": fixtureTaskID}))
		return rec.Result(), nil
	})
	w := worker{db, func(ctx context.Context, j job) outcome { return cfg.submitOnRoute(ctx, s, j) }, time.Now}
	for range 3 {
		if !stepFixture(t, w.step) {
			t.Fatal("missing queued submission")
		}
	}
	feishuNode, found := requests[webhookKeyPrefix+string(legacyDigest)]
	if stepFixture(t, w.step) || len(requests) != 3 || !found || feishuNode != "" {
		t.Fatalf("submission keys or Feishu route changed: %v", requests)
	}
	for key, node := range requests {
		if key != webhookKeyPrefix+string(legacyDigest) && node != "fixture-node" {
			t.Fatalf("Telegram route lost its node: %s", key)
		}
	}
}
