package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func workbenchURL() (*url.URL, error) {
	address := strings.TrimSpace(os.Getenv("ATO_WORKBENCH_URL"))
	if address == "" {
		dir := os.Getenv("XDG_CONFIG_HOME")
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			dir = filepath.Join(home, ".config")
		}
		data, err := os.ReadFile(filepath.Join(dir, "ato", "workbench-url"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		address = strings.TrimSpace(string(data))
		if err == nil && address == "" {
			return nil, errors.New("empty workbench-url file")
		}
	}
	if address == "" {
		address = "http://127.0.0.1:8765/workbench/board/"
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("workbench URL must be an absolute HTTP(S) address without embedded credentials")
	}
	return u, nil
}

func openWorkbench(ctx context.Context, opts Options, args []string) int {
	fs := flag.NewFlagSet("ato web", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	printURL := fs.Bool("print-url", false, "Print the workbench URL without launching a browser")
	var task, child, run string
	idFlag := func(dst *string, kind string) func(string) error {
		return func(value string) error {
			if *dst != "" || !contract.ValidID(value, kind) {
				return fmt.Errorf("expected a single valid %s ID", kind)
			}
			*dst = value
			return nil
		}
	}
	fs.Func("task-id", "Open a standalone or parent task by `ID`", idFlag(&task, "task"))
	fs.Func("child-task-id", "Select a child of --task-id by `ID`", idFlag(&child, "task"))
	fs.Func("run-id", "Select a run by `ID` (requires --task-id)", idFlag(&run, "run"))
	if err := fs.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if task == "" && (child != "" || run != "") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Provide --task-id with --child-task-id or --run-id.", nil))
	}
	if child != "" && child == task {
		return emit(opts, envelope.Fail(ports.ErrUsage, "The child task must differ from its parent.", nil))
	}
	board, err := workbenchURL()
	if err != nil {
		fmt.Fprintln(opts.Err, err)
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if task != "" {
		// Match the Workbench detail route without carrying over a saved
		// search, question occurrence or run from the configured board URL.
		board = board.JoinPath("tasks", task, child)
		board.RawQuery, board.ForceQuery, board.Fragment = "", false, ""
		if run != "" {
			board.RawQuery = url.Values{"run": {run}}.Encode()
		}
	}
	address := board.String()
	if *printURL {
		fmt.Fprintln(opts.Out, address)
		return 0
	}
	launcher := "xdg-open"
	if runtime.GOOS == "darwin" {
		launcher = "open"
	}
	if err := exec.CommandContext(ctx, launcher, address).Run(); err != nil {
		fmt.Fprintf(opts.Err, "Could not open the browser (%s): %v. Retry with --print-url to get the address.\n", launcher, err)
		return 1
	}
	return 0
}
