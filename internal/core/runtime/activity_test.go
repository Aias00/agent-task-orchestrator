package runtime

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestActivityParser(t *testing.T) {
	var events []ports.ActivityEvent
	p := activityParser{base: ports.ActivityEvent{Actor: "reviewer", Attempt: 2}, emit: func(e ports.ActivityEvent) { events = append(events, e) }}
	for _, c := range []string{
		`{"type":"item.started","item":{"type":"command_execution","id":"a","command":"cat README.md"}}`,
		`{"type":"item.completed","item":{"type":"command_execution","id":"a","command":"cat README.md","exit_code":0,"aggregated_output":"private result"}}`,
		`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"a.go"},{"path":"b.go"}]}}`,
		`{"method":"item/started","params":{"item":{"id":"b","type":"commandExecution","command":"python -m unittest"}}}`,
		`{"method":"item/completed","params":{"item":{"id":"b","type":"commandExecution","command":"python -m unittest","exitCode":1,"durationMs":42100}}}`,
		`{"type":"item.completed","item":{"type":"reasoning","text":"private result"}}`,
		`{"type":"unknown","text":"private result"}`, "private result", strings.Repeat("x", maxActivityLine+1),
	} {
		mid := len(c) / 2
		p.feed([]byte(c[:mid]))
		p.feed([]byte(c[mid:] + "\n"))
	}
	want := []string{"file_read", "command_done", "file_edit", "file_edit", "command_start", "command_done", "thinking", "heartbeat", "heartbeat", "heartbeat"}
	if len(events) != len(want) {
		t.Fatal(events)
	}
	for i, event := range events {
		if event.Kind != want[i] || event.Actor != "reviewer" || event.Attempt != 2 {
			t.Fatal(event)
		}
	}
	if events[0].Path != "README.md" || events[1].ExitCode == nil || *events[1].ExitCode != 0 || events[1].DurationMS == nil || events[3].Path != "b.go" || !strings.Contains(events[5].Summary, "exit 1, 42.1s") {
		t.Fatal(events)
	}
	for _, cmd := range []string{"curl -H 'Authorization: Bearer private'", "env MY_KEY='private token' cmd", "curl -H 'Cookie: a=one; b=private'", "echo sk-private", "curl --api-key private", "curl -b private", "curl -u user:private"} {
		raw, _ := json.Marshal(map[string]any{"type": "item.started", "item": map[string]string{"type": "command_execution", "command": cmd}})
		p.line(raw, time.Now())
	}
	raw, _ := json.Marshal(events)
	if bytes.Contains(raw, []byte("private")) {
		t.Fatal("credential or provider payload escaped")
	}
}

func TestActivityCursorAndTail(t *testing.T) {
	root := t.TempDir()
	id := ports.TaskID("task-" + strings.Repeat("1", 32))
	run := ports.RunRecord{Binding: ports.RunBinding{Task: ports.TaskBinding{ID: id}, RunID: ports.RunID("run-" + strings.Repeat("2", 32))}}
	dir, err := runDirectory(root, id, run.Binding.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	r := execution{path: dir}
	for range 48 {
		r.recordActivity(ports.ActivityEvent{Actor: "worker", Kind: "file_edit", Summary: strings.Repeat("界", 130)})
	}
	r.recordActivity(ports.ActivityEvent{Actor: "reviewer", Kind: "thinking", Summary: "Thinking"})
	r.recordActivity(ports.ActivityEvent{Actor: "reviewer", Kind: "heartbeat", Summary: "Provider output"})
	cursor := ""
	count := 0
	for {
		var page ports.ActivityPage
		if err := ReadActivity(t.Context(), root, run, cursor, 100, &page); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(page)
		if len(raw) > 8192 || page.Summary.CurrentAction != "Thinking" {
			t.Fatal(len(raw), page.Summary)
		}
		for _, e := range page.Events {
			if e.Cursor <= cursor {
				t.Fatal(e.Cursor)
			}
			cursor = e.Cursor
			count++
		}
		if cursor != page.NextCursor {
			t.Fatal(page)
		}
		if !page.HasMore {
			break
		}
	}
	if count != 50 {
		t.Fatal(count)
	}
	f, err := os.OpenFile(filepath.Join(dir, activityLog), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	line, _ := json.Marshal(activityRow{Event: ports.ActivityEvent{Kind: "thinking", TS: time.Now()}, Action: "Thinking"})
	if _, err = f.Write(line); err != nil {
		t.Fatal(err)
	}
	read := func(want int) {
		t.Helper()
		var page ports.ActivityPage
		if err := ReadActivity(t.Context(), root, run, cursor, 30, &page); err != nil || len(page.Events) != want {
			t.Fatal(err, page)
		}
	}
	read(0)
	if _, err = f.Write([]byte{'\n'}); err != nil {
		t.Fatal(err)
	}
	read(1)
}

func TestHistoricalActivity(t *testing.T) {
	root := t.TempDir()
	run := ports.RunRecord{Binding: ports.RunBinding{Task: ports.TaskBinding{ID: ports.TaskID("task-" + strings.Repeat("1", 32))}, RunID: ports.RunID("run-" + strings.Repeat("2", 32))}}
	dir, _ := runDirectory(root, run.Binding.Task.ID, run.Binding.RunID)
	log := filepath.Join(dir, "attempt-2", "worker-123", "stdout.jsonl")
	if err := os.MkdirAll(filepath.Dir(log), 0700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"item.started","item":{"type":"command_execution","command":"cat app.py"}}`,
		`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"first.go"},{"path":"second.go"}]}}`,
		"plain text",
	}
	if err := os.WriteFile(log, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	var page ports.ActivityPage
	if err := ReadActivity(t.Context(), root, run, "", 5, &page); err != nil || len(page.Events) != 4 || page.Events[0].Path != "app.py" || page.Events[0].Attempt != 2 || page.Events[3].Kind != "heartbeat" {
		t.Fatal(err, page)
	}
	if page.Events[1].Path != "first.go" || page.Events[2].Path != "second.go" {
		t.Fatal(page.Events)
	}
	var after string
	for i, want := range page.Events {
		var one ports.ActivityPage
		if err := ReadActivity(t.Context(), root, run, after, 1, &one); err != nil || len(one.Events) != 1 ||
			one.Events[0].Path != want.Path || one.NextCursor != want.Cursor || one.NextCursor <= after || one.HasMore != (i+1 < len(page.Events)) {
			t.Fatalf("event %d after %q: %+v, %v", i, after, one, err)
		}
		after = one.NextCursor
	}
}
