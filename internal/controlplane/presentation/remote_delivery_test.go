package presentation_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
)

type deliveryParityFile struct {
	DeliveryReminderCases []struct {
		ID               string                        `json:"id"`
		Description      string                        `json:"description"`
		ExecutionState   string                        `json:"execution_state"`
		ManualAcceptance string                        `json:"manual_acceptance"`
		Receipts         []ports.RemoteDeliveryReceipt `json:"receipts"`
		Expected         struct {
			Count           int    `json:"count"`
			State           string `json:"state"`
			Guidance        string `json:"guidance"`
			ReminderNeeded  bool   `json:"reminder_needed"`
			HasLastVerified bool   `json:"has_last_verified"`
		} `json:"expected"`
	} `json:"delivery_reminder_cases"`
}

func TestSharedDeliveryReminderParityFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "parity", "operation_parity.json"))
	if err != nil {
		t.Fatalf("read shared parity fixtures: %v", err)
	}
	var suite deliveryParityFile
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("decode shared parity fixtures: %v", err)
	}
	if len(suite.DeliveryReminderCases) == 0 {
		t.Fatal("expected delivery_reminder_cases")
	}
	for _, tc := range suite.DeliveryReminderCases {
		t.Run(tc.ID, func(t *testing.T) {
			got := presentation.BuildDeliveryReminders(tc.Receipts, tc.ExecutionState, tc.ManualAcceptance)
			if len(got) != tc.Expected.Count {
				t.Fatalf("case %s: count = %d, want %d", tc.ID, len(got), tc.Expected.Count)
			}
			if tc.Expected.Count == 0 {
				return
			}
			r := got[0]
			if r.State != tc.Expected.State || r.Guidance != tc.Expected.Guidance || r.ReminderNeeded != tc.Expected.ReminderNeeded {
				t.Fatalf("case %s: got %+v, want state=%q guidance=%q needed=%v", tc.ID, r, tc.Expected.State, tc.Expected.Guidance, tc.Expected.ReminderNeeded)
			}
			if (r.LastVerified != nil) != tc.Expected.HasLastVerified {
				t.Fatalf("case %s: last_verified present = %v, want %v", tc.ID, r.LastVerified != nil, tc.Expected.HasLastVerified)
			}
			if tc.ID == "previously_verified_then_remote_unavailable" {
				if r.LatestObservation == nil || r.LatestObservation.State != "remote_unavailable" || r.LastVerified == nil || r.LastVerified.State != "verified" {
					t.Fatalf("case %s: expected both latest_observation and last_verified preserved, got %+v", tc.ID, r)
				}
			}
		})
	}
}
