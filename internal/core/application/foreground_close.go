package application

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// CloseForeground records a trusted local operator's attestation. The task
// selector resolves parent membership and retains the existing local authority.
func (a *Local) CloseForeground(ctx context.Context, caller ports.Caller, id ports.TaskID, run ports.RunID, delivery ports.ForegroundDelivery) (ports.ForegroundClosure, error) {
	var out ports.ForegroundClosure
	if !trustedLocal(caller) {
		return out, api(ports.ErrForbidden)
	}
	if err := contract.RequireID(string(run), "run"); err != nil {
		return out, err
	}
	delivery.Operator = strings.TrimSpace(delivery.Operator)
	delivery.DeliveryRepo = strings.TrimSpace(delivery.DeliveryRepo)
	delivery.StaticReview = strings.TrimSpace(delivery.StaticReview)
	if !attestationText(delivery.Operator, 200) || !attestationText(delivery.DeliveryRepo, 512) ||
		!attestationText(delivery.StaticReview, 4096) || !contract.ValidOID(delivery.DeliveryCommit) ||
		(delivery.ProductTests != "not_run" && delivery.ProductTests != "passed" && delivery.ProductTests != "failed") {
		return out, api(ports.ErrInvalidEvidence)
	}
	if a.RejectMaterial != nil && (a.RejectMaterial([]byte(delivery.Operator)) ||
		a.RejectMaterial([]byte(delivery.DeliveryRepo)) || a.RejectMaterial([]byte(delivery.StaticReview))) {
		return out, api(ports.ErrInvalidEvidence)
	}
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, caller, ports.OpStatus, targetOf(id))
	if err != nil {
		return out, err
	}
	if other != nil || t.Origin.Kind == "workflow" {
		return out, api(ports.ErrTaskControlUnsupported)
	}
	store, ok := a.Control.(interface {
		CloseForeground(context.Context, ports.TaskRecord, ports.RunID, ports.ForegroundDelivery) (ports.ForegroundClosure, error)
	})
	if !ok {
		return out, api(ports.ErrUnsupportedCapability)
	}
	return store.CloseForeground(call, t, run, delivery)
}

func attestationText(s string, maxBytes int) bool {
	return s != "" && len(s) <= maxBytes && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
