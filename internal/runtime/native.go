package runtime

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type nativeDelivery struct {
	engine    *Executor
	run       ports.RunBinding
	inputs    ports.InputSnapshot
	mu        sync.Mutex
	candidate *ports.LiveInputReceipt
	detail    ports.JSONDocument
	thread    string
}

var _ ports.NativeInput = (*nativeDelivery)(nil)

func (n *nativeDelivery) Offer(ctx context.Context, b ports.RunBinding, turn ports.NativeTurn) (*ports.LiveInputOffer, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !sameRun(n.run, b) || turn.ThreadID == "" || turn.TurnID == "" || n.thread != "" && n.thread != turn.ThreadID {
		return nil, invalid(ports.ErrBindingChanged)
	}
	n.thread = turn.ThreadID
	// A persisted offer survives process failure. Never resend it via a
	// replacement call, even when its grant or the turn has expired.
	if n.candidate != nil {
		return nil, nil
	}
	call, cancel := short(ctx)
	defer cancel()
	pending, err := n.engine.Live.UnresolvedLiveInput(call, b.Task.ID)
	if err != nil || len(pending) > 0 {
		return nil, err
	}
	records, err := n.engine.Material.StoredInputs(call, b.Task.ID)
	if err != nil || ports.Revision(len(records)) <= n.inputs.Revision {
		return nil, err
	}
	if b.Task.Node == nil && b.Task.Kind == ports.StandaloneTask {
		err = n.engine.Live.GrantLiveInput(call, ports.LiveInputGrant{Run: b, Records: records})
		if err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool)
	var authority json.RawMessage
	err = readEvents(call, n.engine.Rows, b.Task.ID, func(e ports.Event) {
		switch e.Kind {
		case "native_input_offered":
			var offer struct {
				ID string `json:"input_id"`
			}
			if json.Unmarshal(e.Detail, &offer) == nil {
				seen[offer.ID] = true
			}
		case "native_input_grant":
			if e.Ref.RunID != nil && *e.Ref.RunID == b.RunID {
				authority = e.Detail
			}
		}
	})
	if err != nil || authority == nil {
		return nil, err
	}
	var grant struct {
		Revision ports.Revision `json:"revision"`
	}
	if json.Unmarshal(authority, &grant) != nil {
		return nil, invalid(ports.ErrStateCorrupt)
	}
	for _, in := range records[n.inputs.Revision:] {
		if in.Revision > grant.Revision {
			break
		}
		if seen[in.ID] {
			continue
		}
		offer := ports.LiveInputOffer{Run: b, Native: turn, Records: []ports.InputRecord{in}, Through: in.Revision, PayloadSHA: in.Digest}
		detail, err := contract.Encode(map[string]any{"input_id": in.ID, "revision": in.Revision, "thread_id": turn.ThreadID,
			"turn_id": turn.TurnID, "authority": authority, "payload_sha256": offer.PayloadSHA})
		if err != nil {
			return nil, err
		}
		n.detail = detail
		n.candidate = &ports.LiveInputReceipt{Offer: offer, State: ports.EffectPrepared}
		return &offer, nil
	}
	return nil, nil
}

func matchesOffer(a, b ports.LiveInputOffer) bool {
	if !sameRun(a.Run, b.Run) || a.Native != b.Native || a.Through != b.Through || a.PayloadSHA != b.PayloadSHA ||
		len(a.Records) != 1 || len(b.Records) != 1 {
		return false
	}
	return a.Records[0].ID == b.Records[0].ID && a.Records[0].Digest == b.Records[0].Digest && a.Records[0].Revision == b.Records[0].Revision
}

func (n *nativeDelivery) BeginDelivery(ctx context.Context, o ports.LiveInputOffer) (ports.LiveInputReceipt, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.candidate == nil || n.candidate.State != ports.EffectPrepared || !matchesOffer(n.candidate.Offer, o) {
		return ports.LiveInputReceipt{}, invalid(ports.ErrBindingChanged)
	}
	call, cancel := short(ctx)
	defer cancel()
	ref, err := n.engine.Live.AppendProviderEvent(call, ports.ProviderEvent{Kind: "native_input_offered", Run: n.run, Native: &o.Native, Detail: n.detail})
	if err != nil {
		n.candidate, n.detail = nil, nil
		return ports.LiveInputReceipt{}, err
	}
	n.candidate.Ref, n.candidate.State = &ref, ports.EffectUnknown
	return *n.candidate, nil
}

func (n *nativeDelivery) SettleDelivery(ctx context.Context, r ports.LiveInputReceipt) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.candidate == nil || n.candidate.State != ports.EffectUnknown || !matchesOffer(n.candidate.Offer, r.Offer) ||
		!equal(n.candidate.Ref, r.Ref) {
		return invalid(ports.ErrBindingChanged)
	}
	var kind string
	switch r.State {
	case ports.EffectApplied:
		kind = "native_input_ack"
	case ports.EffectRejected:
		kind = "native_input_rejected"
	case ports.EffectUnknown:
		return nil
	default:
		return invalid(ports.ErrInvalidEvidence)
	}
	call, cancel := short(ctx)
	defer cancel()
	_, err := n.engine.Live.AppendProviderEvent(call, ports.ProviderEvent{Kind: kind, Run: n.run, Native: &r.Offer.Native, Detail: n.detail})
	if err == nil {
		n.candidate, n.detail = nil, nil
	}
	return err
}
