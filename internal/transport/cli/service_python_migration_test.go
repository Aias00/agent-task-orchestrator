package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const pythonServiceBootstrap = `
import sys
if sys.version_info < (3, 12):
    sys.exit("Python 3.12 or newer is required for the ATO Python service compatibility probes")
sys.path.insert(0, sys.argv[1])
`

func runPythonService(t *testing.T, probe string, args ...string) (stdout, stderr []byte, err error) {
	t.Helper()
	python, err := exec.LookPath("python3.12")
	if err != nil {
		python, err = exec.LookPath("python3")
		if err != nil {
			t.Fatal("Python 3.12 or newer is required for the ATO Python service compatibility probes")
		}
	}
	source, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Bypass site packages and Python environment overrides while using the real checkout modules.
	cmd := exec.CommandContext(ctx, python, append([]string{"-I", "-S", "-B", "-c", pythonServiceBootstrap + probe, source}, args...)...)
	cmd.Dir = root
	cmd.Env = []string{"HOME=" + root, "ATO_HOME=" + filepath.Join(root, "ato"),
		"CODEX_HOME=" + filepath.Join(root, "codex"), "TMPDIR=" + root}
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	stdout, err = cmd.Output()
	return stdout, diagnostics.Bytes(), err
}

func observePythonService(t *testing.T, result any, probe string, args ...string) {
	t.Helper()
	stdout, stderr, err := runPythonService(t, probe, args...)
	if err != nil || len(stderr) != 0 {
		t.Fatalf("Python probe %q: %v, stdout %q, stderr %q", args, err, stdout, stderr)
	}
	if err := json.Unmarshal(stdout, result); err != nil {
		t.Fatalf("Python probe %q: decode %q: %v", args, stdout, err)
	}
}

func TestPythonEntrypointsImportWithoutServerExtras(t *testing.T) {
	var observation struct{ Missing, Imported []string }
	modules := []string{"ato.cli", "ato.server.entrypoints", "ato.cluster.entrypoints"}
	extras := []string{"uvicorn", "anyio", "mcp", "starlette", "psycopg"}
	args, err := json.Marshal([][]string{extras, modules})
	if err != nil {
		t.Fatal(err)
	}
	observePythonService(t, &observation, `
import importlib
import importlib.util
import json

extras, modules = json.loads(sys.argv[2])
missing = [name for name in extras if importlib.util.find_spec(name) is None]
for name in modules:
    importlib.import_module(name)
print(json.dumps(dict(missing=missing, imported=[name for name in modules if name in sys.modules])))
`, string(args))
	if !slices.Equal(observation.Missing, extras) || !slices.Equal(observation.Imported, modules) {
		t.Fatalf("isolated interpreter: missing %v, imported %v, want %v and %v", observation.Missing, observation.Imported, extras, modules)
	}
}

func TestPythonListenerTCPOptionsAndTLS(t *testing.T) {
	const probe = `
import importlib
import json
from types import SimpleNamespace
from ato.spec import TaskError

module = importlib.import_module(sys.argv[2])
args = SimpleNamespace(**json.loads(sys.argv[3]))
app = object()
calls = []
sys.modules["uvicorn"] = SimpleNamespace(run=lambda supplied, **kw: calls.append(dict(app=supplied is app, options=kw)))
error = None
try:
    module.listener(app, args)
except TaskError as exc:
    error = exc.code
print(json.dumps(dict(error=error, calls=calls)))
`
	check := func(t *testing.T, module, args string, wantOptions map[string]any) {
		t.Helper()
		var observation struct {
			Error string
			Calls []struct {
				App     bool
				Options map[string]any
			}
		}
		observePythonService(t, &observation, probe, module, args)
		if wantOptions == nil {
			if observation.Error != "USAGE" || len(observation.Calls) != 0 {
				t.Fatalf("%s %s: want USAGE before Uvicorn run, got %+v", module, args, observation)
			}
			return
		}
		if observation.Error != "" || len(observation.Calls) != 1 || !observation.Calls[0].App ||
			!reflect.DeepEqual(observation.Calls[0].Options, wantOptions) {
			t.Fatalf("%s %s: Uvicorn run = %+v, want original app with %v", module, args, observation, wantOptions)
		}
	}
	const complete = `{"host":"127.0.0.1","port":"08765","tls_cert":"synthetic.crt","tls_key":"synthetic.key"}`
	for _, role := range []string{"server", "cluster"} {
		t.Run(role, func(t *testing.T) {
			module := "ato." + role + ".entrypoints"
			options := map[string]any{"host": "127.0.0.1", "port": float64(8765), "proxy_headers": false,
				"access_log": false, "log_level": "critical", "limit_concurrency": float64(64), "timeout_keep_alive": float64(5)}
			if role == "cluster" {
				options["ssl_certfile"], options["ssl_keyfile"] = "synthetic.crt", "synthetic.key"
				check(t, module, `{"tls_cert":"synthetic.crt","tls_key":null}`, nil)
				check(t, module, `{"tls_cert":null,"tls_key":"synthetic.key"}`, nil)
			}
			check(t, module, complete, options)
			for _, invalid := range []string{`"0"`, `"65536"`, `"123456"`, `"１２３"`, `" 123"`, `"123\n"`, `true`} {
				check(t, module, `{"port":`+invalid+`}`, nil)
			}
		})
	}
}

func TestPythonLoggingSuppressionByServiceRole(t *testing.T) {
	const probe = `
import importlib
import io
import json
import logging

module = importlib.import_module(sys.argv[2])
names = json.loads(sys.argv[3])
root = logging.getLogger()
stream = io.StringIO()
root.addHandler(logging.StreamHandler(stream))
get_logger = logging.getLogger
targets = {name: get_logger(name) for name in names}
calls = []
levels = {name: [] for name in names}

def record_levels(name, set_level):
    def observe_level(level):
        levels[name].append(logging.getLevelName(level))
        set_level(level)
    return observe_level

for name, logger in targets.items():
    logger.setLevel = record_levels(name, logger.setLevel)

def observe_logger(name):
    calls.append(name)
    return get_logger(name)

logging.getLogger = observe_logger
try:
    module.quiet_logs()
finally:
    logging.getLogger = get_logger

loggers = {}
for name, logger in targets.items():
    loggers[name] = dict(propagate=logger.propagate, level=logging.getLevelName(logger.level),
                         handlers=[type(handler).__name__ for handler in logger.handlers],
                         levels=levels[name])
    logger.critical(name)
print(json.dumps(dict(calls=calls, loggers=loggers, output=stream.getvalue())))
`
	type loggerState struct {
		Propagate bool
		Level     string
		Handlers  []string
		Levels    []string
	}
	names := []string{"mcp", "httpx", "httpx2", "httpcore", "psycopg"}
	input, err := json.Marshal(names)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role           string
		quiet          []string
		wantRootOutput string
	}{{"server", names[:4], "psycopg\n"}, {"cluster", names, ""}} {
		t.Run(tc.role, func(t *testing.T) {
			var observation struct {
				Calls   []string
				Loggers map[string]loggerState
				Output  string
			}
			observePythonService(t, &observation, probe, "ato."+tc.role+".entrypoints", string(input))
			if !slices.Equal(observation.Calls, tc.quiet) || observation.Output != tc.wantRootOutput {
				t.Fatalf("logger names %v, root output %q, want %v and %q", observation.Calls, observation.Output, tc.quiet, tc.wantRootOutput)
			}
			for _, name := range tc.quiet {
				state := observation.Loggers[name]
				if state.Propagate || state.Level != "CRITICAL" || !slices.Equal(state.Handlers, []string{"NullHandler"}) ||
					!slices.Equal(state.Levels, []string{"CRITICAL"}) {
					t.Errorf("%s logger = %+v, want one setLevel(CRITICAL), NullHandler and propagation disabled", name, state)
				}
			}
			if tc.role == "server" {
				state := observation.Loggers["psycopg"]
				if !state.Propagate || state.Level != "NOTSET" || len(state.Handlers) != 0 || len(state.Levels) != 0 {
					t.Errorf("standalone changed the psycopg logger: %+v", state)
				}
			}
		})
	}
}

func TestPythonMissingServerExtrasAndMCPStdioUsage(t *testing.T) {
	var observation struct {
		MCPDistributionMissing bool `json:"mcp_distribution_missing"`
		Code                   string
		Message                string
	}
	observePythonService(t, &observation, `
import importlib.metadata
import json
from ato.server.entrypoints import dependencies
from ato.spec import TaskError

result = dict(mcp_distribution_missing=False)
try:
    importlib.metadata.distribution("mcp")
except importlib.metadata.PackageNotFoundError:
    result["mcp_distribution_missing"] = True
try:
    dependencies()
except TaskError as exc:
    result.update(code=exc.code, message=str(exc))
print(json.dumps(result))
`)
	if !observation.MCPDistributionMissing || observation.Code != "UNSUPPORTED_CAPABILITY" ||
		!strings.Contains(observation.Message, ".[server]") {
		t.Fatalf("expected missing MCP metadata and an actionable dependency error, got %+v", observation)
	}
	stdout, stderr, err := runPythonService(t, `
from ato.cli import main
sys.exit(main(sys.argv[2:]))
`, "mcp", "--stdio")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || len(stdout) != 0 {
		t.Fatalf("Python ato mcp --stdio: exit %v, stdout %q, stderr %q", err, stdout, stderr)
	}
	var result envelope.Result
	if err := json.Unmarshal(stderr, &result); err != nil || result.OK || result.Error == nil || result.Error.Code != ports.ErrUsage {
		t.Fatalf("Python ato mcp --stdio: expected USAGE on stderr, got %q (%v)", stderr, err)
	}
}
