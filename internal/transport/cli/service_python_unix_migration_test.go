package cli

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"
	"testing"
)

// Uvicorn is the boundary double. The ATO launcher owns the real socket and
// installs its own signal handlers in the isolated Python process.
const pythonUnixListenerProbe = `
import json
import os
import signal
from types import SimpleNamespace
from ato.server.entrypoints import listener

path, mode = sys.argv[2:]
app = object()
config = object()
events = []
sockets_seen = []

def configure(supplied, **options):
    events.append(dict(name="config", identity=supplied is app, options=options))
    return config

def make_server(supplied):
    events.append(dict(name="server", identity=supplied is config))
    return server

def socket_state(name, **fields):
    events.append(dict(name=name, path_exists=os.path.lexists(path),
                       fds=[sock.fileno() for sock in sockets_seen], **fields))

def run(*, sockets):
    sockets_seen.extend(sockets)
    socket_state("run", families=[sock.family.name for sock in sockets],
                 addresses=[sock.getsockname() for sock in sockets])
    if mode == "fail":
        raise RuntimeError("synthetic startup failure")
    signal.raise_signal(signal.SIGTERM)
    socket_state("after_raise", should_exit=server.should_exit)

def previous_handler(signum, _frame):
    socket_state("replay", signal=signum, should_exit=server.should_exit)

server = SimpleNamespace(run=run, started=True, should_exit=False)
sys.modules["uvicorn"] = SimpleNamespace(Config=configure, Server=make_server,
    run=lambda *args, **kw: events.append(dict(name="uvicorn.run")))
result = dict(events=events, error=None)
old = signal.signal(signal.SIGTERM, previous_handler)
try:
    try:
        listener(app, SimpleNamespace(uds=path))
    except Exception as exc:
        result["error"] = dict(type=type(exc).__name__, message=str(exc))
    socket_state("returned", should_exit=server.should_exit)
    result["handler_restored"] = signal.getsignal(signal.SIGTERM) is previous_handler
finally:
    signal.signal(signal.SIGTERM, old)
print(json.dumps(result))
`

type pythonUnixObservation struct {
	Events []struct {
		Name       string
		Identity   bool
		Options    map[string]any
		PathExists bool `json:"path_exists"`
		FDs        []int
		Families   []string
		Addresses  []string
		ShouldExit bool `json:"should_exit"`
		Signal     syscall.Signal
	}
	Error           *struct{ Type, Message string }
	HandlerRestored bool `json:"handler_restored"`
}

func observePythonUnixListener(t *testing.T, mode string, names []string) pythonUnixObservation {
	t.Helper()
	dir := serviceUnixDir(t)
	requireServiceUnixBind(t, dir)
	path := filepath.Join(dir, "http.sock")
	var observation pythonUnixObservation
	observePythonService(t, &observation, pythonUnixListenerProbe, path, mode)
	order := make([]string, 0, len(observation.Events))
	for _, event := range observation.Events {
		order = append(order, event.Name)
	}
	if !slices.Equal(order, names) {
		t.Fatalf("Uvicorn calls and signal events = %v, want %v, error %+v", order, names, observation.Error)
	}
	config, server, run := observation.Events[0], observation.Events[1], observation.Events[2]
	options := map[string]any{"workers": float64(1), "proxy_headers": false, "access_log": false,
		"log_level": "critical", "limit_concurrency": float64(64), "timeout_keep_alive": float64(5)}
	if !config.Identity || !server.Identity || !reflect.DeepEqual(config.Options, options) {
		t.Fatalf("want Uvicorn Server constructed with the Config for the original app and %v, got %+v and %+v", options, config, server)
	}
	if !run.PathExists || len(run.FDs) != 1 || run.FDs[0] < 0 ||
		!slices.Equal(run.Families, []string{"AF_UNIX"}) || !slices.Equal(run.Addresses, []string{path}) {
		t.Fatalf("Uvicorn Server.run did not receive one open AF_UNIX socket bound to %q: %+v", path, run)
	}
	returned := observation.Events[len(observation.Events)-1]
	if returned.PathExists || !slices.Equal(returned.FDs, []int{-1}) {
		t.Fatalf("listener returned without closing and unlinking the socket: %+v", returned)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listener left a socket entry: %v", err)
	}
	return observation
}

func TestPythonUvicornReceivesOpenUnixSocketAndCleansUpOnFailure(t *testing.T) {
	observation := observePythonUnixListener(t, "fail", []string{"config", "server", "run", "returned"})
	if observation.Error == nil || observation.Error.Type != "RuntimeError" || observation.Error.Message != "synthetic startup failure" {
		t.Fatalf("expected the startup failure to reach the caller, got %+v", observation.Error)
	}
}

func TestPythonUvicornReplaysSignalAfterUnixSocketCleanup(t *testing.T) {
	observation := observePythonUnixListener(t, "signal", []string{"config", "server", "run", "after_raise", "replay", "returned"})
	if observation.Error != nil || !observation.HandlerRestored {
		t.Fatalf("signal handler restored = %t, listener error = %+v", observation.HandlerRestored, observation.Error)
	}
	afterRaise, replay, returned := observation.Events[3], observation.Events[4], observation.Events[5]
	if !afterRaise.PathExists || !slices.Equal(afterRaise.FDs, observation.Events[2].FDs) || !afterRaise.ShouldExit {
		t.Fatalf("first SIGTERM did not request shutdown while the socket was open: %+v", afterRaise)
	}
	if replay.Signal != syscall.SIGTERM || replay.PathExists || !slices.Equal(replay.FDs, []int{-1}) || !returned.ShouldExit {
		t.Fatalf("expected one SIGTERM replay after close and unlink, with Uvicorn exiting: %+v, returned %+v", replay, returned)
	}
}
