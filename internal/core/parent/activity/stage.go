package parentactivity

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type RunStage struct {
	Run     ports.RunID   `json:"run_id"`
	ID      string        `json:"stage_id"`
	Attempt ports.Attempt `json:"turn,omitempty"`
	Steps   []RunStep     `json:"steps,omitempty"`
}

type RunStep struct {
	Stage   string        `json:"stage_id"`
	ID      string        `json:"step_id"`
	State   string        `json:"state"`
	Attempt ports.Attempt `json:"attempts"`
}

func Step(stage, step string) string {
	switch {
	case stage == "implement" && step == "worker",
		stage == "verify" && step == "checks",
		stage == "review" && step == "reviewer",
		stage == "host_finalization" && step == "git_commit":
		return step
	}
	return ""
}

func ReadStage(raw ports.JSONDocument, run ports.RunID) RunStage {
	var stage RunStage
	if run == "" || len(raw) > 64<<10 || json.Unmarshal(raw, &stage) != nil || stage.Run != run {
		return RunStage{}
	}
	stage.ID, stage.Attempt = Stage(stage.ID), max(0, stage.Attempt)
	if stage.ID == "" {
		return RunStage{}
	}
	steps := stage.Steps
	stage.Steps = nil
	if stage.Attempt == 0 {
		return stage
	}
	for _, step := range steps {
		if step.Stage == stage.ID && step.State == "running" && Step(stage.ID, step.ID) != "" && step.Attempt == stage.Attempt {
			stage.Steps = []RunStep{step}
			break
		}
	}
	return stage
}

func (s RunStage) CurrentStep() string {
	if len(s.Steps) == 1 {
		return s.Steps[0].ID
	}
	return ""
}

func PublicStage(raw ports.JSONDocument, run ports.RunID) ports.JSONDocument {
	stage := ReadStage(raw, run)
	if stage.ID == "" {
		return nil
	}
	data, _ := json.Marshal(stage)
	return data
}
