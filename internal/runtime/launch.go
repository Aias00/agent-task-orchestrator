package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

// ExecutorArgument is intercepted by the composition root before CLI parsing.
// The private inherited pipe supplies only launch settings. The child reloads
// the authoritative task and run from storage before claiming either.
const ExecutorArgument = "__ato_internal_executor_v1"

type launchOptions struct {
	Task             ports.TaskID `json:"task_id"`
	Run              ports.RunID  `json:"run_id"`
	Spec             ports.SHA256 `json:"spec_sha256"`
	ChecksOnly       bool         `json:"checks_only"`
	VerificationOnly bool         `json:"verification_only"`
}

type Launcher struct {
	Rows        ports.TaskRows
	Runs        ports.LocalRunTx
	Inspector   ports.ProcessInspector
	Locks       ports.HostLocks
	RuntimeRoot string
	Executable  string
	// Explicit host environment for the executor. The composition root strips
	// transport secrets and configures the exact state roots before injecting it.
	Environment []string
}

var _ ports.RunLauncher = (*Launcher)(nil)

func runDirectory(root string, task ports.TaskID, run ports.RunID) (string, error) {
	if !filepath.IsAbs(root) || !contract.ValidID(string(task), "task") || !contract.ValidID(string(run), "run") {
		return "", invalid(ports.ErrInvalidID)
	}
	return filepath.Join(root, string(task), string(run)), nil
}

func privateDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	// The frozen host root may itself use a platform alias (/var on macOS).
	root, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(path)))
	if err != nil {
		return err
	}
	expected := filepath.Join(root, filepath.Base(filepath.Dir(path)), filepath.Base(path))
	if actual != expected {
		return invalid(ports.ErrInvalidEvidence)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return invalid(ports.ErrInvalidEvidence)
	}
	return nil
}

func openPrivateLog(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	var stat unix.Stat_t
	if err != nil || unix.Fstat(fd, &stat) != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || stat.Nlink != 1 {
		file.Close()
		return nil, invalid(ports.ErrInvalidEvidence)
	}
	return file, nil
}

func (l *Launcher) Launch(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
	ctx, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	path, err := runDirectory(l.RuntimeRoot, p.Task.ID, p.RunID)
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	if l.Environment == nil || !filepath.IsAbs(l.Executable) {
		return launchFailure(ports.EffectNotIssued, invalid(ports.ErrUnsupportedCapability))
	}
	if err = privateDirectory(path); err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	lease, err := l.Locks.Acquire(ctx, filepath.Join(path, "launch.lock"), true)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	defer lease.Release()
	r, err := l.Rows.Run(ctx, p.RunID)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	if r.Binding.Task.ID != p.Task.ID {
		return launchFailure(ports.EffectUnknown, invalid(ports.ErrBindingChanged))
	}
	if r.State != ports.RunLaunching || r.Stop || r.Executor != nil {
		return l.ReconcileLaunch(ctx, p)
	}
	// Keep an immutable launch reservation for this run. If the host dies
	// between spawning and recording its identity, only reconciliation is
	// permitted. A fresh run comes from an explicit control operation.
	if err = reserveLaunch(path, p); err != nil {
		if errors.Is(err, os.ErrExist) {
			return l.ReconcileLaunch(ctx, p)
		}
		return launchFailure(ports.EffectUnknown, err)
	}
	return l.spawn(ctx, p, path)
}

func (l *Launcher) spawn(ctx context.Context, p ports.RunPreparation, path string) (ports.LaunchReceipt, error) {
	payload, err := json.Marshal(launchOptions{
		Task: p.Task.ID, Run: p.RunID, Spec: p.Frozen.Digest, ChecksOnly: p.ChecksOnly, VerificationOnly: p.VerificationOnly,
	})
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	log, err := openPrivateLog(filepath.Join(path, "runner.log"))
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	defer log.Close()
	read, write, err := os.Pipe()
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	defer read.Close()
	defer write.Close()
	cmd := exec.Command(l.Executable, ExecutorArgument, string(p.Task.ID), string(p.RunID))
	cmd.ExtraFiles = []*os.File{read}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = make([]string, 0, len(l.Environment))
	for _, kv := range l.Environment {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID", "ATO_ACTOR_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = ctx.Err(); err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	if err = cmd.Start(); err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	read.Close()
	// Reap on this host when it remains alive. The new session and file-backed
	// streams allow ordinary parent exit without cancelling or breaking the run.
	defer func() { go func() { _ = cmd.Wait() }() }()
	identity, err := l.Inspector.Identify(ctx, cmd.Process.Pid)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	if err = l.Runs.MarkRunStarted(ctx, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, Identity: identity}); err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	// EOF without the complete object cannot release the child. No execution
	// starts before MarkRunStarted commits the host-observed PID and birth.
	end, _ := ctx.Deadline()
	if err = write.SetWriteDeadline(end); err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	n, err := write.Write(payload)
	if err != nil || n != len(payload) {
		return launchFailure(ports.EffectUnknown, errors.Join(err, io.ErrShortWrite))
	}
	if err = write.Close(); err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	return ports.LaunchReceipt{State: ports.EffectApplied, Process: &identity}, nil
}

func launchFailure(state ports.EffectState, err error) (ports.LaunchReceipt, error) {
	code := ports.ErrExecutionUnknown
	if state == ports.EffectNotIssued {
		code = ports.ErrLaunchFailed
	}
	return ports.LaunchReceipt{State: state, Reason: &code}, err
}

func (l *Launcher) ReconcileLaunch(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
	ctx, cancel := short(ctx)
	defer cancel()
	r, err := l.Rows.Run(ctx, p.RunID)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	if r.Binding.Task.ID != p.Task.ID {
		return launchFailure(ports.EffectUnknown, invalid(ports.ErrBindingChanged))
	}
	if r.State == ports.RunSettled && r.Executor != nil {
		return ports.LaunchReceipt{State: ports.EffectApplied, Process: r.Executor, Reason: r.Reason}, nil
	}
	if r.Stop && r.Executor == nil {
		code := ports.ErrStopped
		return ports.LaunchReceipt{State: ports.EffectRejected, Reason: &code}, nil
	}
	if r.Executor != nil {
		observation, err := l.Inspector.Inspect(ctx, *r.Executor)
		if err != nil {
			return launchFailure(ports.EffectUnknown, err)
		}
		if observation.Disposition == ports.ProcessLive {
			// Registration precedes the release of the launch gate. Either the
			// child owns the run now or its outcome is still outstanding.
			return ports.LaunchReceipt{State: ports.EffectPrepared, Process: r.Executor}, nil
		}
	}
	return launchFailure(ports.EffectUnknown, nil)
}

// ServeExecutor executes the private child entry. Bootstrap supplies the same
// storage, platform, provider and verification ports used for local admission.
func ServeExecutor(ctx context.Context, argv []string, rows ports.TaskRows, executor ports.RunExecutor) (bool, error) {
	if len(argv) == 0 || argv[0] != ExecutorArgument {
		return false, nil
	}
	if len(argv) != 3 {
		return true, invalid(ports.ErrUsage)
	}
	if err := unix.SetNonblock(3, true); err != nil {
		return true, err
	}
	gate := os.NewFile(3, "executor-launch-gate")
	if gate == nil {
		return true, invalid(ports.ErrInvalidEvidence)
	}
	defer gate.Close()
	if err := gate.SetReadDeadline(time.Now().Add(shortCall)); err != nil {
		return true, err
	}
	data, err := io.ReadAll(io.LimitReader(gate, 4097))
	if err != nil {
		return true, err
	}
	var opt launchOptions
	if len(data) > 4096 || json.Unmarshal(data, &opt) != nil || string(opt.Task) != argv[1] || string(opt.Run) != argv[2] ||
		!contract.ValidID(argv[1], "task") || !contract.ValidID(argv[2], "run") || !contract.ValidSHA(opt.Spec) {
		return true, invalid(ports.ErrInvalidEvidence)
	}
	call, cancel := short(ctx)
	task, err := rows.Task(call, opt.Task)
	if err != nil {
		cancel()
		return true, err
	}
	run, err := rows.Run(call, opt.Run)
	cancel()
	if err != nil {
		return true, err
	}
	if task.Spec.Digest != opt.Spec || run.Binding.Task.ID != opt.Task || run.State != ports.RunRunning ||
		run.Executor == nil || run.Executor.PID != os.Getpid() || run.Stop {
		return true, invalid(ports.ErrBindingChanged)
	}
	return true, executor.Execute(ctx, ports.RunPreparation{
		Task: task.Summary.Task, RunID: opt.Run, Kind: run.Kind, Frozen: task.Spec, Worktree: task.Worktree,
		ChecksOnly: opt.ChecksOnly, VerificationOnly: opt.VerificationOnly,
	})
}

func reserveLaunch(path string, p ports.RunPreparation) error {
	payload, err := json.Marshal(launchOptions{Task: p.Task.ID, Run: p.RunID, Spec: p.Frozen.Digest,
		ChecksOnly: p.ChecksOnly, VerificationOnly: p.VerificationOnly})
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(path, "launch.intent"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err = file.Write(payload); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
