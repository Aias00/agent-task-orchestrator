package task

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

// StallObservation crosses the execution-node boundary only. The controller
// joins DAG state and applies the caller's membership scope before diagnosis.
type StallObservation struct {
	Facts     StallFacts    `json:"facts"`
	Goal      string        `json:"goal"`
	Checks    []StallCheck  `json:"failed_checks"`
	Current   *ports.RunID  `json:"current_run_id"`
	Watermark ports.EventID `json:"event_watermark"`
}

type StallCheck struct {
	Criterion string           `json:"criterion_id"`
	Command   string           `json:"command"`
	Index     int              `json:"command_index"`
	Exit      *int             `json:"returncode"`
	Ref       StallEvidenceRef `json:"ref"`
}

// BindSource verifies the observation's references and translates a standalone
// task ID from the execution node to the controller's public task ID.
func (o *StallObservation) BindSource(source, public ports.TaskBinding) bool {
	f := &o.Facts
	root, child := source.RootID(), ports.TaskID("")
	if source.ParentID != nil {
		child = source.ID
	}
	matches := func(b StallBinding) bool {
		return b.Task == root && b.Child == child && ports.Equal(b.Generation, source.Generation)
	}
	if !matches(f.Binding) || f.Binding.ParentGraph {
		return false
	}
	refs := make([]*StallEvidenceRef, 0, len(f.Refs))

	for i := range f.Refs {
		refs = append(refs, &f.Refs[i])
	}
	for i := range f.Missing {
		if f.Missing[i].Ref != nil {
			refs = append(refs, f.Missing[i].Ref)
		}
	}
	for i := range f.Rounds {
		refs = append(refs, &f.Rounds[i].Ref)
	}
	for i := range f.Reviews {
		refs = append(refs, &f.Reviews[i].Ref)
		if f.Reviews[i].Producer.Run != "" {
			refs = append(refs, &f.Reviews[i].Producer)
		}
	}
	for i := range f.Reviewers {
		refs = append(refs, &f.Reviewers[i].Ref)
	}
	if f.Author != nil {
		refs = append(refs, &f.Author.Ref)
	}
	if f.Question != nil {
		refs = append(refs, &f.Question.Ref)
	}
	for i := range o.Checks {
		refs = append(refs, &o.Checks[i].Ref)
	}
	for _, ref := range refs {
		if !matches(ref.StallBinding) {
			return false
		}
	}
	f.Binding.Task = public.RootID()
	for _, ref := range refs {
		ref.Task = f.Binding.Task
	}
	return true
}
