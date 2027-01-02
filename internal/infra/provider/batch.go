package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"golang.org/x/sys/unix"
)

func codexConfig(req ports.WorkerRequest) map[string]any {
	opts := map[string]any{"approval_policy": "never"}
	if req.Sandbox.Mode == ports.SandboxWorkspaceWrite {
		if req.Sandbox.NetworkAccess != nil {
			opts["sandbox_workspace_write.network_access"] = *req.Sandbox.NetworkAccess
		}
		opts["sandbox_workspace_write.writable_roots"] = append([]string{}, req.Sandbox.WritableRoots...)
	}
	if req.Agent.Model == nil {
		for i := 1; i < len(req.ControllerArgs); i++ {
			key, value, _ := strings.Cut(req.ControllerArgs[i], "=")
			if req.ControllerArgs[i-1] != "-c" || key != "model" && key != "model_reasoning_effort" {
				continue
			}
			var selection string
			if json.Unmarshal([]byte(value), &selection) == nil && selection != "" && !strings.ContainsRune(selection, 0) {
				opts[key] = selection
			}
		}
	}
	if req.Agent.Effort != nil {
		opts["model_reasoning_effort"] = *req.Agent.Effort
	}
	return opts
}

func appendSelection(argv []string, flag string, value *string) []string {
	if value != nil {
		return append(argv, flag, *value)
	}
	return argv
}

func claudeFlags(exe, tools, sid string) []string {
	return []string{exe, "--safe-mode", "--restricted", "--no-session-persistence", "--disable-slash-commands",
		"-p", "--output-format", "stream-json", "--verbose", "--permission-mode", "dontAsk",
		"--tools", tools, "--allowedTools", tools, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--session-id", sid}
}

func (a Adapter) runBatch(ctx context.Context, req ports.WorkerRequest, exe string, grant platform.SocketGrant) (ports.WorkerResult, error) {
	run, err := invocation(req.RuntimeDir, "worker")
	if err != nil {
		return ports.WorkerResult{}, err
	}
	kind := req.Agent.Kind
	schema, err := contract.WorkerSchemaFor(req)
	if err != nil {
		return ports.WorkerResult{}, err
	}
	env := a.env(req.RuntimeDir)
	if req.Hooks.WorkerGuidance != nil {
		env = setEnvironment(env, map[string]string{"ATO_WORKER_GUIDANCE": filepath.Join(req.RuntimeDir, ports.WorkerGuidanceFile)})
	}
	var outer *ports.SandboxRequest
	var argv []string
	launch := ports.WorkerLaunchEnvironment{Platform: runtime.GOOS, LocalSocketPolicy: "unsampled", BasicMemory: "unknown"}
	prompt := req.Prompt
	readonly := req.Sandbox.Mode == ports.SandboxReadOnly
	if kind != ports.ProviderCodex {
		launch.SandboxBackend = "required_outer"
		outer = &ports.SandboxRequest{Role: ports.ProcessWorker, Provider: kind, Policy: req.Sandbox,
			Worktree: req.Worktree, RuntimeDir: req.RuntimeDir, WorkerReleaseDir: a.installedWorkerPackage(kind, exe)}
	}
	output := filepath.Join(run, "worker-result.json")
	switch kind {
	case ports.ProviderCodex:
		schemaFile := filepath.Join(run, "worker-schema.json")
		if err := writePrivate(schemaFile, schema); err != nil {
			return ports.WorkerResult{}, err
		}
		env = setEnvironment(env, map[string]string{"TMPDIR": grant.TempDir})
		flags, selected := a.codexLaunch(req, grant)
		launch = selected
		argv = append([]string{exe, "exec", "--sandbox", string(req.Sandbox.Mode)}, flags...)
		config := codexConfig(req)
		for _, key := range []string{"approval_policy", "sandbox_workspace_write.network_access", "sandbox_workspace_write.writable_roots", "model", "model_reasoning_effort"} {
			if value, exists := config[key]; exists {
				encoded, err := json.Marshal(value)
				if err != nil {
					return ports.WorkerResult{}, err
				}
				argv = append(argv, "-c", key+"="+string(encoded))
			}
		}
		argv = append(argv, "--json", "--output-schema", schemaFile, "-o", output)
	case ports.ProviderClaude:
		sid, err := uuid()
		if err != nil {
			return ports.WorkerResult{}, err
		}
		tools := "Read,Glob,Grep"
		if !readonly {
			tools += ",Edit,Write"
		}
		argv = append(claudeFlags(exe, tools, sid), "--json-schema", string(schema))
		env = setEnvironment(env, map[string]string{"CLAUDE_CODE_TMPDIR": filepath.Join(req.RuntimeDir, "tmp"), "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"})
		if !req.Structured {
			prompt += "\nFinal response must match this JSON schema:\n" + string(schema)
		}
	case ports.ProviderCursor:
		argv = []string{exe, "-p", "--output-format", "stream-json", "--workspace", req.Worktree, "--sandbox", "disabled"}
		if readonly {
			argv = append(argv, "--mode", "plan")
		} else {
			argv = append(argv, "--trust", "--force")
		}
		if !req.Structured {
			prompt += "\nFinal response must be exactly one JSON object or one JSON code block matching this schema:\n" + string(schema)
		}
	case ports.ProviderPi:
		guard, err := asset(run, "pi-path-guard.mjs")
		if err != nil {
			return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "The Pi path guard is unavailable.", nil), nil
		}
		tools := "read,grep,find,ls"
		if !readonly {
			tools += ",edit,write"
		}
		argv = []string{exe, "--mode", "json", "--print", "--tools", tools, "--no-extensions", "--no-skills",
			"--no-prompt-templates", "--no-themes", "--no-mcp", "--no-context-files", "--no-approve", "--offline",
			"--extension", guard, "--session", filepath.Join(req.RuntimeDir, "session.jsonl")}
		env = setEnvironment(env, map[string]string{"JITI_CACHE": filepath.Join(req.RuntimeDir, "jiti"), "PI_TELEMETRY": "0",
			"CTASK_AGENT_REPO": req.Worktree, "CTASK_AGENT_SANDBOX": string(req.Sandbox.Mode)})
		if !req.Structured {
			prompt += "\nFinal response must be one JSON object matching this schema:\n" + string(schema)
		}
	}
	argv = appendSelection(argv, "--model", req.Agent.Model)
	if kind == ports.ProviderCodex {
		argv = append(argv, "-")
	}
	secrets := a.secrets()
	if kind == ports.ProviderCursor && containsSecret(jsonData(argv), secrets) {
		return workerFailure(ports.WorkerBlocked, "SECRET_IN_ARGUMENTS", "Cursor arguments contain a credential.", nil), nil
	}
	hooks := workerExecHooks(req, launch)
	if kind == ports.ProviderCodex {
		if activity := newCodexActivity(ctx, req, ports.WorkerBatch); activity != nil {
			prior := hooks.Stdout
			hooks.Stdout = func(chunk []byte) {
				if prior != nil {
					prior(chunk)
				}
				activity.stdout(chunk)
			}
		}
	}
	result, runErr := a.run(ctx, command(ports.ProcessWorker, req.Worktree, env, argv, prompt), hooks, outer)
	code := executionCode(result, runErr)
	diagnostic := strings.TrimSpace(string(result.Stderr))

	payload, metadata, streamError, parseErr := a.batchResult(ctx, req, result.Stdout, output, code)
	stdout, stderr := redactLines(result.Stdout, secrets), redactLines(result.Stderr, secrets)
	leaked := containsSecret(payload, secrets) || containsSecret(metadata, secrets)
	if kind == ports.ProviderCursor {
		leaked = leaked || !bytes.Equal(stdout, result.Stdout) || !bytes.Equal(stderr, result.Stderr)
		if leaked {
			stdout, stderr = []byte("[REDACTED]\n"), []byte("[REDACTED]\n")
		}
	}
	if err = errorsForOutput(run, stdout, stderr, "stdout.jsonl"); err != nil {
		return ports.WorkerResult{}, err
	}
	status := ports.WorkerFailed
	switch code {
	case ports.ErrStopped, processTimeout, ports.ErrCleanupBlocked, ports.ErrExecutionUnknown, ports.ErrUnsupportedCapability, noExecutable:
		return workerFailure(ports.WorkerBlocked, code, "Worker execution could not continue.", result.ExitCode), nil
	}
	if leaked {
		return workerFailure(status, "SECRET_IN_WORKER_OUTPUT", "Worker result contained a credential.", result.ExitCode), nil
	}
	if kind == ports.ProviderCodex {
		if termination := codexTerminationDiagnosticIfUnvalidated(payload, code, Redact(payload, secrets), stdout, stderr, req.Agent.Transport); termination != nil {
			termination.ExitCode = result.ExitCode
			out := workerFailure(status, termination.Code, termination.Reason, result.ExitCode)
			out.Termination = termination
			out.Metadata = jsonData(map[string]any{
				"termination": termination,
				"runtime":     req.Agent.Transport,
				"stdout":      termination.Stdout,
				"stderr":      termination.Stderr,
			})
			return out, nil
		}
	}
	var auth string
	if code == processError && authLine.MatchString(diagnostic) {
		auth = "stderr"
	} else if kind == ports.ProviderClaude && streamError && claudeAuth(lastClaude(result.Stdout)) {
		auth = "terminal_error"
	}
	if auth != "" {
		out := workerFailure(ports.WorkerBlocked, authBlocked, "Provider authentication is required.", result.ExitCode)
		out.AuthWitness = &auth
		out.Metadata = jsonData(map[string]string{"auth_witness": auth})
		return out, nil
	}
	if kind == ports.ProviderCursor && code == processError {
		limit := strings.TrimSuffix(strings.ToLower(diagnostic), ".")
		if limit == "quota exhausted" || limit == "rate limit exceeded" || limit == "too many requests" {
			failureKind, providerCode := "rate_limit", "RATE_LIMIT_EXCEEDED"
			if limit == "quota exhausted" {
				failureKind, providerCode = "quota", "QUOTA_EXHAUSTED"
			}
			out := workerFailure(ports.WorkerBlocked, "PROVIDER_UNAVAILABLE", "Cursor returned a provider limit diagnostic.", result.ExitCode)
			out.Metadata = workerIncident(req, "stderr", providerCode, failureKind, "submitted", "unknown", "unknown", "external")
			return out, nil
		}
	}
	if kind == ports.ProviderCodex && errors.Is(runErr, unix.EAGAIN) && result.ExitCode == nil {
		out := workerFailure(ports.WorkerFailed, "EAGAIN", "Local process resources are unavailable.", nil)
		out.Metadata = workerIncident(req, "spawn", "EAGAIN", "provider_error", "pre_execution", "none", "none", "ato")
		return out, nil
	}
	var piFailure *piTerminalFailure
	if !result.Truncated && errors.As(parseErr, &piFailure) && (code == ok || code == processError) {
		failureCode := code
		if failureCode == ok {
			failureCode = badProtocol
		}
		out := workerFailure(status, failureCode, "Pi returned a terminal provider error.", result.ExitCode)
		out.FailureCause = piFailure.cause
		if nativeID.MatchString(piFailure.provider) && appSelectionID.MatchString(piFailure.model) &&
			!containsSecret([]byte(piFailure.provider), secrets) && !containsSecret([]byte(piFailure.model), secrets) {
			out.FailureBinding, _ = contract.Digest([]string{"pi-batch", piFailure.provider, piFailure.model})
		}
		return out, nil
	}
	if code != ok || streamError {
		out := workerFailure(status, processError, fmt.Sprintf("%s worker process failed.", kind), result.ExitCode)
		if code != ok {
			out.FailureCode = &code
		}
		return out, nil
	}
	var usageErr *usageError
	if errors.As(parseErr, &usageErr) {
		return ports.WorkerResult{}, usageErr.err
	}
	if parseErr != nil || result.Truncated && kind != ports.ProviderCodex {
		return workerFailure(status, badProtocol, "Worker did not return a valid structured result.", result.ExitCode), nil
	}
	out, err := contract.WorkerResultFor(req, payload)
	if err != nil {
		return workerFailure(status, badProtocol, "Worker did not return a valid structured result.", result.ExitCode), nil
	}
	out.ExitCode, out.Metadata = result.ExitCode, metadata
	return out, nil
}

func codexTerminationDiagnosticIfUnvalidated(payload []byte, code ports.ErrorCode, redactedPayload, stdout, stderr []byte, runtime ports.WorkerTransport) *ports.WorkerTerminationDiagnostic {
	if code == ok {
		if _, err := contract.ValidateWorkerResult(payload); err == nil {
			return nil
		}
	}
	return codexTerminationDiagnostic(redactedPayload, stdout, stderr, runtime)
}

// codexTerminationDiagnostic accepts only the provider/runtime's stable
// termination prefixes and Codex's loop-guard worker-result sentence.
// Ordinary worker prose that happens to mention tools or interruptions remains
// an INVALID_PROTOCOL result.
func codexTerminationDiagnostic(payload, stdout, stderr []byte, runtime ports.WorkerTransport) *ports.WorkerTerminationDiagnostic {
	for _, raw := range [][]byte{payload, stderr} {
		for _, line := range bytes.Split(raw, []byte("\n")) {
			if diagnostic := codexTerminationLine(string(line), runtime); diagnostic != nil {
				diagnostic.Stdout, diagnostic.Stderr = boundedTermination(string(stdout)), boundedTermination(string(stderr))
				return diagnostic
			}
		}
	}
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if diagnostic := codexTerminationLine(string(line), runtime); diagnostic != nil {
			diagnostic.Stdout, diagnostic.Stderr = boundedTermination(string(stdout)), boundedTermination(string(stderr))
			return diagnostic
		}
	}
	return nil
}

func codexTerminationLine(value string, runtime ports.WorkerTransport) *ports.WorkerTerminationDiagnostic {
	text := strings.TrimSpace(value)
	lower := strings.ToLower(text)
	code := ports.ErrorCode("")
	switch {
	case strings.HasPrefix(lower, "this turn was stopped before it reached the model:") &&
		strings.Contains(lower, "same tool call") && strings.Contains(lower, "same result every time"):
		code = ports.ErrWorkerLoopDetected
	case strings.HasPrefix(lower, "worker terminated by loop guard:") &&
		(strings.Contains(lower, "write_stdin") || strings.Contains(lower, "repeated tool call")):
		code = ports.ErrWorkerLoopDetected
	case strings.HasPrefix(lower, "worker terminated after repeated tool call:") && strings.Contains(lower, "write_stdin"):
		code = ports.ErrWorkerLoopDetected
	case strings.HasPrefix(lower, "worker loop detected:") &&
		(strings.Contains(lower, "write_stdin") || strings.Contains(lower, "repeated tool call")):
		code = ports.ErrWorkerLoopDetected
	case strings.HasPrefix(lower, "loop detected:") && strings.Contains(lower, "write_stdin"):
		code = ports.ErrWorkerLoopDetected
	case strings.HasPrefix(lower, "provider turn interrupted:"):
		code = ports.ErrProviderTurnInterrupted
	case strings.HasPrefix(lower, "turn interrupted by provider:"):
		code = ports.ErrProviderTurnInterrupted
	}
	if code == "" {
		return nil
	}
	return &ports.WorkerTerminationDiagnostic{
		Code: code, Reason: boundedTermination(text), Source: "codex_batch", Runtime: runtime,
		Execution: "unknown", SideEffects: "unknown",
	}
}

func boundedTermination(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 2048 {
		n := 2048
		for n > 0 && !utf8.RuneStart(value[n]) {
			n--
		}
		return value[:n]
	}
	return value
}

func redactLines(data []byte, secrets []string) []byte {
	lines := bytes.Split(data, []byte("\n"))
	for i, line := range lines {
		clean := Redact(line, secrets)
		if bytes.Equal(clean, line) && containsEncodedSecret(line, secrets) {
			clean = []byte("[redacted]")
		}
		lines[i] = clean
	}
	return bytes.Join(lines, []byte("\n"))
}

func errorsForOutput(run string, stdout, stderr []byte, name string) error {
	if err := writePrivate(filepath.Join(run, name), stdout); err != nil {
		return err
	}
	return writePrivate(filepath.Join(run, "stderr.log"), stderr)
}

func jsonData(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func (a Adapter) batchResult(ctx context.Context, req ports.WorkerRequest, stdout []byte, output string, code ports.ErrorCode) ([]byte, ports.JSONDocument, bool, error) {
	switch req.Agent.Kind {
	case ports.ProviderCodex:
		thread := ""
		for _, line := range bytes.Split(stdout, []byte("\n")) {
			row, err := decode(line)
			if err != nil {
				continue
			}
			switch field[string](row, "type") {
			case "item.completed":
				if err := observeWorkerLoopback(ctx, req, field[object](row, "item"), "command_execution", "aggregated_output", "exit_code"); err != nil {
					return nil, nil, false, err
				}
			case "thread.started":
				thread = field[string](row, "thread_id")
			case "turn.completed":
				data := field[object](row, "usage")
				if err := usage(ctx, req, "codex_exec", "invocation", "cumulative", "turn.completed", thread, data, nil); err != nil {
					return nil, nil, false, &usageError{err}
				}
				goto endCodex
			}
		}
	endCodex:
		if code == ok {
			doc, err := platform.ReadRegularFile(output, outputLimit)
			return doc, nil, false, err
		}
	case ports.ProviderClaude:
		row := lastClaude(stdout)
		sid, cost := field[string](row, "session_id"), field[*float64](row, "total_cost_usd")
		if row != nil {
			if err := usage(ctx, req, "claude", "invocation", "cumulative", "result", sid, field[object](row, "usage"), cost); err != nil {
				return nil, nil, false, &usageError{err}
			}
		}
		return row["structured_output"], jsonData(map[string]any{"session_id": sid, "cost_usd": cost}), field[bool](row, "is_error"), nil
	case ports.ProviderCursor:
		data, failed, err := cursorResult(stdout)
		return data, nil, failed, err
	case ports.ProviderPi:
		data, meta, err := piResult(ctx, req, stdout)
		return data, meta, false, err
	}
	return nil, nil, false, nil
}

func lastClaude(stdout []byte) object {
	var terminal object
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if row, err := decode(line); err == nil && field[string](row, "type") == "result" {
			terminal = row
		}
	}
	return terminal
}

func claudeAuth(row object) bool {
	for _, message := range field[[]string](row, "errors") {
		if authLine.MatchString(strings.TrimSpace(message)) {
			return true
		}
	}
	return false
}

var jsonFence = regexp.MustCompile("(?s)^\x60\x60\x60json[ \\t]*\\r?\\n(.*?)\\r?\\n\x60\x60\x60$")

// Cursor sometimes describes the two Git credential record prefixes literally.
// A bare "password= value" is still an assignment. Only normalize a list of
// empty field names followed by a description of the record format.
var cursorGitFields = regexp.MustCompile(`\b(?:username=[ \t]+(?:and|or)[ \t]+password=|password=[ \t]+(?:and|or)[ \t]+username=)[ \t]+(?:lines|fields|keys|prefixes)[.,;]?(?:[ \t\r\n]|$)`)

func cursorDocument(value []byte) []byte {
	var content string
	if json.Unmarshal(value, &content) == nil && len(value) > 0 && value[0] == '"' {
		value = []byte(content)
	}
	value = bytes.TrimSpace(value)
	if fields := jsonFence.FindSubmatch(value); len(fields) == 2 {
		value = fields[1]
	}
	doc, err := decode(value)
	if err != nil || field[string](doc, "status") != string(ports.WorkerCompleted) {
		return value
	}
	summary := field[string](doc, "summary")
	clean := cursorGitFields.ReplaceAllStringFunc(summary, func(list string) string {
		return strings.ReplaceAll(list, "=", "")
	})
	if clean == summary {
		return value
	}
	doc["summary"] = jsonData(clean)
	return jsonData(doc)
}

func cursorResult(stdout []byte) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(stdout)
	if jsonFence.Match(trimmed) {
		return cursorDocument(trimmed), false, nil
	}
	if doc, err := decode(trimmed); err == nil && (doc["type"] == nil || field[string](doc, "type") == "worker.result") {
		return cursorDocument(trimmed), false, nil
	}
	var assistant string
	var terminal object
	failed := false
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		row, err := decode(line)
		if err != nil {
			return nil, failed, err
		}
		kind := field[string](row, "type")
		switch kind {
		case "assistant":
			msg := field[object](row, "message")
			assistant = field[string](msg, "content")
			for _, part := range field[[]object](msg, "content") {
				if field[string](part, "type") == "text" {
					assistant += field[string](part, "text")
				}
			}
		case "result":
			terminal = row
		}
		failed = failed || kind == "error" || field[bool](row, "is_error") ||
			kind == "result" && strings.HasPrefix(field[string](row, "subtype"), "error")
	}
	final := cursorDocument(terminal["result"])
	answer := strings.TrimSpace(assistant)
	if raw, text := field[string](terminal, "result"), answer; text != "" && strings.HasSuffix(strings.TrimSpace(raw), text) {
		if _, err := contract.ValidateWorkerResult(final); err != nil {
			final = cursorDocument([]byte(answer))
		}
	}
	return final, failed, nil
}

func piResult(ctx context.Context, req ports.WorkerRequest, stdout []byte) ([]byte, ports.JSONDocument, error) {
	var final object
	var messages []object
	var session string
	terminal := false
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		row, err := decode(line)
		if err != nil {
			return nil, nil, err
		}
		switch field[string](row, "type") {
		case "agent_start", "turn_start", "message_start", "message_update":
			final = nil
			terminal = false
		case "agent_end", "agent_settled":
			terminal = final != nil
		case "session":
			if session == "" {
				session = field[string](row, "id")
			}
		case "message_end":
			msg := field[object](row, "message")
			if field[string](msg, "role") == "assistant" {
				terminal = false
				final = msg
				messages = append(messages, msg)
			}
		}
	}
	if terminal && field[string](final, "stopReason") == "error" {
		if failure := piFailureFromMessage(final); failure != nil {
			return nil, nil, failure
		}
	}
	if !terminal || field[string](final, "stopReason") != "stop" {
		return nil, nil, contract.Error(badProtocol, nil)
	}
	for i, msg := range messages {
		id, timestamp := field[*string](msg, "id"), field[*int64](msg, "timestamp")
		key := []any{i}
		if id != nil || timestamp != nil {
			key = []any{id, timestamp}
		}
		event, err := contract.Digest(key)
		if err != nil {
			return nil, nil, err
		}
		if err = usage(ctx, req, "pi", "invocation", "delta", string(event), session, field[object](msg, "usage"), nil); err != nil {
			return nil, nil, &usageError{err}
		}
	}
	var answer strings.Builder
	for _, part := range field[[]object](final, "content") {
		if field[string](part, "type") == "text" {
			answer.WriteString(field[string](part, "text"))
		}
	}
	return []byte(answer.String()), jsonData(map[string]any{"session_id": session, "usage": final["usage"]}), nil
}
