package provider

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"golang.org/x/sys/unix"
)

const appServerPollInterval = 200 * time.Millisecond

var nativeID = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}$`)
var stopRequested = errors.New("run STOP requested")

type rpcError struct {
	code int
	data object
}

func (e rpcError) Error() string { return "app-server RPC rejected the operation" }

type appServer struct {
	activity       *codexActivity
	wire           *stdio
	req            ports.WorkerRequest
	secrets        []string
	ticker         *time.Ticker
	seq            int
	native         ports.NativeTurn
	submitted      bool
	nativeStarted  bool
	terminal       string
	final          string
	lastError      object
	fileEffect     bool
	usageTotal     *int64
	quota          *ports.ProviderQuota
	modelBinding   []string
	failureBinding ports.SHA256
}

func textInput(prompt string) []map[string]string {
	return []map[string]string{{"type": "text", "text": prompt}}
}

func (s *appServer) event(ctx context.Context, kind string, detail map[string]any) error {
	if s.req.Hooks.Event == nil {
		return nil
	}
	native := s.native
	return s.req.Hooks.Event(ctx, ports.ProviderEvent{Kind: kind, Run: s.req.Dispatch.Run, Native: &native, Detail: jsonData(detail)})
}

func (s *appServer) noteStart(ctx context.Context) error {
	if s.nativeStarted {
		return nil
	}
	if err := s.event(ctx, "native_turn_started", map[string]any{"thread_id": s.native.ThreadID, "turn_id": s.native.TurnID}); err != nil {
		return err
	}
	s.nativeStarted = true
	return nil
}

func (s *appServer) receive(ctx context.Context, row object, waiting int) (object, error) {
	if row == nil {
		return nil, nil
	}
	method := field[string](row, "method")
	if method == "" {
		if id := field[*int](row, "id"); waiting != 0 && id != nil && *id == waiting {
			return row, nil
		}
		return nil, nil
	}
	if row["id"] != nil {
		return nil, s.wire.write(ctx, map[string]any{"id": row["id"], "error": map[string]any{
			"code": -32601, "message": "Interaction unavailable",
		}})
	}
	params := field[object](row, "params")
	if !s.submitted || s.native.ThreadID == "" || field[string](params, "threadId") != s.native.ThreadID {
		return nil, nil
	}
	turn := field[object](params, "turn")
	id := field[string](turn, "id")
	if id == "" {
		id = field[string](params, "turnId")
	}
	if !nativeID.MatchString(id) || containsSecret([]byte(id), s.secrets) || s.native.TurnID != "" && s.native.TurnID != id {
		return nil, nil
	}
	s.native.TurnID = id
	if err := s.noteStart(ctx); err != nil {
		return nil, err
	}
	s.activity.start(s.native.ThreadID, id)
	if field[string](params, "turnId") == id {
		s.activity.item(method, field[object](params, "item"))
	}
	if s.req.Hooks.Exec.Activity != nil {
		s.req.Hooks.Exec.Activity()
	}
	if sink := s.req.Hooks.Exec.Stdout; sink != nil && (method == "item/started" || method == "item/completed") {
		// Only this invocation's bound thread and turn may enter the public activity stream.
		sink(append(jsonData(row), '\n'))
	}
	switch method {
	case "turn/completed":
		phase := field[string](turn, "status")
		if phase == "completed" || phase == "failed" || phase == "interrupted" {
			s.terminal = phase
			s.activity.end()
			if failure := field[object](turn, "error"); failure != nil {
				s.lastError = failure
			}
		}
	case "item/completed":
		item := field[object](params, "item")
		switch field[string](item, "type") {
		case "commandExecution":
			return nil, observeWorkerLoopback(ctx, s.req, item, "commandExecution", "aggregatedOutput", "exitCode")
		case "agentMessage":
			phase := field[string](item, "phase")
			if s.terminal == "" && (phase == "" || phase == "final_answer") {
				s.final = field[string](item, "text")
			}
		case "fileChange":
			s.fileEffect = s.fileEffect || field[string](item, "status") == "completed" && len(field[[]object](item, "changes")) > 0
		}
	case "error":
		if retry := field[*bool](params, "willRetry"); retry != nil && !*retry {
			s.lastError = field[object](params, "error")
		}
	case "thread/tokenUsage/updated":
		total := field[object](field[object](params, "tokenUsage"), "total")
		count := tokens(total, "totalTokens")
		if count != nil && (s.usageTotal == nil || *count >= *s.usageTotal) {
			s.usageTotal = count
			key := map[string]any{}
			for _, name := range []string{"totalTokens", "inputTokens", "outputTokens", "cachedInputTokens", "cacheWriteInputTokens"} {
				key[name] = tokens(total, name)
			}
			event, err := contract.Digest(key)
			if err != nil {
				return nil, err
			}
			return nil, usage(ctx, s.req, "codex_app_server", "fresh_thread", "cumulative", string(event), s.native.ThreadID, total, nil)
		}
	}
	return nil, nil
}

func (s *appServer) pollStop(ctx context.Context) error {
	// The transport can be live before the first turn has been submitted.
	check := stopped
	if s.submitted {
		check = platform.PollStop
	}
	stop, err := check(ctx, s.req.Hooks.Exec)
	if stop {
		return stopRequested
	}
	return err
}

func (s *appServer) rpc(ctx context.Context, method string, params any, interrupt bool) (object, error) {
	if !interrupt {
		if err := s.pollStop(ctx); err != nil {
			return nil, err
		}
	}
	s.seq++
	id := s.seq
	if method == "turn/start" {
		// A partial write cannot prove no turn was submitted.
		s.submitted = true
	}
	if err := s.wire.write(ctx, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	for {
		if s.terminal != "" {
			switch method {
			case "turn/start":
				return object{"turn": jsonData(map[string]string{"id": s.native.TurnID})}, nil
			case "turn/steer":
				return nil, contract.Error(ports.ErrInputDeliveryUnknown, nil)
			case "turn/interrupt":
				return object{}, nil
			}
		}
		if !interrupt {
			if err := s.pollStop(ctx); err != nil {
				return nil, err
			}
		}
		row, tick, err := s.wire.read(ctx, s.ticker.C)
		if err != nil {
			return nil, err
		}
		if tick {
			continue
		}
		response, err := s.receive(ctx, row, id)
		if err != nil {
			return nil, err
		}
		if response == nil {
			continue
		}
		if failure := field[object](response, "error"); failure != nil {
			code := field[int](failure, "code")
			if method == "turn/start" && code == -32601 && s.native.TurnID == "" {
				s.submitted = false
			}
			return nil, rpcError{code, field[object](failure, "data")}
		}
		if result := field[object](response, "result"); result != nil {
			return result, nil
		}
		return nil, contract.Error(badProtocol, nil)
	}
}

func (s *appServer) handshake(ctx context.Context) (object, error) {
	info, err := s.rpc(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "ato", "version": "2.4.0"}}, false)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"codexHome", "platformFamily", "platformOs", "userAgent"} {
		if field[string](info, name) == "" {
			return nil, contract.Error(ports.ErrCodexAppUnsupported, nil)
		}
	}
	if err := s.wire.write(ctx, map[string]string{"method": "initialized"}); err != nil {
		return nil, err
	}
	return info, nil
}

func (s *appServer) initialize(ctx context.Context, tmp string) (object, error) {
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := s.handshake(startup)
	if err != nil {
		return nil, err
	}
	req := s.req
	opts := map[string]any{"cwd": req.Worktree, "approvalPolicy": "never", "sandbox": req.Sandbox.Mode,
		"ephemeral": true, "config": codexConfig(req)}
	if req.Agent.Model != nil {
		opts["model"] = *req.Agent.Model
	}
	reply, err := s.rpc(startup, "thread/start", opts, false)
	if err != nil {
		return nil, err
	}
	if req.QuotaProbe && req.Agent.Model != nil && field[string](reply, "model") == *req.Agent.Model &&
		field[string](reply, "modelProvider") == "openai" {
		s.modelBinding = []string{"openai", *req.Agent.Model}
	}
	sandbox := field[object](reply, "sandbox")
	kind := "readOnly"
	if req.Sandbox.Mode == ports.SandboxWorkspaceWrite {
		kind = "workspaceWrite"
	}
	thread := field[string](field[object](reply, "thread"), "id")
	if sandbox == nil || field[string](sandbox, "type") != kind ||
		field[string](reply, "approvalPolicy") != "never" || field[string](reply, "cwd") != req.Worktree ||
		!nativeID.MatchString(thread) || containsSecret([]byte(thread), s.secrets) {
		return nil, contract.Error(ports.ErrCodexAppUnsupported, nil)
	}
	if raw, exists := sandbox["writableRoots"]; exists {
		var roots []string
		if json.Unmarshal(raw, &roots) != nil || roots == nil {
			return nil, contract.Error(ports.ErrCodexAppUnsupported, nil)
		}
		for _, path := range roots {
			if path != req.Worktree && path != tmp && !slices.Contains(req.Sandbox.WritableRoots, path) {
				return nil, contract.Error(ports.ErrCodexAppUnsupported, nil)
			}
		}
	}
	for _, key := range []string{"networkAccess", "excludeTmpdirEnvVar", "excludeSlashTmp"} {
		if raw, exists := sandbox[key]; exists && string(raw) != "true" && string(raw) != "false" {
			return nil, contract.Error(ports.ErrCodexAppUnsupported, nil)
		}
	}
	if req.Sandbox.NetworkAccess != nil && !*req.Sandbox.NetworkAccess && field[bool](sandbox, "networkAccess") {
		return nil, contract.Error(ports.ErrCodexAppUnsupported, nil)
	}
	model, provider := field[string](reply, "model"), field[string](reply, "modelProvider")
	if appSelectionID.MatchString(model) && nativeID.MatchString(provider) &&
		!containsSecret([]byte(model), s.secrets) && !containsSecret([]byte(provider), s.secrets) {
		s.failureBinding, _ = contract.Digest([]string{"codex-app-server", provider, model})
	}
	policy := object{}
	for _, name := range []string{"type", "networkAccess", "writableRoots", "excludeTmpdirEnvVar", "excludeSlashTmp"} {
		if sandbox[name] != nil {
			policy[name] = sandbox[name]
		}
	}
	if err := workerWitness(startup, req, s.wire.child, "codex_thread_start",
		codexProtocolVersion(field[string](info, "userAgent"), s.secrets)); err != nil {
		return nil, err
	}
	s.native.ThreadID = thread
	return policy, nil
}

func (s *appServer) steer(ctx context.Context) (bool, error) {
	offer, err := s.req.LiveInput.Offer(ctx, s.req.Dispatch.Run, s.native)
	if err != nil || offer == nil {
		return false, err
	}
	if !reflect.DeepEqual(offer.Run, s.req.Dispatch.Run) || offer.Native != s.native ||
		offer.Through <= s.req.Dispatch.Inputs.Revision || offer.PayloadSHA == "" || len(offer.Records) == 0 {
		return false, contract.Error(ports.ErrBindingChanged, nil)
	}
	last := offer.Records[len(offer.Records)-1]
	if last.Revision != offer.Through || !identifier(last.ID) {
		return false, contract.Error(ports.ErrBindingChanged, nil)
	}
	prompt, err := inputPrompt(offer.Records)
	if err != nil {
		return false, err
	}
	if contract.SHA256([]byte(prompt)) != offer.PayloadSHA || len(prompt) >= 1<<20 || containsSecret([]byte(prompt), s.secrets) {
		return false, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	if err = s.pollStop(ctx); err != nil {
		return false, err
	}
	receipt, err := s.req.LiveInput.BeginDelivery(ctx, *offer)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(receipt.Offer, *offer) || receipt.State != ports.EffectPrepared || receipt.Ref == nil {
		return false, contract.Error(ports.ErrInputDeliveryUnknown, nil)
	}
	steerCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reply, rpcErr := s.rpc(steerCtx, "turn/steer", map[string]any{
		"threadId": s.native.ThreadID, "expectedTurnId": s.native.TurnID, "clientUserMessageId": last.ID, "input": textInput(prompt),
	}, false)
	receipt.State = ports.EffectUnknown
	var rejection rpcError
	switch {
	case rpcErr == nil && field[string](reply, "turnId") == s.native.TurnID:
		receipt.State = ports.EffectApplied
	case errors.As(rpcErr, &rejection) && rejection.code == -32601:
		receipt.State, receipt.Rejection = ports.EffectRejected, "live_unsupported"
	case rejection.data["activeTurnNotSteerable"] != nil:
		receipt.State, receipt.Rejection = ports.EffectRejected, "turn_not_steerable"
	}
	now := timeNow()
	receipt.ObservedAt = &now
	settleCtx, settleCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer settleCancel()
	if err = s.req.LiveInput.SettleDelivery(settleCtx, receipt); err != nil {
		return true, contract.Error(ports.ErrInputDeliveryUnknown, nil)
	}
	if receipt.State == ports.EffectUnknown {
		return true, contract.Error(ports.ErrInputDeliveryUnknown, nil)
	}
	return receipt.State != ports.EffectApplied, nil
}

func (s *appServer) work(ctx context.Context, tmp string) error {
	sandbox, err := s.initialize(ctx, tmp)
	if err != nil {
		return err
	}
	if s.req.QuotaProbe {
		if err := s.checkQuota(ctx); err != nil {
			return err
		}
	}
	schema, err := contract.WorkerSchemaFor(s.req)
	if err != nil {
		return err
	}
	reply, err := s.rpc(ctx, "turn/start", map[string]any{"threadId": s.native.ThreadID, "input": textInput(s.req.Prompt),
		"outputSchema": schema, "approvalPolicy": "never", "sandboxPolicy": sandbox}, false)
	if err != nil {
		return err
	}
	id := field[string](field[object](reply, "turn"), "id")
	if !nativeID.MatchString(id) || containsSecret([]byte(id), s.secrets) || s.native.TurnID != "" && s.native.TurnID != id {
		return contract.Error(ports.ErrCodexAppUnsupported, nil)
	}
	s.native.TurnID = id
	if err = s.noteStart(ctx); err != nil {
		return err
	}
	s.activity.start(s.native.ThreadID, s.native.TurnID)
	// A tick due during the handshake must not trigger an immediate input
	// offer while the peer's terminal frame or EOF is still arriving.
	s.ticker.Reset(appServerPollInterval)
	paused := false
	var deliveryErr error
	for s.terminal == "" {
		if err := s.pollStop(ctx); err != nil {
			return err
		}
		row, tick, err := s.wire.read(ctx, s.ticker.C)
		if err != nil {
			return err
		}
		if _, err = s.receive(ctx, row, 0); err != nil {
			return err
		}
		if tick && !paused && s.req.LiveInput != nil && s.terminal == "" {
			// Prefer an already queued terminal frame over a new delivery.
			select {
			case frame, more := <-s.wire.frames:
				row, err := s.wire.decode(frame, more)
				if err != nil {
					return err
				}
				if _, err = s.receive(ctx, row, 0); err != nil {
					return err
				}
				continue
			default:
			}
			if guidance := s.req.Hooks.WorkerGuidance; guidance != nil {
				if msg := guidance(); msg != "" {
					if err := s.progressRequest(ctx, msg); err != nil {
						return err
					}
					continue
				}
			}
			paused, err = s.steer(ctx)
			if err != nil {
				var api *ports.APIError
				if errors.As(err, &api) {
					switch api.Code {
					case ports.ErrStaleRequest:
						continue
					case ports.ErrInputDeliveryUnknown:
						deliveryErr, paused = err, true
						continue
					}
				}
				return err
			}
		}
	}
	return deliveryErr
}

func (s *appServer) interrupt(ctx context.Context) {
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	issued := false
	for wait.Err() == nil && s.terminal == "" {
		if s.native.TurnID != "" && !issued {
			issued = true
			_, _ = s.rpc(wait, "turn/interrupt", map[string]string{"threadId": s.native.ThreadID, "turnId": s.native.TurnID}, true)
			continue
		}
		row, _, err := s.wire.read(wait, s.ticker.C)
		if err != nil {
			return
		}
		if _, err = s.receive(wait, row, 0); err != nil {
			return
		}
	}
}

var appCategories = map[string]string{
	"contextWindowExceeded": "context_overflow", "sessionBudgetExceeded": "quota", "usageLimitExceeded": "quota",
	"rateLimitExceeded": "rate_limit", "serverOverloaded": "overload", "policyCapacityUnavailable": "overload",
	"flexUnavailable": "model_unavailable", "modelNotFound": "model_unavailable", "internalServerError": "provider_error",
	"unauthorized": "auth", "httpConnectionFailed": "network", "responseStreamConnectionFailed": "network",
	"responseStreamDisconnected": "network", "responseTooManyFailedAttempts": "provider_error",
	"threadRollbackFailed": "session_invalid", "sandboxError": "protocol", "badRequest": "protocol",
}

func (s *appServer) failure(err error) ports.WorkerResult {
	if errors.Is(err, platform.ErrStopObservation) {
		return workerFailure(ports.WorkerBlocked, ports.ErrExecutionUnknown, "App-server STOP observation failed.", nil)
	}
	code, category, phase, execution, files, origin := "CODEX_APP_UNSUPPORTED", "protocol", "pre_execution", "none", "none", "ato"
	source := "stdio"
	if s.submitted {
		code, category, phase, execution, files, origin = "TERMINAL_UNVERIFIED", "unknown", "submitted", "unknown", "unknown", "unknown"
	}
	if s.fileEffect {
		files = "occurred"
	}
	if s.terminal != "" {
		code, phase, source = "TURN_FAILED", "terminal", "turn_event"
	}
	recognized := field[string](s.lastError, "codexErrorInfo")
	details := field[object](s.lastError, "codexErrorInfo")
	if len(details) == 1 {
		for key := range details {
			recognized = key
		}
	}
	if kind := appCategories[recognized]; kind != "" {
		code, category, origin = recognized, kind, "external"
	}
	if recognized == "httpConnectionFailed" {
		switch field[int](field[object](details, recognized), "httpStatusCode") {
		case 401:
			code, category = "httpConnectionFailed_401", "auth"
		case 402:
			code, category = "httpConnectionFailed_402", "billing"
		case 429:
			code, category = "httpConnectionFailed_429", "rate_limit"
		case 503:
			code, category = "httpConnectionFailed_503", "overload"
		}
	}
	if s.quota != nil && !s.submitted {
		code, category, source, origin = string(ports.ErrProviderQuota), "quota", "account_rate_limits", "external"
	} else if errors.Is(err, quotaUnverified) && !s.submitted {
		code, category, source, origin = "PROVIDER_QUOTA_UNVERIFIED", "quota", "account_rate_limits", "external"
	} else if errors.Is(err, quotaBindingChanged) && !s.submitted {
		code, category, source = string(ports.ErrProviderBindingChanged), "auth", "account_read"
	}
	var api *ports.APIError
	if errors.As(err, &api) && api.Code == ports.ErrInputDeliveryUnknown {
		code = string(api.Code)
	}
	failure := workerFailure(ports.WorkerBlocked, ports.ErrorCode(code), "Codex app-server turn could not be verified.", nil)
	if s.terminal == "failed" {
		failure.FailureCause = appFailureCause(s.lastError, recognized, details)
		failure.FailureBinding = s.failureBinding
	}
	failure.Quota = s.quota
	failure.Metadata = workerIncident(s.req, source, code, category, phase, execution, files, origin)
	if category == "auth" {
		witness := "native_error"
		failure.AuthWitness = &witness
	}
	return failure
}

func (a Adapter) runAppServer(ctx context.Context, req ports.WorkerRequest, exe string, grant platform.SocketGrant) (out ports.WorkerResult, err error) {
	if a.Exec == nil || a.Inspector == nil || req.Hooks.Event == nil {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "Native process ownership is unavailable.", nil), nil
	}
	env := setEnvironment(a.env(req.RuntimeDir), map[string]string{"TMPDIR": grant.TempDir})
	flags, launch := a.codexLaunch(req, grant)
	argv := append([]string{exe, "app-server"}, flags...)
	argv = append(argv, "--listen", "stdio://")
	hooks := workerExecHooks(req, launch)
	hooks.Stdout = nil // receive forwards turn-bound notifications after checking their identities.
	child, err := a.Exec.Start(ctx, command(ports.ProcessWorker, req.Worktree, env, argv, ""), hooks)
	if err != nil {
		code := executionCode(ports.ProcessResult{}, err)
		out := workerFailure(ports.WorkerBlocked, code, "Codex app-server could not start.", nil)
		if errors.Is(err, unix.EAGAIN) {
			out = workerFailure(ports.WorkerFailed, "EAGAIN", "Local process resources are unavailable.", nil)
			out.Metadata = workerIncident(req, "spawn", "EAGAIN", "provider_error", "pre_execution", "none", "none", "ato")
		}
		return out, nil
	}
	wire := openStdio(ctx, child, 1<<20)
	s := appServer{wire: wire, req: req, secrets: a.secrets(), ticker: time.NewTicker(appServerPollInterval)}
	s.activity = newCodexActivity(ctx, req, ports.WorkerAppServer)
	defer s.ticker.Stop()
	defer func() {
		if cleanupErr := wire.finish(ctx, a.Inspector); cleanupErr != nil {
			out = workerFailure(ports.WorkerBlocked, ports.ErrCleanupBlocked, "Codex app-server cleanup could not be verified.", nil)
		}
		if s.native.ThreadID != "" && s.native.TurnID != "" {
			out.Native = &s.native
		}
	}()
	runErr := s.work(ctx, grant.TempDir)
	if errors.Is(runErr, stopRequested) && s.submitted && s.terminal == "" {
		s.interrupt(ctx)
	}
	if s.terminal == "" {
		s.activity.gap()
	}
	if s.terminal != "" {
		if eventErr := s.event(ctx, "native_turn_terminal", map[string]any{"thread_id": s.native.ThreadID, "turn_id": s.native.TurnID, "status": s.terminal}); eventErr != nil && !errors.Is(runErr, stopRequested) {
			return s.failure(eventErr), nil
		}
	}
	if errors.Is(runErr, stopRequested) && (!s.submitted || s.terminal != "") {
		out = workerFailure(ports.WorkerBlocked, ports.ErrStopped, "Codex app-server execution stopped.", nil)
		out.Reported = true
		return out, nil
	}
	if runErr != nil || s.terminal != "completed" {
		return s.failure(runErr), nil
	}
	parsed, parseErr := contract.WorkerResultFor(req, []byte(s.final))
	if parseErr != nil || containsSecret([]byte(s.final), s.secrets) {
		out = workerFailure(ports.WorkerFailed, badProtocol, "Codex completed without a valid structured result.", nil)
		out.Metadata = workerIncident(req, "turn_event", string(badProtocol), "protocol", "terminal", "occurred", "unknown", "ato")
		return out, nil
	}
	exit := 0
	parsed.ExitCode = &exit
	return parsed, nil
}

// Progress reminders have no task-input authority. Send at most once per
// transition, on the same serialized wire as operator input.
func (s *appServer) progressRequest(ctx context.Context, message string) error {
	// This reminder is advisory. Its reply is consumed like any unsolicited
	// frame. Waiting synchronously could race a perfectly valid terminal frame.
	if err := s.pollStop(ctx); err != nil {
		return err
	}
	// A bounded STOP confirmation can take longer than the write itself.
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.seq++
	return s.wire.write(call, map[string]any{"id": s.seq, "method": "turn/steer", "params": map[string]any{"threadId": s.native.ThreadID, "expectedTurnId": s.native.TurnID, "input": textInput(message)}})
}
