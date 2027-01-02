package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestQueueBinaryAndObserverEnvironment(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("CODEX_HOME", root)
	t.Setenv("ATO_HOME", root)
	t.Setenv("PATH", root)
	t.Setenv("ATO_TEST_PRIVATE", "fixture-private-value")
	for _, name := range []string{"configured-queue", "ato-queue", "legacy-queue", "ato-codex", "legacy-codex", "codex"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keys := []string{"ATO_QUEUE_BIN", "CTASK_QUEUE_BIN", "ATO_CODEX_BIN", "CTASK_CODEX_BIN"}
	values := []string{"ato-queue", "legacy-queue", "ato-codex", "legacy-codex"}
	for i, key := range keys {
		t.Setenv(key, values[i])
	}
	env := observerEnvironment()
	for i, key := range keys {
		if !slices.Contains(env, key+"="+values[i]) {
			t.Fatalf("observer spawn dropped %s", key)
		}
	}
	if slices.Contains(env, "ATO_TEST_PRIVATE=fixture-private-value") {
		t.Fatal("observer spawn inherited an unrelated environment variable")
	}
	check := func(configured, want string) {
		t.Helper()
		if got, err := queueBinary(configured); err != nil || got != filepath.Join(root, want) {
			t.Fatalf("queue binary = %q, %v, want %q", got, err, want)
		}
	}
	check("configured-queue", "configured-queue")
	if sender, err := queueSender(Layout{StateRoot: root}); err != nil || sender == nil {
		t.Fatalf("ATO_QUEUE_BIN did not configure the sender: %v", err)
	}
	for i, key := range keys {
		check("", values[i])
		t.Setenv(key, "")
	}
	check("", "codex")
	t.Setenv("ATO_QUEUE_BIN", "missing-queue")
	if got, err := queueBinary(""); err == nil || got != "" {
		t.Fatal("an invalid queue override should fail without selecting a different binary")
	}
}

func TestControllerWakeHintSettings(t *testing.T) {
	for _, tc := range []struct {
		doc     string
		enabled bool
	}{
		{`{}`, false},
		{`{"controller_wakeup":false}`, false},
		{`{"controller_wakeup":true}`, true},
	} {
		cfg, err := decodeSettings([]byte(tc.doc))
		if err != nil || cfg.noticePolicy().ControllerWakeup != tc.enabled {
			t.Fatalf("unexpected wake policy for %s: %v", tc.doc, err)
		}
	}
	if _, err := decodeSettings([]byte(`{"controller_wakeup":"true"}`)); err == nil {
		t.Fatal("non-boolean wakeup setting accepted")
	}
}

func TestProgressNotificationPolicy(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		minutes int
	}{{"", 10}, {"0", 0}, {"3", 3}, {"-1", 0}, {`"invalid"`, 0}} {
		cfg := settings{ProgressMinutes: []byte(tc.raw)}
		policy := cfg.noticePolicy()
		if !policy.Enabled || policy.ProgressInterval != time.Duration(tc.minutes)*time.Minute {
			t.Errorf("setting %q yielded %+v", tc.raw, policy)
		}
	}
}

func TestCompletionNotificationPolicy(t *testing.T) {
	layout := Layout{StateRoot: t.TempDir()}
	s := &Services{Layout: layout}
	for _, tc := range []struct {
		json  string
		hours int64
	}{{"{}", 24}, {`{"completion_notification_ttl_hours":48}`, 48}, {`{"completion_notification_ttl_hours":0}`, 24},
		{`{"completion_notification_ttl_hours":-1}`, 24}, {`{"completion_notification_ttl_hours":"48"}`, 24},
		{`{"completion_notification_ttl_hours":9999999999}`, 24}} {
		if err := os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), []byte(tc.json), 0600); err != nil {
			t.Fatal(err)
		}
		view, err := s.NotificationPolicy(t.Context(), "")
		if err != nil || view["completion_notification_ttl_hours"] != tc.hours {
			t.Errorf("settings %s yielded %v, %v", tc.json, view, err)
		}
	}
}

func TestParentProgressNotificationUsesPublicSummary(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	id := ports.TaskID("task-parent")
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Status: "running", Updated: now,
		Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "task-child", ChildName: "fixture"}, State: "waiting_input",
			Document: []byte(`{"error":"NEEDS_INPUT","question_text":"fixture-private-question"}`)}}}
	overview := presentation.OverviewAt(p, func(a ports.ActionHint) bool {
		return a.Operation == ports.OpStatus || a.Operation == ports.OpEvidence
	}, now)
	body := parentProgressBody(p, now)
	if !strings.Contains(body, presentation.ParentSummaryText(overview)) ||
		!strings.Contains(body, "waiting human") || strings.Contains(body, "fixture-private-question") {
		t.Fatalf("progress delivery differs from the public summary: %s", body)
	}
}

func TestCodexQueueSlotUsesNativeListAndSharedLease(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	probe := filepath.Join(root, "codex")
	t.Setenv("ATO_CODEX_BIN", probe)
	const target = "12345678-1234-4234-9234-123456789abc"
	const script = `#!/bin/sh
[ "$*" = "app-server --listen stdio://" ] || exit 1
read -r init
case "$init" in *'"experimentalApi":true'*) ;; *) exit 2;; esac
echo '{"id":1,"result":{}}'
read -r initialized
read -r request
case "$request" in *'"method":"thread/queue/list"'*'"limit":1'*'"threadId":"12345678-1234-4234-9234-123456789abc"'*) ;; *) exit 3;; esac
cat "$CODEX_HOME/reply"
`
	if err := os.WriteFile(probe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	sender := codexNoticeSender{layout: Layout{StateRoot: root}}
	for _, tc := range []struct {
		reply          string
		ready, failure bool
	}{
		{`{"id":2,"result":{"data":[{"id":"queued"}]}}`, false, false},
		{`{"id":2,"result":{"data":null}}`, false, true},
		{`{"id":2,"error":{"code":-32601}}`, false, true},
		{`{"id":2,"result":{"data":[]}}`, true, false},
	} {
		if err := os.WriteFile(filepath.Join(root, "reply"), []byte(tc.reply+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		slot, err := sender.AcquireQueueSlot(t.Context(), target)
		if (err != nil) != tc.failure || (slot != nil) != tc.ready {
			t.Fatalf("ready %v, error %v for %s", slot != nil, err, tc.reply)
		}
		if slot != nil {
			wait, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			second, err := sender.AcquireQueueSlot(wait, strings.ToUpper(target))
			cancel()
			if second != nil || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("second sender entered slot: %v", err)
			}
			if err := slot.Release(); err != nil {
				t.Fatal(err)
			}
		}
	}
}
