// Package provider implements the vendor worker and reviewer protocols.
package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

//go:embed assets/*.mjs
var assets embed.FS

const (
	ok             ports.ErrorCode = "OK"
	processError   ports.ErrorCode = "PROCESS_ERROR"
	processTimeout ports.ErrorCode = "TIMEOUT"
	badProtocol    ports.ErrorCode = "INVALID_PROTOCOL"
	noExecutable   ports.ErrorCode = "EXECUTABLE_UNAVAILABLE"
	authBlocked    ports.ErrorCode = "AUTH_BLOCKED"
	outputLimit                    = 8 << 20
	maxPromptArg                   = 128*1024 - 1
)

type Config struct {
	Env                       []string // nil inherits the host environment.
	Executables               map[ports.ProviderKind]string
	ManagedBin                string
	TransportCredentialNames  []string
	TransportCredentialValues []string
	CodexHome                 string
	CodexDefaultModel         string
	CodexDisabledMCP          []string
	CodexConfiguredMCP        map[string]bool
	CodexLocalSockets         []string
	ACPX                      *ACPXConfig
	DSH                       *DSHConfig
	ManagedWorktreePath       func(string) bool
}

// Adapter shares host process ownership and sandbox policy across the
// registered protocols. The run owner supplies durable hooks for each call.
type Adapter struct {
	Exec      ports.Exec
	Sandbox   ports.Sandbox
	Inspector ports.ProcessInspector
	Config    Config
}

var (
	_ ports.WorkerAdapter  = Adapter{}
	_ ports.ReviewAdapter  = Adapter{}
	_ ports.ProviderDoctor = Adapter{}
)

func (a Adapter) environment() []string {
	if a.Config.Env != nil {
		return slices.Clone(a.Config.Env)
	}
	return os.Environ()
}

// Environment removes origin identity, DSH credentials and the configured
// transport credentials, including credentials embedded in other values.
func Environment(env, credentialNames, credentialValues []string) []string {
	return filterEnvironment(env, credentialNames, credentialValues, true)
}

// ControllerEnvironment removes transport credentials before the internal
// executor process receives its environment.
func ControllerEnvironment(env, credentialNames []string) []string {
	return filterEnvironment(env, credentialNames, nil, false)
}

func filterEnvironment(env, credentialNames, credentialValues []string, provider bool) []string {
	names := map[string]bool{
		"ATO_PG_DSN": true, "ATO_CONTROLLER_TOKEN": true, "ATO_NODE_TOKEN": true,
		"PGPASSWORD": true, "PGPASSFILE": true, "PGSSLKEY": true, "PGSSLCERT": true,
	}
	for _, name := range credentialNames {
		names[name] = true
	}
	if provider {
		for _, name := range []string{
			"CODEX_THREAD_ID", "ANTIGRAVITY_CONVERSATION_ID", "ATO_SUBMISSION_KIND",
			"ATO_ACTOR_FILE", "CLAUDE_CODE_SESSION_ID", "DEEPSEEK_API_KEY",
			"ATO_CONFLICT_REPAIR_WORKER", "ATO_CONFLICT_REPAIR_PARENTS",
		} {
			names[name] = true
		}
	}
	private := func(name string) bool {
		return names[name] || provider && strings.HasPrefix(name, "ATO_DSH_PROVIDER_") ||
			strings.HasPrefix(name, "ATO_SERVER_") || strings.HasPrefix(name, "ATO_CLUSTER_")
	}
	values := make(map[string]bool)
	var embeddedSecrets []string
	for _, value := range credentialValues {
		if value != "" {
			values[value] = true
			if len(value) >= 8 {
				embeddedSecrets = append(embeddedSecrets, value)
			}
		}
	}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if value != "" && strings.HasPrefix(key, "ATO_SERVER_TOKEN_") {
			embeddedSecrets = append(embeddedSecrets, value)
		}
		if value != "" && (names[key] || strings.HasPrefix(key, "ATO_CLUSTER_") ||
			provider && strings.HasPrefix(key, "ATO_DSH_PROVIDER_")) {
			values[value] = true
			if len(value) >= 8 {
				embeddedSecrets = append(embeddedSecrets, value)
			}
		}
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, value, valid := strings.Cut(entry, "=")
		if valid && !private(name) && !values[value] &&
			!slices.ContainsFunc(embeddedSecrets, func(token string) bool { return strings.Contains(value, token) }) {
			out = append(out, entry)
		}
	}
	return out
}

func envValue(env []string, key string) string {
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if name == key {
			return value
		}
	}
	return ""
}

func setEnvironment(env []string, values map[string]string) []string {
	out := make([]string, 0, len(env)+len(values))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if _, found := values[key]; !found {
			out = append(out, entry)
		}
	}
	for key, value := range values {
		out = append(out, key+"="+value)
	}
	return out
}

func (a Adapter) env(run string) []string {
	return setEnvironment(Environment(a.environment(), a.Config.TransportCredentialNames, a.Config.TransportCredentialValues), map[string]string{
		"TMPDIR": filepath.Join(run, "tmp"),
	})
}

// ResolveExecutable finds a provider CLI using the host override, PATH and managed CLI directory.
func (a Adapter) ResolveExecutable(kind ports.ProviderKind) string {
	env := a.environment()
	name := string(kind)
	if kind == ports.ProviderCursor {
		name = "cursor-agent"
	}
	binary := a.Config.Executables[kind]
	for _, prefix := range []string{"ATO_", "CTASK_"} {
		if binary == "" {
			binary = envValue(env, prefix+strings.ToUpper(string(kind))+"_BIN")
		}
	}
	explicit := binary != ""
	if binary == "" {
		binary = name
	}
	candidates := []string{binary}
	if !strings.ContainsRune(binary, filepath.Separator) {
		candidates = nil
		for _, dir := range filepath.SplitList(envValue(env, "PATH")) {
			if filepath.IsAbs(dir) {
				candidates = append(candidates, filepath.Join(dir, binary))
			}
		}
	}
	if !explicit {
		managed := a.Config.ManagedBin
		if managed == "" {
			managed = filepath.Join(envValue(env, "HOME"), ".local/share/ctask-agent-clis/node_modules/.bin")
		}
		candidates = append(candidates, filepath.Join(managed, name))
	}
	for _, candidate := range candidates {
		if path := regularPath(candidate, true); path != "" {
			return path
		}
	}
	return ""
}

func regularPath(path string, executable bool) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || executable && unix.Access(resolved, unix.X_OK) != nil {
		return ""
	}
	return resolved
}

func privateDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return contract.Error(ports.ErrInvalidSpec, nil)
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || !ownedByUser(path) {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return nil
}

func ownedByUser(path string) bool {
	var info unix.Stat_t
	return unix.Lstat(path, &info) == nil && info.Uid == uint32(os.Getuid())
}

func prepareRuntime(worktree, run string) error {
	work, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return err
	}
	if within(run, work) || within(work, run) {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err = privateDir(run); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(run)
	if err != nil {
		return err
	}
	if within(resolved, work) || within(work, resolved) {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return privateDir(filepath.Join(run, "tmp"))
}

func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func writePrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func readPrivate(path string, max int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		return nil, errors.New("invalid provider output file")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if int64(len(data)) > max {
		return nil, errors.New("provider output exceeded limit")
	}
	return data, err
}

func asset(run, name string) (string, error) {
	data, err := assets.ReadFile("assets/" + name)
	if err != nil {
		return "", err
	}
	path := filepath.Join(run, name)
	return path, writePrivate(path, data)
}

func invocation(run, label string) (string, error) {
	return os.MkdirTemp(run, label+"-")
}

func uuid() (string, error) {
	var v [16]byte
	if _, err := rand.Read(v[:]); err != nil {
		return "", err
	}
	v[6], v[8] = v[6]&0x0f|0x40, v[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", v[:4], v[4:6], v[6:8], v[8:10], v[10:]), nil
}

func command(role ports.ProcessRole, worktree string, env, argv []string, prompt string) ports.ExecRequest {
	return ports.ExecRequest{Role: role, Argv: argv, Directory: worktree, Env: env,
		Stdin: []byte(prompt), NewSession: true, MaxOutputBytes: outputLimit}
}

func (a Adapter) run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks, outer *ports.SandboxRequest) (ports.ProcessResult, error) {
	if a.Exec == nil {
		return ports.ProcessResult{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if outer == nil {
		return a.Exec.Run(ctx, req, hooks)
	}
	if a.Sandbox == nil {
		return ports.ProcessResult{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	// The platform implementation pairs Prepare with cleanup after a
	// witnessed process exit. Injected sandboxes can implement the same API.
	runner, ok := a.Sandbox.(interface {
		Run(context.Context, ports.SandboxRequest, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
	})
	if !ok {
		return ports.ProcessResult{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return runner.Run(ctx, *outer, req, hooks)
}

func (a Adapter) RunWorker(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
	if req.Agent.Kind != req.Dispatch.Worker.Kind || req.Agent.Transport != req.Dispatch.Worker.Transport ||
		!equal(req.Agent.Model, req.Dispatch.Worker.Model) || !equal(req.Agent.Effort, req.Dispatch.Worker.Effort) {
		return ports.WorkerResult{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	if req.Dispatch.Ref.ID < 1 || req.Dispatch.Ref.TaskID != req.Dispatch.Run.Task.ID ||
		req.Dispatch.Ref.RunID == nil || *req.Dispatch.Ref.RunID != req.Dispatch.Run.RunID ||
		req.Dispatch.Run.Attempt < 1 || req.Dispatch.PromptSHA == "" || contract.SHA256([]byte(req.Prompt)) != req.Dispatch.PromptSHA {
		return ports.WorkerResult{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	if req.Sandbox.Mode != ports.SandboxWorkspaceWrite && req.Sandbox.Mode != ports.SandboxReadOnly {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "Unsupported worker sandbox policy.", nil), nil
	}
	if req.Agent.Transport != "" && req.Agent.Transport != ports.WorkerBatch &&
		(req.Agent.Kind != ports.ProviderCodex || req.Agent.Transport != ports.WorkerAppServer) {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "Unsupported worker transport.", nil), nil
	}
	work, err := filepath.EvalSymlinks(req.Worktree)
	if err != nil || !filepath.IsAbs(work) {
		return ports.WorkerResult{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	req.Worktree = work
	if err := prepareRuntime(req.Worktree, req.RuntimeDir); err != nil {
		return ports.WorkerResult{}, err
	}
	switch req.Agent.Kind {
	case ports.ProviderCodex, ports.ProviderClaude, ports.ProviderCursor, ports.ProviderPi, ports.ProviderDSH:
	default:
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "Unsupported worker provider.", nil), nil
	}
	if req.Agent.Kind == ports.ProviderDSH {
		return a.runDSH(ctx, req)
	}
	exe := a.ResolveExecutable(req.Agent.Kind)
	if req.Agent.Kind == ports.ProviderCursor {
		if code, detail := a.cursorPreflight(ctx, exe); code != ok {
			out := workerFailure(ports.WorkerBlocked, code, detail, nil)
			out.NextStep = detail
			return out, nil
		}
	} else if exe == "" {
		return workerFailure(ports.WorkerBlocked, noExecutable, "Worker executable is unavailable.", nil), nil
	}
	if req.Agent.Kind == ports.ProviderCodex {
		if component := codexWorkerComponent(exe); component != "" {
			return workerFailure(ports.WorkerBlocked, noExecutable, "Missing or invalid standalone Codex worker component.", nil), nil
		}
		// Apply the host default to the launch after checking the frozen selection.
		if req.Agent.Model == nil && a.Config.CodexDefaultModel != "" {
			req.Agent.Model = &a.Config.CodexDefaultModel
		}
		grant, err := platform.CodexWorkerSockets(req.Worktree, req.RuntimeDir, req.Sandbox, a.Config.CodexLocalSockets)
		if err != nil {
			return ports.WorkerResult{}, err
		}
		run := a.runBatch
		if req.Agent.Transport == ports.WorkerAppServer {
			run = a.runAppServer
		}
		result, runErr := run(ctx, req, exe, grant)
		removeTemp := result.FailureCode == nil || *result.FailureCode != ports.ErrCleanupBlocked
		if cleanupErr := grant.Close(removeTemp); cleanupErr != nil {
			var pathErr *os.PathError
			if errors.As(cleanupErr, &pathErr) {
				cleanupErr = pathErr.Err
			}
			result.TempCleanupFailure = &ports.TempCleanupFailure{
				Directory: filepath.Base(grant.TempDir), Reason: cleanupErr.Error(),
			}
		}
		return result, runErr
	}
	return a.runBatch(ctx, req, exe, platform.SocketGrant{})
}

func equal[T comparable](left, right *T) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func workerFailure(status ports.WorkerStatus, code ports.ErrorCode, message string, exit *int) ports.WorkerResult {
	return ports.WorkerResult{Status: status, Summary: message, Blocker: string(code), FailureCode: &code, ExitCode: exit}
}

func reviewFailure(code ports.ErrorCode) ports.ReviewResult { return ports.ReviewResult{Code: code} }

func executionCode(result ports.ProcessResult, err error) ports.ErrorCode {
	var api *ports.APIError
	if result.Cleanup == ports.ProcessUnknown && result.ExitCode != nil ||
		errors.Is(err, platform.ErrProcessUnknown) {
		return ports.ErrCleanupBlocked
	}
	if result.Code == ports.ErrStopped {
		return ports.ErrStopped
	}
	if errors.As(err, &api) {
		return api.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return processTimeout
	}
	if platform.SandboxSetupFailure(result) {
		return ports.ErrUnsupportedCapability
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
		return noExecutable
	}
	if err != nil {
		return processError
	}
	if result.Cleanup != ports.ProcessExited && result.Cleanup != ports.ProcessAbsent {
		return ports.ErrCleanupBlocked
	}
	if result.Code != ok || result.ExitCode == nil || *result.ExitCode != 0 {
		return processError
	}
	return ok
}

var (
	secretName = regexp.MustCompile(`(?i)secret|token|password|credential|api.?key|actor`)
	authLine   = regexp.MustCompile(`(?i)^(?:error:\s*)?(?:not logged in|not authenticated|authentication required|auth required|login required|invalid api key|no api key(?: found)?)(?:[.!]|; no api key found)?$`)
)

func Secrets(env, explicit []string) []string {
	out := slices.Clone(explicit)
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if value != "" && (credential.IsDSHKeyEnvName(key) || key == credential.FeishuEncryptKeyEnvName ||
			len(value) >= 8 && secretName.MatchString(key)) {
			out = append(out, value)
		}
	}
	return out
}

func (a Adapter) secrets() []string {
	env := a.environment()
	explicit := slices.Clone(a.Config.TransportCredentialValues)
	for _, name := range a.Config.TransportCredentialNames {
		explicit = append(explicit, envValue(env, name))
	}
	return Secrets(env, explicit)
}

func Redact(data []byte, secrets []string) []byte {
	return redact(data, secrets, "[redacted]")
}

func redact(data []byte, secrets []string, replacement string) []byte {
	forms := make(map[string]bool)
	for _, value := range secrets {
		if value == "" {
			continue
		}
		forms[value] = true
		encoded, _ := json.Marshal(value)
		forms[string(encoded[1:len(encoded)-1])] = true
		var unescaped bytes.Buffer
		encoder := json.NewEncoder(&unescaped)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(value)
		literal := string(unescaped.Bytes()[1 : unescaped.Len()-2])
		forms[literal] = true
		var ascii strings.Builder
		for _, r := range literal {
			switch {
			case r < 128:
				ascii.WriteRune(r)
			case r <= 0xffff:
				fmt.Fprintf(&ascii, "\\u%04x", r)
			default:
				high, low := utf16.EncodeRune(r)
				fmt.Fprintf(&ascii, "\\u%04x\\u%04x", high, low)
			}
		}
		forms[ascii.String()] = true
	}
	ordered := make([]string, 0, len(forms))
	for form := range forms {
		ordered = append(ordered, form)
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	for _, form := range ordered {
		data = bytes.ReplaceAll(data, []byte(form), []byte(replacement))
	}
	return credential.RedactTokens(data, replacement)
}

func containsSecret(doc []byte, secrets []string) bool {
	return !bytes.Equal(doc, Redact(doc, secrets)) || containsEncodedSecret(doc, secrets)
}

func containsEncodedSecret(doc []byte, secrets []string) bool {
	var value any
	if json.Unmarshal(doc, &value) == nil {
		encoded, err := contract.Encode(value)
		return err == nil && !bytes.Equal(encoded, Redact(encoded, secrets))
	}
	return false
}

type object = map[string]json.RawMessage

func decode(data []byte) (object, error) {
	doc, err := (contract.Codec{}).StrictObject(data, badProtocol)
	if err != nil {
		return nil, err
	}
	var obj object
	err = json.Unmarshal(doc, &obj)
	return obj, err
}

func field[T any](obj object, name string) T {
	var out T
	if json.Unmarshal(obj[name], &out) != nil {
		var zero T
		return zero
	}
	return out
}

func identifier(id string) bool {
	return id != "" && len(id) <= 256 && strings.TrimSpace(id) == id &&
		strings.IndexFunc(id, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

func stopped(ctx context.Context, hooks ports.ExecHooks) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if hooks.Stop == nil {
		return false, nil
	}
	return hooks.Stop(ctx)
}

func timeNow() time.Time { return time.Now().UTC() }
