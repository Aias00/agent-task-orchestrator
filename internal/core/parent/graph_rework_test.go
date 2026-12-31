package parent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type noopLease struct{}

func (noopLease) Release() error { return nil }

type memParentLeaseAuthority struct{}

func (memParentLeaseAuthority) AcquireParentLease(context.Context, ports.TaskID, bool) (ports.FileLease, error) {
	return noopLease{}, nil
}

type memParentAuthority struct {
	ports.ParentAuthority
	snapshot  ports.ParentSnapshot
	saveCount int
}

func (m *memParentAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return m.snapshot, nil
}

func (m *memParentAuthority) SaveTransition(_ context.Context, change ports.ParentTransition) error {
	m.saveCount++
	next := change.After
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(change.After.Document, &doc); err != nil {
		return err
	}
	if raw, ok := doc["graph_revisions"]; ok {
		var revisions []ports.GraphRevision
		if err := json.Unmarshal(raw, &revisions); err != nil {
			return err
		}
		next.Graph = revisions
	}
	if rawNodes, ok := doc["nodes"]; ok {
		var nodes map[string]json.RawMessage
		if err := json.Unmarshal(rawNodes, &nodes); err != nil {
			return err
		}
		next.Children = append([]ports.ChildSnapshot(nil), change.After.Children...)
		for i := range next.Children {
			name := next.Children[i].Task.ChildName
			if raw, ok := nodes[name]; ok {
				next.Children[i].Document = raw
				var st struct {
					State      string           `json:"state"`
					Generation ports.Generation `json:"generation"`
				}
				_ = json.Unmarshal(raw, &st)
				next.Children[i].State = st.State
				next.Children[i].Generation = st.Generation
			}
		}
		if raw, ok := nodes[Final]; ok {
			next.Final.Document = raw
		}
	}
	m.snapshot = next
	return nil
}

func newTargetedReworkFixture(t *testing.T) (*memParentAuthority, *Engine, ports.TaskID, ports.TaskID, ports.RunID, ports.ProductID, ports.RunID) {
	t.Helper()
	parentID := ports.TaskID("task-" + strings.Repeat("1", 32))
	exportID := ports.TaskID("task-" + strings.Repeat("2", 32))
	integrationID := ports.TaskID("task-" + strings.Repeat("3", 32))
	docsID := ports.TaskID("task-" + strings.Repeat("4", 32))
	finalID := ports.TaskID("task-" + strings.Repeat("5", 32))

	exportRun := ports.RunID("run-" + strings.Repeat("2", 32))
	integrationRun := ports.RunID("run-" + strings.Repeat("3", 32))
	docsRun := ports.RunID("run-" + strings.Repeat("4", 32))
	finalRun := ports.RunID("run-" + strings.Repeat("5", 32))

	exportProd := ports.ProductID("product-" + strings.Repeat("2", 64))
	integrationProd := ports.ProductID("product-" + strings.Repeat("3", 64))
	docsProd := ports.ProductID("product-" + strings.Repeat("4", 64))

	commit := ports.GitOID(strings.Repeat("a", 40))
	sha := ports.SHA256(strings.Repeat("b", 64))

	nodeDoc := func(id ports.TaskID, state string, run ports.RunID, prod ports.ProductID, approved bool) ports.JSONDocument {
		obj := map[string]any{
			"task_id": id, "state": state, "generation": 0, "run_id": run,
			"artifact": map[string]any{"task_id": id, "run_id": run, "product_id": prod, "commit": commit},
			"manifest": map[string]any{"digest": sha},
		}
		if approved {
			obj["approval"] = map[string]any{"run_id": run}
		}
		raw, err := contract.Encode(obj)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	exportDoc := nodeDoc(exportID, "passed", exportRun, exportProd, true)
	integrationDoc := nodeDoc(integrationID, "passed", integrationRun, integrationProd, false)
	docsDoc := nodeDoc(docsID, "passed", docsRun, docsProd, false)
	finalDoc, err := contract.Encode(map[string]any{"task_id": finalID, "state": "blocked", "generation": 0, "run_id": finalRun})
	if err != nil {
		t.Fatal(err)
	}
	stateDoc, err := contract.Encode(map[string]any{
		"nodes": map[string]any{
			"export":      json.RawMessage(exportDoc),
			"integration": json.RawMessage(integrationDoc),
			"docs":        json.RawMessage(docsDoc),
			Final:         json.RawMessage(finalDoc),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	auth := &memParentAuthority{
		snapshot: ports.ParentSnapshot{
			Task:     ports.TaskBinding{ID: parentID, Kind: ports.ParentTask, Owner: "@local"},
			Status:   "blocked",
			Epoch:    1,
			Document: stateDoc,
			Definition: ports.ParentDefinition{
				MaxParallel: 2,
				Spec: ports.FrozenSpec{
					Digest: sha,
					Contract: ports.WorkerContract{
						Acceptance: []ports.Criterion{{ID: "csv_header", Kind: ports.CommandCriterion}},
					},
				},
				Children: []ports.ChildDefinition{
					{Name: "export", Spec: ports.FrozenSpec{Digest: sha, Contract: ports.WorkerContract{Acceptance: []ports.Criterion{{ID: "export_csv", Kind: ports.CommandCriterion}}}}},
					{Name: "integration", DependsOn: []string{"export"}, Spec: ports.FrozenSpec{Digest: sha}},
					{Name: "docs", Spec: ports.FrozenSpec{Digest: sha}},
				},
			},
			Children: []ports.ChildSnapshot{
				{
					Task: ports.TaskBinding{ID: exportID, ChildName: "export", Kind: ports.ChildTask}, State: "passed", RunID: &exportRun,
					Artifact: &ports.DependencyProduct{ChildName: "export", TaskID: exportID, RunID: exportRun, ProductID: exportProd, Commit: commit},
					Manifest: &ports.IntegrationManifest{Digest: sha},
					Approval: &ports.AcceptanceBinding{RunID: exportRun},
					Document: exportDoc,
				},
				{
					Task: ports.TaskBinding{ID: integrationID, ChildName: "integration", Kind: ports.ChildTask}, State: "passed", RunID: &integrationRun,
					Artifact: &ports.DependencyProduct{ChildName: "integration", TaskID: integrationID, RunID: integrationRun, ProductID: integrationProd, Commit: commit},
					Manifest: &ports.IntegrationManifest{Digest: sha},
					Document: integrationDoc,
				},
				{
					Task: ports.TaskBinding{ID: docsID, ChildName: "docs", Kind: ports.ChildTask}, State: "passed", RunID: &docsRun,
					Artifact: &ports.DependencyProduct{ChildName: "docs", TaskID: docsID, RunID: docsRun, ProductID: docsProd, Commit: commit},
					Manifest: &ports.IntegrationManifest{Digest: sha},
					Document: docsDoc,
				},
			},
			Final: ports.ChildSnapshot{
				Task: ports.TaskBinding{ID: finalID, ChildName: Final, Kind: ports.FinalTask}, State: "blocked", RunID: &finalRun, Document: finalDoc,
			},
		},
	}
	engine := &Engine{
		Authority:   auth,
		LocalLeases: memParentLeaseAuthority{},
		RejectMaterial: func(b []byte) bool {
			return strings.Contains(string(b), "TOP_SECRET_TOKEN")
		},
	}
	for i := range auth.snapshot.Children {
		child := &auth.snapshot.Children[i]
		child.Task.ParentID, child.Task.Generation = &parentID, &child.Generation
	}
	auth.snapshot.Final.Task.ParentID, auth.snapshot.Final.Task.Generation = &parentID, &auth.snapshot.Final.Generation
	witness := &repairEvidenceFixture{store: auth, product: exportProd}
	engine = engine.WithRepairEvidence(witness, witness)
	return auth, engine, parentID, exportID, exportRun, exportProd, finalRun
}

func TestGraphRepairAtomicTargetedReworkAndGuardrails(t *testing.T) {
	auth, engine, parentID, exportID, exportRun, exportProd, finalRun := newTargetedReworkFixture(t)
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
	finalGen := ports.Generation(0)

	baseReq := ports.GraphRepair{
		Target:     ports.TeamTaskTarget{TaskID: parentID, ChildTaskID: &exportID},
		Expected:   0,
		Epoch:      1,
		Generation: 0,
		Run:        &exportRun,
		Product:    exportProd,
		Criterion:  "export_csv",
		Reason:     "Keep CSV header on empty export",
		Final: &ports.FinalRepairSource{
			FinalRun:        &finalRun,
			FinalGeneration: &finalGen,
			ParentCriterion: "csv_header",
			ReceiptID:       "check-empty-csv",
		},
	}

	// 1. Secret rejection must fail before any persistence.
	secretReq := baseReq
	secretReq.Reason = "Use TOP_SECRET_TOKEN in export"
	if _, err := engine.GraphRepairLocal(t.Context(), caller, "rework-secret", secretReq, true); contract.PublicError(err).Code != ports.ErrInvalidEvidence || auth.saveCount != 0 {
		t.Fatalf("secret rejection = %v (saves=%d), want INVALID_EVIDENCE with 0 saves", err, auth.saveCount)
	}

	// 2. Preview shows invalidated descendants, withdrawn approval, and retained unrelated docs artifact.
	preview, err := engine.GraphRepairLocal(t.Context(), caller, "rework-preview", baseReq, false)
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if auth.saveCount != 0 {
		t.Fatalf("preview persisted state: saves=%d", auth.saveCount)
	}
	if len(preview.Invalidated) != 3 || preview.Invalidated[0] != "export" || preview.Invalidated[1] != "integration" || preview.Invalidated[2] != Final {
		t.Fatalf("invalidated = %v", preview.Invalidated)
	}
	if len(preview.Retained) != 1 || preview.Retained[0].Child != "docs" {
		t.Fatalf("retained = %+v, want [docs]", preview.Retained)
	}
	if len(preview.Withdrawn) != 2 || !preview.Withdrawn[0].Approved {
		t.Fatalf("withdrawn = %+v, want export(approved=true) + integration", preview.Withdrawn)
	}

	// 3. Stale impact must be rejected without saving.
	staleReq := baseReq
	staleReq.Impact = ports.SHA256(strings.Repeat("0", 64))
	if _, err := engine.GraphRepairLocal(t.Context(), caller, "rework-stale", staleReq, true); contract.PublicError(err).Code != ports.ErrStaleRequest || auth.saveCount != 0 {
		t.Fatalf("stale impact = %v (saves=%d), want STALE_REQUEST", err, auth.saveCount)
	}

	// 4. Confirm atomically saves repair material + rebuilds export + records InputID & InputRevision in one transaction.
	applyReq := baseReq
	applyReq.Impact = preview.Impact
	receipt, err := engine.GraphRepairLocal(t.Context(), caller, "rework-key-1", applyReq, true)
	if err != nil {
		t.Fatalf("apply failed: %v", err)
	}
	if auth.saveCount != 1 {
		t.Fatalf("expected 1 atomic SaveTransition, got %d", auth.saveCount)
	}
	if receipt.InputID == "" || receipt.InputRevision != 1 {
		t.Fatalf("expected persisted repair input revision 1, got id=%q rev=%d", receipt.InputID, receipt.InputRevision)
	}

	// Verify persisted export node carries the repair material BEFORE any worker can launch.
	var persistedNode record.Object
	if err := json.Unmarshal(auth.snapshot.Children[0].Document, &persistedNode); err != nil {
		t.Fatal(err)
	}
	inputs, err := record.ParentInputs(persistedNode)
	if err != nil || len(inputs) != 1 || inputs[0].ID != receipt.InputID || inputs[0].Revision != 1 {
		t.Fatalf("persisted inputs = %+v, err=%v", inputs, err)
	}
	if !strings.Contains(inputs[0].Text, "Parent acceptance criterion: csv_header") ||
		!strings.Contains(inputs[0].Text, "Check receipt: check-empty-csv") ||
		inputs[0].Repair == nil || inputs[0].Repair.Final == nil || inputs[0].Repair.Final.ParentCriterion != "csv_header" {
		t.Fatalf("repair input provenance missing: %+v", inputs[0])
	}

	// 5. Idempotent retry with identical key & payload returns the same receipt without rebuilding twice.
	retryReceipt, err := engine.GraphRepairLocal(t.Context(), caller, "rework-key-1", applyReq, true)
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if auth.saveCount != 1 || retryReceipt.InputID != receipt.InputID || retryReceipt.InputRevision != receipt.InputRevision {
		t.Fatalf("retry rebuilt or mismatched: saves=%d receipt=%+v", auth.saveCount, retryReceipt)
	}

	// 6. Conflicting payload with same key fails closed with REQUEST_CONFLICT.
	conflictReq := applyReq
	conflictReq.Reason = "Different change"
	if _, err := engine.GraphRepairLocal(t.Context(), caller, "rework-key-1", conflictReq, true); contract.PublicError(err).Code != ports.ErrRequestConflict {
		t.Fatalf("conflict error = %v, want REQUEST_CONFLICT", err)
	}
}

func TestGraphRepairBlocksStoppedAndUnknownDescendants(t *testing.T) {
	auth, engine, parentID, exportID, exportRun, exportProd, _ := newTargetedReworkFixture(t)
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
	req := ports.GraphRepair{
		Target:     ports.TeamTaskTarget{TaskID: parentID, ChildTaskID: &exportID},
		Expected:   0,
		Epoch:      1,
		Generation: 0,
		Run:        &exportRun,
		Product:    exportProd,
		Reason:     "Fix export",
	}

	// Unknown execution outcome on downstream integration child must block apply with REQUEST_UNRESOLVED.
	auth.snapshot.Children[1].State = "unknown"
	preview, err := engine.GraphRepairLocal(t.Context(), caller, "rework-unknown-prev", req, false)
	if err != nil || len(preview.Blocked) != 1 || preview.Blocked[0].Child != "integration" || preview.Blocked[0].State != "unknown" {
		t.Fatalf("unknown preview = %+v, err=%v", preview, err)
	}
	req.Impact = preview.Impact
	if _, err := engine.GraphRepairLocal(t.Context(), caller, "rework-unknown-apply", req, true); contract.PublicError(err).Code != ports.ErrRequestUnresolved {
		t.Fatalf("unknown apply error = %v, want REQUEST_UNRESOLVED", err)
	}

	// Stopped parent must reject with STOPPED.
	auth.snapshot.Children[1].State = "passed"
	auth.snapshot.Stop = true
	if _, err := engine.GraphRepairLocal(t.Context(), caller, "rework-stopped", req, false); contract.PublicError(err).Code != ports.ErrStopped {
		t.Fatalf("stopped error = %v, want STOPPED", err)
	}
}
