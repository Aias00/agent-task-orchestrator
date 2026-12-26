package ports

// DiagnosticIncident captures one structured, non-CoT recurring failure signal
// derived from reason codes, timelines, failed criteria, and context manifests.
type DiagnosticIncident struct {
	TaskID           TaskID `json:"task_id"`
	ReasonCode       string `json:"reason_code"`
	Category         string `json:"category"` // "env_preflight" | "contract_defect" | "framework_or_template" | "external_unknown"
	FailedCriterion  string `json:"failed_criterion,omitempty"`
	ContextSymptom   string `json:"context_symptom,omitempty"`
	ProductRef       string `json:"product_ref,omitempty"`
	ReceiptRef       string `json:"receipt_ref,omitempty"`
	EvidenceComplete bool   `json:"evidence_complete"`
}

// DiagnosticDisposition classifies the safe recommended next step.
type DiagnosticDisposition string

const (
	DispositionPreflightCheck        DiagnosticDisposition = "preflight_check"
	DispositionTargetedReworkPreview DiagnosticDisposition = "targeted_rework_preview"
	DispositionFixDraftCandidate     DiagnosticDisposition = "fix_draft_candidate"
	DispositionStayInDiagnosis       DiagnosticDisposition = "stay_in_diagnosis"
)

// DiagnosticReport strictly separates confirmed facts, possible causes, missing
// evidence, and suggested disposition without capturing raw prompts or CoT.
type DiagnosticReport struct {
	FaultFingerprint     string                `json:"fault_fingerprint"`
	OccurrenceCount      int                   `json:"occurrence_count"`
	AffectedTasks        []TaskID              `json:"affected_tasks"`
	ConfirmedFacts       []string              `json:"confirmed_facts"`
	PossibleCauses       []string              `json:"possible_causes,omitempty"`
	MissingEvidence      []string              `json:"missing_evidence,omitempty"`
	SuggestedDisposition DiagnosticDisposition `json:"suggested_disposition"`
	EvidenceRefs         []string              `json:"evidence_refs,omitempty"`
}

// FixDraft represents an isolated, human-confirmable repair proposal. It never
// creates production tasks, mutates historical acceptance, expands task
// authorization, or dispatches recursive self-repairs.
type FixDraft struct {
	DraftID                     string   `json:"draft_id"`
	FaultFingerprint            string   `json:"fault_fingerprint"`
	State                       string   `json:"state"` // "draft_pending_human_confirmation"
	DeduplicatedFrom            string   `json:"deduplicated_from,omitempty"`
	MinimalRepro                string   `json:"minimal_repro"`
	ChangeScope                 string   `json:"change_scope"`
	RegressionChecks            []string `json:"regression_checks"`
	RollbackPlan                string   `json:"rollback_plan"`
	CreatesProductionTask       bool     `json:"creates_production_task"`       // Always false
	MutatesHistoricalAcceptance bool     `json:"mutates_historical_acceptance"` // Always false
	ExpandsTaskAuthorization    bool     `json:"expands_task_authorization"`    // Always false
	RecursiveDispatchAllowed    bool     `json:"recursive_dispatch_allowed"`    // Always false
}
