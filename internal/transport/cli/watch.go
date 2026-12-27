package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func watch(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	ndjson := fs.Bool("json", false, "write one activity event per line")
	interval := fs.Duration("interval", time.Second, "time between polls")
	fs.Usage = func() {
		fmt.Fprintln(opts.Err, "Usage: ato watch TASK_ID [--json] [--interval 1s]")
		fs.PrintDefaults()
	}
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		argv = append(append([]string{}, argv[1:]...), argv[0])
	}
	if err := fs.Parse(argv); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return envelope.ExitCode(ports.ErrUsage)
	}
	if fs.NArg() != 1 || *interval <= 0 {
		fs.Usage()
		return envelope.ExitCode(ports.ErrUsage)
	}
	args := map[string]any{"task_id": fs.Arg(0)}
	var previous string
	var reported time.Time
	encoder := json.NewEncoder(opts.Out)
	for {
		res := opts.Gateway.Call(ctx, auth.LocalCaller(), ports.OpActivity, args)
		if !res.OK {
			fmt.Fprintln(opts.Err, res.Error.Message)
			return envelope.ExitCode(res.Error.Code)
		}
		var page ports.ActivityPage
		if json.Unmarshal(res.Data, &page) != nil {
			return envelope.ExitCode(ports.ErrInternal)
		}
		s := page.Summary
		rounds := make([]string, 0, len(s.ReviewTrend))
		for _, r := range s.ReviewTrend {
			rounds = append(rounds, fmt.Sprintf("R%d(%d)", r.Round, r.FindingCount))
		}
		trend := strings.Join(rounds, " -> ")
		if trend == "" {
			trend = "-"
		}
		stage := s.Status
		if s.Stage != "" {
			stage += " " + s.Stage
		}
		if s.Step != "" {
			stage += "/" + s.Step
		}
		if s.Attempt > 0 {
			stage += fmt.Sprintf(" attempt=%d", s.Attempt)
		}
		stage += fmt.Sprintf("  checks=%d/%d  Review: %s", s.ChecksPassed, s.ChecksTotal, trend)
		idle := "unknown"
		if s.IdleSeconds != nil {
			idle = fmt.Sprintf("%ds", *s.IdleSeconds)
		}
		header := fmt.Sprintf("%s  elapsed=%ds  idle=%s", stage, s.ElapsedSeconds, idle)
		if !*ndjson && (previous != stage || time.Since(reported) >= 15*time.Second) {
			fmt.Fprintln(opts.Out, header)
			previous = stage
			reported = time.Now()
		}
		for _, e := range page.Events {
			if *ndjson {
				if encoder.Encode(e) != nil {
					return 1
				}
			} else {
				fmt.Fprintf(opts.Out, "%s [%s] %s\n", e.TS.Format(time.RFC3339), e.Actor, e.Summary)
			}
		}
		if page.NextCursor != "" {
			args["after_cursor"] = page.NextCursor
		}
		if page.HasMore {
			continue
		}
		if s.Terminal() {
			out := opts.Out
			if *ndjson {
				out = opts.Err
			}
			fmt.Fprintln(out, "Final:", header)
			return 0
		}
		select {
		case <-ctx.Done():
			return 130
		case <-time.After(*interval):
		}
	}
}
