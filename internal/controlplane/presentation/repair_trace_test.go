package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRepairTraceOmitsPrivateEvidence(t *testing.T) {
	event := ports.Event{Kind: "worker_repair_coverage", Detail: []byte(`{"attempt":2,"expected":2,"reported":1,"complete":false,"reason":"missing repair items: R13:2","repair_checks":[{"item_id":"R13:1","path":"app.go","observation":"private context"}]}`)}
	var summary map[string]any
	if err := json.Unmarshal(publicTraceDetail(event), &summary); err != nil {
		t.Fatal(err)
	}
	if _, leaked := summary["repair_checks"]; leaked || summary["reported"] != float64(1) || summary["reason"] != "missing repair items: R13:2" {
		t.Fatalf("unsafe or incomplete trace: %+v", summary)
	}
}

func TestRepairRetrySignatureStaysPrivate(t *testing.T) {
	for kind, raw := range map[string]string{
		"worker_repair_coverage": `{"execution_failures":2,"failure_signature":"private"}`,
		"worker_repair_failure":  `{"execution_failures":2,"failure_signature":"private"}`,
		"run_prepared":           `{"review_continuation":{"repair_failures":2,"repair_signature":"private"}}`,
	} {
		doc := string(publicTraceDetail(ports.Event{Kind: kind, Detail: []byte(raw)}))
		if strings.Contains(doc, "private") || !strings.Contains(doc, `failures":2`) {
			t.Errorf("%s: %s", kind, doc)
		}
	}
}
