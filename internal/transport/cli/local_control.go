package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func runForegroundClose(ctx context.Context, opts Options, argv []string) int {
	if len(argv) < 1 || opts.Host == nil || opts.Host.App == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	fs := flag.NewFlagSet("close-foreground", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	fs.Usage = func() {
		_, _ = opts.Err.Write([]byte("Usage: ato project close-foreground TASK_ID [options]\n"))
		fs.PrintDefaults()
	}
	required := map[string]string{
		"run-id": "Settled run ID of the stopped task", "operator": "Accountable operator's name or identifier",
		"delivery-repo": "Delivered repository reference", "commit": "Full delivery commit ID",
		"static-review": "Static review result and evidence reference",
		"product-tests": "Reported product test result (not_run, passed, failed)",
	}
	values := make(map[string]string, len(required))
	for name, help := range required {
		fs.Func(name, help, func(value string) error {
			if _, exists := values[name]; exists {
				return fmt.Errorf("--%s may only be supplied once", name)
			}
			values[name] = value
			return nil
		})
	}
	if argv[0] == "--help" || argv[0] == "-h" {
		fs.Usage()
		return 0
	}
	if err := fs.Parse(argv[1:]); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 || len(values) != len(required) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	delivery := ports.ForegroundDelivery{Operator: values["operator"], DeliveryRepo: values["delivery-repo"],
		DeliveryCommit: ports.GitOID(values["commit"]), StaticReview: values["static-review"], ProductTests: values["product-tests"]}
	value, err := opts.Host.App.CloseForeground(ctx, auth.LocalCaller(), ports.TaskID(argv[0]), ports.RunID(values["run-id"]), delivery)
	return emitValue(opts, value, err)
}

func runResumeWorktree(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 || opts.Host == nil || opts.Host.App == nil || !contract.ValidID(argv[0], "task") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	fs := flag.NewFlagSet("resume-worktree", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	child := fs.String("child-task-id", "", "Invalidated parent member")
	run := fs.String("run-id", "", "Stopped run whose worktree to reuse")
	key := fs.String("request-id", "", "Stable request key")
	if err := fs.Parse(argv[1:]); err != nil || fs.NArg() != 0 || !contract.ValidID(*child, "task") ||
		!contract.ValidID(*run, "run") || !contract.ValidRequestKey(*key) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	caller := auth.LocalCaller()
	ctx, attempt := ingress.Start(ctx, opts.Gateway.Backend.Ingress, caller, ingress.CLI, ports.OpResume)
	finish := func(res envelope.Result) int {
		return emit(opts, ingress.Finish(ctx, opts.Gateway.Backend.Ingress, attempt, res))
	}
	if ingress.Unavailable(ctx) {
		return finish(envelope.Fail(ports.ErrBusy, "", nil))
	}
	id, request := ports.TaskID(*child), ports.RequestKey(*key)
	target := ports.TaskTarget{TaskID: ports.TaskID(argv[0]), ChildTaskID: &id}
	receipt, err := opts.Host.App.Resume(ctx, caller, ports.ResumeRequest{
		Mutation: ports.Mutation{Target: target, Key: &request}, ReuseWorktree: ports.RunID(*run),
	})
	ports.BindIngress(ctx, receipt.Task, receipt.RunID, receipt.Command)
	if err != nil {
		return finish(envelope.FromError(err))
	}
	return finish(envelope.OK(receipt))
}

func runProjectControl(ctx context.Context, opts Options, argv []string) int {
	caller := auth.LocalCaller()
	store := opts.Gateway.Backend.Ingress
	action := argv[0]
	if opts.Gateway.Backend.OpenTasks != nil {
		return runEnrolledControl(ctx, opts, argv)
	}
	var attempt *ports.IngressAttempt
	if action == "recheck" || action == "land" {
		ctx, attempt = ingress.Start(ctx, store, caller, ingress.CLI, ports.Operation(action))
	}
	finish := func(res envelope.Result) int {
		return emit(opts, ingress.Finish(ctx, store, attempt, res))
	}
	if opts.Host == nil || opts.Host.App == nil || len(argv) < 2 || !contract.ValidID(argv[1], "task") {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	id := ports.TaskID(argv[1])
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var forceReview bool
	var child, run, product string
	if action == "recheck" {
		fs.StringVar(&child, "child-task-id", "", "Revalidate a retained parent member")
		fs.StringVar(&run, "run-id", "", "Original member run")
		fs.StringVar(&product, "product-id", "", "Original pinned product")
	}
	option := "checks-only"
	if action == "land" {
		option = "push"
		fs.BoolVar(&forceReview, "force-review", false, "Land a stopped or blocked product with passing command checks")
	}
	if action == "cleanup" {
		option = "confirm"
	}
	yes := fs.Bool(option, false, "")
	if err := fs.Parse(argv[2:]); err != nil || fs.NArg() != 0 {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	if action == "cleanup" {
		if !*yes {
			value, err := opts.Host.App.ProjectCleanup(ctx, caller, ports.CleanupRequest{TaskID: id})
			return emitValue(opts, value, err)
		}
		ctx, attempt = ingress.Start(ctx, store, caller, ingress.CLI, ports.OpCleanup)
	}
	if ingress.Unavailable(ctx) {
		return finish(envelope.Fail(ports.ErrBusy, "", nil))
	}
	if action == "recheck" || action == "land" {
		var value ports.ControlReceipt
		var err error
		if action == "land" {
			value, err = opts.Host.App.Land(ctx, caller, ports.LandRequest{TaskID: id, Push: *yes, ForceReview: forceReview})
		} else {
			req := ports.RecheckRequest{TaskID: id, ChecksOnly: *yes}
			// Even explicitly empty selectors must not fall back to a new final run.
			var selected bool
			fs.Visit(func(f *flag.Flag) { selected = selected || f.Name != "checks-only" })
			if selected {
				if *yes || !contract.ValidID(child, "task") || !contract.ValidID(run, "run") || !contract.ValidProduct(ports.ProductID(product)) {
					return finish(envelope.Fail(ports.ErrUsage, "", nil))
				}
				req.Retained = &ports.RetainedProductTarget{ChildTaskID: ports.TaskID(child), RunID: ports.RunID(run), ProductID: ports.ProductID(product)}
			}
			value, err = opts.Host.App.Recheck(ctx, caller, req)
		}
		ports.BindIngress(ctx, value.Task, value.RunID, value.Command)
		if err != nil {
			return finish(envelope.FromError(err))
		}
		contract.NoteUnkeyed(ctx)
		return finish(envelope.OK(value))
	}
	value, err := opts.Host.App.ProjectCleanup(ctx, caller, ports.CleanupRequest{TaskID: id, Confirm: true})
	if receipt, ok := value.(ports.ControlReceipt); ok {
		ports.BindIngress(ctx, receipt.Task, receipt.RunID, receipt.Command)
	}
	if err != nil {
		return finish(envelope.FromError(err))
	}
	contract.NoteUnkeyed(ctx)
	return finish(envelope.OK(value))
}

func runAgent(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if opts.Gateway.Backend.OpenTasks != nil {
		return runEnrolledControl(ctx, opts, argv)
	}
	caller := auth.LocalCaller()
	store := opts.Gateway.Backend.Ingress
	var attempt *ports.IngressAttempt
	switch argv[0] {
	case "reviewer":
		ctx, attempt = ingress.Start(ctx, store, caller, ingress.CLI, ports.OpSetReviewer)
	case "ask":
		ctx, attempt = ingress.Start(ctx, store, caller, ingress.CLI, ports.OpAsk)
	}
	finish := func(res envelope.Result) int {
		return emit(opts, ingress.Finish(ctx, store, attempt, res))
	}
	if opts.Host == nil || opts.Host.App == nil || len(argv) < 2 || !contract.ValidID(argv[1], "task") {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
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
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	if err := fs.Parse(argv[2:]); err != nil || fs.NArg() != 0 {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	id := ports.TaskID(taskID)
	if ingress.Unavailable(ctx) {
		return finish(envelope.Fail(ports.ErrBusy, "", nil))
	}
	switch action {
	case "binding":
		return emit(opts, opts.Gateway.Call(ctx, caller, ports.OpBinding, map[string]any{"task_id": taskID}))
	case "reviewer":
		req := ports.ReviewerRequest{TaskID: id, MemberID: optionalString(member), Evidence: optionalString(evidence),
			Agent: ports.AgentSelection{Kind: ports.ProviderKind(kind), Model: optionalString(model), Effort: optionalString(effort)}}
		value, err := opts.Host.App.SetReviewer(ctx, caller, req)
		if err != nil {
			return finish(envelope.FromError(err))
		}
		contract.NoteUnkeyed(ctx)
		ports.BindIngress(ctx, value.Task, value.RunID, value.Command)
		var detail struct {
			Reviewer json.RawMessage `json:"reviewer"`
		}
		if err := json.Unmarshal(value.Detail, &detail); err != nil {
			return finish(envelope.Fail(ports.ErrInternal, "", nil))
		}
		return finish(envelope.OK(struct {
			ports.ControlReceipt
			Reviewer json.RawMessage `json:"reviewer"`
		}{value, detail.Reviewer}))
	default:
		req := ports.AskRequest{TaskID: id, Kind: kind, Question: question, Reason: reason,
			Continuation: optionalString(continuation), PurposeRef: optionalString(purpose)}
		value, err := opts.Host.App.Ask(ctx, caller, req)
		if err != nil {
			return finish(envelope.FromError(err))
		}
		contract.NoteUnkeyed(ctx)
		ports.BindIngress(ctx, ports.TaskBinding{ID: value.TaskID}, value.RunID, nil)
		return finish(envelope.OK(map[string]any{"request_id": value.ID, "task_id": value.TaskID, "state": value.State}))
	}
}

// Preserve the ordinary positional form and share the controller's
// field parser, key validation and admission path with the historical verbs.
func runEnrolledControl(ctx context.Context, opts Options, argv []string) int {
	if len(argv) < 2 || !contract.ValidID(argv[1], "task") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	verb := argv[0]
	switch verb {
	case "reviewer":
		verb = "set-reviewer"
	case "land", "recheck", "cleanup", "ask", "binding":
	default:
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	for _, raw := range argv[2:] {
		key, _, _ := strings.Cut(raw, "=")
		if key == "-config" || key == "--config" || key == "-task-id" || key == "--task-id" {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
	}
	return runCluster(ctx, opts, append([]string{verb, "--task-id", argv[1]}, argv[2:]...))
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
	var task *ports.TaskID
	fs.Func("task-id", "exact local task ID", func(value string) error {
		task = new(ports.TaskID(value))
		return nil
	})
	mute := fs.Bool("mute-failures", false, "mute failure notices for the selected task")
	unmute := fs.Bool("unmute-failures", false, "unmute failure notices for the selected task")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 || opts.Host == nil ||
		*mute && *unmute || task == nil && (*mute || *unmute) || task != nil && *repo != "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if task != nil {
		var set *bool
		if *mute || *unmute {
			set = mute
		}
		value, err := opts.Host.TaskNotificationPolicy(ctx, *task, set)
		return emitValue(opts, value, err)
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

func runNotificationStats(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("notification-stats", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	sinceText := fs.String("since", "", "inclusive RFC3339 timestamp (default 7 days before --until)")
	untilText := fs.String("until", "", "exclusive RFC3339 timestamp (default now)")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	now := time.Now().UTC()
	until := now
	var err error
	if *untilText != "" {
		until, err = time.Parse(time.RFC3339, *untilText)
		if err != nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "Invalid --until timestamp.", nil))
		}
	}
	since := until.AddDate(0, 0, -7)
	if *sinceText != "" {
		since, err = time.Parse(time.RFC3339, *sinceText)
		if err != nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "Invalid --since timestamp.", nil))
		}
	}
	if !since.Before(until) || until.After(now) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Expected --since before --until, through the present.", nil))
	}
	s := opts.Host
	if s == nil {
		s, err = host.BootstrapReadOnly(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer s.Close()
	}
	value, err := s.NotificationStats(ctx, auth.LocalCaller(), since, until, now)
	return emitValue(opts, value, err)
}
