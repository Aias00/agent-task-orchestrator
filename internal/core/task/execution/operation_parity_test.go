package execution_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
)

type operationParityFile struct {
	SchemaVersion      int                  `json:"schema_version"`
	CardActionCases    []cardActionCase     `json:"card_action_cases"`
	PreflightFactCases []preflightFactCase  `json:"preflight_fact_cases"`
}

type cardActionCase struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Auth        struct {
		BoardActionsEnabled   bool     `json:"board_actions_enabled"`
		BackendAllowedActions []string `json:"backend_allowed_actions"`
	} `json:"auth"`
	Facts struct {
		TaskID                   ports.TaskID       `json:"task_id"`
		RootTaskID               ports.TaskID       `json:"root_task_id"`
		Kind                     ports.TaskKind     `json:"kind"`
		Title                    string             `json:"title"`
		RunID                    *ports.RunID       `json:"run_id"`
		Generation               *ports.Generation  `json:"generation"`
		ProductID                ports.ProductID    `json:"product_id"`
		ManualPendingSameProduct bool               `json:"manual_pending_same_product"`
		RawStatus                ports.TaskState    `json:"raw_status"`
		RawReason                ports.ErrorCode    `json:"raw_reason"`
		Questions                []struct {
			ID           string `json:"id"`
			OccurrenceID string `json:"occurrence_id"`
			Freshness    string `json:"freshness"`
			CanAnswer    bool   `json:"can_answer"`
		} `json:"questions"`
	} `json:"facts"`
	Expected struct {
		DisplayPhase         ports.DisplayPhase `json:"display_phase"`
		Reason               ports.ErrorCode    `json:"reason"`
		AllowedActions       []string           `json:"allowed_actions"`
		NeedsIntervention    bool               `json:"needs_intervention"`
		CanResumeAfterAnswer bool               `json:"can_resume_after_answer"`
		MissingSourceCodes   []string           `json:"missing_source_codes"`
	} `json:"expected"`
}

type preflightFactCase struct {
	ID              string                     `json:"id"`
	Description     string                     `json:"description"`
	Now             string                     `json:"now"`
	SnapshotCurrent bool                       `json:"snapshot_current"`
	Fact            ports.WorkerDiagnosticFact `json:"fact"`
	Expected        struct {
		State    ports.WorkerDiagnosticState `json:"state"`
		NextStep string                      `json:"next_step"`
	} `json:"expected"`
}

func TestSharedOperationParityFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "testdata", "parity", "operation_parity.json"))
	if err != nil {
		t.Fatalf("read shared parity fixtures: %v", err)
	}
	var suite operationParityFile
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("decode shared parity fixtures: %v", err)
	}
	if len(suite.CardActionCases) == 0 || len(suite.PreflightFactCases) == 0 {
		t.Fatalf("expected both card_action_cases and preflight_fact_cases")
	}

	for _, tc := range suite.CardActionCases {
		t.Run("card/"+tc.ID, func(t *testing.T) {
			binding := ports.ExecutionBinding{
				TaskID:     tc.Facts.TaskID,
				RunID:      tc.Facts.RunID,
				Generation: tc.Facts.Generation,
			}
			productBinding := ports.ExecutionProductBinding{
				ExecutionBinding: binding,
				ProductID:        tc.Facts.ProductID,
			}
			var manualPending *ports.ExecutionProductBinding
			if tc.Facts.ManualPendingSameProduct {
				copyBinding := productBinding
				manualPending = &copyBinding
			}
			var questions []ports.ExecutionQuestion
			for _, q := range tc.Facts.Questions {
				var occ *ports.DecisionOccurrence
				if q.OccurrenceID != "" {
					occ = &ports.DecisionOccurrence{
						Version:    1,
						ID:         q.OccurrenceID,
						Kind:       ports.CommandAnswer,
						TaskID:     tc.Facts.TaskID,
						QuestionID: ports.RequestID(q.ID),
						RunID:      tc.Facts.RunID,
						Generation: tc.Facts.Generation,
					}
				}
				questions = append(questions, ports.ExecutionQuestion{
					Item: ports.ActionItem{
						ID:         q.ID,
						Type:       ports.ActionQuestion,
						TaskID:     tc.Facts.TaskID,
						RunID:      tc.Facts.RunID,
						Generation: tc.Facts.Generation,
						Freshness:  q.Freshness,
						Source:     "question",
						Occurrence: occ,
					},
					CanAnswer: q.CanAnswer,
				})
			}

			card := execution.ProjectExecutionPhase(tc.Facts.RootTaskID, ports.ExecutionPhaseFacts{
				ExecutionProductBinding: productBinding,
				Kind:                    tc.Facts.Kind,
				Title:                   tc.Facts.Title,
				RawStatus:               tc.Facts.RawStatus,
				RawReason:               tc.Facts.RawReason,
				ManualPending:           manualPending,
				Questions:               questions,
				AllowedActions:          tc.Auth.BackendAllowedActions,
			})

			if card.DisplayPhase != tc.Expected.DisplayPhase {
				t.Fatalf("case %s: display_phase = %q, want %q", tc.ID, card.DisplayPhase, tc.Expected.DisplayPhase)
			}
			if card.Reason != tc.Expected.Reason {
				t.Fatalf("case %s: reason = %q, want %q", tc.ID, card.Reason, tc.Expected.Reason)
			}
			if !slices.Equal(card.AllowedActions, tc.Expected.AllowedActions) {
				t.Fatalf("case %s: allowed_actions = %v, want %v", tc.ID, card.AllowedActions, tc.Expected.AllowedActions)
			}
			if card.NeedsIntervention != tc.Expected.NeedsIntervention {
				t.Fatalf("case %s: needs_intervention = %v, want %v", tc.ID, card.NeedsIntervention, tc.Expected.NeedsIntervention)
			}
			if card.CanResumeAfterAnswer != tc.Expected.CanResumeAfterAnswer {
				t.Fatalf("case %s: can_resume_after_answer = %v, want %v", tc.ID, card.CanResumeAfterAnswer, tc.Expected.CanResumeAfterAnswer)
			}
			gotGaps := make([]string, 0, len(card.MissingSources))
			for _, g := range card.MissingSources {
				gotGaps = append(gotGaps, g.Code)
			}
			if !slices.Equal(gotGaps, tc.Expected.MissingSourceCodes) {
				t.Fatalf("case %s: missing_source_codes = %v, want %v", tc.ID, gotGaps, tc.Expected.MissingSourceCodes)
			}
		})
	}

	for _, tc := range suite.PreflightFactCases {
		t.Run("preflight/"+tc.ID, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.Now)
			if err != nil {
				t.Fatalf("case %s: parse now: %v", tc.ID, err)
			}
			got := contract.PreflightFactAt(tc.Fact, now, tc.SnapshotCurrent)
			if got.State != tc.Expected.State {
				t.Fatalf("case %s: state = %q, want %q", tc.ID, got.State, tc.Expected.State)
			}
			if got.NextStep != tc.Expected.NextStep {
				t.Fatalf("case %s: next_step = %q, want %q", tc.ID, got.NextStep, tc.Expected.NextStep)
			}
		})
	}
}
