package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Each invocation owns this recorder and reads its protocol on one goroutine.
type codexActivity struct {
	ctx               context.Context
	req               ports.WorkerRequest
	transport         ports.WorkerTransport
	key               [32]byte
	stream            string
	thread            string
	sequence          int
	completed, failed int
	recent            [ports.WorkerProtocolActivityLimit]activityPhase
	cursor            int
	pending           map[string]bool
	ended             bool
	gapped            bool
	seen              map[activityPhase]bool
	line              []byte
	discard           bool
}

var testCommand = regexp.MustCompile(`(^|[[:space:]/'"(;&|])(go[[:space:]]+test|run_go_tests[.]sh|pytest|cargo[[:space:]]+test|npm[[:space:]]+test|node[[:space:]]+--test)([[:space:]]|$)`)

type activityPhase struct {
	call  string
	phase string
}

func newCodexActivity(ctx context.Context, req ports.WorkerRequest, transport ports.WorkerTransport) *codexActivity {
	if req.Hooks.Event == nil || req.Dispatch.Ref.ID < 1 || req.Dispatch.Run.Attempt < 1 {
		return nil
	}
	a := &codexActivity{ctx: ctx, req: req, transport: transport, seen: make(map[activityPhase]bool), pending: make(map[string]bool)}
	if _, err := rand.Read(a.key[:]); err != nil {
		return nil
	}
	return a
}

func (a *codexActivity) token(domain, value string) string {
	h := hmac.New(sha256.New, a.key[:])
	h.Write([]byte(domain))
	h.Write([]byte{0})
	h.Write([]byte(value))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (a *codexActivity) start(thread, turn string) {
	if a == nil || a.stream != "" {
		return
	}
	a.thread = thread
	a.stream = a.token("stream", thread+"\x00"+turn)
	a.emit(ports.WorkerProtocolActivity{Phase: "stream_started"})
	if a.gapped {
		a.emit(ports.WorkerProtocolActivity{Phase: "gap"})
	}
}

func (a *codexActivity) emit(fact ports.WorkerProtocolActivity) {
	fact.Completed, fact.Failed = a.completed, a.failed
	if !a.gapped && a.sequence >= ports.WorkerProtocolActivityLimit/2 && len(a.pending) == 0 && (fact.Phase == "completed" || fact.Phase == "failed") {
		fact.IdleBoundary = true
	}
	a.sequence++
	fact.Attempt, fact.Dispatch = a.req.Dispatch.Run.Attempt, a.req.Dispatch.Ref.ID
	fact.Sequence, fact.Stream, fact.Transport = a.sequence, a.stream, a.transport
	// A lost write leaves a sequence gap if a later observation reaches the ledger.
	// Activity is advisory and cannot fail the worker operation.
	_ = a.req.Hooks.Event(a.ctx, ports.ProviderEvent{Kind: ports.WorkerProtocolActivityEvent, Run: a.req.Dispatch.Run, Activity: &fact})
}

func (a *codexActivity) gap() {
	if a == nil || a.gapped {
		return
	}
	a.gapped = true
	if a.stream != "" {
		a.emit(ports.WorkerProtocolActivity{Phase: "gap"})
	}
}

func (a *codexActivity) end() {
	if a != nil && a.stream != "" && !a.ended {
		a.ended = true
		a.emit(ports.WorkerProtocolActivity{Phase: "stream_ended"})
	}
}

func (a *codexActivity) item(method string, item object) {
	if a == nil || a.stream == "" || a.ended {
		return
	}
	var tool string
	switch field[string](item, "type") {
	case "commandExecution", "command_execution":
		tool = "command"
	case "mcpToolCall", "mcp_tool_call":
		tool = "mcp"
	case "dynamicToolCall":
		tool = "dynamic"
	case "fileChange", "file_change":
		tool = "file_change"
	case "webSearch", "web_search":
		tool = "web_search"
	case "collabAgentToolCall", "collab_tool_call", "collab_agent_tool_call":
		tool = "native_agent"
	default:
		return
	}
	id := field[string](item, "id")
	// IDs are opaque. Oversized or missing IDs cannot bind two observations.
	if id == "" || len(id) > 512 {
		a.gap()
		return
	}
	status := field[string](item, "status")
	phase := ""
	switch method {
	case "item/started", "item.started":
		phase = "started"
		if tool == "native_agent" && field[string](item, "tool") == "wait" {
			phase = "waiting"
		}
	case "item/completed", "item.completed":
		exit := field[*int](item, "exitCode")
		if a.transport == ports.WorkerBatch {
			exit = field[*int](item, "exit_code")
		}
		switch {
		case status == "failed" || status == "declined" || tool == "command" && exit != nil && *exit != 0:
			phase = "failed"
		case status == "completed" || tool == "command" && exit != nil && *exit == 0:
			phase = "completed"
		default:
			phase = "unknown"
		}
	default:
		return
	}
	call := a.token(tool, id)
	key := activityPhase{call, phase}
	if a.seen[key] {
		return
	}
	// Replays are bounded in memory even for multi-hour turns. Never evict
	// outstanding calls silently or manufacture a complete stream after loss.
	delete(a.seen, a.recent[a.cursor])
	a.recent[a.cursor] = key
	a.cursor = (a.cursor + 1) % len(a.recent)
	a.seen[key] = true
	switch phase {
	case "started", "waiting":
		if len(a.pending) >= ports.WorkerProtocolActivityLimit-1 {
			a.gap()
		} else {
			a.pending[call] = true
		}
	case "completed", "failed":
		delete(a.pending, call)
		if phase == "failed" {
			a.failed++
		} else {
			a.completed++
		}
	default:
		a.gap()
	}
	if tool == "command" && a.req.Hooks.WorkerCheck != nil {
		command := field[string](item, "command")
		if testCommand.MatchString(command) {
			a.req.Hooks.WorkerCheck(call, a.token("test", command), phase)
		} else if phase != "started" {
			a.req.Hooks.WorkerCheck(call, "", "unknown")
		}
	}
	fact := ports.WorkerProtocolActivity{Tool: tool, Call: call, Phase: phase}
	if tool == "native_agent" {
		fact.Children = a.children(item)
	}
	a.emit(fact)
}

func (a *codexActivity) children(item object) []string {
	senderKey, receiversKey := "senderThreadId", "receiverThreadIds"
	if a.transport == ports.WorkerBatch {
		senderKey, receiversKey = "sender_thread_id", "receiver_thread_ids"
	}
	if field[string](item, senderKey) != a.thread || a.thread == "" {
		return nil
	}
	var children []string
	for _, child := range field[[]string](item, receiversKey) {
		if child == "" || child == a.thread || len(child) > 512 {
			continue
		}
		id := a.token("child", child)
		if !slices.Contains(children, id) {
			children = append(children, id)
		}
		if len(children) == 8 {
			break
		}
	}
	slices.Sort(children)
	return children
}

// The exec JSON stream has no native turn ID. It can witness one outer turn per
// invocation. A second boundary is ambiguous with replay and degrades coverage.
func (a *codexActivity) batchLine(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	row, err := decode(line)
	if err != nil {
		a.gap()
		return
	}
	kind := field[string](row, "type")
	switch kind {
	case "thread.started":
		thread := field[string](row, "thread_id")
		if a.thread == "" && len(thread) <= 512 {
			a.thread = thread
		} else if thread != a.thread {
			a.gap()
		}
	case "turn.started":
		if a.ended {
			a.gap()
		} else if a.thread != "" {
			a.start(a.thread, "")
		}
	case "turn.completed", "turn.failed":
		a.end()
	case "item.started", "item.completed":
		a.item(kind, field[object](row, "item"))
	}
}

func (a *codexActivity) stdout(chunk []byte) {
	if chunk == nil {
		// A clipped frame or missing turn terminal leaves the stream incomplete.
		if !a.ended || len(a.line) != 0 || a.discard {
			a.gap()
		}
		return
	}
	for len(chunk) != 0 {
		line, rest, complete := bytes.Cut(chunk, []byte{'\n'})
		if !a.discard && len(a.line)+len(line) <= 1<<20 {
			a.line = append(a.line, line...)
		} else {
			a.discard = true
			a.gap()
		}
		if !complete {
			return
		}
		if !a.discard {
			a.batchLine(a.line)
		}
		a.line, a.discard, chunk = a.line[:0], false, rest
	}
}
