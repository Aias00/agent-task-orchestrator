package cli

import (
	"context"
	"flag"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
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
	var task, id, run, source, consumer string
	if len(argv) != 0 && !strings.HasPrefix(argv[0], "-") {
		task, argv = argv[0], argv[1:]
	}
	fs.StringVar(&task, "task-id", task, "")
	fs.StringVar(&id, "ingress", "", "")
	fs.StringVar(&run, "run-id", "", "")
	fs.StringVar(&source, "source", "", "")
	fs.StringVar(&consumer, "consumer", "", "")
	cursor := fs.Int64("cursor", 0, "")
	limit := fs.Int("limit", 50, "")
	fs.Bool("full", false, "")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	args := traceOptions{Task: task, Ingress: id, Run: run, Source: source, Consumer: consumer, Cursor: *cursor, Limit: *limit}
	return emit(opts, lifecycle(ctx, opts.Gateway, auth.LocalCaller(), args, true))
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
		if row.Authority != c.Authority && !(internal && row.Principal == "") ||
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
		if c == auth.LocalCaller() {
			principal = ""
		}
		view.Ingress, err = gw.Backend.Ingress.TaskIngress(ctx, tasks, principal, c.Authority, q.Cursor, q.Limit+1)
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

// RunWithIngressOnly handles queries and records run bootstrap failures when
// the request ledger is readable but task services could not be opened.
func RunWithIngressOnly(ctx context.Context, opts Options, argv []string, bootstrapErr error) (int, bool) {
	if len(argv) == 0 || argv[0] != "run" && (argv[0] != "trace" || len(argv) < 2 || argv[1] != "--ingress") {
		return 0, false
	}
	opts = opts.withDefaults()
	layout := host.LayoutFromEnv()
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
	if argv[0] == "trace" {
		opts.Gateway.Backend.Ingress = store
		return traceFlags(ctx, opts, argv[1:]), true
	}
	trace, attempt := ingress.Start(ctx, store, auth.LocalCaller(), ingress.CLI, ports.OpSubmit)
	return emit(opts, ingress.Finish(trace, store, attempt, envelope.FromError(bootstrapErr))), true
}
