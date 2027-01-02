package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"golang.org/x/sys/unix"
)

const (
	dshVersion     = "0.2.2-rc.2"
	dshMinimumNode = "24.9.0"
	dshProvider    = "deepseek-official"
	dshBaseURL     = "https://api.deepseek.com/anthropic"
	dshResolve     = `
const {createRequire} = require('node:module');
const resolve = createRequire(process.argv[1]);
const packages = ['headless', 'base'].map(id => {
	const name = '@deepseek-ai/dsh-' + id;
	const file = resolve.resolve(name + '/package.json');
	if (resolve(file).name !== name) throw Error('unexpected package');
	return {version: resolve(file).version, file};
});
console.log(JSON.stringify({node: process.versions.node, packages}));
`
)

type DSHModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type DSHConfig struct {
	Executable    string                             `json:"executable"`
	Node          string                             `json:"node"`
	DefaultModel  string                             `json:"default_model"`
	Models        map[string]DSHModel                `json:"models"`
	APIKeyEnv     string                             `json:"api_key_env"`
	BaseURL       string                             `json:"base_url"`
	CAFile        string                             `json:"ca_file"`
	VerifiedModes map[ports.SandboxMode]ports.SHA256 `json:"verified_modes"`
}

var (
	dshModelName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]*(?:\[[A-Za-z][A-Za-z0-9_-]*=[A-Za-z0-9_.:/-]+(?:,[A-Za-z][A-Za-z0-9_-]*=[A-Za-z0-9_.:/-]+)*\])?$`)
	dshNodeVersion     = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	dshReportedVersion = regexp.MustCompile(`^[0-9A-Za-z.-]{1,80}$`)
	dshSafeEnv         = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}
	dshDisabled        = strings.Fields(`
tool-plugin-manager plugin-manager hmr config-editor settings
credentials authorization deepseek-account llm-deepseek-account llm-pi-ai
session-title-llm otel session-telemetry-otel pwsh-sandbox shell-env
tool-bash tool-pwsh tool-fs-search tool-jobs jobs tool-working-directory
skill skill-filesystem tool-skill command-feedback goal goal-round-driver command-goal tool-goal plan-mode
subagent agent-team tool-agent-team subagent-spawn-in-process subagent-fork-in-process
tool-subagent-control tool-subagent tool-subagent-fork ptc-runtime workflow-ptc tool-workflow tool-executor-ptc
web web-search-deepseek web-deepseek-api web-fetch-http tool-web mcp-resources
`)
)

func (a Adapter) dshInstallationPath(path, worktree, run string, executable bool) string {
	path = regularPath(path, executable)
	if path == "" || a.Config.ManagedWorktreePath != nil && a.Config.ManagedWorktreePath(path) {
		return ""
	}
	protected := []string{worktree, run}
	atoHome := platform.EnvValue(a.environment(), "ATO_HOME")
	if atoHome == "" {
		if home := platform.EnvValue(a.environment(), "HOME"); home != "" {
			atoHome = filepath.Join(home, ".local/share/ato")
		}
	}
	if filepath.IsAbs(atoHome) {
		if real, err := filepath.EvalSymlinks(atoHome); err == nil {
			atoHome = real
		}
		protected = append(protected, filepath.Join(atoHome, "v2", "worktrees"), filepath.Join(atoHome, "v2", "runtime"))
	}
	if runtime.GOOS == "linux" {
		protected = append(protected, "/run", "/tmp")
	}
	for _, root := range protected {
		if root != "" && platform.PathWithin(path, root) {
			return ""
		}
	}
	return path
}

func (a Adapter) dshSettings(work, run string) (DSHConfig, error) {
	if a.Config.DSH == nil {
		return DSHConfig{}, contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, "DSH worker is unconfigured.")
	}
	cfg := *a.Config.DSH
	cfg.Executable = a.dshInstallationPath(cfg.Executable, work, run, false)
	cfg.Node = a.dshInstallationPath(cfg.Node, work, run, true)
	if cfg.Executable == "" || cfg.Node == "" || !slices.Contains([]string{".js", ".mjs", ".cjs"}, filepath.Ext(cfg.Executable)) ||
		!credential.IsDSHKeyEnvName(cfg.APIKeyEnv) || len(cfg.Models) < 1 || len(cfg.Models) > 64 {
		return DSHConfig{}, contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, "Invalid DSH configuration or installation.")
	}
	if cfg.CAFile != "" {
		cfg.CAFile = a.dshInstallationPath(cfg.CAFile, work, run, false)
		if cfg.CAFile == "" {
			return DSHConfig{}, contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, "DSH CA file is unavailable.")
		}
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = dshBaseURL
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		base.RawQuery != "" || base.ForceQuery || strings.Contains(cfg.BaseURL, "#") || base.Port() == "0" ||
		strings.IndexFunc(cfg.BaseURL, func(r rune) bool { return r < 33 || r == 127 }) >= 0 {
		return DSHConfig{}, contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, "Invalid DSH HTTPS endpoint.")
	}
	if _, exists := cfg.Models[cfg.DefaultModel]; !exists {
		return DSHConfig{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	for alias, selection := range cfg.Models {
		if len(alias) > 256 || len(selection.Model) > 256 || !dshModelName.MatchString(alias) || !dshModelName.MatchString(selection.Model) || selection.Provider != dshProvider {
			return DSHConfig{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
	}
	for mode, fingerprint := range cfg.VerifiedModes {
		if mode != ports.SandboxReadOnly && mode != ports.SandboxWorkspaceWrite || !contract.ValidSHA(fingerprint) {
			return DSHConfig{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
	}
	return cfg, nil
}

func overlay(cfg DSHConfig, mode ports.SandboxMode, selection DSHModel) []map[string]any {
	rows := make([]map[string]any, 0, len(dshDisabled)+5)
	for _, name := range dshDisabled {
		rows = append(rows, map[string]any{"id": name, "disabled": true})
	}
	provider := map[string]any{"baseURL": cfg.BaseURL, "apiKeyEnv": cfg.APIKeyEnv}
	var names []string
	custom := false
	for _, model := range cfg.Models {
		if !slices.Contains(names, model.Model) {
			names = append(names, model.Model)
		}
		custom = custom || model.Model != "deepseek-flash" && model.Model != "deepseek-v4-pro"
	}
	if custom {
		slices.Sort(names)
		models := make([]map[string]string, 0, len(names))
		for _, name := range names {
			models = append(models, map[string]string{"id": name})
		}
		provider["models"] = models
	}
	presets := map[string]any{}
	for _, name := range []string{string(ports.SandboxReadOnly), string(ports.SandboxWorkspaceWrite)} {
		presets[name] = map[string]string{"sandbox": name, "approval": "never"}
	}
	return append(rows,
		map[string]any{"id": "agent-default-model", "config": map[string]string{"provider": selection.Provider, "model": selection.Model}},
		map[string]any{"id": "permission", "config": map[string]any{"defaultPreset": mode, "presets": presets}},
		map[string]any{"id": "approval", "config": map[string]string{"policy": "never"}},
		map[string]any{"id": "llm-deepseek", "config": provider},
		map[string]any{"id": "tool-fs", "config": map[string]bool{"applyPatch": mode == ports.SandboxWorkspaceWrite, "readImage": false}},
	)
}

func (a Adapter) dshFingerprint(ctx context.Context, cfg DSHConfig, req ports.WorkerRequest, diagnostic *ports.DSHCapabilityFacts) (ports.SHA256, error) {
	return a.dshFingerprintWithFacts(ctx, cfg, req, diagnostic, true)
}

func (a Adapter) dshFingerprintWithFacts(ctx context.Context, cfg DSHConfig, req ports.WorkerRequest, diagnostic *ports.DSHCapabilityFacts, probeIncompatible bool) (ports.SHA256, error) {
	if a.Exec == nil {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	probe := func(args ...string) ([]byte, error) {
		short, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := command(ports.ProcessProbe, filepath.Dir(cfg.Executable), dshSafeEnv, append([]string{cfg.Node}, args...), "")
		cmd.MaxOutputBytes = 16 << 10
		r, err := a.Exec.Run(short, cmd, req.Hooks.Exec)
		code := executionCode(r, err)
		if code == ports.ErrCleanupBlocked || code == ports.ErrStopped || code == processTimeout {
			return nil, contract.Error(code, nil)
		}
		if code != ok || r.Truncated {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return r.Stdout, nil
	}
	resolved, err := probe("-e", dshResolve, cfg.Executable)
	if err != nil {
		return "", err
	}
	facts, err := decode(resolved)
	if err != nil {
		return "", err
	}
	node := field[string](facts, "node")
	if !dshNodeVersion.MatchString(node) {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	packages := field[[]object](facts, "packages")
	var headlessVersion, baseVersion string
	if len(packages) == 2 {
		headlessVersion, baseVersion = field[string](packages[0], "version"), field[string](packages[1], "version")
	}
	if diagnostic != nil {
		diagnostic.NodeVersion = a.dshPublicVersion(node)
		diagnostic.HeadlessVersion = a.dshPublicVersion(headlessVersion)
		diagnostic.BaseVersion = a.dshPublicVersion(baseVersion)
	}
	probeVersion := func() (string, error) {
		cli, err := probe(cfg.Executable, "--version")
		version := strings.TrimSpace(string(cli))
		if diagnostic != nil {
			diagnostic.Version = a.dshPublicVersion(version)
		}
		return version, err
	}
	var cliVersion string
	if diagnostic != nil && probeIncompatible {
		cliVersion, err = probeVersion()
		if err != nil {
			return "", err
		}
	}
	version := strings.Split(node, ".")
	major, errMajor := strconv.Atoi(version[0])
	minor, errMinor := strconv.Atoi(version[1])
	if errMajor != nil || errMinor != nil || major < 24 || major == 24 && minor < 9 {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if len(packages) != 2 || headlessVersion != dshVersion || baseVersion != dshVersion {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if diagnostic == nil || !probeIncompatible {
		cliVersion, err = probeVersion()
		if err != nil {
			return "", err
		}
	}
	if cliVersion != dshVersion || diagnostic != nil && probeIncompatible && diagnostic.Version == nil {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	headless, base := field[string](packages[0], "file"), field[string](packages[1], "file")
	lib := filepath.Join(filepath.Dir(headless), "lib")
	paths := []string{cfg.Node, cfg.Executable, headless, base, filepath.Join(lib, "startup.js"), filepath.Join(lib, "index.js"),
		filepath.Join(filepath.Dir(headless), "cordis.patch.yml"), filepath.Join(filepath.Dir(base), "cordis.patch.yml")}
	streams, err := filepath.Glob(filepath.Join(lib, "json-stream-*.js"))
	if err != nil {
		return "", err
	}
	paths = append(paths, streams...)
	if cfg.CAFile != "" {
		paths = append(paths, cfg.CAFile)
	}
	var files [][]any
	for _, file := range paths {
		path := a.dshInstallationPath(file, req.Worktree, req.RuntimeDir, false)
		if path == "" {
			return "", contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		var stat unix.Stat_t
		if err = unix.Stat(path, &stat); err != nil {
			return "", err
		}
		files = append(files, []any{path, int64(stat.Dev), stat.Ino, info.Size(), info.ModTime().UnixNano(), stat.Ctim.Sec, stat.Ctim.Nsec})
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	implementation, err := os.Stat(self)
	if err != nil {
		return "", err
	}
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	return contract.Digest(map[string]any{"format": "ato-go-dsh-v1", "os": runtime.GOOS, "arch": runtime.GOARCH,
		"host": host, "uid": os.Getuid(), "ato_home": platform.EnvValue(a.environment(), "ATO_HOME"),
		"implementation": []any{self, implementation.Size(), implementation.ModTime().UnixNano()},
		"node_version":   node, "files": files, "default_model": cfg.DefaultModel,
		"overlay": map[string]any{
			string(ports.SandboxReadOnly):       overlay(cfg, ports.SandboxReadOnly, cfg.Models[cfg.DefaultModel]),
			string(ports.SandboxWorkspaceWrite): overlay(cfg, ports.SandboxWorkspaceWrite, cfg.Models[cfg.DefaultModel]),
		}, "models": jsonData(cfg.Models)})
}

func (a Adapter) dshCredential(cfg DSHConfig) string {
	env := a.environment()
	key := platform.EnvValue(env, cfg.APIKeyEnv)
	if slices.Contains(a.Config.TransportCredentialValues, key) {
		return ""
	}
	for _, name := range a.Config.TransportCredentialNames {
		if name == cfg.APIKeyEnv || platform.EnvValue(env, name) == key {
			return ""
		}
	}
	return key
}

type dshStream struct {
	session string
	final   object
	issue   ports.ErrorCode
}

func (s *dshStream) receive(row object) {
	if s.issue != "" {
		return
	}
	kind := field[string](row, "type")
	sid := field[string](row, "sessionId")
	switch {
	case s.final != nil:
		s.issue = "DSH_EVENT_AFTER_FINAL"
		if kind == "final" {
			s.issue = "DSH_DUPLICATE_FINAL"
		}
	case kind == "error":
		s.issue = "DSH_HEADLESS_ERROR"
	case s.session == "":
		if kind != "session" || !contract.ValidToken(sid) {
			s.issue = "DSH_INVALID_SESSION"
		} else {
			s.session = sid
		}
	case kind == "final":
		s.final = row
		if sid != s.session {
			s.issue = "DSH_SESSION_MISMATCH"
		}
	case !slices.Contains([]string{"status", "text", "thinking", "tool_call", "tool_result"}, kind):
		s.issue = "DSH_UNEXPECTED_EVENT"
	}
}

func (a Adapter) runDSH(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
	if req.Sandbox.NetworkAccess != nil && !*req.Sandbox.NetworkAccess ||
		a.Sandbox == nil || a.Exec == nil || a.Inspector == nil {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "DSH requires network access and the host sandbox.", nil), nil
	}
	work, err := filepath.EvalSymlinks(req.Worktree)
	if err != nil {
		return ports.WorkerResult{}, err
	}
	cfg, err := a.dshSettings(work, req.RuntimeDir)
	if err != nil {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "DSH worker settings or installation are unavailable.", nil), nil
	}
	alias := cfg.DefaultModel
	if req.Agent.Model != nil {
		alias = *req.Agent.Model
	}
	selection, exists := cfg.Models[alias]
	key := a.dshCredential(cfg)
	if !exists || key == "" {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "DSH model or provider credential reference is unavailable.", nil), nil
	}
	fingerprint, err := a.dshFingerprint(ctx, cfg, req, nil)
	if err != nil {
		var api *ports.APIError
		if errors.As(err, &api) && (api.Code == ports.ErrStopped || api.Code == processTimeout || api.Code == ports.ErrCleanupBlocked) {
			return workerFailure(ports.WorkerBlocked, api.Code, "DSH preflight did not settle.", nil), nil
		}
	}
	if err != nil || !contract.ValidSHA(fingerprint) || cfg.VerifiedModes[req.Sandbox.Mode] != fingerprint {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "DSH local protocol or host mode acceptance is unavailable.", nil), nil
	}
	return a.executeDSH(ctx, req, cfg, selection, key)
}

func (a Adapter) executeDSH(ctx context.Context, req ports.WorkerRequest, cfg DSHConfig, selection DSHModel, key string) (ports.WorkerResult, error) {
	if containsSecret([]byte(req.Prompt), []string{key}) {
		return workerFailure(ports.WorkerBlocked, "DSH_PROMPT_CREDENTIAL", "DSH prompt contains credential material.", nil), nil
	}
	if _, err := os.Lstat(filepath.Join(req.Worktree, ".env")); !errors.Is(err, os.ErrNotExist) {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "DSH requires a worktree without a root .env file.", nil), nil
	}
	run, err := invocation(req.RuntimeDir, "dsh")
	if err != nil {
		return ports.WorkerResult{}, err
	}
	clean := true
	defer func() {
		if clean {
			_ = os.RemoveAll(run)
		}
	}()
	private := filepath.Join(run, "private")
	for _, path := range []string{"home", "dsh", "tmp"} {
		if err := privateDir(filepath.Join(private, path)); err != nil {
			return ports.WorkerResult{}, err
		}
	}
	patch := filepath.Join(run, "worker.yml")
	if err := writePrivate(patch, jsonData(overlay(cfg, req.Sandbox.Mode, selection))); err != nil {
		return ports.WorkerResult{}, err
	}
	env := setEnvironment(dshSafeEnv, map[string]string{"HOME": filepath.Join(private, "home"),
		"DSH_HOME": filepath.Join(private, "dsh"), "TMPDIR": filepath.Join(private, "tmp"), "DSH_TELEMETRY_DISABLED": "1",
		"DSH_PERMISSION_MODE": string(req.Sandbox.Mode), cfg.APIKeyEnv: key})
	if cfg.CAFile != "" {
		env = append(env, "NODE_EXTRA_CA_CERTS="+cfg.CAFile)
	}
	argv := []string{cfg.Node, cfg.Executable, "--profile", "headless", "--patch", patch, "--json", "--permission-mode",
		string(req.Sandbox.Mode), "--approval-policy", "never", "-"}
	schema, err := contract.WorkerSchemaFor(req)
	if err != nil {
		return ports.WorkerResult{}, err
	}
	cmd := command(ports.ProcessWorker, req.Worktree, env, argv, "")
	prepared, err := a.Sandbox.Prepare(ctx, ports.SandboxRequest{Role: ports.ProcessWorker, Provider: ports.ProviderDSH,
		Policy: req.Sandbox, Worktree: req.Worktree, RuntimeDir: private}, cmd)
	if err != nil {
		return workerFailure(ports.WorkerBlocked, ports.ErrUnsupportedCapability, "DSH outer sandbox is unavailable.", nil), nil
	}
	child, err := a.Exec.Start(ctx, prepared.Exec, workerExecHooks(req, dshLaunch(prepared)))
	if err != nil {
		code := executionCode(ports.ProcessResult{}, err)
		clean = code != ports.ErrCleanupBlocked
		return workerFailure(ports.WorkerBlocked, code, "DSH worker could not start.", nil), nil
	}
	wire := openStdio(ctx, child, 256<<10)
	inputCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	writeDone := make(chan error, 1)
	go func() {
		prompt := req.Prompt
		if !req.Structured {
			prompt += "\n\nReturn only one JSON object matching this schema, without code fences.\n" + string(schema)
		}
		writeDone <- errors.Join(child.Write(inputCtx, []byte(prompt)), child.CloseInput())
	}()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	var stream dshStream
	var witnessErr error
	exiting, framingLost := false, false
	checkStop := true
	code := ok
	var pollErr error
	pollStop := func() bool {
		stop, err := platform.PollStop(ctx, req.Hooks.Exec)
		if stop {
			code = ports.ErrStopped
		} else {
			pollErr = err
		}
		return stop || err != nil
	}
	for !exiting && !framingLost {
		if checkStop {
			if pollStop() {
				break
			}
			checkStop = false
		}
		// Keep draining once the parser rejects an event, so a child can exit
		// normally and retain its real exit status.
		frame, elapsed, err := wire.read(ctx, tick.C)
		if elapsed {
			checkStop = true
		}
		switch {
		case err != nil:
			if err != io.EOF && stream.issue == "" {
				stream.issue = "DSH_INVALID_NDJSON"
				if errors.Is(err, io.EOF) {
					stream.issue = "DSH_OUTPUT_TRUNCATED"
				}
			}
			if errors.Is(err, io.EOF) {
				exiting, framingLost = err == io.EOF, err != io.EOF
			}
		case !elapsed && frame != nil:
			data := jsonData(frame)
			if len(data) >= 32<<10 && field[string](frame, "type") != "final" && stream.issue == "" {
				stream.issue = "DSH_OUTPUT_TRUNCATED"
			}
			hadSession := stream.session != ""
			stream.receive(frame)
			if !hadSession && stream.session != "" && stream.issue == "" &&
				(prepared.Report.Declaration.Protocol == "seatbelt" || prepared.Report.Declaration.Protocol == "bubblewrap-apparmor") {
				witnessErr = workerWitness(ctx, req, child, "dsh_session_under_wrapper", "")
			}
		}
		if witnessErr != nil {
			break
		}
	}
	var exit *int
	for exiting {
		if pollStop() {
			break
		}
		state, err := child.ProbeExit(ctx)
		if err != nil {
			break
		}
		if state != ports.ProcessLive {
			reap, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			r, err := child.Reap(reap)
			cancel()
			exit = r.ExitCode
			code = executionCode(r, err)
			break
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	cancel()
	cleanupErr := wire.finish(ctx, a.Inspector)
	writeErr := <-writeDone
	if cleanupErr != nil {
		clean = false
		return workerFailure(ports.WorkerBlocked, ports.ErrCleanupBlocked, "DSH process cleanup could not be verified.", exit), nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return workerFailure(ports.WorkerBlocked, processTimeout, "DSH worker exceeded its deadline.", exit), nil
	}
	if witnessErr != nil {
		return ports.WorkerResult{}, witnessErr
	}
	if code == ports.ErrStopped {
		return workerFailure(ports.WorkerBlocked, code, "DSH worker stopped.", exit), nil
	}
	if pollErr != nil {
		return workerFailure(ports.WorkerBlocked, executionCode(ports.ProcessResult{}, pollErr), "DSH STOP observation failed.", exit), nil
	}
	if framingLost {
		return workerFailure(ports.WorkerFailed, stream.issue, "DSH stdout violated the headless protocol.", exit), nil
	}
	if code != ok || exit == nil || writeErr != nil {
		return workerFailure(ports.WorkerFailed, processError, "DSH worker process failed.", exit), nil
	}
	if stream.issue == "" && stream.session == "" {
		stream.issue = "DSH_MISSING_SESSION"
	}
	if stream.issue == "" && stream.final == nil {
		stream.issue = "DSH_MISSING_FINAL"
	}
	if stream.issue != "" {
		return workerFailure(ports.WorkerFailed, stream.issue, "DSH stdout violated the headless protocol.", exit), nil
	}
	terminal := field[string](field[object](stream.final, "reason"), "kind")
	if terminal != "completed" {
		return workerFailure(ports.WorkerFailed, "DSH_NOT_COMPLETED", "DSH did not report a completed turn.", exit), nil
	}
	body := []byte(field[string](stream.final, "text"))
	result, err := contract.WorkerResultFor(req, body)
	if err != nil {
		return workerFailure(ports.WorkerFailed, "DSH_INVALID_FINAL_RESULT", "DSH final record had no valid result.", exit), nil
	}
	if containsSecret(body, []string{key}) {
		return workerFailure(ports.WorkerFailed, "DSH_RESULT_CREDENTIAL", "DSH result contained credential material.", exit), nil
	}
	evidence := map[string]any{"provider": selection.Provider, "model": selection.Model, "version": dshVersion, "terminal_kind": terminal}
	if !containsSecret([]byte(stream.session), []string{key}) {
		evidence["session_id"] = stream.session
	}
	result.ExitCode, result.Metadata = exit, jsonData(evidence)
	return result, nil
}

func dshFingerprintDetail(fingerprint ports.SHA256) string {
	return fmt.Sprintf("DSH %s local installation fingerprint %s", dshVersion, fingerprint)
}

// probeDSH is the existing opt-in doctor operation. Its receipt describes
// this invocation and never enrolls the host or satisfies a task criterion.
func (a Adapter) probeDSH(ctx context.Context, mode ports.SandboxMode) ports.CapabilityDiagnostic {
	now := timeNow()
	available := false
	report := ports.CapabilityDiagnostic{Declaration: ports.CapabilityDeclaration{Name: "provider_probe",
		Provider: ports.ProviderDSH, Role: ports.ProcessProbe, Protocol: string(mode), Supported: true},
		Available: &available, At: &now}
	unavailable := func(code ports.ErrorCode, detail string) ports.CapabilityDiagnostic {
		report.Reason, report.Detail = &code, detail
		return report
	}
	if mode != ports.SandboxReadOnly && mode != ports.SandboxWorkspaceWrite || a.Sandbox == nil || a.Inspector == nil {
		return unavailable(ports.ErrUnsupportedCapability, "DSH provider probe requires a supported sandbox mode.")
	}
	cfg, err := a.dshSettings("", "")
	if err != nil || a.dshCredential(cfg) == "" {
		return unavailable(ports.ErrUnsupportedCapability, "DSH installation or credential reference is unavailable.")
	}
	fingerprint, err := a.dshFingerprint(ctx, cfg, ports.WorkerRequest{}, nil)
	if err != nil {
		return unavailable(ports.ErrUnsupportedCapability, "DSH local protocol preflight failed.")
	}
	root, err := os.MkdirTemp("/var/tmp", "ato-dsh-doctor-")
	if err != nil {
		return unavailable(processError, "Could not prepare an isolated DSH doctor worktree.")
	}
	clean := true
	defer func() {
		if clean {
			_ = os.RemoveAll(root)
		}
	}()
	work, run := filepath.Join(root, "worktree"), filepath.Join(root, "runtime")
	if err = privateDir(work); err != nil {
		return unavailable(processError, "Could not prepare an isolated DSH doctor worktree.")
	}
	if err = prepareRuntime(work, run); err != nil {
		return unavailable(processError, "Could not prepare an isolated DSH doctor runtime.")
	}
	challenge, err := uuid()
	if err != nil || writePrivate(filepath.Join(work, "challenge.txt"), []byte(challenge)) != nil {
		return unavailable(processError, "Could not prepare DSH doctor material.")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	result, err := a.executeDSH(probeCtx, ports.WorkerRequest{Worktree: work, RuntimeDir: run,
		Agent: ports.AgentSelection{Kind: ports.ProviderDSH}, Sandbox: ports.SandboxPolicy{Mode: mode},
		Prompt: "Use the read tool on challenge.txt. Set status to completed, summary to the exact text read, and leave blocker and next_step empty."},
		cfg, cfg.Models[cfg.DefaultModel], a.dshCredential(cfg))
	if result.FailureCode != nil && *result.FailureCode == ports.ErrCleanupBlocked {
		clean = false
		return unavailable(ports.ErrCleanupBlocked, "DSH probe process cleanup could not be verified.")
	}
	if err != nil || result.Status != ports.WorkerCompleted || result.Summary != challenge {
		return unavailable("DSH_PROVIDER_PROBE_FAILED", "DSH provider probe did not return the isolated challenge.")
	}
	available = true
	report.Detail = dshFingerprintDetail(fingerprint)
	return report
}
