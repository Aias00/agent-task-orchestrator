package cli

import (
	"context"
	"encoding/json"
	"flag"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func runProjectControl(ctx context.Context, opts Options, argv []string) int {
	if opts.Host == nil || opts.Host.App == nil || len(argv) < 2 || !contract.ValidID(argv[1], "task") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	action, id := argv[0], ports.TaskID(argv[1])
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var yes bool
	if action == "recheck" {
		fs.BoolVar(&yes, "checks-only", false, "")
	} else {
		fs.BoolVar(&yes, "confirm", false, "")
	}
	if err := fs.Parse(argv[2:]); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	caller := auth.LocalCaller()
	if action == "recheck" {
		value, err := opts.Host.App.Recheck(ctx, caller, ports.RecheckRequest{TaskID: id, ChecksOnly: yes})
		return emitValue(opts, value, err)
	}
	if !yes {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	value, err := opts.Host.App.Cleanup(ctx, caller, ports.CleanupRequest{TaskID: id, Confirm: true})
	return emitValue(opts, value, err)
}

func runAgent(ctx context.Context, opts Options, argv []string) int {
	if opts.Host == nil || opts.Host.App == nil || len(argv) < 2 || !contract.ValidID(argv[1], "task") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	action, taskID := argv[0], argv[1]
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var kind, member, model, effort, evidence, question, reason, continuation, purpose string
	switch action {
	case "binding":
	case "reviewer":
		fs.StringVar(&kind, "kind", "", "")
		fs.StringVar(&member, "reviewer-id", "", "")
		fs.StringVar(&model, "model", "", "")
		fs.StringVar(&effort, "effort", "", "")
		fs.StringVar(&evidence, "evidence", "", "")
	case "ask":
		fs.StringVar(&kind, "kind", "", "")
		fs.StringVar(&question, "question", "", "")
		fs.StringVar(&reason, "reason", "", "")
		fs.StringVar(&continuation, "continuation", "", "")
		fs.StringVar(&purpose, "purpose-ref", "", "")
	default:
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if err := fs.Parse(argv[2:]); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	caller, id := auth.LocalCaller(), ports.TaskID(taskID)
	switch action {
	case "binding":
		return emit(opts, opts.Gateway.Call(ctx, caller, ports.OpBinding, map[string]any{"task_id": taskID}))
	case "reviewer":
		req := ports.ReviewerRequest{TaskID: id, MemberID: optionalString(member), Evidence: optionalString(evidence),
			Agent: ports.AgentSelection{Kind: ports.ProviderKind(kind), Model: optionalString(model), Effort: optionalString(effort)}}
		value, err := opts.Host.App.SetReviewer(ctx, caller, req)
		if err != nil {
			return emitValue(opts, value, err)
		}
		var detail struct {
			Reviewer json.RawMessage `json:"reviewer"`
		}
		if err := json.Unmarshal(value.Detail, &detail); err != nil {
			return emit(opts, envelope.Fail(ports.ErrInternal, "", nil))
		}
		return emitValue(opts, struct {
			ports.ControlReceipt
			Reviewer json.RawMessage `json:"reviewer"`
		}{value, detail.Reviewer}, nil)
	default:
		req := ports.AskRequest{TaskID: id, Kind: kind, Question: question, Reason: reason,
			Continuation: optionalString(continuation), PurposeRef: optionalString(purpose)}
		value, err := opts.Host.App.Ask(ctx, caller, req)
		return emitValue(opts, map[string]any{"request_id": value.ID, "task_id": value.TaskID, "state": value.State}, err)
	}
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func runNotificationPolicy(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("notification-policy", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	repo := fs.String("repo", "", "")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 || opts.Host == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	value, err := opts.Host.NotificationPolicy(ctx, *repo)
	return emitValue(opts, value, err)
}

func runSystemStatus(ctx context.Context, opts Options, argv []string) int {
	if len(argv) != 0 || opts.Host == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	value, err := opts.Host.SystemStatus(ctx, auth.LocalCaller())
	return emitValue(opts, value, err)
}
