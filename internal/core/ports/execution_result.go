package ports

// ExecutionResult is optional display evidence, never completion authority.
type ExecutionResult struct {
	NodeInstance  InstanceID  `json:"node_instance,omitempty"`
	TaskID        TaskID      `json:"task_id"`
	RunID         RunID       `json:"run_id"`
	Attempt       Attempt     `json:"attempt"`
	Generation    *Generation `json:"generation,omitempty"`
	ProductID     ProductID   `json:"product_id"`
	Base          GitOID      `json:"base"`
	Summary       string      `json:"summary,omitempty"`
	Files         []string    `json:"files,omitempty"`
	FilesKnown    bool        `json:"files_known"`
	Omitted       int         `json:"omitted"`
	ChecksOmitted int         `json:"checks_omitted,omitempty"`
	RisksOmitted  int         `json:"risks_omitted,omitempty"`
	Checks        []string    `json:"checks,omitempty"`
	Risks         []string    `json:"risks,omitempty"`
}
