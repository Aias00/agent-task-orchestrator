package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const (
	receiptConsumer = "coordinator"
	receiptPrivate  = "/fixture/private-host/credential"
)

type receiptList struct {
	Receipts []struct {
		ID string `json:"receipt_id"`
	} `json:"receipts"`
	NextCursor *int64 `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

func delivery(t *testing.T, ctx context.Context, authority ports.ParentAuthority, id ports.TaskID, lease *ports.TaskLease,
	run ports.RunID, generation ports.Generation, product, material string) {
	t.Helper()
	before, err := authority.Parent(ctx, id)
	must(t, err)
	doc := parentCheckpoint(t, before.Document)
	member := doc["nodes"].(map[string]any)[before.Children[0].Task.ChildName].(map[string]any)
	if member["run_id"] != nil {
		history, _ := member["history"].([]any)
		member["history"] = append(history,
			map[string]any{"generation": member["generation"], "run_id": run},
			map[string]any{"generation": member["generation"], "run_id": member["run_id"], "artifact": member["artifact"]},
		)
	}
	member["state"], member["generation"], member["run_id"], member["run_outcome"] = "passed", generation, run, "completed"
	member["artifact"] = map[string]any{"product_id": product, "run_id": run, "generation": generation}
	member["input_revision"], member["input_material_sha256"] = generation, material
	member["manifest"] = map[string]any{"base_commit": before.Definition.Spec.Base, "private_path": receiptPrivate}
	after := before
	after.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, authority.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after, Lease: lease}))
}

func receiptDetailData(t *testing.T, result envelope.Result, id ports.TaskID) ports.ParentReceiptDetail {
	t.Helper()
	requireReply(t, result, "")
	wire := decode[struct {
		Parent  ports.TaskID              `json:"parent_id"`
		Receipt ports.ParentReceiptDetail `json:"receipt"`
	}](t, result.Data)
	if fields := decode[map[string]any](t, result.Data); len(fields) != 3 || fields["consumer"] != receiptConsumer ||
		wire.Parent != id || wire.Receipt.ID == "" || bytes.Contains(result.Data, []byte(receiptPrivate)) || bytes.Contains(result.Data, []byte("credential")) {
		t.Fatalf("unexpected receipt detail envelope: %s", result.Data)
	}
	return wire.Receipt
}

func TestOperationMatrixParentReceiptDetail(t *testing.T) {
	f := newLocal(t)
	authority := workflowService(t, f)
	_, parent := seedParent(t, f)
	id, child := parent.Task.ID, parent.Children[0].Task.ID
	path := taskPath(id) + "/receipts?consumer=" + receiptConsumer
	reader := f.cfg.Principals["fixture"]
	reader.Name, reader.Token = "read-only", "read-only-fixture"
	reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	f.cfg.Principals[reader.Name] = reader
	denied := reader
	denied.Name, denied.Token, denied.Repos = "outside", "outside-fixture", nil
	f.cfg.Principals[denied.Name] = denied
	h := f.handler()
	get := func(path string) envelope.Result {
		return replyFrom(t, h, request(f.ctx, http.MethodGet, path, "", ""))
	}
	productA, productB := "product-"+strings.Repeat("1", 64), "product-"+strings.Repeat("2", 64)
	materialA, materialB := strings.Repeat("3", 64), strings.Repeat("4", 64)
	delivery(t, f.ctx, authority, id, nil, runOne, 0, productA, materialA)
	first := get(path)
	requireReply(t, first, "")
	listed := decode[receiptList](t, first.Data).Receipts
	if len(listed) != 1 {
		t.Fatalf("expected one initial receipt: %s", first.Data)
	}
	receiptID := listed[0].ID
	exact := path + "&receipt_id=" + receiptID
	current := receiptDetailData(t, get(exact), id)
	if !current.CurrentGeneration || !current.CurrentRun || current.Acknowledged || current.Evidence == nil || current.Evidence.Execution == nil ||
		current.Evidence.Execution.TaskID != child || current.Evidence.Execution.RunID == nil || *current.Evidence.Execution.RunID != runOne {
		t.Fatalf("unexpected current receipt: %+v", current)
	}
	args := map[string]any{"task_id": id, "consumer": receiptConsumer, "receipt_id": receiptID}
	readClient := decisionClient{t, h, reader.Token}
	if got := receiptDetailData(t, readClient.mcp(f.ctx, "ato_receipts", args), id); !reflect.DeepEqual(current, got) {
		t.Fatalf("MCP read-only detail differs from REST: %+v", got)
	}
	requireReply(t, get(exact+"&cursor=0"), ports.ErrUsage)
	requireReply(t, get(exact+"&limit=20"), ports.ErrUsage)
	requireReply(t, get(path+"&receipt_id="), ports.ErrUsage)
	requireReply(t, get(path+"&receipt_id=partial"), ports.ErrUsage)
	requireReply(t, get(path+"&receipt_id=receipt-"+strings.Repeat("0", 64)), ports.ErrNotFound)
	withoutAuth := request(f.ctx, http.MethodGet, exact, "", "")
	withoutAuth.Header.Del("Authorization")
	requireReply(t, replyFrom(t, h, withoutAuth), ports.ErrAuthRequired)
	requireReply(t, (decisionClient{t, h, denied.Token}).rest(f.ctx, http.MethodGet, exact, "", nil), ports.ErrNotFound)
	requireReply(t, get(taskPath(child)+"/receipts?consumer="+receiptConsumer+"&receipt_id="+receiptID), ports.ErrParentTaskControl)
	other, err := authority.CreateParent(f.ctx, ports.ParentAdmission{Definition: parent.Definition,
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "other", Digest: parent.Definition.Digest}})
	must(t, err)
	requireReply(t, get(strings.Replace(exact, string(id), string(other.Task.ID), 1)), ports.ErrNotFound)

	delivery(t, f.ctx, authority, id, nil, runTwo, 1, productB, materialB)
	page := get(path + "&limit=1")
	requireReply(t, page, "")
	paged := decode[receiptList](t, page.Data)
	if len(paged.Receipts) != 1 || paged.Receipts[0].ID != receiptID || paged.NextCursor == nil || *paged.NextCursor != 1 || !paged.HasMore {
		t.Fatalf("receipt detail changed default paging: %s", page.Data)
	}
	row := decode[struct{ Receipts []map[string]any }](t, page.Data).Receipts[0]
	if len(row) != 6 || row["run_id"] != nil || row["current_run"] != nil {
		t.Fatalf("receipt page shape changed: %s", page.Data)
	}
	ackPath := taskPath(id) + "/receipts/ack"
	ackBody := jsonText(t, map[string]any{"consumer": receiptConsumer, "cursor": 1, "receipt_id": receiptID})
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, ackPath, ackBody, "ack-a")), "")
	beforeRead, err := authority.Parent(f.ctx, id)
	must(t, err)
	old := receiptDetailData(t, get(exact), id)
	if current.At == nil || old.At == nil || *current.At != *old.At || old.ID != receiptID || old.ChildID == nil || *old.ChildID != child || old.Kind != "passed" || old.Role != "child" ||
		old.Generation == nil || *old.Generation != 0 || old.RunID == nil || *old.RunID != runOne || old.RunOutcome == nil || *old.RunOutcome != "completed" ||
		old.ProductID == nil || string(*old.ProductID) != productA || old.InputRevision == nil || *old.InputRevision != 0 ||
		old.InputMaterialSHA256 == nil || string(*old.InputMaterialSHA256) != materialA || old.InputSHA256 == nil || !reflect.DeepEqual(old.InputSHA256, current.InputSHA256) ||
		old.CurrentRun || old.CurrentGeneration || !old.Acknowledged || old.Evidence == nil || old.Evidence.History == nil {
		t.Fatalf("lost historical delivery binding: %+v", old)
	}
	history := old.Evidence.History
	if history.Cursor == nil || *history.Cursor != 1 || history.Limit != 1 || history.TaskID != child || history.Section != ports.EvidenceHistory {
		t.Fatalf("history query did not bind the exact run and generation: %+v", history)
	}
	evidencePath := taskPath(history.TaskID) + "/evidence?section=history&cursor=1&limit=1"
	evidence := get(evidencePath)
	requireReply(t, evidence, "")
	if !bytes.Contains(evidence.Data, []byte(runOne)) || !bytes.Contains(evidence.Data, []byte(productA)) ||
		bytes.Contains(evidence.Data, []byte(runTwo)) || bytes.Contains(evidence.Data, []byte(receiptPrivate)) {
		t.Fatalf("history query fetched a different delivery: %s", evidence.Data)
	}
	cliArgs := []string{"receipts", string(id), "--consumer", receiptConsumer, "--receipt-id", receiptID}
	local := receiptDetailData(t, actionItemsCLI(t, f.ctx, f.gw, cliArgs...), id)
	if local.Acknowledged || local.RunID == nil || *local.RunID != runOne {
		t.Fatalf("local principal did not have its own consumer position: %+v", local)
	}
	requireReply(t, actionItemsCLI(t, f.ctx, f.gw, append(cliArgs, "--cursor", "0")...), ports.ErrUsage)
	requireReply(t, actionItemsCLI(t, f.ctx, f.gw, append(cliArgs, "--limit", "0")...), ports.ErrUsage)
	remaining := get(path)
	requireReply(t, remaining, "")
	unacked := decode[receiptList](t, remaining.Data)
	if len(unacked.Receipts) != 1 || unacked.Receipts[0].ID == receiptID || unacked.HasMore || unacked.NextCursor != nil {
		t.Fatalf("detail changed consumer acknowledgment or paging: %s", remaining.Data)
	}
	latest := receiptDetailData(t, get(path+"&receipt_id="+unacked.Receipts[0].ID), id)
	if !latest.CurrentRun || !latest.CurrentGeneration || latest.Acknowledged || latest.ProductID == nil || string(*latest.ProductID) != productB {
		t.Fatalf("wrong current delivery: %+v", latest)
	}
	afterRead, err := authority.Parent(f.ctx, id)
	must(t, err)
	if !bytes.Equal(beforeRead.Document, afterRead.Document) || !beforeRead.Updated.Equal(afterRead.Updated) || beforeRead.Epoch != afterRead.Epoch {
		t.Fatal("receipt reads mutated the checkpoint")
	}
	// A later run can replace a delivery within the same generation.
	runC := ports.RunID("run-" + strings.Repeat("c", 32))
	delivery(t, f.ctx, authority, id, nil, runC, 1, "product-"+strings.Repeat("5", 64), materialB)
	sameGeneration := receiptDetailData(t, get(path+"&receipt_id="+latest.ID), id)
	if !sameGeneration.CurrentGeneration || sameGeneration.CurrentRun || sameGeneration.RunID == nil || *sameGeneration.RunID != runTwo ||
		sameGeneration.Evidence == nil || sameGeneration.Evidence.History == nil {
		t.Fatalf("receipt detail confused generation and run currentness: %+v", sameGeneration)
	}

	db := openSQLite(t, sqlite.ParentPath(f.path))
	defer db.Close()
	_, err = db.ExecContext(f.ctx, `UPDATE workflows SET state_json=json_set(json_remove(state_json,
		'$.receipt_outbox.events[0].generation', '$.receipt_outbox.events[0].product_id', '$.receipt_outbox.events[0].input_revision',
		'$.receipt_outbox.events[0].input_material_sha256', '$.receipt_outbox.events[0].input_sha256', '$.receipt_outbox.events[0].evidence'),
		'$.receipt_outbox.events[0].reason', 'CHECKS_FAILED', '$.receipt_outbox.events[0].run_error', ?) WHERE id=?`, receiptPrivate, id)
	must(t, err)
	legacy := receiptDetailData(t, get(exact), id)
	if legacy.Generation != nil || legacy.ProductID != nil || legacy.InputRevision != nil || legacy.InputMaterialSHA256 != nil || legacy.InputSHA256 != nil ||
		legacy.Evidence != nil || legacy.RunError != nil || legacy.CurrentRun || legacy.CurrentGeneration || legacy.Reason == nil || *legacy.Reason != "CHECKS_FAILED" ||
		legacy.RunID == nil || *legacy.RunID != runOne {
		t.Fatalf("legacy receipt fields were replaced or exposed: %+v", legacy)
	}

	apiReply := get("/api/v1/openapi.json")
	requireReply(t, apiReply, "")
	api := decode[struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name, In string
				Required bool
			}
		}
	}](t, apiReply.Data)
	fields := map[string]bool{}
	for _, param := range api.Paths["/api/v1/tasks/{task_id}/receipts"]["get"].Parameters {
		if param.In == "query" {
			fields[param.Name] = param.Required
		}
	}
	if !reflect.DeepEqual(fields, map[string]bool{"consumer": true, "receipt_id": false, "cursor": false, "limit": false}) {
		t.Fatalf("incomplete REST receipt discovery: %+v", fields)
	}
	discovery := maintenanceMCP(t, h, f.ctx, reader.Token, "tools/list", nil)
	tools := decode[struct {
		Tools []struct {
			Name        string
			InputSchema struct {
				Properties map[string]json.RawMessage
				Not        json.RawMessage
			}
		}
	}](t, discovery).Tools
	for _, tool := range tools {
		if tool.Name == "ato_receipts" && tool.InputSchema.Properties["receipt_id"] != nil && len(tool.InputSchema.Not) > 0 {
			return
		}
	}
	t.Fatal("MCP receipt discovery omitted the selector or its pagination constraint")
}

func TestOperationMatrixClusterParentReceiptDetail(t *testing.T) {
	const clusterID ports.ClusterID = "receipt-fixture"
	base := t.TempDir()
	east := ports.Repository{Alias: "demo", Root: filepath.Join(base, "east"), Key: ports.RepoKey(filepath.Join(base, "east", ".git"))}
	west := ports.Repository{Alias: "demo", Root: filepath.Join(base, "west"), Key: ports.RepoKey(filepath.Join(base, "west", ".git"))}
	fixture := newActionItemsAuthority(t, clusterID, map[ports.NodeID]string{"east": "https://east.invalid", "west": "https://west.invalid"},
		map[ports.NodeID]string{"east": strings.Repeat("e", 32), "west": strings.Repeat("w", 32)}, map[ports.NodeBinding][]ports.Repository{
			{Cluster: clusterID, Node: "east", Instance: "receipt-east"}: {east},
			{Cluster: clusterID, Node: "west", Instance: "receipt-west"}: {west},
		})
	store := fixture.authority.(*postgres.Store)
	ctx := fixture.ctx
	parent, err := store.CreateParent(ctx, actionParentAdmission(t, east, west))
	must(t, err)
	id := parent.Task.ID
	lease, err := store.ClaimParent(ctx, "fixture-controller", nil, time.Minute)
	must(t, err)
	if lease == nil || lease.TaskID != id {
		t.Fatal("fixture did not claim the parent")
	}
	product := "product-" + strings.Repeat("a", 64)
	delivery(t, ctx, store, id, lease, runOne, 0, product, strings.Repeat("b", 64))
	baseArgs := []string{"cluster", "receipts", "--config", fixture.config, "--task-id", string(id), "--consumer", receiptConsumer}
	listing := actionItemsCLI(t, ctx, nil, baseArgs...)
	requireReply(t, listing, "")
	rows := decode[receiptList](t, listing.Data).Receipts
	if len(rows) != 1 {
		t.Fatalf("unexpected receipts: %s", listing.Data)
	}
	delivery(t, ctx, store, id, lease, runTwo, 1, "product-"+strings.Repeat("c", 64), strings.Repeat("d", 64))
	before := fixture.snapshot()
	cliResult := actionItemsCLI(t, ctx, nil, append(baseArgs, "--receipt-id", rows[0].ID)...)
	old := receiptDetailData(t, cliResult, id)
	if old.CurrentGeneration || old.CurrentRun || old.RunID == nil || *old.RunID != runOne || old.ProductID == nil || string(*old.ProductID) != product ||
		old.Evidence == nil || old.Evidence.History == nil {
		t.Fatalf("cluster detail changed historical delivery: %+v", old)
	}
	grants := cluster.Grants{Authority: store, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		"operator": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"east": {"demo": true}, "west": {"demo": true}}},
	}}
	principal := auth.Principal{Name: "operator", Token: fixturePrincipalToken, Authority: ports.ClusterAuthority, Scopes: grants.Principals["operator"].Scopes}
	service := cluster.Service{Auth: grants, Authority: store}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: service, Authorizer: grants, Projector: presentation.New()}}
	cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{principal.Name: principal}, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20}
	h := (&rest.Service{Config: cfg, Gateway: gw, Ops: catalog.ServerOperations(ports.ClusterAuthority, false), MCPPath: "/mcp"}).NewHandler()
	client := decisionClient{t, h, principal.Token}
	query := url.Values{"consumer": {receiptConsumer}, "receipt_id": {rows[0].ID}}
	path := taskPath(id) + "/receipts?" + query.Encode()
	for _, result := range []envelope.Result{
		client.rest(ctx, http.MethodGet, path, "", nil),
		client.mcp(ctx, "ato_receipts", map[string]any{"task_id": id, "consumer": receiptConsumer, "receipt_id": rows[0].ID}),
	} {
		if got := receiptDetailData(t, result, id); !reflect.DeepEqual(old, got) {
			t.Fatalf("cluster detail differs by transport: %+v, want %+v", got, old)
		}
	}
	delete(grants.Principals["operator"].Repositories, "west")
	requireReply(t, client.rest(ctx, http.MethodGet, path, "", nil), ports.ErrNotFound)
	if after := fixture.snapshot(); before != after {
		t.Fatal("cluster receipt read changed authority state")
	}
}
