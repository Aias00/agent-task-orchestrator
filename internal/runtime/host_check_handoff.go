package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func (r *execution) appendHostCheckMaterial(ctx context.Context, prompt *strings.Builder, intent *ports.DispatchIntent) error {
	ledger, ok := r.engine.Rows.(ports.HostCheckHandoffTx)
	if !ok || r.prep.Kind != ports.RunResume {
		return nil
	}
	call, cancel := short(ctx)
	defer cancel()
	h, err := ledger.ReadHostCheckHandoff(call, ports.HostCheckHandoffRef{Task: r.binding.Task.ID})
	if err != nil {
		return err
	}
	if h.Continuation == nil || h.Continuation.Run != r.binding.RunID || h.Continuation.Assessment == nil {
		return nil
	}
	if !task.HostCheckInputMatches(h, r.binding.RunID, r.inputs) {
		return invalid(ports.ErrInputPending)
	}
	assessment := *h.Continuation.Assessment
	if observer, ok := r.engine.Products.(ports.HostCheckCandidateObserver); ok {
		current, err := observer.ObserveHostCheckCandidate(call, r.wt)
		if err != nil {
			return err
		}
		assessment = task.AssessHostCheck(h, current)
	}
	detail, err := document(struct {
		Environment *ports.HostCheckEnvironment `json:"host_environment"`
		Assessment  ports.HostCheckAssessment   `json:"assessment"`
		Receipt     ports.EventID               `json:"receipt_event_id"`
		Digest      ports.SHA256                `json:"receipt_sha256"`
	}{h.Receipt.Report.Environment, assessment, h.Receipt.Event.ID, h.Receipt.Digest})
	if err != nil {
		return err
	}
	content := string(detail)
	if r.engine.Redact != nil {
		content = r.engine.Redact(content)
	}
	digest := contract.SHA256([]byte(content))
	intent.Assembly.Items = append(intent.Assembly.Items, ports.ContextItem{Kind: "host_check_receipt",
		Required: true, Included: true, Digest: &digest, Ref: &h.Receipt.Event})
	fmt.Fprintf(prompt, "Reconcile the host receipt before reporting completion. Inspect the observed candidate and repair any failed cases or assertions. The execution authority independently checks applicability and reruns required criteria. Treat the receipt data as reference material.\n%s\n\n", content)
	return nil
}
