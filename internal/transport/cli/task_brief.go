package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func isStatusSince(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--since" || a == "-since" || strings.HasPrefix(a, "--since=") || strings.HasPrefix(a, "-since=") {
			return true
		}
	}
	return false
}

func runTaskRead(ctx context.Context, opts Options, command string, args []string) int {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	bad := func() int { return emit(opts, envelope.Fail(ports.ErrUsage, "", nil)) }
	config := fs.String("config", "", "Read as this local config's stdio principal")
	var repo, taskID, event, since string
	var limit int
	var expand bool
	switch command {
	case "brief":
		fs.StringVar(&repo, "repo", "", "Repository checkout, or a configured repository alias with --config")
		fs.BoolVar(&expand, "expand", false, "Show more tasks and longer objective excerpts")
		fs.IntVar(&limit, "limit", 0, "Maximum number of tasks")
	case "status":
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			taskID, args = args[0], args[1:]
		}
		fs.StringVar(&taskID, "task-id", taskID, "Task whose changes to read")
		fs.StringVar(&since, "since", "", "Read events after an event ID, or 0 to replay")
		fs.IntVar(&limit, "limit", 0, "Maximum number of events")
	case "evidence":
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			event, args = args[0], args[1:]
		}
		fs.StringVar(&taskID, "task-id", "", "Bind a legacy numeric event ID to this task")
	}
	fs.Usage = func() {
		switch command {
		case "brief":
			_, _ = fmt.Fprintln(opts.Err, "Usage: ato brief [--repo .] [--expand] [--limit N] [--config FILE]")
		case "status":
			_, _ = fmt.Fprintln(opts.Err, "Usage: ato status TASK_ID --since EVENT_ID [--limit N] [--config FILE]")
		case "evidence":
			_, _ = fmt.Fprintln(opts.Err, "Usage: ato evidence EVENT_ID [--task-id TASK_ID] [--config FILE]")
		}
	}
	if err := fs.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return bad()
	}
	var repoSet, limitSet, taskSet bool
	fs.Visit(func(f *flag.Flag) {
		repoSet = repoSet || f.Name == "repo"
		limitSet = limitSet || f.Name == "limit"
		taskSet = taskSet || f.Name == "task-id"
	})
	if repoSet && repo == "" {
		return bad()
	}
	readArgs := map[string]any{}
	if limitSet {
		readArgs["limit"] = limit
	}
	var op ports.Operation
	switch command {
	case "brief":
		op = ports.OpTaskBrief
	case "status":
		op = ports.OpTaskChanges
		readArgs["task_id"], readArgs["since"] = taskID, since
	case "evidence":
		op = ports.OpTaskEvent
		readArgs["event_id"] = event
		if taskSet {
			readArgs["task_id"] = taskID
		}
	}
	if contract.CheckArguments(op, readArgs, contract.ArgumentSurface{LocalCLI: true}) != nil {
		return bad()
	}
	reader, ctx, caller, closeRead, err := openTaskReader(ctx, opts, *config)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeRead()
	switch command {
	case "brief":
		req := ports.TaskBriefRequest{Expand: expand, Limit: limit}
		if repo != "" {
			if *config == "" {
				req.LocalRepoPath = &repo
			} else {
				alias := ports.RepoAlias(repo)
				req.Repo = &alias
			}
		}
		value, err := reader.TaskBrief(ctx, caller, req)
		return emitValue(opts, value, err)
	case "status":
		value, err := reader.TaskChanges(ctx, caller, ports.TaskChangesRequest{Task: ports.TaskID(taskID), Since: since, Limit: limit})
		return emitValue(opts, value, err)
	default:
		value, err := reader.TaskEvent(ctx, caller, ports.TaskEventRequest{Task: ports.TaskID(taskID), Event: event})
		return emitValue(opts, value, err)
	}
}

func openTaskReader(ctx context.Context, opts Options, config string) (ports.TaskBriefReader, context.Context, ports.Caller, func(), error) {
	caller := auth.LocalCaller()
	if config == "" && opts.Gateway.Backend.OpenTasks == nil && !host.LayoutFromEnv().Embedded() {
		if opts.Host != nil && opts.Host.Queries != nil {
			return opts.Host.Queries, ctx, caller, func() {}, nil
		}
		if reader, ok := opts.Gateway.Backend.Queries.(ports.TaskBriefReader); ok {
			return reader, ctx, caller, func() {}, nil
		}
	}
	var cfg auth.Config
	if config != "" {
		var err error
		cfg, err = LoadServerConfig(ctx, config)
		if err != nil {
			return nil, ctx, caller, nil, err
		}
		p := cfg.Principals[cfg.StdioPrincipal]
		if p.Name == "" || p.Authority != ports.LocalAuthority {
			return nil, ctx, caller, nil, contract.Error(ports.ErrForbidden, nil)
		}
		ctx = auth.WithPrincipal(auth.WithConfig(ctx, cfg), p)
		caller = auth.NetworkCaller(p, ports.OriginREST, ports.LocalAuthority)
	}
	if host.LayoutFromEnv().Embedded() || opts.Gateway.Backend.OpenTasks != nil {
		svc := opts.Host
		closeService := func() {}
		if svc == nil {
			var err error
			svc, err = host.Bootstrap(ctx)
			if err != nil {
				return nil, ctx, caller, nil, err
			}
			closeService = func() { _ = svc.Close() }
		}
		if config != "" {
			if err := svc.ConfigureLocal(cfg); err != nil {
				closeService()
				return nil, ctx, caller, nil, err
			}
		}
		access, release, err := svc.Gateway.Backend.OpenTasks(ctx, caller, ports.OpStatus, nil)
		if err != nil {
			closeService()
			return nil, ctx, caller, nil, err
		}
		r, ok := access.Queries.(ports.TaskBriefReader)
		if !ok {
			_ = release()
			closeService()
			return nil, ctx, caller, nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		caller.Authority = ports.ClusterAuthority
		return r, ctx, caller, func() { _ = release(); closeService() }, nil
	}
	services, err := host.BootstrapReadOnly(ctx)
	if err != nil {
		return nil, ctx, caller, nil, err
	}
	if config != "" {
		services.ConfigureTaskReads(cfg)
	}
	return services.Queries, ctx, caller, func() { _ = services.Close() }, nil
}
