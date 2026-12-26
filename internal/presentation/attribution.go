package presentation

import (
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// AttributionViewer defines the caller's viewing boundary so read-only members
// never see another principal's private resources, accounts, secrets, or keys.
type AttributionViewer struct {
	Caller      ports.Caller
	ReadOnly    bool
	HasControl  bool
	HasHuman    bool
	HasMaintain bool
	IsTaskOwner bool
}

// AttributionInput bundles already-authorized read-only records for one task.
type AttributionInput struct {
	Row                      ports.TaskRecord
	Run                      *ports.RunRecord
	Inputs                   []ports.InputRecord
	Usage                    []ports.RunUsage
	Pricing                  ports.InsightPricing
	RemoteDeliveries         []ports.RemoteDeliveryReceipt
	Template                 *ports.TaskTemplateProvenance
	DeclaredResourceProvider string
	PayerAgreement           *ports.PayerAgreement
	RequestKey               *ports.RequestKey
	Submitter                *ports.PrincipalID
	Viewer                   AttributionViewer
}

// EstimateRunCost computes an optional cost estimate from measured token counts
// and configured InsightPricing without mutating or inventing missing usage.
func EstimateRunCost(run ports.RunUsage, pricing ports.InsightPricing) (cost *float64, currency string, source string) {
	if run.NativeCost != nil {
		v := *run.NativeCost
		return &v, run.Currency, "provider_native"
	}
	if run.Input == nil && run.Output == nil {
		return nil, "", ""
	}
	for _, rate := range pricing.Rates {
		if rate.Provider != run.Provider || rate.Model != run.Model {
			continue
		}
		var total float64
		matched := false
		if run.Input != nil && rate.Input != nil {
			total += float64(*run.Input) / 1_000_000.0 * (*rate.Input)
			matched = true
		}
		if run.Output != nil && rate.Output != nil {
			total += float64(*run.Output) / 1_000_000.0 * (*rate.Output)
			matched = true
		}
		if matched {
			return &total, rate.Currency, "pricing_table"
		}
	}
	return nil, "", ""
}

// BuildTaskAttribution builds a strictly read-only attribution report answering
// the five provenance questions while distinguishing recorded, missing_evidence,
// and unauthorized fields and preserving existing acceptance/delivery conclusions.
func BuildTaskAttribution(in AttributionInput) ports.TaskAttributionView {
	row := in.Row
	viewer := in.Viewer
	canSeePrivate := !viewer.ReadOnly && (viewer.IsTaskOwner || viewer.HasMaintain || viewer.Caller.Origin == ports.OriginCLI)

	viewerRole := ports.AttributionViewerReadOnly
	switch {
	case viewer.Caller.Origin == ports.OriginCLI && !viewer.ReadOnly:
		viewerRole = ports.AttributionViewerLocalCLI
	case viewer.HasControl || viewer.HasMaintain:
		viewerRole = ports.AttributionViewerOperator
	case viewer.HasHuman:
		viewerRole = ports.AttributionViewerHumanReviewer
	}

	view := ports.TaskAttributionView{
		TaskID:     row.Summary.Task.ID,
		Generation: row.Summary.Task.Generation,
		ViewerRole: viewerRole,
	}
	if in.Run != nil {
		rid := in.Run.Binding.RunID
		view.RunID = &rid
	}

	// Q1: Request & submission attribution.
	submitter := row.Summary.Task.Owner
	if in.Submitter != nil && *in.Submitter != "" {
		submitter = *in.Submitter
	}
	var sourceRefs []ports.AttributionSourceRef
	requesterRef := ""
	for _, inp := range in.Inputs {
		if inp.SourceRef != nil {
			sr := ports.AttributionSourceRef{
				System:  inp.SourceRef.System,
				Project: inp.SourceRef.Project,
				Scope:   inp.SourceRef.Scope,
				Witness: inp.SourceRef.Witness,
			}
			sourceRefs = append(sourceRefs, sr)
			if requesterRef == "" && inp.SourceRef.Witness != "" {
				requesterRef = inp.SourceRef.System + ":" + inp.SourceRef.Witness
			}
		}
		if requesterRef == "" && inp.Actor != "" && inp.Actor != submitter {
			requesterRef = string(inp.Actor)
		}
	}
	reqStatus := ports.AttributionMissingEvidence
	if requesterRef != "" {
		reqStatus = ports.AttributionRecorded
	}
	reqKeyStatus := ports.AttributionMissingEvidence
	var reqKey *ports.RequestKey
	if in.RequestKey != nil && *in.RequestKey != "" {
		if canSeePrivate {
			k := *in.RequestKey
			reqKey = &k
			reqKeyStatus = ports.AttributionRecorded
		} else {
			reqKeyStatus = ports.AttributionUnauthorized
		}
	}
	q1Status := ports.AttributionMissingEvidence
	if submitter != "" || row.Origin.Kind != "" || requesterRef != "" {
		q1Status = ports.AttributionRecorded
	}
	view.RequestSubmission = ports.AttributionRequestSubmission{
		Status:               q1Status,
		RequesterStatus:      reqStatus,
		RequesterRef:         requesterRef,
		SubmitterPrincipal:   submitter,
		SubmissionOriginKind: row.Origin.Kind, // Never leaks private row.Origin.SessionID.
		RequestKeyStatus:     reqKeyStatus,
		RequestKey:           reqKey,
		SourceRefs:           sourceRefs,
		NonInferenceNote:     "A chat or external requester does not inherit the submitting service principal's ATO permissions.",
	}

	// Q2: Resource authorization attribution (never leaks Repository.Root/Key or other principals' private resources).
	var nodeID *ports.NodeID
	var clusterID *ports.ClusterID
	if row.Summary.Task.Node != nil {
		n := row.Summary.Task.Node.Node
		c := row.Summary.Task.Node.Cluster
		nodeID = &n
		clusterID = &c
	}
	templateStatus := ports.AttributionMissingEvidence
	if in.Template != nil && in.Template.TemplateID != "" {
		templateStatus = ports.AttributionRecorded
	}
	privateResStatus := ports.AttributionUnauthorized
	if canSeePrivate {
		privateResStatus = ports.AttributionRecorded
	}
	q2Status := ports.AttributionMissingEvidence
	if row.Summary.Task.Repository.Alias != "" || nodeID != nil || row.Spec.Contract.Sandbox.Mode != "" {
		q2Status = ports.AttributionRecorded
	}
	view.ResourceAuthorization = ports.AttributionResourceAuthorization{
		Status:                q2Status,
		RepositoryAlias:       row.Summary.Task.Repository.Alias,
		NodeID:                nodeID,
		TemplateStatus:        templateStatus,
		Template:              in.Template,
		SandboxMode:           row.Spec.Contract.Sandbox.Mode,
		NetworkAccess:         row.Spec.Contract.Sandbox.NetworkAccess,
		CommitOnCompletion:    row.Spec.Contract.CommitOnCompletion,
		PushOnCompletion:      row.Spec.Contract.PushOnCompletion,
		PrivateResourceStatus: privateResStatus,
		ViewerCanMutate:       !viewer.ReadOnly && (viewer.HasControl || viewer.HasHuman || viewer.HasMaintain),
		NonInferenceNote:      "Task read visibility never grants access to another principal's personal tools, accounts, or host credentials.",
	}

	// Q3: Model & compute provider attribution.
	workerModel := ""
	if row.Spec.Contract.Agent.Model != nil {
		workerModel = *row.Spec.Contract.Agent.Model
	} else if row.Spec.Contract.LegacyModel != nil {
		workerModel = *row.Spec.Contract.LegacyModel
	}
	var revProvider ports.ProviderKind
	revModel := ""
	if row.Spec.Reviewer != nil {
		revProvider = row.Spec.Reviewer.Agent.Kind
		if row.Spec.Reviewer.Agent.Model != nil {
			revModel = *row.Spec.Reviewer.Agent.Model
		}
	}
	resProvStatus := ports.AttributionMissingEvidence
	declaredProv := strings.TrimSpace(in.DeclaredResourceProvider)
	if declaredProv != "" {
		resProvStatus = ports.AttributionRecorded
	}
	q3Status := ports.AttributionMissingEvidence
	if row.Spec.Contract.Agent.Kind != "" || nodeID != nil {
		q3Status = ports.AttributionRecorded
	}
	view.ModelAndCompute = ports.AttributionModelAndCompute{
		Status:                   q3Status,
		ExecutionAuthority:       viewer.Caller.Authority,
		NodeID:                   nodeID,
		ClusterID:                clusterID,
		WorkerProvider:           row.Spec.Contract.Agent.Kind,
		WorkerModel:              workerModel,
		WorkerTransport:          row.Spec.Contract.Agent.Transport,
		ReviewerProvider:         revProvider,
		ReviewerModel:            revModel,
		ResourceProviderStatus:   resProvStatus,
		DeclaredResourceProvider: declaredProv,
		NonInferenceNote:         "The execution node owner is not automatically the model subscription owner or billing account holder.",
	}

	// Q4: Cost attribution — task-scoped usage stays visible even when payer agreement is absent.
	var runCosts []ports.AttributionRunCost
	for _, u := range in.Usage {
		est, curr, src := EstimateRunCost(u, in.Pricing)
		rc := ports.AttributionRunCost{
			RunID:          u.Run,
			Provider:       u.Provider,
			Model:          u.Model,
			TotalTokens:    u.Total,
			NativeCost:     u.NativeCost,
			EstimatedCost:  est,
			Currency:       curr,
			EstimateSource: src,
		}
		if rc.Currency == "" {
			rc.Currency = u.Currency
		}
		runCosts = append(runCosts, rc)
	}
	usageStatus := ports.AttributionMissingEvidence
	if len(runCosts) > 0 {
		usageStatus = ports.AttributionRecorded
	}
	payerStatus := ports.AttributionMissingEvidence
	payer := "unknown"
	payerRef := ""
	if in.PayerAgreement != nil && strings.TrimSpace(in.PayerAgreement.Payer) != "" {
		payerStatus = ports.AttributionRecorded
		payer = strings.TrimSpace(in.PayerAgreement.Payer)
		payerRef = strings.TrimSpace(in.PayerAgreement.AgreementRef)
	}
	pricingSource := ""
	if in.Pricing.Version != "" {
		pricingSource = "configured_pricing"
	}
	q4Status := ports.AttributionMissingEvidence
	if usageStatus == ports.AttributionRecorded || payerStatus == ports.AttributionRecorded {
		q4Status = ports.AttributionRecorded
	}
	view.CostAttribution = ports.AttributionCostAttribution{
		Status:            q4Status,
		UsageStatus:       usageStatus,
		PayerStatus:       payerStatus,
		Payer:             payer,
		PayerAgreementRef: payerRef,
		PricingVersion:    in.Pricing.Version,
		PricingSource:     pricingSource,
		Runs:              runCosts,
		NonInferenceNote:  "Estimated cost from token usage does not constitute an actual vendor invoice or establish the legal payer.",
	}

	// Q5: Product delivery & acceptance attribution (zero network calls; preserves existing conclusions).
	prodStatus := ports.AttributionMissingEvidence
	var prodID *ports.ProductID
	var prodCommit *ports.GitOID
	branch := ""
	if row.Product != nil {
		prodStatus = ports.AttributionRecorded
		pid := row.Product.ID
		prodID = &pid
		if row.Product.Commit != nil {
			c := *row.Product.Commit
			prodCommit = &c
		}
		branch = row.Product.Branch
	}
	manualState := ManualAcceptanceState(row)
	deliveryStatus := ports.AttributionMissingEvidence
	var reminders []ports.RemoteDeliveryReminder
	if len(in.RemoteDeliveries) > 0 {
		deliveryStatus = ports.AttributionRecorded
		reminders = BuildDeliveryReminders(in.RemoteDeliveries, string(row.Summary.State), manualState)
	}
	accStatus := ports.AttributionMissingEvidence
	var decisions []ports.AttributionDecisionSummary
	if row.Acceptance != nil && len(row.Acceptance.Detail) > 0 {
		var accDetail struct {
			ReceiptID string                 `json:"receipt_id"`
			ProductID ports.ProductID        `json:"product_id"`
			Decision  *ports.DecisionReceipt `json:"decision"`
		}
		if json.Unmarshal(row.Acceptance.Detail, &accDetail) == nil && accDetail.Decision != nil {
			d := accDetail.Decision
			accStatus = ports.AttributionRecorded
			decisions = append(decisions, ports.AttributionDecisionSummary{
				ReceiptID:    d.ID,
				OccurrenceID: d.Occurrence.ID,
				Kind:         d.Occurrence.Kind,
				State:        d.State,
				Actor:        d.Actor,
				Origin:       d.Origin,
				ProductID:    d.Occurrence.ProductID,
				RunID:        d.Occurrence.RunID,
			})
		}
	}
	q5Status := ports.AttributionMissingEvidence
	if prodStatus == ports.AttributionRecorded || deliveryStatus == ports.AttributionRecorded || accStatus == ports.AttributionRecorded {
		q5Status = ports.AttributionRecorded
	}
	view.ProductAndAcceptance = ports.AttributionProductAndAcceptance{
		Status:                q5Status,
		ProductStatus:         prodStatus,
		ProductID:             prodID,
		BaseCommit:            row.Spec.Base,
		ProductCommit:         prodCommit,
		Branch:                branch,
		DeliveryIntentStatus:  deliveryStatus,
		DeliveryReminders:     reminders,
		ManualAcceptanceState: manualState,
		AcceptanceStatus:      accStatus,
		DecisionReceipts:      decisions,
		NonInferenceNote:      "Target repository, acceptance signer, and legal rights holder are tracked separately and are not assumed identical.",
	}

	return view
}
