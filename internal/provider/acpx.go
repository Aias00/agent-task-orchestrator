package provider

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

type ACPXConfig struct {
	Node     string `json:"node"`
	Runtime  string `json:"runtime"`
	Launcher string `json:"launcher"`
}

func (a Adapter) acpHost(worktree string) (ACPXConfig, bool) {
	if a.Config.ACPX == nil || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return ACPXConfig{}, false
	}
	if worktree != "" {
		resolved, err := filepath.EvalSymlinks(worktree)
		if err != nil || !filepath.IsAbs(resolved) {
			return ACPXConfig{}, false
		}
		worktree = resolved
	}
	cfg := *a.Config.ACPX
	cfg.Node, cfg.Runtime, cfg.Launcher = regularPath(cfg.Node, true), regularPath(cfg.Runtime, false), regularPath(cfg.Launcher, true)
	for _, path := range []string{cfg.Node, cfg.Runtime, cfg.Launcher} {
		if path == "" || worktree != "" && within(path, worktree) {
			return ACPXConfig{}, false
		}
	}
	return cfg, unix.Access(cfg.Runtime, unix.R_OK) == nil
}

func (a Adapter) acpEnvironment(home, node, worktree string) ([]string, error) {
	env := []string{"PATH=" + filepath.Dir(node) + ":/usr/bin:/bin", "HOME=" + home, "LANG=C.UTF-8", "INITIAL_AGENT_MODE=read-only", "NO_BROWSER=1"}
	for name, dir := range map[string]string{
		"CODEX_HOME": "codex", "TMPDIR": "tmp", "XDG_CONFIG_HOME": "config",
		"XDG_DATA_HOME": "data", "XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache",
	} {
		path := filepath.Join(home, dir)
		if err := privateDir(path); err != nil {
			return nil, err
		}
		env = append(env, name+"="+path)
	}
	// Codex must treat the reviewed repository as untrusted local config.
	toml := "[projects." + string(jsonData(worktree)) + "]\ntrust_level = \"untrusted\"\n"
	if err := writePrivate(filepath.Join(home, "codex", "config.toml"), []byte(toml)); err != nil {
		return nil, err
	}
	if key := envValue(a.env(home), "OPENAI_API_KEY"); key != "" {
		env = append(env, "OPENAI_API_KEY="+key, `DEFAULT_AUTH_REQUEST={"methodId":"api-key"}`)
	}
	return env, nil
}

var (
	acpUUID   = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	acpSecret = regexp.MustCompile(`(?i)\b(?:sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|bearer\s+[a-z0-9._~+/=-]{16,}|eyJ[a-z0-9_-]{8,}\.[a-z0-9_-]{8,}\.[a-z0-9_-]{8,})`)
)

var acpDone = map[ports.ErrorCode]bool{
	ok: true, ports.ErrStopped: true, "ACPX_SETUP_FAILED": true, "ACPX_DISPATCH_REJECTED": true,
	"ACPX_READ_ONLY_UNVERIFIED": true, "ACPX_PERMISSION_DENIED": true, "ACPX_REVIEW_FAILED": true,
}

var acpDelivery = map[string]string{"unsent": "not_dispatched", "finished": "response", "failed": "rpc_error", "unknown": "no_response"}

type acpExchange struct {
	wire           *stdio
	req            ports.ReviewRequest
	inspector      ports.ProcessInspector
	intent         ports.ACPIntent
	launch         *ports.ACPLaunchWitness
	dispatch       *ports.ACPDispatch
	acknowledged   bool
	receipt        object
	done           object
	noProcess      bool
	stopping       bool
	startAttempted bool
}

func (s *acpExchange) ack(ctx context.Context, dispatch ports.ACPDispatch, stage string) error {
	if s.stopping {
		return s.wire.write(ctx, map[string]any{"type": "ack", "for": stage, "ok": false})
	}
	ackCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return s.req.ACP.WithACPAck(ackCtx, dispatch, stage, func(ctx context.Context) error {
		return s.wire.write(ctx, map[string]any{"type": "ack", "for": stage, "ok": true})
	})
}

func (s *acpExchange) inspectLaunch(ctx context.Context, pid, group int) (ports.ProcessIdentity, error) {
	if pid <= 1 || pid >= 1<<31 || group != pid || pid == s.wire.child.Group().Leader.PID {
		return ports.ProcessIdentity{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	bridge := s.wire.child.Group()
	bridgeObs, err := s.inspector.Inspect(ctx, bridge.Leader)
	if err != nil || bridgeObs.Disposition != ports.ProcessLive || bridgeObs.GroupID == nil || *bridgeObs.GroupID != bridge.PGID {
		return ports.ProcessIdentity{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	id, err := s.inspector.Identify(ctx, pid)
	if err != nil {
		return ports.ProcessIdentity{}, err
	}
	obs, err := s.inspector.Inspect(ctx, id)
	if err != nil || obs.Disposition != ports.ProcessLive || obs.GroupID == nil || *obs.GroupID != group ||
		obs.ParentPID == nil || *obs.ParentPID != bridge.Leader.PID {
		return ports.ProcessIdentity{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return id, nil
}

func (s *acpExchange) onLaunch(ctx context.Context, row object) error {
	id := field[string](row, "launch_id")
	pid, group := field[int](row, "pid"), field[int](row, "group_id")
	if s.launch != nil || !acpUUID.MatchString(id) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	leader, err := s.inspectLaunch(ctx, pid, group)
	if err != nil {
		return err
	}
	process := ports.ProcessGroup{Leader: leader, PGID: group}
	s.launch = &ports.ACPLaunchWitness{LaunchID: id, Process: process}
	if err := s.req.ACP.RecordACPLaunch(ctx, s.intent, *s.launch); err != nil {
		return err
	}
	return s.ack(ctx, ports.ACPDispatch{Intent: s.intent, LaunchID: id, Process: process, RecordID: "launch_json"}, "launch")
}

func (s *acpExchange) matchesIdentity(row object, needsRPC bool) bool {
	rpc := field[*int64](row, "rpc_id")
	validRPC := rpc != nil && *rpc >= 0 && *rpc < 1<<53 || !needsRPC && (row["rpc_id"] == nil || string(row["rpc_id"]) == "null")
	return field[string](row, "request_id") == string(s.intent.RequestID) &&
		field[string](row, "record_id") == string(s.intent.RequestID) &&
		acpUUID.MatchString(field[string](row, "turn_id")) &&
		contract.ValidSHA(ports.SHA256(field[string](row, "session_sha256"))) && validRPC
}

func (s *acpExchange) onDispatch(ctx context.Context, row object) error {
	if s.launch == nil || s.dispatch != nil || !s.matchesIdentity(row, true) ||
		field[string](row, "launch_id") != s.launch.LaunchID {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if s.stopping {
		return s.wire.write(ctx, map[string]any{"type": "ack", "for": "dispatch", "ok": false})
	}
	process := s.launch.Process
	members, err := s.inspector.Members(ctx, process.PGID)
	if err != nil {
		return err
	}
	confirmed, err := s.inspectLaunch(ctx, process.Leader.PID, process.PGID)
	if err != nil || confirmed != process.Leader {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if len(members) > 64 {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	process.Witnesses = members
	s.launch.Process.Witnesses = members
	native := object{}
	for _, key := range []string{"request_id", "record_id", "turn_id", "session_sha256", "rpc_id", "launch_id"} {
		native[key] = row[key]
	}
	d := ports.ACPDispatch{Intent: s.intent, LaunchID: s.launch.LaunchID, Process: process,
		RecordID: string(s.intent.RequestID), Native: jsonData(native)}
	// A persistence error may follow a commit. Keep this association for
	// cleanup and classify it as uncertain until a durable receipt resolves it.
	s.dispatch = &d
	if err := s.req.ACP.AuthorizeACPDispatch(ctx, d); err != nil {
		return err
	}
	if err := s.ack(ctx, d, "dispatch"); err != nil {
		return err
	}
	s.acknowledged = true
	return nil
}

func (s *acpExchange) onReceipt(ctx context.Context, row object) error {
	delivery, transport, status := field[string](row, "delivery"), field[string](row, "transport"), field[string](row, "turn_status")
	if s.receipt != nil || s.launch == nil || field[string](row, "launch_id") != s.launch.LaunchID ||
		!s.matchesIdentity(row, delivery != "unsent") || acpDelivery[delivery] == "" || acpDelivery[delivery] != transport ||
		status != "completed" && status != "cancelled" && status != "failed" || delivery != "unsent" && s.dispatch == nil {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	for _, key := range []string{"cancel_requested", "cancel_written", "cancel_acknowledged"} {
		if field[*bool](row, key) == nil {
			return contract.Error(ports.ErrInvalidEvidence, nil)
		}
	}
	if field[bool](row, "cancel_acknowledged") && delivery != "finished" {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	d := ports.ACPDispatch{Intent: s.intent, LaunchID: s.launch.LaunchID, Process: s.launch.Process}
	if s.dispatch != nil {
		d = *s.dispatch
		actual, err := decode(d.Native)
		if err != nil {
			return err
		}
		for _, key := range []string{"request_id", "record_id", "turn_id", "session_sha256"} {
			if field[string](row, key) != field[string](actual, key) {
				return contract.Error(ports.ErrBindingChanged, nil)
			}
		}
		if rpc := field[*int64](row, "rpc_id"); rpc != nil && !equal(rpc, field[*int64](actual, "rpc_id")) {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
	}
	state := ports.EffectApplied
	switch delivery {
	case "unsent":
		state = ports.EffectNotIssued
	case "unknown":
		state = ports.EffectUnknown
	case "failed":
		state = ports.EffectRejected
	}
	if err := s.req.ACP.RecordACPReceipt(ctx, ports.ACPReceipt{Dispatch: d, Accepted: s.acknowledged, State: state, Receipt: jsonData(row)}); err != nil {
		return err
	}
	s.receipt = row
	return nil
}

func (s *acpExchange) exchange(ctx context.Context, host ACPXConfig) error {
	s.startAttempted = true
	if err := s.wire.write(ctx, map[string]any{"type": "start", "request_id": s.intent.RequestID, "prompt": s.req.Prompt,
		"cwd": s.req.Worktree, "launcher": host.Launcher, "runtime": host.Runtime, "observe_activity": s.req.Hooks.Exec.Activity != nil}); err != nil {
		return err
	}
	setupDeadline := time.Now().Add(30 * time.Second)
	var stopDeadline, doneDeadline time.Time
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	count := 0
	cleanupSeen := false
	for {
		if !s.stopping {
			stop, err := stopped(ctx, s.req.Hooks.Exec)
			if err != nil {
				return err
			}
			if stop {
				s.stopping = true
				stopDeadline = time.Now().Add(2 * time.Second)
				stopCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
				_ = s.wire.write(stopCtx, map[string]string{"type": "stop"})
				cancel()
			}
		}
		deadline := doneDeadline
		if s.stopping {
			deadline = stopDeadline
		} else if deadline.IsZero() && !s.acknowledged {
			deadline = setupDeadline
		}
		readCtx, cancel := context.WithCancel(ctx)
		if !deadline.IsZero() {
			cancel()
			readCtx, cancel = context.WithDeadline(ctx, deadline)
		}
		row, _, err := s.wire.read(readCtx, tick.C)
		cancel()
		if err != nil {
			if s.done != nil && (err == io.EOF || errors.Is(err, context.DeadlineExceeded)) {
				return nil
			}
			return err
		}
		if row == nil {
			continue
		}
		if s.done != nil {
			return contract.Error(ports.ErrInvalidEvidence, nil)
		}
		kind := field[string](row, "type")
		if s.req.Hooks.Exec.Activity != nil {
			s.req.Hooks.Exec.Activity()
		}
		if kind == "activity" && s.dispatch != nil && len(row) == 2 && field[string](row, "request_id") == string(s.intent.RequestID) {
			continue
		}
		count++
		if count > 5 {
			return contract.Error(ports.ErrInvalidEvidence, nil)
		}
		switch kind {
		case "launch":
			err = s.onLaunch(ctx, row)
		case "dispatch":
			err = s.onDispatch(ctx, row)
		case "receipt":
			err = s.onReceipt(ctx, row)
		case "cleanup":
			if cleanupSeen || s.launch == nil || field[string](row, "launch_id") != s.launch.LaunchID {
				return contract.Error(ports.ErrBindingChanged, nil)
			}
			cleanupSeen = true // The host still verifies or stops the same group.
		case "done":
			if !acpDone[field[ports.ErrorCode](row, "code")] || field[*bool](row, "no_process") == nil ||
				s.launch != nil && field[bool](row, "no_process") {
				return contract.Error(ports.ErrInvalidEvidence, nil)
			}
			s.done, s.noProcess = row, field[bool](row, "no_process")
			doneDeadline = time.Now().Add(500 * time.Millisecond)
		default:
			return contract.Error(ports.ErrInvalidEvidence, nil)
		}
		if err != nil {
			// WithACPAck may fail after writing. Do not write a second ACK.
			return err
		}
	}
}

func (a Adapter) closeACP(ctx context.Context, s *acpExchange, home string) error {
	bridgeErr := s.wire.finish(ctx, a.Inspector)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	disposition := ports.ProcessUnknown
	switch {
	case s.launch != nil:
		gone, err := a.Inspector.StopOwnedGroup(cleanup, s.launch.Process, 300*time.Millisecond)
		if err == nil {
			disposition = gone
		}
		// Retry only the already witnessed launch persistence, never its ACK.
		if s.dispatch == nil {
			if err := s.req.ACP.RecordACPLaunch(cleanup, s.intent, *s.launch); err != nil {
				disposition = ports.ProcessUnknown
			}
		}
	case s.noProcess || !s.startAttempted:
		disposition = ports.ProcessAbsent
	}
	closed := bridgeErr == nil && (disposition == ports.ProcessExited || disposition == ports.ProcessAbsent)
	if err := s.req.ACP.RecordACPCleanup(cleanup, s.intent.RequestID, disposition, closed); err != nil {
		return err
	}
	if !closed {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	return os.RemoveAll(home)
}

func (a Adapter) runACP(ctx context.Context, req ports.ReviewRequest) (ports.ReviewResult, error) {
	if req.SessionMode != "fresh_only" || req.Agent.Model != nil || req.Agent.Effort != nil || req.Binding.Phase == ports.ReviewResponse {
		return reviewFailure("ACPX_UNSUPPORTED_CONFIGURATION"), nil
	}
	work, err := filepath.EvalSymlinks(req.Worktree)
	if err != nil {
		return ports.ReviewResult{}, err
	}
	req.Worktree = work
	host, configured := a.acpHost(work)
	if !configured {
		return reviewFailure("ACPX_UNCONFIGURED"), nil
	}
	if req.ACP == nil || a.Exec == nil || a.Inspector == nil || req.Binding.Run.RunID == "" {
		return reviewFailure("ACPX_DISPATCH_REJECTED"), nil
	}
	if pending, err := req.ACP.UnsettledACP(ctx, req.Binding.Run.Task.ID); err != nil {
		return ports.ReviewResult{}, err
	} else if pending != nil {
		return reviewFailure(ports.ErrACPXDeliveryUnknown), nil
	}
	run, err := invocation(req.RuntimeDir, "acp")
	if err != nil {
		return ports.ReviewResult{}, err
	}
	bridge, err := asset(run, "acpx_bridge.mjs")
	if err != nil {
		return reviewFailure(ports.ErrUnsupportedCapability), nil
	}
	home := filepath.Join(run, "native")
	env, err := a.acpEnvironment(home, host.Node, work)
	if err != nil {
		return ports.ReviewResult{}, err
	}
	id, err := uuid()
	if err != nil {
		return ports.ReviewResult{}, err
	}
	intent := ports.ACPIntent{RequestID: ports.RequestID("review-" + strings.ReplaceAll(id, "-", "")), Binding: req.Binding}
	if len(jsonData(map[string]string{"prompt": req.Prompt, "cwd": work, "runtime": host.Runtime, "launcher": host.Launcher})) >= 2<<20-512 {
		return reviewFailure("REVIEW_PROMPT_TOO_LARGE"), nil
	}
	hooks := req.Hooks.Exec
	admitted := false
	hooks.Started = func(p ports.ProcessGroup) error {
		if req.Hooks.Exec.Started != nil {
			if err := req.Hooks.Exec.Started(p); err != nil {
				return err
			}
		}
		intent.Bridge = jsonData(map[string]any{"pid": p.Leader.PID, "birth": p.Leader.Birth, "group_id": p.PGID})
		if err := req.ACP.BeginACP(ctx, intent); err != nil {
			return err
		}
		admitted = true
		return nil
	}
	child, err := a.Exec.Start(ctx, command(ports.ProcessBridge, home, env, []string{host.Node, bridge}, ""), hooks)
	if err != nil {
		if admitted {
			// The platform tears down a failed start. Use independent recovery
			// if the admission survived, because Start did not return a child.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			info, detailErr := decode(intent.Bridge)
			identity := ports.ProcessIdentity{PID: field[int](info, "pid"), Birth: field[string](info, "birth")}
			obs, inspectErr := a.Inspector.Inspect(cleanup, identity)
			members, membersErr := a.Inspector.Members(cleanup, identity.PID)
			if detailErr != nil || inspectErr != nil || obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessExited ||
				membersErr != nil || len(members) != 0 || req.ACP.RecordACPCleanup(cleanup, intent.RequestID, ports.ProcessAbsent, true) != nil {
				return reviewFailure(ports.ErrCleanupBlocked), nil
			}
		}
		_ = os.RemoveAll(home)
		code := executionCode(ports.ProcessResult{}, err)
		if code == processError {
			code = "ACPX_BRIDGE_FAILED"
		}
		return reviewFailure(code), nil
	}
	wire := openStdio(ctx, child, 512<<10)
	wire.writeLimit = 2 << 20
	s := &acpExchange{wire: wire, req: req, inspector: a.Inspector, intent: intent}
	wireErr := s.exchange(ctx, host)
	cleanupErr := a.closeACP(ctx, s, home)
	if s.dispatch != nil && (s.receipt == nil || field[string](s.receipt, "delivery") == "unknown") {
		return reviewFailure(ports.ErrACPXDeliveryUnknown), nil
	}
	if cleanupErr != nil {
		return reviewFailure(ports.ErrCleanupBlocked), nil
	}
	if stop, stopErr := stopped(ctx, hooks); s.stopping || stop || stopErr != nil {
		return reviewFailure(ports.ErrStopped), stopErr
	}
	if wireErr != nil || s.done == nil {
		return reviewFailure("ACPX_BRIDGE_FAILED"), nil
	}
	code := field[ports.ErrorCode](s.done, "code")
	if code != ok {
		return reviewFailure(code), nil
	}
	if !s.acknowledged || field[string](s.receipt, "delivery") != "finished" || field[string](s.receipt, "turn_status") != "completed" {
		return reviewFailure("ACPX_REVIEW_FAILED"), nil
	}
	content := []byte(field[string](s.done, "verdict"))
	if len(content) == 0 || len(content) > 64<<10 {
		return reviewFailure(ports.ErrInvalidEvidence), nil
	}
	out := reviewDocument(req, content, "", a.secrets())
	if !out.OK && out.Code == badProtocol {
		return reviewFailure(ports.ErrInvalidEvidence), nil
	}
	if reviewHasSensitiveText(content, acpSecret.MatchString) {
		return reviewFailure("SECRET_IN_REVIEW"), nil
	}
	if reviewHasSensitiveText(content, func(text string) bool {
		return strings.IndexFunc(text, func(r rune) bool { return r < ' ' && !strings.ContainsRune("\t\r\n", r) || r >= 127 && r <= 159 }) >= 0
	}) {
		return reviewFailure(ports.ErrInvalidEvidence), nil
	}
	return out, nil
}

// ReconcileACP uses only durable process identities. Reconciliation may clean
// groups during STOP but cannot replay or settle an ambiguous prompt delivery.
func (a Adapter) ReconcileACP(ctx context.Context, journal ports.ACPJournal, task ports.TaskID, stop bool) (bool, error) {
	if a.Inspector == nil || journal == nil {
		return false, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	pending, err := journal.UnsettledACP(ctx, task)
	if err != nil || pending == nil {
		return pending == nil && err == nil, err
	}
	d := pending.Dispatch
	doc, err := decode(d.Intent.Bridge)
	if err != nil {
		return false, err
	}
	pid := field[int](doc, "pid")
	pgid := field[int](doc, "group_id")
	if pgid == 0 {
		pgid = pid
	}
	bridge := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: pid, Birth: field[string](doc, "birth")}, PGID: pgid}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	gone := func(g ports.ProcessGroup) bool {
		if g.Leader.PID <= 1 || g.Leader.PID != g.PGID || g.Leader.Birth == "" {
			return false
		}
		if stop {
			state, err := a.Inspector.StopOwnedGroup(cleanup, g, 300*time.Millisecond)
			return err == nil && (state == ports.ProcessAbsent || state == ports.ProcessExited)
		}
		obs, err := a.Inspector.Inspect(cleanup, g.Leader)
		if err != nil || obs.Disposition != ports.ProcessExited && obs.Disposition != ports.ProcessAbsent {
			return false
		}
		members, err := a.Inspector.Members(cleanup, g.PGID)
		return err == nil && len(members) == 0
	}
	if !gone(bridge) || !gone(d.Process) {
		return false, contract.Error(ports.ErrCleanupBlocked, nil)
	}
	if err := journal.RecordACPCleanup(cleanup, d.Intent.RequestID, ports.ProcessExited, true); err != nil {
		return false, err
	}
	if len(d.Native) > 0 {
		receipt, err := decode(pending.Receipt)
		delivery := field[string](receipt, "delivery")
		if err != nil || delivery != "finished" && delivery != "failed" && delivery != "unsent" {
			return false, contract.Error(ports.ErrACPXDeliveryUnknown, nil)
		}
	}
	return true, nil
}
