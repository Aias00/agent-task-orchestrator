package parent

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	parentactivity "github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// The child report already binds the running stage to the execution host.
// Carry only the proof of the check that led to the current review.
func withNoticeCheck(report ports.ChildReport, progress *ports.CheckProgress) (ports.ChildReport, error) {
	if report.Run == nil || progress == nil || progress.LastSettled == nil || progress.Current != nil {
		return report, nil
	}
	check, binding := progress.LastSettled, report.Run.Binding
	stage := parentactivity.ReadStage(report.Run.Stage, binding.RunID)
	if stage.ID != "review" || stage.Attempt <= 0 || stage.Attempt != check.Attempt ||
		check.Task != binding.Task.ID || check.Run != binding.RunID || !ports.Equal(check.Generation, binding.Task.Generation) ||
		check.Result == nil || !check.Result.Passed || check.Result.Event <= 0 {
		return report, nil
	}
	proof := ports.MemberNoticeCheck{
		Run: check.Run, Generation: binding.Task.Generation, Attempt: check.Attempt, Event: check.Result.Event,
	}
	if check.Product != nil && contract.ValidProduct(*check.Product) {
		proof.Product = *check.Product
	}
	doc := reportFields(report)
	if err := doc.Set("notice_check", proof); err != nil {
		return report, err
	}
	var err error
	report.Document, err = contract.Encode(doc)
	return report, err
}

func noticeCheckBinds(check ports.MemberNoticeCheck, child ports.ChildSnapshot, report ports.ChildReport) bool {
	if report.State != "running" || report.Run == nil || report.Run.State != ports.RunRunning ||
		report.Run.Binding.Task.ID != child.Task.ID || check.Product != "" && !contract.ValidProduct(check.Product) {
		return false
	}
	child.RunID = &report.Run.Binding.RunID
	stage := parentactivity.ReadStage(report.Run.Stage, *child.RunID)
	return check.Binds(child) && stage.ID == "review" && stage.Attempt == check.Attempt
}
