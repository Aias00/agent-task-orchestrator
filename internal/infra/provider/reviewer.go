package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"golang.org/x/sys/unix"
)

func (a Adapter) RunReview(ctx context.Context, req ports.ReviewRequest) (ports.ReviewResult, error) {
	switch req.Agent.Kind {
	case ports.ProviderCodex, ports.ProviderClaude, ports.ProviderAGY, ports.ProviderACPX:
	default:
		return reviewFailure(ports.ErrUnsupportedCapability), nil
	}
	if req.Binding.Phase != "" && req.Binding.Phase != ports.ReviewInitial && req.Binding.Phase != ports.ReviewResponse {
		return reviewFailure(ports.ErrInvalidEvidence), nil
	}
	if req.SessionMode != "fresh_only" && req.SessionMode != "resume_if_supported" && req.SessionMode != "require_resume" {
		return reviewFailure(ports.ErrInvalidSpec), nil
	}
	if req.SessionMode == "fresh_only" {
		req.ResumeSessionID = nil
	}
	if req.Agent.Kind == ports.ProviderClaude && req.SessionMode == "require_resume" {
		return reviewFailure("RESUME_NOT_QUALIFIED"), nil
	}
	if req.ResumeSessionID != nil && (!identifier(*req.ResumeSessionID) || strings.HasPrefix(*req.ResumeSessionID, "-")) {
		return reviewFailure("SESSION_MISMATCH"), nil
	}
	if req.Binding.Phase == ports.ReviewResponse && req.SessionMode == "require_resume" && req.ResumeSessionID == nil {
		return reviewFailure("SESSION_MISMATCH"), nil
	}
	if req.Agent.Kind == ports.ProviderAGY && len(req.Prompt) >= maxPromptArg || len(req.Prompt) > 2<<20 {
		return reviewFailure("REVIEW_PROMPT_TOO_LARGE"), nil
	}
	if err := prepareRuntime(req.Worktree, req.RuntimeDir); err != nil {
		return ports.ReviewResult{}, err
	}
	if stop, err := stopped(ctx, req.Hooks.Exec); stop || err != nil {
		return reviewFailure(ports.ErrStopped), err
	}
	if req.Agent.Kind == ports.ProviderACPX {
		return a.runACP(ctx, req)
	}
	return a.runCLIReview(ctx, req)
}

func (a Adapter) runCLIReview(ctx context.Context, req ports.ReviewRequest) (ports.ReviewResult, error) {
	kind := req.Agent.Kind
	exe := a.ResolveExecutable(kind)
	if exe == "" {
		return reviewFailure(noExecutable), nil
	}
	run, err := invocation(req.RuntimeDir, "review")
	if err != nil {
		return ports.ReviewResult{}, err
	}
	schema, err := contract.ReviewSchemaFor(req)
	if err != nil {
		return ports.ReviewResult{}, err
	}
	schemaFile, outputFile := filepath.Join(run, "review-schema.json"), filepath.Join(run, "review-output.json")
	if kind != ports.ProviderClaude {
		if err = writePrivate(schemaFile, schema); err != nil {
			return ports.ReviewResult{}, err
		}
	}
	env := a.env(req.RuntimeDir)
	prompt := req.Prompt
	var argv []string
	var outer *ports.SandboxRequest
	var localSession string
	if kind != ports.ProviderCodex {
		outer = &ports.SandboxRequest{Role: ports.ProcessReviewer, Provider: kind,
			Policy: ports.SandboxPolicy{Mode: ports.SandboxReadOnly}, Worktree: req.Worktree, RuntimeDir: req.RuntimeDir}
	}
	switch kind {
	case ports.ProviderCodex:
		argv = []string{exe, "exec"}
		if req.ResumeSessionID != nil {
			argv = append(argv, "resume", *req.ResumeSessionID, "-c", `sandbox_mode="read-only"`)
		} else {
			argv = append(argv, "--sandbox", "read-only")
		}
		argv = append(argv, "-c", `approval_policy="never"`, "--json", "--output-schema", schemaFile, "-o", outputFile)
		if req.Agent.Effort != nil {
			argv = append(argv, "-c", "model_reasoning_effort="+string(jsonData(*req.Agent.Effort)))
		}
	case ports.ProviderClaude:
		localSession, err = uuid()
		if err != nil {
			return ports.ReviewResult{}, err
		}
		argv = append(claudeFlags(exe, "Read,Glob,Grep", localSession), "--json-schema", string(schema))
		argv = appendSelection(argv, "--effort", req.Agent.Effort)
		env = setEnvironment(env, map[string]string{"CLAUDE_CODE_TMPDIR": filepath.Join(req.RuntimeDir, "tmp")})
	case ports.ProviderAGY:
		argv = []string{exe, "-p", req.Prompt, "--output-format", "json", "--json-schema", schemaFile, "--disable-slash-commands"}
		argv = appendSelection(argv, "--conversation", req.ResumeSessionID)
		argv = appendSelection(argv, "--effort", req.Agent.Effort)
		prompt = ""
	}
	argv = appendSelection(argv, "--model", req.Agent.Model)
	if kind == ports.ProviderCodex {
		argv = append(argv, "-")
	}
	secrets := a.secrets()
	if containsSecret(jsonData(argv), secrets) {
		return reviewFailure("SECRET_IN_REVIEW"), nil
	}
	if kind == ports.ProviderCodex && req.PromptCopy {
		// TMPDIR is private to this format attempt. Expose only the same
		// redacted bytes sent on stdin, outside the repository and argv.
		file := filepath.Join(req.RuntimeDir, "tmp", ports.ReviewPromptFile)
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
		if err != nil {
			return ports.ReviewResult{}, err
		}
		defer os.Remove(file)
		_, writeErr := f.WriteString(prompt)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return ports.ReviewResult{}, err
		}
	}
	result, runErr := a.run(ctx, command(ports.ProcessReviewer, req.Worktree, env, argv, prompt), req.Hooks.Exec, outer)
	if req.Binding.MemberID != nil {
		if err = errorsForOutput(run, redactLines(result.Stdout, secrets), redactLines(result.Stderr, secrets), "stdout.log"); err != nil {
			return ports.ReviewResult{}, err
		}
	}
	if errors.Is(runErr, unix.E2BIG) && kind == ports.ProviderAGY {
		return reviewFailure("REVIEW_PROMPT_TOO_LARGE"), nil
	}
	code := executionCode(result, runErr)
	if code == processError && authLine.MatchString(strings.TrimSpace(string(result.Stderr))) {
		return reviewAuth("stderr"), nil
	}
	if code != ok && code != processError {
		return reviewFailure(code), nil
	}
	var doc []byte
	var session string
	if kind == ports.ProviderClaude {
		terminal := lastClaude(result.Stdout)
		if field[bool](terminal, "is_error") {
			if claudeAuth(terminal) {
				return reviewAuth("terminal_error"), nil
			}
			return reviewFailure(processError), nil
		}
		doc, session = terminal["structured_output"], localSession
	}
	if code != ok {
		return reviewFailure(code), nil
	}
	if result.Truncated {
		return reviewFailure(badProtocol), nil
	}
	switch kind {
	case ports.ProviderCodex:
		starts := 0
		for _, line := range bytes.Split(result.Stdout, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			envelope, err := decode(line)
			if err != nil {
				return reviewFailure(badProtocol), nil
			}
			if field[string](envelope, "type") == "thread.started" {
				session = field[string](envelope, "thread_id")
				starts++
			}
		}
		if starts != 1 {
			session = ""
		}
		doc, err = platform.ReadRegularFile(outputFile, outputLimit)
		if err != nil {
			doc = nil
		}
	case ports.ProviderAGY:
		envelope, err := decode(result.Stdout)
		if err != nil || field[string](envelope, "status") != "SUCCESS" {
			out := reviewFailure(badProtocol)
			out.Detail = "Expected a valid AGY success envelope containing structured_output."
			return out, nil
		}
		session, doc = field[string](envelope, "conversation_id"), envelope["structured_output"]
	}
	if kind != ports.ProviderClaude && req.ResumeSessionID != nil && *req.ResumeSessionID != session {
		return reviewFailure("SESSION_MISMATCH"), nil
	}
	return reviewDocument(req, doc, session, secrets), nil
}

func reviewAuth(witness string) ports.ReviewResult {
	out := reviewFailure(authBlocked)
	out.Metadata = jsonData(map[string]string{"auth_witness": witness})
	return out
}

func reviewDocument(req ports.ReviewRequest, doc []byte, session string, secrets []string) ports.ReviewResult {
	out := reviewFailure(badProtocol)
	if identifier(session) && !containsSecret([]byte(session), secrets) {
		out.SessionID = &session
	}
	if containsSecret(doc, secrets) {
		return reviewFailure("SECRET_IN_REVIEW")
	}
	var verdict ports.ReviewVerdict
	var err error
	if req.Structured {
		verdict, out.Responses, err = contract.DecodeReviewMessage(req, doc)
	} else if req.Binding.Phase == ports.ReviewResponse {
		verdict, out.Responses, err = contract.ValidateReviewResponse(doc, nil, req.AssessmentsRequired)
	} else {
		verdict, err = contract.ValidateReviewVerdict(doc, req.AssessmentsRequired)
	}
	if err != nil {
		out.Detail = string(Redact([]byte(err.Error()), secrets))
		return out
	}
	if req.Structured {
		out.Draft = doc
	}
	out.OK, out.Code, out.Verdict = true, ok, &verdict
	return out
}

func reviewHasSensitiveText(doc []byte, pattern func(string) bool) bool {
	var value any
	if json.Unmarshal(doc, &value) != nil {
		return false
	}
	var contains func(any) bool
	contains = func(value any) bool {
		switch item := value.(type) {
		case string:
			return pattern(item)
		case []any:
			for _, v := range item {
				if contains(v) {
					return true
				}
			}
		case map[string]any:
			for _, v := range item {
				if contains(v) {
					return true
				}
			}
		}
		return false
	}
	return contains(value)
}

// RedactReviewEvidence strips private values from display text without clipping evidence.
func RedactReviewEvidence(value string, secrets, paths []string) string {
	value = string(Redact([]byte(value), secrets))
	paths = slices.Clone(paths)
	slices.SortFunc(paths, func(a, b string) int { return len(b) - len(a) })
	for _, path := range paths {
		if filepath.IsAbs(path) && path != "/" {
			value = strings.ReplaceAll(value, "file://"+path, "[host-path]")
			value = strings.ReplaceAll(value, path, "[host-path]")
		}
	}
	value = credential.RedactAssignments(value)
	value = reviewKnownPathSuffix.ReplaceAllString(value, "[host-path]")
	value = reviewHostFileURI.ReplaceAllString(value, "[host-path]")
	return reviewHostPath.ReplaceAllString(value, "${1}[host-path]")
}

var reviewKnownPathSuffix = regexp.MustCompile(`\[host-path\]/[^\s"'<>|,;)\]}\x60]+`)
var reviewHostFileURI = regexp.MustCompile(`(?i)\bfile://[^\s"'<>|,;)\]}\x60]+`)
var reviewHostPath = regexp.MustCompile(`(?i)(^|[^[:word:]:/.\]])/(?:Users|home|private|var|tmp|Volumes|opt)/[^\s"'<>|,;)\]}\x60]*`)
