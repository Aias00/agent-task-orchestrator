package record

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

const BoardPhaseField = "go_execution_board_phases"

// BoardPhase records a phase transition on its authority, in seconds on the
// host clock. Parent entries are keyed by public task ID.
type BoardPhase struct {
	Binding  ports.ExecutionBinding `json:"binding"`
	Phase    ports.DisplayPhase     `json:"phase"`
	At       float64                `json:"at"`
	StageRun *ports.RunID           `json:"stage_run_id,omitempty"`
}

func NewBoardPhase(f ports.ExecutionPhaseFacts, phase ports.DisplayPhase, at float64) BoardPhase {
	return BoardPhase{Binding: f.ExecutionBinding, Phase: phase, At: at}
}

func (p BoardPhase) Matches(f ports.ExecutionPhaseFacts, phase ports.DisplayPhase) bool {
	return p.At > 0 && p.Binding.TaskID == f.TaskID && Equal(p.Binding.Generation, f.Generation) &&
		p.Phase == phase && (phase == ports.PhaseQueued || Equal(p.Binding.RunID, f.RunID))
}
