package platform

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRuntimeProcessIdentityAndUnreapedExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	inspector := Inspector{}
	self, err := inspector.Identify(ctx, os.Getpid())
	if err != nil || self.Birth == "" {
		t.Fatalf("identify: %+v %v", self, err)
	}
	for _, disposition := range []ports.ProcessDisposition{ports.ProcessLive, ports.ProcessOther} {
		id := self
		if disposition == ports.ProcessOther {
			id.Birth = strings.Repeat("0", 64)
		}
		got, err := inspector.Inspect(ctx, id)
		if err != nil || got.Disposition != disposition {
			t.Fatalf("inspect: %+v %v", got, err)
		}
	}
	for _, command := range []string{"exit 0", "exec /bin/sleep 45"} {
		child, err := (Executor{}).Start(ctx, ports.ExecRequest{Argv: []string{"/bin/sh", "-c", command}, Directory: tempRoot(t), NewSession: true}, ports.ExecHooks{})
		if err != nil {
			t.Fatal(err)
		}
		defer CloseStreams(child)
		defer child.Reap(ctx)
		group := child.Group()
		if command != "exit 0" {
			if p, err := inspector.StopOwnedGroup(ctx, group, 100*time.Millisecond); err != nil || p != ports.ProcessExited {
				t.Fatalf("STOP=%s %v", p, err)
			}
		}
		for {
			p, err := child.ProbeExit(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if p == ports.ProcessExited {
				break
			}
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(time.Millisecond)
		}
		if p, err := inspector.Inspect(ctx, group.Leader); err != nil || p.Disposition != ports.ProcessExited {
			t.Fatalf("process probe consumed the zombie: %+v %v", p, err)
		}
		result, err := child.Reap(ctx)
		if err != nil || result.Cleanup != ports.ProcessExited {
			t.Fatalf("reap: %+v %v", result, err)
		}
	}
}

func TestRuntimeGroupSurvivorsNeedIdentityEvidence(t *testing.T) {
	for _, leaderReaped := range []bool{false, true} {
		name := "live_leader"
		if leaderReaped {
			name = "reaped_leader"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `trap '' TERM; /bin/sleep 45 & printf '%s\n' "$!"; read ready`)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			reaped := false
			defer func() {
				if !reaped {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			scan := bufio.NewScanner(stdout)
			if !scan.Scan() {
				t.Fatalf("missing descendant PID: %v", scan.Err())
			}
			pid, err := strconv.Atoi(scan.Text())
			if err != nil || pid < 2 {
				t.Fatalf("bad fixture PID %q", scan.Text())
			}
			inspector := Inspector{}
			leader, err := inspector.Identify(ctx, cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			witness, err := inspector.Identify(ctx, pid)
			if err != nil {
				t.Fatal(err)
			}
			group := ports.ProcessGroup{Leader: leader, PGID: leader.PID}
			defer func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				group.Witnesses = []ports.ProcessIdentity{witness}
				_, _ = inspector.StopOwnedGroup(cleanup, group, 100*time.Millisecond)
			}()
			if leaderReaped {
				if _, err := stdin.Write([]byte("exit\n")); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
				reaped = true
				if p, err := inspector.StopOwnedGroup(ctx, group, time.Millisecond); err == nil || p != ports.ProcessUnknown {
					t.Fatalf("unwitnessed survivor group was accepted: %s %v", p, err)
				}
				if p, err := inspector.Inspect(ctx, witness); err != nil || p.Disposition != ports.ProcessLive {
					t.Fatalf("unwitnessed cleanup signaled survivor: %+v %v", p, err)
				}
				group.Witnesses = []ports.ProcessIdentity{witness}
			}
			if p, err := inspector.StopOwnedGroup(ctx, group, 100*time.Millisecond); err != nil || p != ports.ProcessExited {
				t.Fatalf("verified group not cleaned: %s, %v", p, err)
			}
			if p, err := inspector.Inspect(ctx, witness); err != nil || p.Disposition == ports.ProcessLive || p.Disposition == ports.ProcessUnknown {
				t.Fatalf("descendant survived: %+v %v", p, err)
			}
		})
	}
}
