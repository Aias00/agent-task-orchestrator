package ports

import (
	"context"
	"encoding/json"
)

type TeamKind string

const (
	TeamSkill    TeamKind = "skill"
	TeamAgent    TeamKind = "agent"
	TeamSquad    TeamKind = "squad"
	TeamWorkflow TeamKind = "workflow"
)

type TeamRef struct {
	Name     string   `json:"name"`
	Revision Revision `json:"revision"`
}

type TeamResource struct {
	Project ProjectID `json:"project_id"`
	Kind    TeamKind  `json:"kind"`
	TeamRef
	Actor PrincipalID     `json:"actor,omitempty"`
	Body  json.RawMessage `json:"body"`
}

type SkillRevision struct {
	Source         string `json:"source"`
	SourceRevision string `json:"source_revision"`
	Text           string `json:"text"`
	Digest         SHA256 `json:"sha256,omitempty"`
}

type TeamAgentConfig struct {
	Provider     ProviderKind     `json:"provider"`
	Model        string           `json:"model,omitempty"`
	Protocol     string           `json:"protocol"`
	Role         ProcessRole      `json:"role"`
	Instructions string           `json:"instructions,omitempty"`
	Repositories []RepoAlias      `json:"repositories"`
	Nodes        []NodeID         `json:"nodes,omitempty"`
	Users        []PrincipalID    `json:"users,omitempty"`
	Managers     []PrincipalID    `json:"managers,omitempty"`
	Skills       []TeamRef        `json:"skills,omitempty"`
	Capabilities []CapabilityName `json:"capabilities,omitempty"`
	Disabled     bool             `json:"disabled,omitempty"`
}

type SquadConfig struct {
	Leader  PrincipalID   `json:"leader"`
	Members []PrincipalID `json:"members"`
}

type IssueWorkflow struct {
	Template TeamRef        `json:"template"`
	Stage    IssueStage     `json:"stage"`
	Assignee PrincipalID    `json:"assignee"`
	Blocked  string         `json:"blocked,omitempty"`
	Repair   *IssueRepair   `json:"repair,omitempty"`
	Evidence *TeamTaskFacts `json:"evidence,omitempty"`
}

// TeamTaskTarget is the collaboration API representation of a native task target.
type TeamTaskTarget struct {
	TaskID      TaskID  `json:"task_id"`
	ChildTaskID *TaskID `json:"child_task_id,omitempty"`
}

type IssueTeamAction struct {
	IssueMutation
	TargetedOnly bool            `json:"-"` // Restrict board requests without changing the replay identity.
	Action       string          `json:"action"`
	Template     *TeamRef        `json:"template,omitempty"`
	To           PrincipalID     `json:"to,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	Target       *TeamTaskTarget `json:"target,omitempty"`
	Product      ProductID       `json:"product_id,omitempty"`
	Repair       *GraphRepair    `json:"repair,omitempty"`
	Impact       SHA256          `json:"impact_sha256,omitempty"`
}

type TeamCandidate struct {
	Node         *NodeID          `json:"node,omitempty"`
	Instance     InstanceID       `json:"-"`
	Capacity     int              `json:"capacity"`
	Reservations int              `json:"reservations"`
	Reason       ErrorCode        `json:"reason,omitempty"`
	Capabilities []CapabilityName `json:"capabilities"`
}

type TeamPreview struct {
	Agent        TeamRef         `json:"agent"`
	Instructions string          `json:"instructions,omitempty"`
	Candidates   []TeamCandidate `json:"candidates"`
}

type BoundTeamAgent struct {
	Agent       TeamRef          `json:"agent"`
	Child       string           `json:"child,omitempty"`
	Reviewer    string           `json:"reviewer,omitempty"`
	Node        *NodeID          `json:"node,omitempty"`
	Instance    InstanceID       `json:"instance_id,omitempty"`
	Role        ProcessRole      `json:"role,omitempty"`
	Provider    ProviderKind     `json:"provider,omitempty"`
	Model       string           `json:"model,omitempty"`
	Deliverable string           `json:"deliverable,omitempty"`
	Required    []CapabilityName `json:"required_capabilities,omitempty"`
	Reason      string           `json:"selection_reason,omitempty"`
}

type TeamPlacement struct {
	Agent       TeamRef          `json:"agent"`
	Child       string           `json:"child,omitempty"`
	Reviewer    string           `json:"reviewer,omitempty"`
	Role        ProcessRole      `json:"role,omitempty"`
	Deliverable string           `json:"deliverable,omitempty"`
	Required    []CapabilityName `json:"required_capabilities,omitempty"`
}

type TeamTaskFacts struct {
	Child         string         `json:"child_key,omitempty"`
	Target        TeamTaskTarget `json:"target"`
	State         string         `json:"state"`
	Product       ProductID      `json:"product_id,omitempty"`
	GraphRevision Revision       `json:"graph_revision"`
	Epoch         Epoch          `json:"epoch"`
	Generation    Generation     `json:"generation"`
	Run           *RunID         `json:"run_id,omitempty"`
	Criteria      []string       `json:"criteria,omitempty"`
	Stopped       bool           `json:"stopped"`
}

type GraphRepair struct {
	Target      TeamTaskTarget     `json:"target"`
	Expected    Revision           `json:"expected_graph_revision"`
	Epoch       Epoch              `json:"expected_epoch"`
	Generation  Generation         `json:"generation"`
	Run         *RunID             `json:"run_id,omitempty"`
	Product     ProductID          `json:"product_id,omitempty"`
	Criterion   string             `json:"criterion,omitempty"`
	Reason      string             `json:"reason"`
	RepairChild string             `json:"repair_child,omitempty"`
	Impact      SHA256             `json:"impact_sha256,omitempty"`
	Review      *AttemptReview     `json:"review,omitempty"`
	Final       *FinalRepairSource `json:"final,omitempty"`
}

type GraphReceipt struct {
	Revision      Revision       `json:"graph_revision"`
	PriorDigest   SHA256         `json:"prior_graph_sha256"`
	Digest        SHA256         `json:"graph_sha256"`
	Child         string         `json:"child"`
	Dependencies  []string       `json:"dependencies"`
	Placement     *NodeID        `json:"node,omitempty"`
	Contract      SHA256         `json:"contract_sha256"`
	Invalidated   []string       `json:"invalidated"`
	Affected      []GraphMember  `json:"affected,omitempty"`
	Impact        SHA256         `json:"impact_sha256"`
	Blocked       []GraphBlocker `json:"blocked,omitempty"`
	Withdrawn     []GraphProduct `json:"withdrawn"`
	Retained      []GraphProduct `json:"retained"`
	RepairTask    *TaskID        `json:"repair_task_id,omitempty"`
	InputID       string         `json:"input_id,omitempty"`
	InputRevision Revision       `json:"input_revision,omitempty"`
}

// GraphMember includes affected runs without a published product.
type GraphMember struct {
	Child      string     `json:"child"`
	Task       TaskID     `json:"task_id"`
	State      string     `json:"state"`
	Generation Generation `json:"generation"`
	Run        *RunID     `json:"run_id,omitempty"`
	Manifest   SHA256     `json:"input_sha256,omitempty"`
	Stored     Revision   `json:"stored_input_revision"`
	Covered    *Revision  `json:"covered_input_revision,omitempty"`
}

type GraphBlocker struct {
	Child string `json:"child"`
	State string `json:"state"`
}

type GraphProduct struct {
	Child      string     `json:"child"`
	Task       TaskID     `json:"task_id"`
	Generation Generation `json:"generation"`
	Run        RunID      `json:"run_id"`
	Product    ProductID  `json:"product_id"`
	Commit     GitOID     `json:"commit"`
	Input      SHA256     `json:"input_sha256"`
	Approved   bool       `json:"approved,omitempty"`
}

// GraphSuccessor is a contract overlay on a frozen parent template. Private
// source material and operator credentials stay in the authority ledger.
type GraphSuccessor struct {
	Format                                                        int
	Prior                                                         BudgetHead
	Digest                                                        SHA256
	Intent, Arguments, Parent, Prefix, Source, Policy, Difference SHA256
	Template, Replacement                                         SHA256
	Agent                                                         JSONDocument
	Reviewer                                                      JSONDocument `json:"reviewer,omitempty"`
	Head                                                          BudgetHead
	Group                                                         SHA256
	Version                                                       int64
}

type GraphRevision struct {
	Successor *GraphSuccessor `json:"successor,omitempty"`
	Actor     PrincipalID     `json:"actor"`
	Key       RequestKey      `json:"request_id"`
	Request   GraphRepair     `json:"request"`
	Receipt   GraphReceipt    `json:"receipt"`
}

type IssueRepair struct {
	StoredInput    Revision          `json:"stored_input_revision,omitempty"`
	Standalone     bool              `json:"standalone,omitempty"`
	Resume         *TeamRepairResume `json:"resume,omitempty"`
	Actor          PrincipalID       `json:"actor"`
	Key            RequestKey        `json:"request_id"`
	Request        GraphRepair       `json:"request"`
	Preview        GraphReceipt      `json:"preview"`
	Receipt        *GraphReceipt     `json:"receipt,omitempty"`
	ApplyKey       RequestKey        `json:"apply_key,omitempty"`
	Approver       PrincipalID       `json:"approver,omitempty"`
	ApprovalOrigin Origin            `json:"approval_origin,omitempty"`
	Cancelled      bool              `json:"cancelled,omitempty"`
	Failure        ErrorCode         `json:"failure,omitempty"`
	ApplyExpected  Revision          `json:"apply_expected_revision,omitempty"`
	ApplyReason    string            `json:"apply_reason,omitempty"`
}

// Targeted identifies a final failure preview for an existing graph member.
func (r *IssueRepair) Targeted() bool {
	return r != nil && !r.Standalone && r.Request.Final != nil && r.Request.Target.ChildTaskID != nil &&
		r.Request.RepairChild == "" && r.Request.Review == nil && len(r.Preview.Affected) > 0
}

func (r *IssueRepair) Pending() bool {
	return r != nil && !r.Cancelled && r.Receipt == nil && r.Resume == nil
}

func (r *IssueRepair) AwaitingReceipt() bool {
	return r.Pending() && r.ApplyKey != ""
}

type TeamRepairResume struct {
	InputRevision Revision   `json:"input_revision"`
	Run           *RunID     `json:"run_id,omitempty"`
	Command       *CommandID `json:"command_id,omitempty"`
}

type StandaloneTeamRepair interface {
	ResumeTeamRepair(context.Context, Caller, RequestKey, GraphRepair) (TeamRepairResume, error)
}

type StandaloneTeamRepairLookup interface {
	LookupTeamRepair(context.Context, Caller, RequestKey, GraphRepair) (TeamRepairResume, bool, error)
}

type TeamTaskAuthority interface {
	TeamFacts(context.Context, Caller, TeamTaskTarget) (TeamTaskFacts, error)
	GraphRepair(context.Context, Caller, RequestKey, GraphRepair, bool) (GraphReceipt, error)
	GraphReceipt(context.Context, Caller, TeamTaskTarget, PrincipalID, RequestKey) (*GraphReceipt, error)
}
