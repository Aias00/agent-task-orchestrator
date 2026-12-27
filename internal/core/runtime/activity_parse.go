package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Suppress the whole command when a credential, assignment or credential-bearing
// option appears. Shell quoting makes substring replacement unsafe.
var sensitiveActivity = regexp.MustCompile(`(?i)(?:\b(?:bearer|cookie|authorization|api[_-]?key|password|secret|token)\b|\bcurl\b.*\s-(?:b|u)\S*\s*\S|--(?:[^ ]*token|user|password|cookie)|(?:^|[\s;'"])[a-z_][a-z0-9_]*=|://[^/\s]+@|\bsk-[a-z0-9_-]+)`)

func activityText(s string) string {
	if credential.Contains(s) || sensitiveActivity.MatchString(s) {
		return "[redacted]"
	}
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }), " ")
	runes := []rune(s)
	if len(runes) > 140 {
		return string(runes[:139]) + "…"
	}
	return s
}

var readCommand = regexp.MustCompile(`^(?:cat|type|Get-Content|less|head|tail)\s+(?:-[A-Za-z0-9]+\s+)*(?:'([^']+)'|"([^"]+)"|([^\s;&|<>]+))$`)

type activityParser struct {
	base      ports.ActivityEvent
	pending   []byte
	oversized bool
	starts    map[string]time.Time
	redact    func(string) string
	emit      func(ports.ActivityEvent)
}

const maxActivityLine = 128 << 10

// feed handles arbitrary pipe boundaries. A long record consumes at most
// maxActivityLine bytes and produces one generic observation.
func (p *activityParser) feed(chunk []byte) {
	if chunk == nil && (len(p.pending) > 0 || p.oversized) {
		p.line(p.pending, time.Now().UTC())
		p.pending = nil
		p.oversized = false
		return
	}
	for len(chunk) > 0 {
		part, rest, complete := bytes.Cut(chunk, []byte{'\n'})
		if len(part)+len(p.pending) > maxActivityLine {
			p.oversized = true
			p.pending = nil
		}
		if !p.oversized {
			p.pending = append(p.pending, part...)
		}
		if complete {
			p.line(p.pending, time.Now().UTC())
			p.pending = nil
			p.oversized = false
		}
		chunk = rest
	}
}

func (p *activityParser) line(data []byte, at time.Time) {
	type item struct {
		Type, ID, Command string
		ExitCode          *int   `json:"exit_code"`
		NativeExit        *int   `json:"exitCode"`
		Duration          *int64 `json:"duration_ms"`
		NativeDuration    *int64 `json:"durationMs"`
		Changes           []struct{ Path string }
		Actions           []struct{ Type, Path string } `json:"commandActions"`
	}
	var row struct {
		Type, Method string
		Timestamp    string `json:"timestamp"`
		Item         item
		Params       struct{ Item item }
	}
	e := p.base
	e.TS = at
	e.Kind, e.Summary = "heartbeat", "Provider output"
	if json.Unmarshal(data, &row) == nil {
		if ts, err := time.Parse(time.RFC3339Nano, row.Timestamp); err == nil {
			e.TS = ts.UTC()
		}
		i := row.Item
		if row.Method == "item/started" || row.Method == "item/completed" {
			i = row.Params.Item
			row.Type = strings.Replace(row.Method, "/", ".", 1)
			i.ExitCode, i.Duration = i.NativeExit, i.NativeDuration
		}
		protect := func(s string) string {
			if p.redact != nil {
				s = p.redact(s)
			}
			return activityText(s)
		}
		switch i.Type {
		case "reasoning":
			e.Kind, e.Summary = "thinking", "Thinking"
		case "agent_message", "agentMessage":
			e.Kind, e.Summary = "output", "Agent message"
		case "file_change", "fileChange":
			for _, change := range i.Changes {
				e.Path = protect(change.Path)
				e.Kind, e.Summary = "file_edit", activityText("Edit "+e.Path)
				p.emit(e)
			}
			if len(i.Changes) > 0 {
				return
			}
		case "command_execution", "commandExecution":
			e.Command = protect(i.Command)
			e.Kind, e.Summary = "command_start", activityText("Run "+e.Command)
			cmd := strings.TrimSpace(i.Command)
			for _, shell := range []string{"/bin/bash -lc ", "/bin/sh -c ", "bash -lc ", "/usr/bin/bash -lc "} {
				if value, ok := strings.CutPrefix(cmd, shell); ok {
					cmd = strings.Trim(value, "'\"")
					break
				}
			}
			if row.Type == "item.completed" {
				e.Kind, e.ExitCode, e.DurationMS = "command_done", i.ExitCode, i.Duration
				if start, ok := p.starts[i.ID]; ok {
					if e.DurationMS == nil {
						ms := max(int64(0), e.TS.Sub(start).Milliseconds())
						e.DurationMS = &ms
					}
					delete(p.starts, i.ID)
				}
				if i.ExitCode != nil {
					suffix := fmt.Sprintf(" (exit %d", *i.ExitCode)
					if e.DurationMS != nil {
						suffix += fmt.Sprintf(", %.1fs", float64(*e.DurationMS)/1000)
					}
					e.Summary = activityText(e.Summary + suffix + ")")
				}
			} else {
				if row.Type == "item.started" && i.ID != "" && len(p.starts) < 128 {
					if p.starts == nil {
						p.starts = map[string]time.Time{}
					}
					p.starts[i.ID] = e.TS
				}
				if len(i.Actions) == 1 && i.Actions[0].Type == "read" && i.Actions[0].Path != "" {
					e.Path = protect(i.Actions[0].Path)
					e.Kind, e.Summary = "file_read", activityText("Read "+e.Path)
				} else if m := readCommand.FindStringSubmatch(cmd); m != nil && e.Command != "[redacted]" {
					e.Path = protect(m[1] + m[2] + m[3])
					e.Kind, e.Summary = "file_read", activityText("Read "+e.Path)
				}
			}
		}
	}
	p.emit(e)
}
