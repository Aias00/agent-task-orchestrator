package platform

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const execGate = "__ato_internal_process_gate_v1"
const execGateLimit = 16 << 20

const sandboxGate = "__ato_internal_sandbox_gate_v1"
const sandboxProbe = "__ato_internal_sandbox_probe_v1"

// The same native executable is invoked inside the sandbox. This runs before
// command registration or settings initialization and uses only supplied paths.
func init() {
	if len(os.Args) < 2 {
		return
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case execGate:
		if len(args) == 0 || !filepath.IsAbs(args[0]) {
			os.Exit(125)
		}
		control := os.NewFile(3, "dispatch")
		var env []string
		if err := gob.NewDecoder(io.LimitReader(control, execGateLimit)).Decode(&env); err != nil {
			os.Exit(125)
		}
		if err := control.Close(); err != nil {
			os.Exit(125)
		}
		if err := syscall.Exec(args[0], args, env); err != nil {
			fmt.Fprintln(os.Stderr, "ATO process exec:", err)
			os.Exit(126)
		}
		os.Exit(125)
	case sandboxGate:
		if runtime.GOOS == "linux" {
			if err := verifyLinuxGate(args); err == nil {
				if !filepath.IsAbs(args[6]) {
					sandboxExit("command path must be absolute")
				}
				if err = syscall.Exec(args[6], args[6:], os.Environ()); err != nil {
					sandboxExit("cannot execute sandbox command")
				}
			} else {
				sandboxExit(err.Error())
			}
		}
		sandboxExit("Linux sandbox gate is unavailable")
	case sandboxProbe:
		if err := runSandboxProbe(args); err != nil {
			sandboxExit(err.Error())
		}
		fmt.Println("ato-sandbox-probe-ok")
		os.Exit(0)
	}
}

func sandboxExit(detail string) {
	fmt.Fprintln(os.Stderr, "ATO Linux sandbox setup: "+detail)
	os.Exit(125)
}

// SandboxSetupFailure classifies runtime wrapper failures without leaking
// provider or sandbox path output into public capability receipts.
func SandboxSetupFailure(result ports.ProcessResult) bool {
	if result.Code == OK {
		return false
	}
	for _, line := range strings.Split(string(result.Stderr), "\n") {
		for _, prefix := range []string{"ATO Linux sandbox setup:", "bwrap:", "aa-exec:", "sandbox-exec:"} {
			if strings.HasPrefix(line, prefix) {
				return true
			}
		}
	}
	return false
}

func sandboxExecutable() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(self)
}

func readSmall(file *os.File, limit int64) ([]byte, error) {
	st, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errors.New("expected a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, errors.New("file exceeds limit")
	}
	return data, err
}

func runSandboxProbe(args []string) error {
	if len(args) != 5 && len(args) != 6 {
		return errors.New("invalid sandbox probe arguments")
	}
	work, run, outside := args[0], args[1], args[2]
	deny := func(err error) error {
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
			return nil
		}
		if err == nil {
			return errors.New("write unexpectedly permitted")
		}
		return err
	}
	if err := os.WriteFile(filepath.Join(run, "runtime-ok"), []byte("ok"), 0600); err != nil {
		return err
	}
	if len(args) == 6 {
		if data, err := os.ReadFile(outside); err != nil || string(data) != "probe" {
			return errors.New("read-only probe file is unavailable")
		}
		if _, err := os.Lstat(args[5]); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unauthorized host probe path is visible")
		}
	}
	if err := deny(os.WriteFile(outside, []byte("denied"), 0600)); err != nil {
		return err
	}
	normal := filepath.Join(work, "normal")
	if args[3] == string(ports.SandboxReadOnly) {
		return deny(os.WriteFile(normal, nil, 0600))
	}
	if args[3] != string(ports.SandboxWorkspaceWrite) {
		return errors.New("invalid probe sandbox mode")
	}
	if err := os.WriteFile(normal, []byte("ok"), 0600); err != nil {
		return err
	}
	nested := filepath.Join(work, "first", "later")
	if err := os.MkdirAll(nested, 0700); err != nil {
		return err
	}
	for _, name := range sensitiveComponents {
		path := filepath.Join(nested, strings.ToUpper(strings.ReplaceAll(name, "*", "local")))
		if err := deny(os.WriteFile(path, nil, 0600)); err != nil {
			return err
		}
	}
	if args[4] == "deny-links" {
		return deny(os.Link(normal, filepath.Join(work, "hardlink")))
	}
	return nil
}
