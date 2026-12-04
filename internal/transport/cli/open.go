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

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func workbenchURL() (string, error) {
	address := strings.TrimSpace(os.Getenv("ATO_WORKBENCH_URL"))
	if address == "" {
		dir := os.Getenv("XDG_CONFIG_HOME")
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			dir = filepath.Join(home, ".config")
		}
		data, err := os.ReadFile(filepath.Join(dir, "ato", "workbench-url"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		address = strings.TrimSpace(string(data))
		if err == nil && address == "" {
			return "", errors.New("empty workbench-url file")
		}
	}
	if address == "" {
		return "http://127.0.0.1:8765/workbench/board/", nil
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("workbench URL must be an absolute HTTP(S) address without embedded credentials")
	}
	return u.String(), nil
}

func openWorkbench(ctx context.Context, opts Options, args []string) int {
	fs := flag.NewFlagSet("ato open", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	printURL := fs.Bool("print-url", false, "Print the workbench URL without launching a browser")
	if err := fs.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	address, err := workbenchURL()
	if err != nil {
		fmt.Fprintln(opts.Err, err)
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if *printURL {
		fmt.Fprintln(opts.Out, address)
		return 0
	}
	launcher := "xdg-open"
	if runtime.GOOS == "darwin" {
		launcher = "open"
	}
	if err := exec.CommandContext(ctx, launcher, address).Run(); err != nil {
		fmt.Fprintf(opts.Err, "Could not open the browser (%s): %v. Use ato open --print-url to get the address.\n", launcher, err)
		return 1
	}
	return 0
}
