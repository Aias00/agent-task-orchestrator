package task

import (
	"cmp"
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// SourceVersion is the authoritative read set, including facts omitted from
// the public diagnosis. Empty sets have digests too. Zero is not "unknown".
type SourceVersion struct {
	Revision                                                      ports.Revision
	LastEvent                                                     ports.EventID
	Run, Stage, Decisions, Checks, Reviews, History, Budget, Idle ports.SHA256
	GraphRevision                                                 ports.Revision
	ControlEpoch                                                  ports.Epoch
	Graph, Dependencies, Placement                                ports.SHA256
	JournalCursor                                                 int64
}

type SourceRef struct {
	Source      ports.ExecutionLocation
	Run         ports.RunID
	Attempt     ports.Attempt
	Event       ports.EventID
	Kind, Field string
	Content     ports.SHA256
	Redaction   int
}

type TakeoverProduct struct {
	SnapshotOnly bool
	ID           ports.ProductID
	Producer     ports.RunID
	Attempt      ports.Attempt
	Dispatch     ports.EventID
	Commit, Tree ports.GitOID
	Manifest     ports.SHA256
}

type TakeoverEvidence struct {
	Location                                    ports.ExecutionLocation
	Binding                                     StallBinding
	Version                                     SourceVersion
	State                                       ports.TaskState
	Product                                     *TakeoverProduct
	ProductStatus, AbsenceReason                string
	NoDispatchProof, AbsenceProof               ports.EventID
	Spec, Reviewer, Identity, Policy, Materials ports.SHA256
	Participants                                ports.SHA256
	References                                  []SourceRef
	Missing                                     []StallGap
}

type HandoffSelection struct {
	Ref                    SourceRef
	Projection, Permission ports.SHA256
	Recipient, Role        string
	ApprovedBy             ports.PrincipalID
}

type TakeoverSource struct {
	Version                                     int
	Evidence                                    TakeoverEvidence
	DiagnosisDigest, BriefDigest, HandoffDigest ports.SHA256
	Handoff                                     []HandoffSelection
}

type TakeoverSeal struct {
	Document ports.JSONDocument
	Digest   ports.SHA256
}

func validSourceEvidence(e TakeoverEvidence) bool {
	b, v, k := e.Binding, e.Version, e.Location.Key
	if !ValidExecutionLocation(e.Location) || b.ParentGraph || b.Undispatched || b.Run == "" || b.PlannedRun != "" ||
		b.Revision == nil || *b.Revision != v.Revision || v.Revision < 0 || v.LastEvent < 1 || b.InputRevision == nil ||
		*b.InputRevision < 0 || !contract.ValidOID(b.Base) || !contract.ValidSHA(b.InputDigest) ||
		(e.State != "blocked" && e.State != "stopped") {
		return false
	}
	required := []ports.SHA256{v.Run, v.Stage, v.Decisions, v.Checks, v.Reviews, v.History, v.Budget, v.Idle, e.Spec, e.Identity, e.Policy, e.Materials, e.Participants}
	if e.Reviewer != "" {
		required = append(required, e.Reviewer)
	}
	if k.Parent != "" {
		if b.Task != k.Parent || b.Child != k.Task || b.Generation == nil || *b.Generation != k.Generation ||
			!contract.ValidSHA(b.GraphRevision) || v.GraphRevision < 0 || v.ControlEpoch < 0 {
			return false
		}
		required = append(required, v.Graph, v.Dependencies)
	} else if b.Task != k.Task || b.Child != "" || b.Generation != nil {
		return false
	}
	if e.Location.Site.Authority == ports.ClusterAuthority {
		if v.JournalCursor < 1 {
			return false
		}
		required = append(required, v.Placement)
	}
	for _, digest := range required {
		if !contract.ValidSHA(digest) {
			return false
		}
	}
	if b.Dispatch == 0 {
		if e.NoDispatchProof <= 0 || e.NoDispatchProof > v.LastEvent {
			return false
		}
	} else if b.Attempt < 1 || b.Dispatch < 0 || b.Dispatch > v.LastEvent || e.NoDispatchProof != 0 {
		return false
	}
	p := e.Product
	if p == nil {
		return e.ProductStatus == "absent" && b.Product == "" && e.AbsenceReason != "" && e.AbsenceProof > 0 && e.AbsenceProof <= v.LastEvent
	}
	return e.ProductStatus == "present" && contract.ValidProduct(p.ID) && p.ID == b.Product && e.AbsenceReason == "" && e.AbsenceProof == 0 &&
		p.Producer != "" && p.Dispatch > 0 && p.Dispatch <= v.LastEvent && p.Attempt > 0 && contract.ValidSHA(p.Manifest) &&
		(p.Producer != b.Run || p.Dispatch == b.Dispatch && p.Attempt == b.Attempt) &&
		(p.Commit == "" || contract.ValidOID(p.Commit)) && (p.Tree == "" || contract.ValidOID(p.Tree))
}

func refID(r SourceRef) string {
	doc, _ := json.Marshal([]any{r.Source, r.Run, r.Attempt, r.Event, r.Kind, r.Field})
	return string(doc)
}

// BindSource accepts only authority facts and the authorized public projection
// of the same current read. The transport supplies expected digests and IDs only.
func BindSource(facts StallFacts, e TakeoverEvidence, projection ports.EvidenceView, selected []HandoffSelection) (TakeoverSeal, error) {
	var out TakeoverSeal
	if facts.Historical || facts.StopRequested || facts.Uncertainty != "" || facts.Question != nil && !facts.Question.Closed ||
		!validSourceEvidence(e) || !reflect.DeepEqual(facts.Binding, e.Binding) || facts.State != e.State ||
		projection.Section != ports.EvidenceStallDiagnosis || projection.Target.ID != e.Location.Key.Task ||
		!ports.Equal(projection.Target.Generation, e.Binding.Generation) {
		return out, invalidSuccessor()
	}
	e.Missing = slices.Clone(facts.Missing)
	for _, gap := range e.Missing {
		if gap.Critical {
			return out, invalidSuccessor()
		}
	}
	e.References = slices.Clone(e.References)
	slices.SortFunc(e.References, func(a, b SourceRef) int { return cmp.Compare(refID(a), refID(b)) })
	refs := make(map[string]SourceRef)
	for _, ref := range e.References {
		id := refID(ref)
		if !ValidExecutionLocation(ref.Source) || ref.Run == "" || ref.Event < 1 || ref.Kind == "" || ref.Field == "" ||
			ref.Attempt < 0 || !contract.ValidSHA(ref.Content) || ref.Redaction < 1 || refs[id].Kind != "" ||
			ref.Source == e.Location && ref.Event > e.Version.LastEvent {
			return out, invalidSuccessor()
		}
		refs[id] = ref
	}
	if len(refs) == 0 {
		return out, invalidSuccessor()
	}
	type deliveryKey struct {
		Ref             SourceRef
		Recipient, Role string
	}
	seen := make(map[deliveryKey]bool)
	source := TakeoverSource{Version: 1, Evidence: e, Handoff: make([]HandoffSelection, 0, len(selected))}
	for _, m := range selected {
		if refs[refID(m.Ref)] != m.Ref || m.ApprovedBy == "" || m.Recipient == "" || (m.Role != "author" && m.Role != "reviewer") ||
			!contract.ValidSHA(m.Permission) || !contract.ValidSHA(m.Projection) {
			return out, successorDenied()
		}
		switch m.Ref.Kind {
		case "blocker", "failed_criterion", "failed_command", "diff_ref", "handoff":
		default:
			return out, invalidSuccessor()
		}
		k := deliveryKey{m.Ref, m.Recipient, m.Role}
		if !seen[k] {
			source.Handoff = append(source.Handoff, m)
			seen[k] = true
		} else if !slices.Contains(source.Handoff, m) {
			return out, invalidSuccessor()
		}
	}
	var view struct {
		Diagnosis  ports.JSONDocument `json:"stall_diagnosis"`
		Brief      ports.JSONDocument `json:"takeover_brief"`
		Exportable bool               `json:"exportable"`
	}
	if _, err := contract.CanonicalJSON(projection.Document); err != nil {
		return out, err
	}
	if json.Unmarshal(projection.Document, &view) != nil || !view.Exportable || len(view.Diagnosis) == 0 ||
		!slices.Equal(view.Diagnosis, view.Brief) {
		return out, invalidSuccessor()
	}
	var public struct {
		Binding StallBinding    `json:"binding"`
		State   ports.TaskState `json:"state"`
	}
	if json.Unmarshal(view.Diagnosis, &public) != nil || !reflect.DeepEqual(public.Binding, e.Binding) || public.State != facts.State {
		return out, staleSuccessor()
	}
	var err error
	source.DiagnosisDigest, err = contract.Digest([]any{"stall_diagnosis/v1", view.Diagnosis})
	if err != nil {
		return out, err
	}
	source.HandoffDigest, err = EvidenceDigest("handoff/v1", source.Handoff)
	if err != nil {
		return out, err
	}
	source.BriefDigest, err = contract.Digest([]any{"takeover_brief/v1", view.Brief, source.HandoffDigest})
	if err != nil {
		return out, err
	}
	doc, err := json.Marshal(source)
	if err != nil {
		return out, err
	}
	out.Document, err = contract.CanonicalJSON(doc)
	if err != nil {
		return out, err
	}
	out.Digest, err = contract.Digest([]any{"takeover_source/v1", out.Document})
	return out, err
}

// RevalidateSource compares an expected preview with a newly bound authority
// read. Never reconstruct a source from a copied diagnosis or its display text.
func RevalidateSource(expected, current TakeoverSeal) error {
	if !contract.ValidSHA(expected.Digest) || expected.Digest != current.Digest || !slices.Equal(expected.Document, current.Document) {
		return staleSuccessor()
	}
	actual, err := contract.Digest([]any{"takeover_source/v1", current.Document})
	if err != nil || actual != current.Digest {
		return invalidSuccessor()
	}
	return nil
}

// HandoffReader resolves exactly one redacted leaf and rechecks source read
// permission, target placement and the actual recipient in the same scope.
// Implementations cannot return whole events or unapproved nested references.
type HandoffReader interface {
	AuthorizedLeaf(context.Context, ports.ExecutionLocation, ports.ParticipantProof, HandoffSelection) (ports.SHA256, ports.SHA256, string, error)
}

type ExecutionAttachment struct {
	Target                           ports.ExecutionLocation
	Recipient, Role                  string
	Source, Intent, Prefix, Manifest ports.SHA256
	Revision                         ports.Revision
	Items                            []AttachmentItem
}

type AttachmentItem struct {
	Ref                    SourceRef
	Text                   string
	Projection, Permission ports.SHA256
}

// BindHandoff is also used on delivery. Replacing a recipient or moving to a
// new execution changes the manifest even for an identical material prefix.
// The attachment is never appended to the parent's shared input records.
func BindHandoff(ctx context.Context, reader HandoffReader, seal TakeoverSeal, recipient ports.ParticipantProof,
	target ports.ExecutionLocation, witness SuccessorWitness, intent ports.SHA256) (ExecutionAttachment, error) {
	var out ExecutionAttachment
	var src TakeoverSource
	if reader == nil || RevalidateSource(seal, seal) != nil || !contract.ValidSHA(intent) ||
		json.Unmarshal(seal.Document, &src) != nil || src.Version != 1 || !validSourceEvidence(src.Evidence) ||
		src.Evidence.Identity != witness.Digest || src.Evidence.Policy != witness.PolicySHA || src.Evidence.Version.History != witness.lineage ||
		witness.CheckLaunchParticipant(recipient) != nil || !ValidExecutionLocation(target) || recipient.Site != target.Site {
		return out, successorDenied()
	}
	prior := src.Evidence.Location
	participants, err := EvidenceDigest("successor_inventory/v1", witness.inventory)
	if err != nil || participants != src.Evidence.Participants || !ExecutionSuccessor(prior, target) {
		return out, invalidSuccessor()
	}
	out = ExecutionAttachment{Target: target, Recipient: recipient.Subject, Role: recipient.Role, Source: seal.Digest, Intent: intent,
		Prefix: src.Evidence.Materials, Revision: *src.Evidence.Binding.InputRevision, Items: []AttachmentItem{}}
	for _, selection := range src.Handoff {
		if selection.Recipient != recipient.Subject || selection.Role != recipient.Role {
			continue
		}
		if selection.ApprovedBy != witness.operator || selection.Ref.Source != prior || !slices.Contains(src.Evidence.References, selection.Ref) {
			return ExecutionAttachment{}, successorDenied()
		}
		current, permission, leaf, err := reader.AuthorizedLeaf(ctx, target, recipient, selection)
		if err != nil {
			return ExecutionAttachment{}, err
		}
		if leaf == "" || permission != selection.Permission || current != selection.Ref.Content ||
			contract.SHA256([]byte(leaf)) != selection.Projection {
			return ExecutionAttachment{}, staleSuccessor()
		}
		out.Items = append(out.Items, AttachmentItem{selection.Ref, leaf, selection.Projection, permission})
	}
	sha, err := EvidenceDigest("takeover_input/v1", []any{out, recipient.Binding})
	if err != nil {
		return ExecutionAttachment{}, err
	}
	out.Manifest = sha
	return out, nil
}

// DeliverHandoff reopens every approved field with current authority and checks
// the immutable destination and prefix before the first byte reaches a prompt.
func DeliverHandoff(ctx context.Context, reader HandoffReader, seal TakeoverSeal, recipient ports.ParticipantProof,
	target ports.ExecutionLocation, witness SuccessorWitness, intent ports.SHA256, expected ExecutionAttachment) ([]AttachmentItem, error) {
	if expected.Target != target || expected.Recipient != recipient.Subject || expected.Role != recipient.Role ||
		expected.Source != seal.Digest || expected.Intent != intent {
		return nil, staleSuccessor()
	}
	current, err := BindHandoff(ctx, reader, seal, recipient, target, witness, intent)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(current, expected) {
		return nil, staleSuccessor()
	}
	return current.Items, nil
}
