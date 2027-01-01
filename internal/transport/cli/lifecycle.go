package cli

import (
	"context"
	"flag"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func isFullTrace(argv []string) bool {
	for _, arg := range argv {
		if arg == "--full" {
			return true
		}
	}
	return false
}

func traceFlags(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("trace", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var task, child, id, run, source, consumer, authority string
	if len(argv) != 0 && !strings.HasPrefix(argv[0], "-") {
		task, argv = argv[0], argv[1:]
	}
	fs.StringVar(&task, "task-id", task, "")
	fs.StringVar(&child, "child-task-id", "", "member of the selected parent task")
	fs.StringVar(&id, "ingress", "", "")
	fs.StringVar(&run, "run-id", "", "")
	fs.StringVar(&source, "source", "", "")
	fs.StringVar(&authority, "task-source", "", "configured task authority")
	fs.StringVar(&consumer, "consumer", "", "")
	var kinds []string
	fs.Func("event-kind", "Filter the structured timeline by comma-separated event kinds. Repeat to add kinds.", func(value string) error {
		kinds = append(kinds, strings.Split(value, ",")...)
		return nil
	})
	fs.String("page-cursor", "", "Continue a structured timeline with the same event kinds.")
	cursor := fs.Int64("cursor", 0, "")
	limit := fs.Int("limit", 50, "")
	full := fs.Bool("full", false, "")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	args := map[string]any{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "cursor", "limit", "page-cursor", "run-id":
			args[strings.ReplaceAll(f.Name, "-", "_")] = f.Value.(flag.Getter).Get()
		}
	})
	caller := auth.LocalCaller()
	qualified := visitedFlag(fs, "task-source") || strings.Contains(task, ":") || strings.Contains(child, ":")
	if qualified && opts.Gateway.Backend.ResolveTaskLink != nil {
		address := map[string]any{"task_id": task}
		if child != "" {
			address["child_task_id"] = child
		}
		if authority != "" {
			address["source"] = authority
		}
		native, err := opts.Gateway.MigratedTaskLink(ctx, address)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if native != nil {
			task, _ = native["task_id"].(string)
			child, _ = native["child_task_id"].(string)
			qualified = false
		}
	}
	if opts.Gateway.Backend.OpenTasks != nil && !qualified {
		b, closeSession, err := opts.Gateway.Backend.OpenTasks(ctx, caller, ports.OpTrace, nil)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer closeSession()
		opts.Gateway = &gateway.Gateway{Backend: b}
		caller.Authority = ports.ClusterAuthority
	}
	if qualified || visitedFlag(fs, "child-task-id") && caller.Authority != ports.ClusterAuthority {
		if id != "" || source != "" || consumer != "" || *full || task == "" ||
			visitedFlag(fs, "task-source") && authority == "" {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		args["task_id"] = task
		if visitedFlag(fs, "child-task-id") {
			args["child_task_id"] = child
		}
		if len(kinds) != 0 {
			args["event_kinds"] = kinds
		}
		return querySources(ctx, opts, os.Getenv(sourcesEnv), authority, ports.OpTrace, args, false)
	}
	if len(kinds) != 0 || args["page_cursor"] != nil || visitedFlag(fs, "child-task-id") {
		if id != "" || source != "" || consumer != "" || *full {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		if _, err := contract.NormalizeEventKinds(kinds); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if opts.Gateway.Backend.Queries == nil {
			services, err := host.BootstrapReadOnly(ctx)
			if err != nil {
				return emit(opts, envelope.FromError(err))
			}
			defer services.Close()
			opts.Gateway = services.Gateway
		}
		if child != "" {
			args["child_task_id"] = child
		}
		if task == "" && contract.ValidID(run, "run") {
			reader, ok := opts.Gateway.Backend.Queries.(ports.LifecycleReader)
			if !ok {
				return emit(opts, envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
			}
			resolved, err := reader.LifecycleTask(ctx, caller, ports.RunID(run))
			if err != nil {
				return emit(opts, envelope.FromError(err))
			}
			task = string(resolved)
		}
		args["task_id"] = task
		if len(kinds) != 0 {
			args["event_kinds"] = kinds
		}
		gw := *opts.Gateway
		gw.Backend.Ingress = nil
		return emit(opts, gw.Call(ctx, caller, ports.OpTrace, args))
	}
	if opts.Gateway.Backend.Queries == nil && opts.Gateway.Backend.Ingress == nil {
		services, err := host.BootstrapTraceReadOnly(ctx)
		if err == nil {
			defer services.Close()
			opts.Gateway = services.Gateway
		} else if id == "" {
			return emit(opts, envelope.FromError(err))
		} else {
			store, openErr := sqlite.OpenTraceIngressReadOnly(ctx, host.LayoutFromEnv().RequestsDB, contract.Codec{})
			if openErr != nil {
				if contract.PublicError(openErr).Code == ports.ErrForbidden {
					err = openErr
				}
				return emit(opts, envelope.FromError(err))
			}
			defer store.Close()
			opts.Gateway.Backend.Ingress = store
		}
	}
	return emit(opts, lifecycle(ctx, opts.Gateway, caller, traceOptions{
		Task: task, Ingress: id, Run: run, Source: source, Consumer: consumer, Cursor: *cursor, Limit: *limit,
	}, true))
}

type traceOptions struct {
	Task, Ingress, Run, Source, Consumer string
	Cursor                               int64
	Limit                                int
}

func lifecycle(ctx context.Context, gw *gateway.Gateway, c ports.Caller, args traceOptions, internal bool) envelope.Result {
	if (args.Consumer != "") != (args.Source == "receipts") || args.Limit < 1 || args.Limit > 100 || args.Cursor < 0 || args.Cursor > 0 && args.Source == "" {
		return envelope.Fail(ports.ErrUsage, "", nil)
	}
	if args.Ingress != "" {
		if args.Task != "" || args.Run != "" || args.Source != "" || !contract.ValidID(args.Ingress, "ingress") {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		if gw.Backend.Ingress == nil {
			return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
		}
		row, err := gw.Backend.Ingress.ReadIngress(ctx, args.Ingress)
		if err != nil {
			return envelope.FromError(err)
		}
		authority := c.Authority
		if gw.Backend.IngressAuthority != "" {
			authority = gw.Backend.IngressAuthority
		}
		if row.Authority != authority && !(internal && row.Principal == "") ||
			!internal && (row.Principal == "" || row.Principal != c.Principal || row.Outcome == "rejected") {
			return envelope.Fail(ports.ErrNotFound, "", nil)
		}
		if !internal {
			req := ports.AuthorityRequest{Caller: c, Operation: ports.OpTrace}
			if row.TaskID != "" {
				req.Task = &ports.TaskTarget{TaskID: row.TaskID}
			} else if row.Repository != "" {
				// Submission failures without a task are visible only to the
				// authenticated principal while it still has the recorded grant.
				p, _ := auth.PrincipalFromContext(ctx)
				if !p.Repos[row.Repository] {
					return envelope.Fail(ports.ErrNotFound, "", nil)
				}
				req.Repo = &row.Repository
			}
			if _, err := gw.Backend.Authorizer.Authorize(ctx, req); err != nil {
				return envelope.FromError(err)
			}
		}
		if resolver, ok := gw.Backend.Queries.(interface {
			ResolveIngress(context.Context, ports.Caller, ports.IngressAttempt) (ports.IngressAttempt, error)
		}); ok {
			if resolved, err := resolver.ResolveIngress(ctx, c, row); err == nil {
				row = resolved
			}
		}
		return envelope.OK(row)
	}
	reader, ok := gw.Backend.Queries.(ports.LifecycleReader)
	if !ok {
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	q := ports.LifecycleRequest{TaskID: ports.TaskID(args.Task), Source: args.Source, Cursor: args.Cursor, Limit: args.Limit}
	switch q.Source {
	case "", "runtime", "dag", "commands", "controller", "ingress", "streams", "receipts":
	default:
		stream, ok := strings.CutPrefix(q.Source, "node:")
		if id, err := strconv.ParseInt(stream, 10, 64); !ok || err != nil || id < 1 {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
	}
	if args.Run != "" {
		if args.Source == "receipts" {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		if !contract.ValidID(args.Run, "run") {
			return envelope.Fail(ports.ErrInvalidID, "", nil)
		}
		run := ports.RunID(args.Run)
		task, err := reader.LifecycleTask(ctx, c, run)
		if err != nil {
			return envelope.FromError(err)
		}
		if q.TaskID != "" && q.TaskID != task {
			return envelope.Fail(ports.ErrNotFound, "", nil)
		}
		q.TaskID, q.RunID = task, &run
	}
	if !contract.ValidID(string(q.TaskID), "task") {
		return envelope.Fail(ports.ErrInvalidID, "", nil)
	}
	view, err := reader.Lifecycle(ctx, c, q)
	if err != nil {
		return envelope.FromError(err)
	}
	if q.Source == "receipts" {
		if view.Kind != ports.ParentTask || !contract.ValidRequestKey(args.Consumer) {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		receipts, err := gw.Backend.Queries.Receipts(ctx, c, ports.ReceiptsRequest{ParentID: view.TaskID,
			Consumer: args.Consumer, Page: ports.InputPage{Cursor: &q.Cursor, Limit: &q.Limit}})
		if err != nil {
			return envelope.FromError(err)
		}
		page := ports.LifecyclePage{Entries: []ports.LifecycleEntry{}}
		if receipts.HasMore {
			page.Next = &receipts.NextCursor
		}
		for _, r := range receipts.Receipts {
			task := view.TaskID
			if r.ChildID != nil {
				task = *r.ChildID
			}
			page.Entries = append(page.Entries, ports.LifecycleEntry{Cursor: r.Cursor, EventID: r.ID, TaskID: task,
				RunID: r.RunID, Kind: r.Kind, At: r.At, Facts: map[string]any{"acknowledged": r.Acknowledged, "generation": r.Generation}})
		}
		view.Sources[q.Source] = page
	}
	if q.Source == "ingress" && gw.Backend.Ingress == nil {
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	if gw.Backend.Ingress != nil && (q.Source == "" || q.Source == "ingress") {
		tasks := []ports.TaskID{q.TaskID}
		if view.ParentID != nil {
			tasks = append(tasks, *view.ParentID)
		}
		principal := c.Principal
		authority := c.Authority
		if gw.Backend.IngressAuthority != "" {
			authority = gw.Backend.IngressAuthority
		}
		if c == auth.LocalCaller() || authority == ports.LocalAuthority && c.Origin == ports.OriginCLI && c.Principal == auth.LocalCaller().Principal {
			principal = ""
		}
		view.Ingress, err = gw.Backend.Ingress.TaskIngress(ctx, tasks, principal, authority, q.Cursor, q.Limit+1)
		if err != nil {
			return envelope.FromError(err)
		}
		if len(view.Ingress) > q.Limit {
			cursor := view.Ingress[q.Limit-1].Cursor
			view.Ingress, view.IngressNext = view.Ingress[:q.Limit], &cursor
		}
	}
	return envelope.OK(view)
}

// RunWithIngressOnly records run bootstrap failures when
// the request ledger is readable but task services could not be opened.
func RunWithIngressOnly(ctx context.Context, opts Options, argv []string, bootstrapErr error) (int, bool) {
	if len(argv) == 0 || argv[0] != "run" {
		return 0, false
	}
	opts = opts.withDefaults()
	layout := host.LayoutFromEnv()
	if layout.Embedded() {
		return 0, false
	}
	call, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	defer cancel()
	store, err := sqlite.OpenRequests(call, layout.RequestsDB, contract.Codec{}, false)
	if err != nil {
		return 0, false
	}
	defer store.Close()
	if err := store.EnsureIngress(call); err != nil {
		return 0, false
	}
	trace, attempt := ingress.Start(ctx, store, auth.LocalCaller(), ingress.CLI, ports.OpSubmit)
	return emit(opts, ingress.Finish(trace, store, attempt, envelope.FromError(bootstrapErr))), true
}
