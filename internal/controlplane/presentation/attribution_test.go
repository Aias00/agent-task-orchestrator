package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBuildTaskAttributionMultiPartyAndReadOnlyRedaction(t *testing.T) {
	taskID := ports.TaskID("task-" + strings.Repeat("7", 32))
	runID := ports.RunID("run-" + strings.Repeat("8", 32))
	prodID := ports.ProductID("product-" + strings.Repeat("9", 64))
	gen := ports.Generation(1)
	nodeID := ports.NodeID("team-node-1")
	clusterID := ports.ClusterID("cluster-main")
	session := "secret-session-uuid"
	modelName := "gpt-5.4"
	reqKey := ports.RequestKey("feishu-key-12345")
	inTok := int64(100000)
	outTok := int64(50000)
	totTok := int64(150000)
	inRate := 2.0
	outRate := 8.0
	netFalse := false

	accRaw, _ := json.Marshal(map[string]any{
		"receipt_id": "decision-1",
		"product_id": prodID,
		"decision": ports.DecisionReceipt{
			Version: 1,
			ID:      "decision-1",
			State:   "accepted",
			Actor:   "reviewer-bob",
			Origin:  ports.OriginREST,
			Occurrence: ports.DecisionOccurrence{
				ID:        "occurrence-" + strings.Repeat("a", 64),
				Kind:      ports.CommandAccept,
				TaskID:    taskID,
				ProductID: prodID,
				RunID:     &runID,
			},
		},
	})

	baseInput := AttributionInput{
		Row: ports.TaskRecord{
			Summary: ports.TaskSummary{
				Task: ports.TaskBinding{
					ID:         taskID,
					Kind:       ports.StandaloneTask,
					Owner:      "feishu-service-bot",
					Generation: &gen,
					Repository: ports.Repository{Alias: "payments", Key: "secret-repo-key", Root: "/private/host/payments"},
					Node:       &ports.NodeBinding{Cluster: clusterID, Node: nodeID},
				},
				State: ports.TaskState("completed"),
			},
			Spec: ports.FrozenSpec{
				Base: ports.GitOID(strings.Repeat("b", 40)),
				Contract: ports.WorkerContract{
					Agent:   ports.AgentSelection{Kind: ports.ProviderCodex, Model: &modelName, Transport: ports.WorkerBatch},
					Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite, NetworkAccess: &netFalse},
				},
			},
			Origin:     ports.SubmissionOrigin{Kind: "feishu", SessionID: &session},
			Product:    &ports.Product{ID: prodID, Commit: func() *ports.GitOID { c := ports.GitOID(strings.Repeat("c", 40)); return &c }(), Branch: "ato/fix-1"},
			Acceptance: &ports.ControlReceipt{Detail: accRaw},
		},
		Run: &ports.RunRecord{Binding: ports.RunBinding{RunID: runID}},
		Inputs: []ports.InputRecord{{
			ID:     "input-1",
			TaskID: taskID,
			Actor:  "dev-alice",
			SourceRef: &ports.SourceRef{
				Version: 1, System: "feishu", Project: "payments", Scope: "thread", Witness: "dev-alice",
			},
		}},
		Usage: []ports.RunUsage{{
			Run: runID, Provider: ports.ProviderCodex, Model: modelName,
			Input: &inTok, Output: &outTok, Total: &totTok,
		}},
		Pricing: ports.InsightPricing{
			Version: "2026-04",
			Rates:   []ports.InsightRate{{Provider: ports.ProviderCodex, Model: modelName, Currency: "USD", Input: &inRate, Output: &outRate}},
		},
		RequestKey: &reqKey,
		// Deliberately leave PayerAgreement nil and DeclaredResourceProvider empty.
		Viewer: AttributionViewer{
			Caller:   ports.Caller{Principal: "readonly-charlie", Origin: ports.OriginREST, Authority: ports.ClusterAuthority},
			ReadOnly: true,
		},
	}

	view := BuildTaskAttribution(baseInput)

	// Q1: Distinguishes requester vs submitting service principal; redacts private request_key & session_id for read-only viewer.
	if view.RequestSubmission.RequesterRef != "feishu:dev-alice" || view.RequestSubmission.SubmitterPrincipal != "feishu-service-bot" {
		t.Fatalf("Q1 requester/submitter mismatch: %+v", view.RequestSubmission)
	}
	if view.RequestSubmission.RequestKey != nil || view.RequestSubmission.RequestKeyStatus != ports.AttributionUnauthorized {
		t.Fatalf("read-only viewer must not see private request_key: %+v", view.RequestSubmission)
	}

	// Q2: Shows repo alias without private host paths or mutation rights.
	if view.ResourceAuthorization.RepositoryAlias != "payments" || view.ResourceAuthorization.ViewerCanMutate {
		t.Fatalf("Q2 resource auth mismatch: %+v", view.ResourceAuthorization)
	}
	if view.ResourceAuthorization.PrivateResourceStatus != ports.AttributionUnauthorized {
		t.Fatalf("Q2 private_resource_status = %q, want unauthorized", view.ResourceAuthorization.PrivateResourceStatus)
	}

	// Q3: Node + provider recorded; missing resource provider marked missing_evidence (never guessed from node).
	if view.ModelAndCompute.WorkerProvider != ports.ProviderCodex || view.ModelAndCompute.ResourceProviderStatus != ports.AttributionMissingEvidence {
		t.Fatalf("Q3 model/compute mismatch: %+v", view.ModelAndCompute)
	}

	// Q4: Missing payer agreement shows payer="unknown" while authorized task usage & estimate remain visible.
	if view.CostAttribution.Payer != "unknown" || view.CostAttribution.PayerStatus != ports.AttributionMissingEvidence {
		t.Fatalf("Q4 payer mismatch: %+v", view.CostAttribution)
	}
	if view.CostAttribution.UsageStatus != ports.AttributionRecorded || len(view.CostAttribution.Runs) != 1 || view.CostAttribution.Runs[0].EstimatedCost == nil {
		t.Fatalf("Q4 usage should remain visible: %+v", view.CostAttribution)
	}

	// Q5: Product & acceptance signer tracked independently without mutating acceptance conclusion.
	if view.ProductAndAcceptance.AcceptanceStatus != ports.AttributionRecorded || len(view.ProductAndAcceptance.DecisionReceipts) != 1 ||
		view.ProductAndAcceptance.DecisionReceipts[0].Actor != "reviewer-bob" {
		t.Fatalf("Q5 product/acceptance mismatch: %+v", view.ProductAndAcceptance)
	}

	// Ensure private host path, repo key, and session ID never leak anywhere in serialized JSON.
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"/private/host/payments", "secret-repo-key", session, string(reqKey)} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("serialized attribution leaked private secret %q: %s", secret, string(raw))
		}
	}
}
