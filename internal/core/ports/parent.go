package ports

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"time"
)

type ChildDefinition struct {
	Name         string
	DependsOn    []string
	Execution    *NodeID
	Spec         FrozenSpec
	Deliverables []string
	Consumes     []DeliverableConsumption
}

type DeliverableConsumption struct {
	ChildKey    string `json:"child_key"`
	Deliverable string `json:"deliverable"`
}

const (
	ParentParallelLimit = 16
	ParentParallelAuto  = "auto"
)

type ParentDefinition struct {
	Spec             FrozenSpec
	Children         []ChildDefinition
	MaxParallel      int  // Protocol ceiling when AutoParallel is set.
	AutoParallel     bool `json:"-"`
	Integration      *NodeID
	FinalExecution   *NodeID
	NodeRepositories map[NodeID]Repository
	Document         JSONDocument
	Digest           SHA256
}

type parentFields ParentDefinition

// The typed cluster snapshot uses the same discriminator as the frozen
// document so an integer-only peer rejects automatic scheduling.
type parentWire struct {
	parentFields
	MaxParallel json.RawMessage
}

const parentAutoJSON = `"` + ParentParallelAuto + `"`

func (d ParentDefinition) MarshalJSON() ([]byte, error) {
	if !d.AutoParallel {
		return json.Marshal(parentFields(d))
	}
	return json.Marshal(parentWire{parentFields(d), json.RawMessage(parentAutoJSON)})
}

var errParentParallelism = errors.New("invalid parent parallelism")

func readParallelism(raw json.RawMessage) (int, bool, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var mode string
		if json.Unmarshal(raw, &mode) == nil && mode == ParentParallelAuto {
			return ParentParallelLimit, true, nil
		}
	} else {
		var limit int
		if json.Unmarshal(raw, &limit) == nil && limit >= 1 && limit <= ParentParallelLimit {
			return limit, false, nil
		}
	}
	return 0, false, errParentParallelism
}

// FrozenParentParallelism reads the exact, unique top-level discriminator
// before a snapshot or storage projection can overwrite it by field folding.
func FrozenParentParallelism(doc JSONDocument) (int, bool, error) {
	var fields map[string]json.RawMessage
	if err := jsonv2.Unmarshal(doc, &fields); err != nil {
		return 0, false, err
	}
	for name := range fields {
		if name != "max_parallel" && strings.EqualFold(name, "max_parallel") {
			return 0, false, errParentParallelism
		}
	}
	return readParallelism(fields["max_parallel"])
}

func (d *ParentDefinition) UnmarshalJSON(data []byte) error {
	var wire parentWire
	if err := jsonv2.Unmarshal(data, &wire, json.FormatDurationAsNano(true)); err != nil {
		return err
	}
	out := ParentDefinition(wire.parentFields)
	frozen := out.Digest != "" || (len(out.Document) != 0 && string(out.Document) != "null")
	// A zero-value definition also appears in replies without a frozen plan.
	if !frozen && (len(wire.MaxParallel) == 0 || string(wire.MaxParallel) == "0") {
		*d = out
		return nil
	}
	limit, auto, err := readParallelism(wire.MaxParallel)
	if err != nil {
		return err
	}
	if frozen {
		max, automatic, err := FrozenParentParallelism(out.Document)
		if err != nil || limit != max || auto != automatic {
			return errParentParallelism
		}
	}
	out.MaxParallel, out.AutoParallel = limit, auto
	*d = out
	return nil
}

// NotificationRepository resolves policy against the frozen placement. The
// public cluster binding contains only the alias and must stay redacted.
func (d ParentDefinition) NotificationRepository(member string) Repository {
	node := d.Placement(member, false)
	if member == "" && d.Integration != nil {
		node = *d.Integration
	}
	if repo, ok := d.NodeRepositories[node]; ok {
		return repo
	}
	return d.Spec.Repo
}

// Placement returns the node assigned to the requested child or final stage.
func (d ParentDefinition) Placement(name string, integration bool) NodeID {
	var node *NodeID
	if name == "__final__" {
		node = d.FinalExecution
		if integration {
			node = d.Integration
		}
	} else {
		for _, child := range d.Children {
			if child.Name == name {
				node = child.Execution
				break
			}
		}
	}
	if node != nil {
		return *node
	}
	return ""
}

type DependencyProduct struct {
	ChildName  string
	TaskID     TaskID
	RunID      RunID
	Generation Generation
	ProductID  ProductID
	Commit     GitOID
	Tree       GitOID
	Bundle     *BundleManifest
}

type IntegrationManifest struct {
	Base         GitOID
	InputTree    *GitOID
	Dependencies []DependencyProduct
	Resolution   *GitOID
	Integrated   *BundleManifest
	Document     JSONDocument
	Digest       SHA256
}

type ConflictRepairEvidence struct {
	State   string    `json:"state"`
	Reason  ErrorCode `json:"reason,omitempty"`
	Program string    `json:"program,omitempty"`
	Commit  GitOID    `json:"commit,omitempty"`
	Checks  SHA256    `json:"checks_sha256,omitempty"`
}

type ChildSnapshot struct {
	Task           TaskBinding
	Generation     Generation
	State          string
	RunID          *RunID
	Manifest       *IntegrationManifest
	Artifact       *DependencyProduct
	Approval       *AcceptanceBinding
	Input          InputProgress
	Observation    *StatusView
	ConflictRepair *ConflictRepairEvidence
	Document       JSONDocument
}

type ParentSnapshot struct {
	// RequirementChecks is populated only for an overview read, indexed by
	// the verified host receipt. It is never part of a persisted checkpoint.
	RequirementChecks map[string]RequirementVerification `json:"-"`
	// Mirror marks a worker's retained controller snapshot, including its members.
	Mirror     bool                          `json:"-"`
	Graph      []GraphRevision               `json:"-"`
	Activity   *ParentActivitySummary        `json:"-"`
	CreatedAt  *time.Time                    `json:"-"`
	TaskTimes  map[TaskID]TaskLifecycleTimes `json:"-"`
	Task       TaskBinding
	Definition ParentDefinition
	Children   []ChildSnapshot
	Final      ChildSnapshot
	Stop       bool
	StopAt     *time.Time `json:"-"`
	Status     TaskState
	Epoch      Epoch
	Updated    time.Time
	Document   JSONDocument
}

// LifecycleUpdatedAt uses the historical workflow row time until a lifecycle
// timestamp is tracked separately from observation writes.
func (p ParentSnapshot) LifecycleUpdatedAt() *time.Time {
	times, tracked := p.TaskTimes[p.Task.ID]
	if !tracked && p.Updated.After(time.Unix(0, 0)) {
		times.UpdatedAt = &p.Updated
	}
	if p.StopAt != nil && (times.UpdatedAt == nil || p.StopAt.After(*times.UpdatedAt)) {
		return p.StopAt
	}
	return times.UpdatedAt
}

// RequirementProduct is a read-only checkout witness returned by the owning host.
type RequirementProduct struct {
	ID            ProductID
	Base          GitOID
	Head          GitOID
	SpecSHA       SHA256
	InputRevision Revision
	InputSHA256   *SHA256 `json:",omitempty"`
	HeadTree      GitOID  // Present when the visible product matched the HEAD tree.
	FailedRecheck bool
}

// FinalReviewRejection locates the review for the witnessed final product.
type FinalReviewRejection struct {
	ProductID ProductID
	ReviewID  int64
	GroupID   int64
}

type RequirementEvidence struct {
	TaskID      TaskID      `json:"task_id"`
	ChildKey    string      `json:"child_key,omitempty"`
	CriterionID string      `json:"criterion_id"`
	Status      string      `json:"status"`
	Source      ProofSource `json:"source,omitempty"`
	ReceiptID   string      `json:"receipt_id,omitempty"`
	RunID       *RunID      `json:"run_id,omitempty"`
	Generation  *Generation `json:"generation,omitempty"`
}

type RequirementVerification struct {
	TaskID             TaskID
	CriterionID        string
	ProductID          ProductID
	Base               GitOID
	Attempt            Attempt
	Event              EventID
	InputRevision      Revision
	InputSHA256        SHA256
	ProductInputSHA256 *SHA256
	Selected           *Revision
	Prepared           *Revision
}

type RequirementCoverage struct {
	ID            string                `json:"id"`
	Description   string                `json:"description"`
	Kind          CriterionKind         `json:"kind"`
	Status        string                `json:"status"`
	Contributions []RequirementEvidence `json:"contributions"`
	FinalEvidence *RequirementEvidence  `json:"final_evidence,omitempty"`
}

type ParentReceipt struct {
	ParentID          TaskID
	ChildID           *TaskID
	Cursor            int64
	ID                string
	Kind              string
	At                time.Time
	Generation        Generation
	RunID             *RunID
	CurrentGeneration bool
	CurrentRun        bool
	Acknowledged      bool
	Detail            JSONDocument
}

type ReceiptsView struct {
	ParentID           TaskID
	Consumer           string
	AcknowledgedCursor int64
	Receipts           []ParentReceipt
	Detail             *ParentReceiptDetail `json:",omitempty"`
	NextCursor         int64
	HasMore            bool
}

type ParentReceiptDetail struct {
	ID                  string           `json:"receipt_id"`
	Cursor              int64            `json:"cursor"`
	Kind                string           `json:"kind,omitempty"`
	At                  *int64           `json:"at"`
	ChildID             *TaskID          `json:"child_task_id"`
	ChildKey            string           `json:"child_key,omitempty"`
	Role                string           `json:"role,omitempty"`
	Generation          *Generation      `json:"generation"`
	RunID               *RunID           `json:"run_id"`
	RunOutcome          *string          `json:"run_outcome"`
	RunError            *ErrorCode       `json:"run_error"`
	ProductID           *ProductID       `json:"product_id"`
	InputRevision       *Revision        `json:"input_revision"`
	InputMaterialSHA256 *SHA256          `json:"input_material_sha256"`
	InputSHA256         *SHA256          `json:"input_sha256"`
	Reason              *ErrorCode       `json:"reason"`
	CurrentGeneration   bool             `json:"current_generation"`
	CurrentRun          bool             `json:"current_run"`
	Acknowledged        bool             `json:"acknowledged"`
	Evidence            *ReceiptEvidence `json:"evidence"`
}

type ReceiptEvidence struct {
	Operation Operation             `json:"operation"`
	Execution *ReceiptEvidenceQuery `json:"execution,omitempty"`
	History   *ReceiptEvidenceQuery `json:"history,omitempty"`
}

// ReceiptEvidenceQuery contains arguments for the existing evidence operation.
type ReceiptEvidenceQuery struct {
	TaskID  TaskID          `json:"task_id"`
	Section EvidenceSection `json:"section"`
	RunID   *RunID          `json:"run_id,omitempty"`
	Cursor  *int            `json:"cursor,omitempty"`
	Limit   int             `json:"limit,omitempty"`
}

type ReceiptsRequest struct {
	ParentID  TaskID
	Consumer  string
	ReceiptID string
	Page      InputPage
}

type ReceiptAckRequest struct {
	ParentID      TaskID
	Key           RequestKey
	Consumer      string
	Cursor        int64
	ReceiptID     string
	FollowThrough *FollowThroughReceipt
}

type ConsumerPosition struct {
	ParentID      TaskID
	Principal     PrincipalID
	Consumer      string
	Cursor        int64
	ReceiptID     *string
	FollowThrough *NoticeFollowThrough `json:"follow_through,omitempty"`
}

type ParentAdmission struct {
	Definition ParentDefinition
	Request    RequestIntent
	Origin     SubmissionOrigin
}

type ParentTransition struct {
	Command     CommandID
	GraphChange bool
	Before      ParentSnapshot
	After       ParentSnapshot
	Lease       *TaskLease
}

type ParentAuthority interface {
	FindParentRequest(context.Context, RequestIntent) (*ParentSnapshot, error)
	CreateParent(context.Context, ParentAdmission) (ParentSnapshot, error)
	Parent(context.Context, TaskID) (ParentSnapshot, error)
	ResolveMember(context.Context, TaskID) (*TaskBinding, error)
	ActiveParents(context.Context, *TaskID, int) ([]TaskID, error)
	SaveTransition(context.Context, ParentTransition) error
	RequestParentStop(context.Context, TaskID, Epoch) error
	AppendParentInput(context.Context, TaskBinding, RequestIntent, InputAddRequest) (InputRecord, error)
	ReadParentInputs(context.Context, TaskBinding) ([]InputRecord, error)
	ReadReceipts(context.Context, PrincipalID, ReceiptsRequest) (ReceiptsView, error)
	AcknowledgeReceipt(context.Context, PrincipalID, ReceiptAckRequest) (ConsumerPosition, error)
}

type ChildExecution struct {
	Parent    TaskID
	Authority *ParentSnapshot
	Child     ChildSnapshot
	Manifest  IntegrationManifest
	Frozen    FrozenSpec
	Control   ParentFence
	Inputs    []InputRecord
}

type ChildReport struct {
	HostCheck   *HostCheckGuidance `json:",omitempty"`
	State       string
	Run         *RunRecord
	Product     *Product
	Inputs      InputProgress
	Explanation Explanation
	Document    JSONDocument
}

type ChildBackend interface {
	PrepareChild(context.Context, ChildExecution) (IntegrationManifest, error)
	LaunchChild(context.Context, ChildExecution, RunKind) (RunID, error)
	QueryChild(context.Context, ChildExecution) (ChildReport, error)
	StopChild(context.Context, ChildExecution) error
	SyncChildInputs(context.Context, ChildExecution) error
	ExportChild(context.Context, ChildExecution) (DependencyProduct, error)
}

type ParentIntegration interface {
	Integrate(context.Context, ChildExecution) (IntegrationManifest, error)
	ResolveIntegration(context.Context, ChildExecution, GitOID) (IntegrationManifest, error)
}
