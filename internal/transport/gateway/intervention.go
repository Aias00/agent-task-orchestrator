package gateway

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

const interventionNextStep = "Open My inbox in the workbench or run ato inbox --aggregate. The aggregate inbox covers questions, manual acceptance and reconciliation. For other blockers run ato status <task-id> on the owning service."

type submissionIntervention struct {
	OriginWarning ports.ErrorCode            `json:"intervention_origin_warning,omitempty"`
	Delivery      ports.InterventionDelivery `json:"intervention_destination"`
	NextStep      string                     `json:"intervention_next_step,omitempty"`
}

func (g *Gateway) PresentSubmission(ctx context.Context, receipt ports.SubmissionReceipt) any {
	return g.presentSubmission(ctx, auth.LocalCaller(), receipt, false)
}

func (g *Gateway) presentSubmission(ctx context.Context, caller ports.Caller, receipt ports.SubmissionReceipt, hideRepo bool) any {
	repo := receipt.Task.Repository
	if receipt.InterventionRepository != nil {
		repo = *receipt.InterventionRepository
	}
	if hideRepo {
		receipt.Task.Repository = ports.Repository{}
	}
	base := presentation.Submission(receipt)
	if receipt.Task.ID == "" {
		return base
	}
	var origin ports.SubmissionOrigin
	var err error
	if lookup := g.Backend.SubmissionOrigin; lookup != nil {
		origin, err = lookup(ctx, receipt.Task)
		if ports.Is(err, ports.ErrNotFound) {
			err = nil
		}
	}
	notice := g.submissionIntervention(ctx, caller, repo, origin, err)
	if check := g.Backend.FailureMuted; check != nil && receipt.Task.Kind == ports.StandaloneTask && notice.Delivery.State == ports.NoticeAvailable && origin.Kind == "codex" {
		if muted, err := check(ctx, receipt.Task.ID); err != nil {
			notice.Delivery.State, notice.Delivery.Reason, notice.NextStep = ports.NoticeUnsupported, "NOTIFICATION_POLICY_UNAVAILABLE", interventionNextStep
		} else if muted {
			notice.Delivery.State, notice.Delivery.Reason, notice.NextStep = ports.NoticeMuted, ports.TaskFailureMuted, interventionNextStep
		}
	}
	if notice.NextStep != "" {
		caller = g.notificationCaller(caller)
		if p, ok := auth.PrincipalFromContext(ctx); ok && p.Name == caller.Principal && p.Authority == caller.Authority &&
			p.HasScope(ports.OpBoardNotificationRead) {
			service := g.Backend.notificationService()
			if configured, ok := service.(ports.BoardNotificationConfigurator); ok {
				service = configured.ConfigureBoard(g.Backend.executionBoardService(), auth.NotificationPolicyCurrent)
			}
			if routes, ok := service.(interface {
				SubmissionDestination(context.Context, ports.Caller, ports.TaskID) (ports.InterventionDelivery, bool)
			}); ok {
				if destination, ok := routes.SubmissionDestination(ctx, auth.NetworkCaller(p, ports.OriginREST, p.Authority), receipt.Task.ID); ok {
					if notice.Delivery.Reason == "NO_ORIGIN_DESTINATION" {
						notice = submissionIntervention{Delivery: destination}
					} else {
						notice.OriginWarning, notice.Delivery = notice.Delivery.Reason, destination
					}
				}
			}
		}
	}
	return struct {
		presentation.SubmissionView
		submissionIntervention
	}{base, notice}
}

func (g *Gateway) PresentValidation(ctx context.Context, caller ports.Caller, receipt ports.ValidationReceipt) ports.JSONDocument {
	var preview map[string]json.RawMessage
	if json.Unmarshal(receipt.Preview, &preview) != nil || preview == nil {
		return receipt.Preview
	}
	var repo ports.Repository
	var origin ports.SubmissionOrigin
	var err error
	parent := receipt.Parent != nil || receipt.ParentOriginRepository != nil
	if parent {
		if receipt.Parent != nil {
			repo = receipt.Parent.Spec.Repo
		} else {
			repo = *receipt.ParentOriginRepository
		}
		if caller.Origin == ports.OriginMCP && caller.DSHSession.Valid() {
			origin = ports.SubmissionOrigin{Kind: "dsh", SessionID: new(string(caller.DSHSession))}
		}
	} else if receipt.Spec != nil {
		repo = receipt.Spec.Repo
	}
	if origin.Kind == "" && g.Backend.PreviewOrigin != nil && (caller.Authority == ports.LocalAuthority || parent) {
		origin, err = g.Backend.PreviewOrigin(ctx, caller)
	}
	notice := g.submissionIntervention(ctx, caller, repo, origin, err)
	preview["intervention_destination"], _ = json.Marshal(notice.Delivery)
	if notice.NextStep != "" {
		preview["intervention_next_step"], _ = json.Marshal(notice.NextStep)
	}
	raw, err := json.Marshal(preview)
	if err != nil {
		return receipt.Preview
	}
	return raw
}

func (g *Gateway) submissionIntervention(ctx context.Context, caller ports.Caller, repo ports.Repository, origin ports.SubmissionOrigin, err error) submissionIntervention {
	delivery := ports.InterventionDelivery{Destination: "workbench", State: ports.NoticeUnsupported, Reason: "NO_ORIGIN_DESTINATION"}
	switch {
	case err != nil:
		delivery.Reason = "ORIGIN_UNAVAILABLE"
	case origin.Kind == "codex" && origin.SessionID == nil:
		delivery.Reason = "ORIGIN_SESSION_UNVERIFIED"
	case g.Backend.OriginPolicy != nil && (origin.Kind == "codex" || origin.Kind == "dsh"):
		delivery = g.Backend.OriginPolicy(ctx, caller, repo, origin)
	}
	notice := submissionIntervention{Delivery: delivery}
	if delivery.State != ports.NoticeAvailable {
		notice.NextStep = interventionNextStep
	}
	return notice
}

func (g *Gateway) notificationCaller(caller ports.Caller) ports.Caller {
	if g.Backend.IngressAuthority == ports.LocalAuthority {
		// The enrolled host dispatches with a controller grant. Notification
		// ownership and channel grants retain the listener's caller identity.
		caller.Authority = ports.LocalAuthority
	}
	return caller
}

func (g *Gateway) projectIntervention(ctx context.Context, caller ports.Caller, view ports.StatusView) *ports.InterventionNotice {
	caller = g.notificationCaller(caller)
	doc := record.Get[record.Object](record.Object{"status": view.Document}, "status")
	execution := record.Get[record.Object](doc, "execution")
	if view.Run != nil && view.Run.Stop || view.Parent != nil && view.Parent.Stop ||
		record.Get[bool](doc, "stop_requested") || record.Get[bool](execution, "stop_requested") {
		return nil
	}
	if view.Intervention == nil && view.Task.State != "blocked" && view.Task.State != "failed" {
		return nil
	}
	s := g.Backend.notificationService()
	if s == nil {
		return nil
	}
	if configurable, ok := s.(ports.BoardNotificationConfigurator); ok {
		s = configurable.ConfigureBoard(g.Backend.executionBoardService(), auth.NotificationPolicyCurrent)
	}
	root := view.Task.Task.ID
	if view.Task.Task.ParentID != nil {
		root = *view.Task.Task.ParentID
	}
	run := view.SurfaceRun
	if view.Run != nil {
		run = &view.Run.Binding.RunID
	} else if run == nil {
		run = record.Get[*ports.RunID](execution, "run_id")
	}
	card := ports.ExecutionCard{RootTaskID: root, ExecutionBinding: ports.ExecutionBinding{
		TaskID: view.Task.Task.ID, RunID: run, Generation: view.Task.Task.Generation}, Kind: view.Task.Task.Kind,
		RawStatus: view.Task.State, Intervention: view.Intervention}
	if view.Task.Blocker != nil {
		card.Reason = *view.Task.Blocker
	}
	if view.Task.State == "blocked" || view.Task.State == "failed" {
		card.DisplayPhase = ports.PhaseBlocked
	}

	parent := view.Parent
	if parent == nil {
		parent = view.SummaryParent
	}
	for _, entry := range view.ParentExceptionInbox {
		if entry.Current && entry.Kind == ports.NoticeParentBlocked && parent != nil && parent.Task.ID == root && entry.Epoch == parent.Epoch {
			card.Intervention = &ports.InterventionNotice{ExecutionBinding: card.ExecutionBinding, Event: ports.BoardNoticeBlocked, Deliveries: []ports.InterventionDelivery{{Destination: "origin_dsh_inbox", State: ports.NoticeAvailable}}}
			break
		}
	}
	p, authenticated := auth.PrincipalFromContext(ctx)
	operator := caller
	authorized := authenticated && p.Name == caller.Principal && p.Authority == caller.Authority && p.HasScope(ports.OpBoardNotificationRead)
	if authorized {
		operator = auth.NetworkCaller(p, ports.OriginREST, p.Authority)
	}
	if authorized || caller == auth.LocalCaller() && g.Backend.IngressAuthority == ports.LocalAuthority {
		board := g.Backend.executionBoardService()
		if board == nil {
			return nil
		}
		group, err := board.Group(ctx, caller, root)
		if err == nil {
			cards := append([]ports.ExecutionCard{group.Root}, group.Members...)
			if group.FinalAcceptance != nil {
				cards = append(cards, *group.FinalAcceptance)
			}
			for _, current := range cards {
				if current.TaskID != card.TaskID || current.RawStatus != card.RawStatus ||
					!record.Equal(current.RunID, card.RunID) || !record.Equal(current.Generation, card.Generation) {
					continue
				}
				if view.Task.Blocker != nil && current.RawReason != *view.Task.Blocker {
					continue
				}
				if n := view.Intervention; n != nil && n.Event != ports.BoardNoticeStalled && current.RawReason != n.Reason {
					continue
				}
				// Live node status can invalidate a persisted stall sample before
				// the controller's next checkpoint.
				if view.Task.State == "running" {
					if current.Intervention == nil || view.Intervention == nil || current.Intervention.Occurrence != view.Intervention.Occurrence {
						break
					}
				}
				current.Intervention = card.Intervention
				if notice, err := s.Intervention(ctx, operator, current); err == nil {
					return notice
				}
				break
			}
		}
	}
	if s != nil {
		notice, _ := s.Intervention(ctx, caller, card)
		return notice
	}
	return nil
}
