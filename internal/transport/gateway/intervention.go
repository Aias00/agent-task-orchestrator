package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (g *Gateway) PresentSubmission(ctx context.Context, receipt ports.SubmissionReceipt) any {
	base := presentation.Submission(receipt)
	if receipt.Task.Kind != ports.StandaloneTask || receipt.Task.ID == "" {
		return base
	}
	delivery := ports.InterventionDelivery{Destination: "workbench", State: ports.NoticeUnsupported, Reason: "NO_ORIGIN_DESTINATION"}
	step := "Find blocked tasks in My inbox. For push delivery, bind an authorized notification destination to this task."
	if lookup := g.Backend.SubmissionOrigin; lookup != nil {
		origin, err := lookup(ctx, receipt.Task.ID)
		if err != nil {
			delivery.Reason = "ORIGIN_UNAVAILABLE"
		} else if origin.Kind == "codex" && origin.SessionID != nil && application.ValidNotificationTarget(ports.ChannelCodex, *origin.SessionID) {
			delivery = ports.InterventionDelivery{Destination: "origin_codex", State: ports.NoticeAvailable}
			step = ""
		}
	}
	return struct {
		presentation.SubmissionView
		Intervention ports.InterventionDelivery `json:"intervention_destination"`
		NextStep     string                     `json:"intervention_next_step,omitempty"`
	}{base, delivery, step}
}

func (g *Gateway) projectIntervention(ctx context.Context, caller ports.Caller, view ports.StatusView) *ports.InterventionNotice {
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
		TaskID: view.Task.Task.ID, RunID: run, Generation: view.Task.Task.Generation}, RawStatus: view.Task.State, Intervention: view.Intervention}
	if view.Task.Blocker != nil {
		card.Reason = *view.Task.Blocker
	}
	if view.Task.State == "blocked" || view.Task.State == "failed" {
		card.DisplayPhase = ports.PhaseBlocked
	}

	p, authenticated := auth.PrincipalFromContext(ctx)
	if authenticated && p.Name == caller.Principal && p.Authority == caller.Authority && p.HasScope(ports.OpBoardNotificationRead) {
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
				current.Intervention = view.Intervention
				if notice, err := s.Intervention(ctx, auth.NetworkCaller(p, ports.OriginREST, p.Authority), current); err == nil {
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
