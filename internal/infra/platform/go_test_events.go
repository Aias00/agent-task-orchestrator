package platform

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"path/filepath"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const maxGoEventBytes = 32 << 20
const maxGoEventLine = 64 << 10

type goTestEvents struct {
	mu       sync.Mutex
	left     int
	line     []byte
	discard  bool
	last     time.Time
	next     time.Time
	reported time.Time
	packages map[string]bool
	passed   int
	kind     ports.GoTestKind
	sink     func(ports.ProcessIdentity, ports.GoTestActivity)
}

func newGoTestEvents(req ports.ExecRequest, program string, hook func(ports.ProcessIdentity, ports.GoTestActivity)) *goTestEvents {
	if hook == nil || req.Role != ports.ProcessCheck {
		return nil
	}
	args, ok := goTestArgs(req.Argv)
	if !ok {
		return nil
	}
	jsonMode := false
flags:
	for _, arg := range args {
		switch arg {
		case "--", "-args", "--args":
			break flags
		case "-json", "-json=true", "--json", "--json=true":
			jsonMode = true
		case "-json=false", "--json=false":
			jsonMode = false
		}
	}
	if !jsonMode {
		return nil
	}
	// Resolve through the execution host's configured check PATH. A script
	// or executable supplied by the worktree is not an event producer.
	onPath, err := executable("go", req.Directory, req.Env)
	if err != nil {
		return nil
	}
	trusted, err := filepath.EvalSymlinks(onPath)
	if err != nil {
		return nil
	}
	actual, err := filepath.EvalSymlinks(program)
	if err != nil || actual != trusted {
		return nil
	}
	root, err := filepath.EvalSymlinks(req.Directory)
	if err != nil || insideWorktree(root, actual) {
		return nil
	}
	info, err := buildinfo.ReadFile(actual)
	if err != nil || info.Path != "cmd/go" {
		return nil
	}
	kind := goTestKind(req.Argv, true)
	if kind == "" {
		return nil
	}
	return &goTestEvents{left: maxGoEventBytes, packages: make(map[string]bool), kind: kind, sink: hook}
}

func (e *goTestEvents) feed(chunk []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	chunk = chunk[:min(len(chunk), e.left)]
	e.left -= len(chunk)
	for len(chunk) > 0 {
		line, remaining, newline := bytes.Cut(chunk, []byte{'\n'})
		if len(e.line)+len(line) > maxGoEventLine {
			e.discard = true
		}
		if !e.discard {
			e.line = append(e.line, line...)
		}
		if newline {
			if !e.discard {
				e.event(e.line)
			}
			e.line, e.discard = e.line[:0], false
		}
		chunk = remaining
	}
}

func (e *goTestEvents) event(line []byte) {
	var event struct {
		Action  string
		Package string
		Test    string
		Time    time.Time
	}
	if json.Unmarshal(line, &event) != nil || event.Time.IsZero() || event.Package == "" || len(event.Package) > 512 {
		return
	}
	switch event.Action {
	case "start", "pass", "fail", "skip", "run", "pause", "cont", "output", "bench":
	default:
		return
	}
	passed, ok := e.packages[event.Package]
	if !ok {
		if event.Action != "start" || event.Test != "" || len(e.packages) >= ports.ActivityMaxPackages {
			return
		}
		e.packages[event.Package] = false
	}
	if event.Action == "pass" && event.Test == "" && !passed {
		e.packages[event.Package] = true
		e.passed++
	}
	e.last = time.Now().UTC()
}

func (e *goTestEvents) publish(process ports.ProcessIdentity) {
	e.mu.Lock()
	now := time.Now()
	if !e.last.After(e.reported) || now.Before(e.next) {
		e.mu.Unlock()
		return
	}
	last, count := e.last, e.passed
	e.next, e.reported = now.Add(time.Second), last
	e.mu.Unlock()
	e.sink(process, ports.GoTestActivity{Kind: e.kind, LastEventAt: &last, PackagesPassed: &count})
}
