package platform

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const (
	OK            ports.ErrorCode = "OK"
	ProcessError  ports.ErrorCode = "PROCESS_ERROR"
	defaultOutput                 = 8 * 1024 * 1024
)

type Executor struct{ Inspector Inspector }

var _ ports.Exec = Executor{}

// ErrStopObservation distinguishes a short control read from the deadline of
// the process itself. Keep database error text out of process diagnostics.
var ErrStopObservation = errors.New("STOP observation failed")

// A short query can expire while the caller is still live. Do not retry
// cancellation, loss of authority or any other policy/storage failure.
func stopReadFailure(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return nil
	}
	var api *ports.APIError
	if errors.As(err, &api) {
		if api.Code == ports.ErrBusy {
			return errors.Join(ErrStopObservation, &ports.APIError{Code: ports.ErrBusy})
		}
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(ErrStopObservation, context.DeadlineExceeded)
	}
	return nil
}

func checkStop(ctx context.Context, hooks ports.ExecHooks) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if hooks.Stop == nil {
		return false, nil
	}
	stop, err := hooks.Stop(ctx)
	if stop {
		return true, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if failure := stopReadFailure(err); failure != nil {
		return false, failure
	}
	return false, err
}

// PollStop is for an already dispatched process. Both launch gates must use
// the strict hook directly. Re-read the full fence synchronously once: no
// progress, new dispatch or successful exit is inferred from a failed read.
func PollStop(ctx context.Context, hooks ports.ExecHooks) (bool, error) {
	stop, err := checkStop(ctx, hooks)
	if stop || !errors.Is(err, ErrStopObservation) {
		return stop, err
	}
	// Each read has its own short control context. Keep the original parent
	// so its cancellation and any earlier deadline still take precedence.
	return checkStop(ctx, hooks)
}

type child struct {
	inspector       Inspector
	cmd             *exec.Cmd
	group           ports.ProcessGroup
	in, out, errout *os.File
	stdout          func([]byte)
	activity        func()
	goTest          *goTestEvents
	reaped          func(context.Context, ports.ProcessIdentity, bool)
	forkWitness     func(bool) bool // guarded by mu, closes the witness on use
	activityMu      sync.Mutex
	mu              sync.Mutex
	reapMu          sync.Mutex
	result          *ports.ProcessResult
	waitErr         error
}

func (e Executor) Start(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, error) {
	process, _, err := e.start(ctx, req, hooks)
	return process, err
}

// start reports whether the gated child was spawned, including failures before dispatch.
func (e Executor) start(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return nil, false, errors.New("missing process argv")
	}
	stop, err := checkStop(ctx, hooks)
	if err != nil {
		return nil, false, err
	}
	if stop {
		return nil, false, &ports.APIError{Code: ports.ErrStopped, Message: "process stopped before launch"}
	}
	program, err := executable(req.Argv[0], req.Directory, req.Env)
	if err != nil {
		if req.Role == ports.ProcessCheck && !strings.ContainsRune(req.Argv[0], '/') && errors.Is(err, exec.ErrNotFound) {
			err = errors.Join(&ports.APIError{Code: ports.ErrCheckToolMissing, Message: "check command unavailable on host PATH"}, err)
		}
		return nil, false, err
	}

	// A private fd carries the environment only after Started persists the
	// identity. The gate itself starts with a fixed environment.
	self, err := sandboxExecutable()
	if err != nil {
		return nil, false, err
	}
	targetEnv := req.Env
	if targetEnv == nil {
		targetEnv = os.Environ()
	}
	var payload bytes.Buffer
	if err = gob.NewEncoder(&payload).Encode(targetEnv); err != nil {
		return nil, false, err
	}
	if payload.Len() > execGateLimit {
		return nil, false, errors.New("process environment exceeds gate limit")
	}
	cmd := exec.Command(self, append([]string{execGate, program}, req.Argv[1:]...)...)
	cmd.Env, cmd.Dir, cmd.SysProcAttr = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}, req.Directory, newGroup(req.NewSession)
	var pipes [4][2]*os.File
	for i := range pipes {
		r, w, err := os.Pipe()
		if err != nil {
			closePipes(pipes)
			return nil, false, err
		}
		pipes[i] = [2]*os.File{r, w}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pipes[0][0], pipes[1][1], pipes[2][1]
	cmd.ExtraFiles = []*os.File{pipes[3][0]}
	if err = cmd.Start(); err != nil {
		closePipes(pipes)
		var pathErr *os.PathError
		if req.Role == ports.ProcessCheck && errors.As(err, &pathErr) && pathErr.Op == "chdir" && pathErr.Path == req.Directory {
			err = errors.Join(&ports.APIError{Code: ports.ErrCheckDirectory, Message: "check directory unavailable at launch"}, err)
		}
		return nil, false, err
	}
	for _, f := range []*os.File{pipes[0][0], pipes[1][1], pipes[2][1], pipes[3][0]} {
		f.Close()
	}
	fail := func(cause error) (ports.ChildProcess, bool, error) {
		closePipes(pipes)
		// This process is our unreaped child. Its PID cannot be reassigned.
		_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, true, cause
	}
	id, err := e.Inspector.Identify(ctx, cmd.Process.Pid)
	if err != nil {
		return fail(err)
	}
	info, err := e.Inspector.Inspect(ctx, id)
	if err != nil || info.Disposition != ports.ProcessLive || info.GroupID == nil || *info.GroupID != id.PID {
		return fail(errors.Join(ErrProcessUnknown, err))
	}
	c := &child{inspector: e.Inspector, cmd: cmd, group: ports.ProcessGroup{Leader: id, PGID: id.PID}, in: pipes[0][1], out: pipes[1][0], errout: pipes[2][0], activity: hooks.Activity}
	if req.Role == ports.ProcessWorker || req.Role == ports.ProcessReviewer {
		c.stdout = hooks.Stdout
	}
	c.goTest = newGoTestEvents(req, program, hooks.GoTestActivity)
	if hooks.Started != nil {
		if err = hooks.Started(c.group); err != nil {
			return fail(err)
		}
	}
	stop, err = checkStop(ctx, hooks)
	if err != nil {
		return fail(err)
	}
	if stop {
		return fail(&ports.APIError{Code: ports.ErrStopped, Message: "process stopped before dispatch"})
	}
	if hooks.Reaped != nil {
		// The private launch gate is still blocked on its payload.
		c.reaped = hooks.Reaped
		c.forkWitness = watchForks(id.PID)
	}
	if _, err = pipes[3][1].Write(payload.Bytes()); err != nil {
		c.finishForkWitness(false)
		return fail(err)
	}
	pipes[3][1].Close()
	if hooks.Dispatched != nil {
		hooks.Dispatched(id)
	}
	return c, true, nil
}

func closePipes(pipes [4][2]*os.File) {
	for _, p := range pipes {
		for _, f := range p {
			if f != nil {
				f.Close()
			}
		}
	}
}

func executable(name, dir string, env []string) (string, error) {
	if !strings.ContainsRune(name, '/') {
		path := EnvValue(env, "PATH")
		if env == nil {
			path = os.Getenv("PATH")
		}
		for _, root := range filepath.SplitList(path) {
			if !filepath.IsAbs(root) {
				continue
			}
			candidate := filepath.Join(root, name)
			if executableFile(candidate) {
				return candidate, nil
			}
		}
		return "", exec.ErrNotFound
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(dir, name)
	}
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	if !executableFile(name) {
		return "", exec.ErrNotFound
	}
	return name, nil
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && unix.Access(path, unix.X_OK) == nil
}

// EnvValue returns the last value set for name in env, as os/exec does.
func EnvValue(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], name+"="); ok {
			return value
		}
	}
	return ""
}

func withoutEnv(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		keep := true
		for _, name := range names {
			if key == name {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, entry)
		}
	}
	return out
}

func setEnv(env []string, key, value string) []string {
	return append(withoutEnv(env, key), key+"="+value)
}

func (c *child) Group() ports.ProcessGroup { return c.group }
func (c *child) CloseInput() error {
	err := c.in.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

func pipeIO(ctx context.Context, f *os.File, op func() (int, error)) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		deadline := time.Now().Add(100 * time.Millisecond)
		if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
			deadline = end
		}
		if err := f.SetDeadline(deadline); err != nil {
			return 0, err
		}
		n, err := op()
		if n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
	}
}

func (c *child) Write(ctx context.Context, data []byte) error {
	for len(data) > 0 {
		n, err := pipeIO(ctx, c.in, func() (int, error) { return c.in.Write(data) })
		data = data[n:]
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *child) read(ctx context.Context, f *os.File, buf []byte) (int, error) {
	n, err := pipeIO(ctx, f, func() (int, error) { return f.Read(buf) })
	if n > 0 && c.activity != nil {
		c.activityMu.Lock()
		c.activity()
		c.activityMu.Unlock()
	}
	return n, err
}

func (c *child) ReadStdout(ctx context.Context, buf []byte) (int, error) {
	n, err := c.read(ctx, c.out, buf)
	if c.stdout != nil {
		if n > 0 {
			c.stdout(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			c.stdout(nil)
		}
	}
	return n, err
}
func (c *child) ReadStderr(ctx context.Context, buf []byte) (int, error) {
	return c.read(ctx, c.errout, buf)
}

func (c *child) ProbeExit(ctx context.Context) (ports.ProcessDisposition, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result != nil {
		return ports.ProcessExited, nil
	}
	state, err := c.inspector.Inspect(ctx, c.group.Leader)
	return state.Disposition, err
}

func (c *child) Reap(ctx context.Context) (ports.ProcessResult, error) {
	c.reapMu.Lock()
	defer c.reapMu.Unlock()
	c.mu.Lock()
	saved, waitErr := c.result, c.waitErr
	c.mu.Unlock()
	if saved != nil {
		return *saved, waitErr
	}
	for {
		info, err := c.inspector.Inspect(ctx, c.group.Leader)
		if err != nil || info.Disposition != ports.ProcessLive {
			result := ports.ProcessResult{Code: ProcessError, Cleanup: ports.ProcessUnknown}
			if err != nil || info.Disposition != ports.ProcessExited {
				return result, errors.Join(ErrProcessUnknown, err)
			}
			return c.finish(ctx)
		}
		if err = pause(ctx, 25*time.Millisecond); err != nil {
			return ports.ProcessResult{Code: ProcessError, Cleanup: ports.ProcessUnknown}, err
		}
	}
}

func (c *child) finish(ctx context.Context) (ports.ProcessResult, error) {
	result := ports.ProcessResult{Code: ProcessError, Cleanup: ports.ProcessUnknown}
	cleaned, err := c.inspector.stopGroup(ctx, c.group, 0, true, nil)
	result.Cleanup = cleaned
	if err != nil || cleaned != ports.ProcessExited {
		return result, errors.Join(ErrProcessUnknown, err)
	}
	_ = c.CloseInput()
	err = c.cmd.Wait()
	if status := c.cmd.ProcessState; status != nil {
		noForks := c.finishForkWitness(true)
		if c.reaped != nil {
			c.reaped(ctx, c.group.Leader, noForks)
		}
		code := status.ExitCode()
		if wait, ok := status.Sys().(syscall.WaitStatus); ok && wait.Signaled() {
			code = -int(wait.Signal())
		}
		result.ExitCode = &code
		if status.Success() {
			result.Code = OK
		}
	} else {
		c.finishForkWitness(false)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		err = nil
	}
	c.mu.Lock()
	c.result, c.waitErr = &result, err
	c.mu.Unlock()
	return result, err
}

func (c *child) finishForkWitness(waited bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forkWitness == nil {
		return false
	}
	noForks := c.forkWitness(waited)
	c.forkWitness = nil
	return noForks
}

// CloseStreams releases the adapter's pipe descriptors after it has drained them.
func CloseStreams(process ports.ChildProcess) error {
	if c, ok := process.(*child); ok {
		c.finishForkWitness(false)
		return errors.Join(c.CloseInput(), c.out.Close(), c.errout.Close())
	}
	return nil
}

type capture struct {
	data      []byte
	truncated bool
	err       error
}

func drain(ctx context.Context, limit int64, read func(context.Context, []byte) (int, error)) capture {
	var out capture
	buf := make([]byte, 32*1024)
	for {
		n, err := read(ctx, buf)
		remain := limit - int64(len(out.data))
		keep := min(int64(n), remain)
		out.data = append(out.data, buf[:int(keep)]...)
		out.truncated = out.truncated || keep < int64(n)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				out.err = err
			}
			return out
		}
	}
}

func (e Executor) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	return e.RunStream(ctx, req, hooks, func(w io.Writer) error {
		_, err := w.Write(req.Stdin)
		// The command may exit before consuming optional input, and the
		// reaper may close the pipe before the pending write returns.
		if errors.Is(err, unix.EPIPE) || errors.Is(err, os.ErrClosed) {
			return nil
		}
		return err
	})
}

type childInput struct {
	context context.Context
	process ports.ChildProcess
}

func (w childInput) Write(data []byte) (int, error) {
	if err := w.process.Write(w.context, data); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (e Executor) RunStream(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks, send func(io.Writer) error) (ports.ProcessResult, error) {
	process, spawned, err := e.start(ctx, req, hooks)
	if err != nil {
		result := ports.ProcessResult{Code: ProcessError, Cleanup: ports.ProcessUnknown}
		if !spawned && (errors.Is(err, exec.ErrNotFound) || errors.Is(err, unix.E2BIG)) {
			result.Cleanup = ports.ProcessAbsent
		}
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrStopped {
			result.Code = ports.ErrStopped
		} else if !spawned && api != nil && ports.IsCheckEnvironmentCode(api.Code) {
			result.Code, result.Cleanup = api.Code, ports.ProcessAbsent
		}
		return result, err
	}
	defer CloseStreams(process)
	limit := req.MaxOutputBytes
	if limit <= 0 {
		limit = defaultOutput
	}
	streams, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	gone := make(chan capture, 1)
	errorsOut := make(chan capture, 1)
	test := process.(*child).goTest
	go func() {
		gone <- drain(streams, limit, func(ctx context.Context, buf []byte) (int, error) {
			n, err := process.ReadStdout(ctx, buf)
			if test != nil {
				test.feed(buf[:n])
			}
			return n, err
		})
	}()
	go func() { errorsOut <- drain(streams, limit, process.ReadStderr) }()
	inputDone := make(chan error, 1)
	go func() { inputDone <- errors.Join(send(childInput{streams, process}), process.CloseInput()) }()
	var inputErr error
	var inputFailureDeadline <-chan time.Time
	stopped := false
monitor:
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		select {
		case inputErr = <-inputDone:
			inputDone = nil
			if inputErr != nil && !errors.Is(inputErr, unix.EPIPE) {
				// Closing stdin lets a receiver reject partial input and clean up.
				// Bound the wait in case it ignores EOF.
				inputFailureDeadline = time.After(2 * time.Second)
			}
		case <-inputFailureDeadline:
			err = inputErr
			break monitor
		default:
		}
		stopped, err = PollStop(ctx, hooks)
		if stopped || err != nil {
			break
		}
		if test != nil {
			test.publish(process.Group().Leader)
		}
		var state ports.ProcessDisposition
		state, err = process.ProbeExit(ctx)
		if err != nil || state != ports.ProcessLive {
			break
		}
		if err = pause(ctx, 30*time.Millisecond); err != nil {
			break
		}
	}
	cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelCleanup()
	if stopped || err != nil {
		c := process.(*child)
		c.reapMu.Lock()
		_, stopErr := e.Inspector.stopGroup(cleanup, c.group, 0, true, nil)
		c.reapMu.Unlock()
		err = errors.Join(err, stopErr)
	}
	result, reapErr := process.Reap(cleanup)
	if reapErr != nil {
		cancel()
	}
	waitStreams := time.AfterFunc(time.Second, cancel)
	defer waitStreams.Stop()
	stdout, stderr := <-gone, <-errorsOut
	if inputDone != nil && streams.Err() == nil {
		select {
		case inputErr = <-inputDone:
			inputDone = nil
		case <-streams.Done():
		}
	}
	if inputDone != nil {
		select {
		case inputErr = <-inputDone:
		case <-time.After(time.Second):
			cancel()
		}
	}
	if stdout.err != nil || stderr.err != nil {
		result.Cleanup = ports.ProcessUnknown
		result.Code = ProcessError
	}
	if errors.Is(inputErr, unix.EPIPE) && result.Code != OK {
		inputErr = nil
	}
	result.Stdout, result.Stderr = stdout.data, stderr.data
	result.Truncated = stdout.truncated || stderr.truncated
	if stopped {
		result.Code = ports.ErrStopped
	} else if errors.Is(err, ErrStopObservation) {
		// A coincident zero exit does not establish a successful observation.
		result.Code = ProcessError
	}
	return result, errors.Join(err, reapErr, stdout.err, stderr.err, inputErr)
}
