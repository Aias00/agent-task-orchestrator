package observer_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestNotificationModeCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, settings, source string
		mode                   ports.NotificationMode
		minutes                int64
		disabled, muted        bool
	}{
		{name: "missing", source: "legacy_default", mode: ports.NotificationVerbose, minutes: 10},
		{name: "existing unrelated settings", settings: `{"observer_sample_seconds":30}`, source: "legacy_default", mode: ports.NotificationVerbose, minutes: 10},
		{name: "legacy object repository mute and explicit interval", settings: `{"progress_notification_interval_minutes":23,"muted_repos":[{"repo":"REPO"}]}`,
			source: "legacy_default", mode: ports.NotificationVerbose, minutes: 23, muted: true},
		{name: "legacy zero", settings: `{"progress_notification_interval_minutes":0}`, source: "legacy_default", mode: ports.NotificationVerbose},
		{name: "legacy bad interval", settings: `{"progress_notification_interval_minutes":"invalid"}`, source: "legacy_default", mode: ports.NotificationVerbose},
		{name: "quiet and explicit interval", settings: `{"notification_mode":"quiet","progress_notification_interval_minutes":12}`,
			source: "settings", mode: ports.NotificationQuiet, minutes: 12},
		{name: "normal with zero preserved", settings: `{"notification_mode":"normal","progress_notification_interval_minutes":0}`,
			source: "settings", mode: ports.NotificationNormal},
		{name: "normal and string repository mute", settings: `{"notification_mode":"normal","muted_repos":["REPO"]}`,
			source: "settings", mode: ports.NotificationNormal, minutes: 10, muted: true},
		{name: "verbose with global mute", settings: `{"notification_mode":"verbose","notifications_enabled":false}`,
			source: "settings", mode: ports.NotificationVerbose, minutes: 10, disabled: true},
		{name: "unknown mode", settings: `{"notification_mode":"future","progress_notification_interval_minutes":6}`,
			source: "invalid_settings", mode: ports.NotificationVerbose, minutes: 6},
		{name: "malformed mode value", settings: `{"notification_mode":{"private":"fixture"}}`,
			source: "invalid_settings", mode: ports.NotificationVerbose, minutes: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := host.Layout{StateRoot: t.TempDir()}
			repo := ports.Repository{Key: "fixture", Root: filepath.Join(layout.StateRoot, "repo")}
			if tc.settings != "" {
				// Decode and set the synthetic path without interpolating it into JSON.
				var cfg map[string]any
				if err := json.Unmarshal([]byte(tc.settings), &cfg); err != nil {
					t.Fatal(err)
				}
				if entries, ok := cfg["muted_repos"].([]any); ok {
					switch entry := entries[0].(type) {
					case map[string]any:
						entry["repo"] = repo.Root
					case string:
						entries[0] = repo.Root
					}
				}
				raw, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p, err := layout.ParentNotificationPolicy(t.Context(), repo)
			progress := !tc.disabled && tc.mode != ports.NotificationQuiet && tc.minutes > 0
			if err != nil || p.Mode != tc.mode || p.ModeSource != tc.source || p.ProgressInterval != time.Duration(tc.minutes)*time.Minute ||
				p.Enabled == tc.disabled || p.ProgressEnabled() != progress || p.StallInterval != 30*time.Minute ||
				slices.Contains(p.Muted, repo.Key) != tc.muted {
				t.Fatalf("parent delivery policy = %+v, err = %v", p, err)
			}
			view, err := (&host.Services{Layout: layout}).NotificationPolicy(t.Context(), "")
			if err != nil || view["notification_mode"] != tc.mode || view["notification_mode_source"] != tc.source ||
				view["progress_notifications_enabled"] != progress || view["progress_notification_interval_minutes"] != tc.minutes ||
				view["notifications_enabled"] != !tc.disabled || view["stall_notification_minutes"] != int64(30) {
				t.Fatalf("notification-policy view = %+v, err = %v", view, err)
			}
		})
	}
}
