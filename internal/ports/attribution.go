package ports

// AttributionStatus explicitly separates recorded facts from missing evidence
// and unauthorized/redacted fields.
type AttributionStatus string

const (
	AttributionRecorded        AttributionStatus = "recorded"
	AttributionMissingEvidence AttributionStatus = "missing_evidence"
	AttributionUnauthorized    AttributionStatus = "unauthorized"
)

// AttributionViewerRole summarizes the caller's viewing boundary for redaction.
type AttributionViewerRole string

const (
	AttributionViewerLocalCLI      AttributionViewerRole = "local_cli"
	AttributionViewerOperator      AttributionViewerRole = "operator"
	AttributionViewerHumanReviewer AttributionViewerRole = "human_reviewer"
	AttributionViewerReadOnly      AttributionViewerRole = "read_only_member"
)

// PayerAgreement captures an explicit cost-responsibility record when declared.
type PayerAgreement struct {
	Payer        string `json:"payer"`
	AgreementRef string `json:"agreement_ref,omitempty"`
}

// AttributionSourceRef exposes safe, non-secret provenance references.
type AttributionSourceRef struct {
	System  string `json:"system,omitempty"`
	Project string `json:"project,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Witness string `json:"witness,omitempty"`
}

// AttributionRequestSubmission answers Q1: who requested and who submitted the task.
type AttributionRequestSubmission struct {
	Status               AttributionStatus      `json:"status"`
	RequesterStatus      AttributionStatus      `json:"requester_status"`
	RequesterRef         string                 `json:"requester_ref,omitempty"`
	SubmitterPrincipal   PrincipalID            `json:"submitter_principal,omitempty"`
	SubmissionOriginKind string                 `json:"submission_origin_kind,omitempty"`
	RequestKeyStatus     AttributionStatus      `json:"request_key_status"`
	RequestKey           *RequestKey            `json:"request_key,omitempty"`
	SourceRefs           []AttributionSourceRef `json:"source_refs,omitempty"`
	NonInferenceNote     string                 `json:"non_inference_note"`
}

// AttributionResourceAuthorization answers Q2: who authorized which resources.
type AttributionResourceAuthorization struct {
	Status                AttributionStatus       `json:"status"`
	RepositoryAlias       RepoAlias               `json:"repository_alias,omitempty"`
	NodeID                *NodeID                 `json:"node_id,omitempty"`
	TemplateStatus        AttributionStatus       `json:"template_status"`
	Template              *TaskTemplateProvenance `json:"template,omitempty"`
	SandboxMode           SandboxMode             `json:"sandbox_mode,omitempty"`
	NetworkAccess         *bool                   `json:"network_access,omitempty"`
	CommitOnCompletion    bool                    `json:"commit_on_completion"`
	PushOnCompletion      bool                    `json:"push_on_completion"`
	PrivateResourceStatus AttributionStatus       `json:"private_resource_status"`
	ViewerCanMutate       bool                    `json:"viewer_can_mutate"`
	NonInferenceNote      string                  `json:"non_inference_note"`
}

// AttributionModelAndCompute answers Q3: who supplied model and compute capacity.
type AttributionModelAndCompute struct {
	Status                   AttributionStatus `json:"status"`
	ExecutionAuthority       Authority         `json:"execution_authority,omitempty"`
	NodeID                   *NodeID           `json:"node_id,omitempty"`
	ClusterID                *ClusterID        `json:"cluster_id,omitempty"`
	WorkerProvider           ProviderKind      `json:"worker_provider,omitempty"`
	WorkerModel              string            `json:"worker_model,omitempty"`
	WorkerTransport          WorkerTransport   `json:"worker_transport,omitempty"`
	ReviewerProvider         ProviderKind      `json:"reviewer_provider,omitempty"`
	ReviewerModel            string            `json:"reviewer_model,omitempty"`
	ResourceProviderStatus   AttributionStatus `json:"resource_provider_status"`
	DeclaredResourceProvider string            `json:"declared_resource_provider,omitempty"`
	NonInferenceNote         string            `json:"non_inference_note"`
}

// AttributionRunCost records one task-scoped run's measured usage and optional estimate.
type AttributionRunCost struct {
	RunID           RunID        `json:"run_id"`
	Provider        ProviderKind `json:"provider,omitempty"`
	Model           string       `json:"model,omitempty"`
	TotalTokens     *int64       `json:"total_tokens,omitempty"`
	NativeCost      *float64     `json:"native_cost,omitempty"`
	EstimatedCost   *float64     `json:"estimated_cost,omitempty"`
	Currency        string       `json:"currency,omitempty"`
	EstimateSource  string       `json:"estimate_source,omitempty"`
}

// AttributionCostAttribution answers Q4: who bears cost, separating usage from payer.
type AttributionCostAttribution struct {
	Status            AttributionStatus    `json:"status"`
	UsageStatus       AttributionStatus    `json:"usage_status"`
	PayerStatus       AttributionStatus    `json:"payer_status"`
	Payer             string               `json:"payer"` // "unknown" when payer agreement missing
	PayerAgreementRef string               `json:"payer_agreement_ref,omitempty"`
	PricingVersion    string               `json:"pricing_version,omitempty"`
	PricingSource     string               `json:"pricing_source,omitempty"`
	Runs              []AttributionRunCost `json:"runs,omitempty"`
	NonInferenceNote  string               `json:"non_inference_note"`
}

// AttributionDecisionSummary summarizes one recorded acceptance or human decision receipt.
type AttributionDecisionSummary struct {
	ReceiptID    string      `json:"receipt_id"`
	OccurrenceID string      `json:"occurrence_id,omitempty"`
	Kind         CommandKind `json:"kind,omitempty"`
	State        string      `json:"state,omitempty"`
	Actor        PrincipalID `json:"actor,omitempty"`
	Origin       Origin      `json:"origin,omitempty"`
	ProductID    ProductID   `json:"product_id,omitempty"`
	RunID        *RunID      `json:"run_id,omitempty"`
}

// AttributionProductAndAcceptance answers Q5: where product goes and who accepted it.
type AttributionProductAndAcceptance struct {
	Status                AttributionStatus            `json:"status"`
	ProductStatus         AttributionStatus            `json:"product_status"`
	ProductID             *ProductID                   `json:"product_id,omitempty"`
	BaseCommit            GitOID                       `json:"base_commit,omitempty"`
	ProductCommit         *GitOID                      `json:"product_commit,omitempty"`
	Branch                string                       `json:"branch,omitempty"`
	DeliveryIntentStatus  AttributionStatus            `json:"delivery_intent_status"`
	DeliveryReminders     []RemoteDeliveryReminder     `json:"delivery_reminders,omitempty"`
	ManualAcceptanceState string                       `json:"manual_acceptance_state,omitempty"`
	AcceptanceStatus      AttributionStatus            `json:"acceptance_status"`
	DecisionReceipts      []AttributionDecisionSummary `json:"decision_receipts,omitempty"`
	NonInferenceNote      string                       `json:"non_inference_note"`
}

// TaskAttributionView is the strictly read-only attribution report answering
// request/submission, resource authorization, model/compute, cost, and product
// acceptance provenance without mutating state or leaking private resources.
type TaskAttributionView struct {
	TaskID                TaskID                           `json:"task_id"`
	RunID                 *RunID                           `json:"run_id,omitempty"`
	Generation            *Generation                      `json:"generation,omitempty"`
	ViewerRole            AttributionViewerRole            `json:"viewer_role"`
	RequestSubmission     AttributionRequestSubmission     `json:"request_submission"`
	ResourceAuthorization AttributionResourceAuthorization `json:"resource_authorization"`
	ModelAndCompute       AttributionModelAndCompute       `json:"model_and_compute"`
	CostAttribution       AttributionCostAttribution       `json:"cost_attribution"`
	ProductAndAcceptance  AttributionProductAndAcceptance  `json:"product_and_acceptance"`
}
