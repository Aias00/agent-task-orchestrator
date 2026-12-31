package task

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func invalidSuccessor() error { return contract.Error(ports.ErrInvalidEvidence, nil) }
func successorDenied() error  { return contract.Error(ports.ErrForbidden, nil) }
func staleSuccessor() error   { return contract.Error(ports.ErrStaleRequest, nil) }

// EvidenceDigest is for internal, typed evidence. Domain separation prevents a
// byte-identical public projection from being substituted for a source seal.
func EvidenceDigest(domain string, payload any) (ports.SHA256, error) {
	doc, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return contract.Digest([]any{domain, ports.JSONDocument(doc)})
}

func ValidExecutionKey(k ports.ExecutionKey) bool {
	if k.Task == "" {
		return false
	}
	if k.Parent == "" {
		return k.Child == "" && k.Generation == 0
	}
	return k.Task != k.Parent && contract.ValidToken(k.Child) && k.Child != "__final__" && k.Generation >= 0
}

func ValidExecutionLocation(b ports.ExecutionLocation) bool {
	if !ValidExecutionKey(b.Key) || b.Local == "" || b.Site.Instance == "" {
		return false
	}
	n := b.Site.Node
	switch b.Site.Authority {
	case ports.LocalAuthority:
		return n == (ports.NodeBinding{}) && b.Local == b.Key.Task
	case ports.ClusterAuthority:
		return n.Cluster != "" && n.Node != "" && n.Instance != ""
	}
	return false
}

func ExecutionLocation(target ports.TaskBinding, instance ports.InstanceID) (ports.ExecutionLocation, error) {
	b := ports.ExecutionLocation{Key: ports.ExecutionKey{Task: target.ID}, Local: target.ID,
		Site: ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: instance}}
	switch target.Kind {
	case ports.StandaloneTask:
		if target.ParentID != nil || target.Generation != nil || target.ChildName != "" {
			return b, invalidSuccessor()
		}
	case ports.ChildTask:
		if target.ParentID == nil || target.Generation == nil || target.ChildName == "" {
			return b, invalidSuccessor()
		}
		b.Key.Parent, b.Key.Child, b.Key.Generation = *target.ParentID, target.ChildName, *target.Generation
	default:
		return b, invalidSuccessor()
	}
	if target.Node == nil && target.LocalTaskID != nil && *target.LocalTaskID != target.ID {
		return b, invalidSuccessor()
	}
	if target.Node != nil {
		if target.LocalTaskID == nil {
			return b, invalidSuccessor()
		}
		b.Site.Authority, b.Site.Node, b.Local = ports.ClusterAuthority, *target.Node, *target.LocalTaskID
	}
	if !ValidExecutionLocation(b) {
		return b, invalidSuccessor()
	}
	return b, nil
}

// SuccessorWitness is built by the authority at preview and rebuilt at commit.
// No participant identity or grant comes from the requested change.
type SuccessorWitness struct {
	replacedReviewer bool
	// Recreated solely by FreezeSuccessor after a fresh policy and identity
	// read. A serialized preview has no authority at a write or launch fence.
	confirmed                     ports.SHA256
	subject                       ports.TaskBinding
	operator                      ports.PrincipalID
	lineage                       ports.SHA256
	inventory                     []ports.Participation
	Contract                      contract.SuccessorContract
	Author                        ports.ParticipantProof
	Reviewers                     []ports.ParticipantProof
	History                       []ports.ParticipantProof
	HistorySHA, PolicySHA, Digest ports.SHA256
}

func checkSuccessorScope(ctx context.Context, auth ports.Authorizer, caller ports.Caller, target ports.TaskBinding, changeReview bool) error {
	if auth == nil || caller.Principal == "" || caller.Authority != ports.LocalAuthority && caller.Authority != ports.ClusterAuthority ||
		(target.Node != nil) != (caller.Authority == ports.ClusterAuthority) || target.Repository.Key == "" {
		return successorDenied()
	}
	ops := []ports.Operation{ports.OpEvidence, ports.OpResume}
	if changeReview {
		ops = append(ops, ports.OpSetReviewer)
	}
	ids := []ports.TaskID{target.ID}
	if target.ParentID != nil {
		ids = append(ids, *target.ParentID)
	}
	for _, id := range ids {
		for _, op := range ops {
			request := ports.AuthorityRequest{Caller: caller, Operation: op, Task: &ports.TaskTarget{TaskID: id}}
			if id == target.ID && target.Node != nil {
				request.Execution = &target
			}
			scope, err := auth.Authorize(ctx, request)
			if err != nil {
				return err
			}
			if scope.Principal != caller.Principal || scope.Task == nil || scope.Task.ID != id ||
				id == target.ID && !matchesAuthorityTarget(*scope.Task, target) ||
				op == ports.OpResume && scope.Scope != ports.ScopeControl ||
				op == ports.OpSetReviewer && scope.Scope != ports.ScopeMaintain ||
				op == ports.OpEvidence && scope.Scope != ports.ScopeRead {
				return successorDenied()
			}
			if target.ParentID != nil && (scope.Task.Owner == "" || scope.Task.Owner != caller.Principal) {
				return successorDenied()
			}
		}
	}
	return checkSubmitGrant(ctx, auth, caller, target)
}

// A workflow grant identifies the member. Placement and local ID are
// supplied by the execution authority, which checks the actual host and repo.
func matchesAuthorityTarget(granted, target ports.TaskBinding) bool {
	if target.Kind == ports.ChildTask && granted.Node == nil && granted.LocalTaskID == nil {
		target.Node, target.LocalTaskID = nil, nil
	}
	return reflect.DeepEqual(granted, target)
}

func checkSubmitGrant(ctx context.Context, auth ports.Authorizer, caller ports.Caller, target ports.TaskBinding) error {
	request := ports.AuthorityRequest{Caller: caller, Operation: ports.OpSubmit}
	if target.Repository.Alias != "" {
		request.Repo = &target.Repository.Alias
	} else if target.Node == nil {
		// Native SQLite bindings persist the root and key. Resolve visibility
		// on the actual row for an unaliased path or a task workspace.
		request.Task = &ports.TaskTarget{TaskID: target.ID}
	}
	if target.Node != nil {
		if request.Repo == nil {
			return successorDenied()
		}
		request.Node = &target.Node.Node
		request.Execution = &target
	}
	scope, err := auth.Authorize(ctx, request)
	if err != nil {
		return err
	}
	if scope.Principal != caller.Principal || scope.Scope != ports.ScopeControl ||
		request.Task != nil && (scope.Task == nil || !matchesAuthorityTarget(*scope.Task, target)) ||
		scope.Repo != nil && *scope.Repo != target.Repository ||
		scope.Node != nil && !ports.Equal(scope.Node, target.Node) ||
		target.Node != nil && scope.Node == nil || request.Repo != nil && scope.Repo == nil {
		return successorDenied()
	}
	return nil
}

func successorSlots(spec ports.FrozenSpec, cfg *ports.ReviewerConfig) ([]ports.ParticipantSlot, error) {
	// Binding to the whole frozen contract includes the legacy model fallback,
	// transport and sandbox. Panel slots bind the aggregate and member digest.
	slots := []ports.ParticipantSlot{{Role: "author", Config: spec.Digest}}
	if cfg == nil {
		return slots, nil
	}
	if len(cfg.Members) == 0 {
		return append(slots, ports.ParticipantSlot{Role: "reviewer", Config: cfg.Digest}), nil
	}
	for _, m := range cfg.Members {
		digest, err := contract.Digest([]any{cfg.Digest, m.ID, m.ConfigSHA})
		if err != nil {
			return nil, err
		}
		slots = append(slots, ports.ParticipantSlot{Role: "reviewer", Member: m.ID, Config: digest})
	}
	return slots, nil
}

func proofMatches(p ports.ParticipantProof, slot ports.ParticipantSlot) bool {
	return p.ParticipantSlot == slot && p.Subject != "" && p.Domain != "" && p.Issuer != "" && p.Principal != "" &&
		p.Repository != "" && p.Site.Instance != "" && contract.ValidSHA(p.Binding) &&
		contract.ValidSHA(p.Evidence) && contract.ValidSHA(p.Policy) && contract.ValidSHA(slot.Config)
}

// FreezeSuccessor requires an actual provider binding for the selected author,
// all panel slots and every dispatch on the retained product lineage.
func FreezeSuccessor(ctx context.Context, auth ports.Authorizer, resolver ports.ParticipantResolver, caller ports.Caller,
	target ports.TaskBinding, source ports.TaskRecord, change contract.SuccessorChange, lineage, policy ports.SHA256) (SuccessorWitness, error) {
	var out SuccessorWitness
	if resolver == nil || !contract.ValidSHA(lineage) || !contract.ValidSHA(policy) ||
		target.Repository.Key != source.Spec.Repo.Key || target.ID != source.Summary.Task.ID || source.Summary.Task.Kind != target.Kind || !reflect.DeepEqual(source.Summary.Task, target) {
		return out, successorDenied()
	}
	if _, err := ExecutionLocation(target, "authority"); err != nil {
		return out, err
	}
	if err := checkSuccessorScope(ctx, auth, caller, target, change.Reviewer != nil); err != nil {
		return out, err
	}
	frozen, err := contract.FreezeSuccessor(source.Spec, source.Reviewer, change, policy)
	if err != nil {
		return out, err
	}
	out.Contract, out.PolicySHA = frozen, policy
	history, cursor, err := resolver.History(ctx, target, lineage)
	if err != nil {
		return out, err
	}
	if history == nil || !contract.ValidSHA(cursor) {
		return out, invalidSuccessor()
	}
	out.HistorySHA = cursor
	authors := make(map[string]bool)
	priorReviewers := make(map[string]bool)
	var domain string
	for _, entry := range history {
		if !ValidExecutionLocation(entry.Source) || entry.Source.Site.Authority != caller.Authority || target.Node != nil && entry.Source.Site.Node.Cluster != target.Node.Cluster ||
			entry.Run == "" || entry.Attempt < 1 || entry.Dispatch <= 0 ||
			!contract.ValidSHA(entry.Receipt) || !contract.ValidSHA(entry.Input) ||
			(entry.Role != "author" && entry.Role != "reviewer") || entry.Role == "reviewer" && (entry.Product == "" || entry.Phase == "") {
			return out, invalidSuccessor()
		}
		proof, err := resolver.Witness(ctx, entry)
		if err != nil {
			return out, err
		}
		// A historical witness retains the policy in force at dispatch, but
		// it must still belong to the repository of this execution chain.
		if !contract.ValidSHA(entry.Config) || !proofMatches(proof, entry.ParticipantSlot) ||
			proof.Repository != target.Repository.Key || proof.Site != entry.Source.Site || domain != "" && proof.Domain != domain {
			return out, invalidSuccessor()
		}
		domain = proof.Domain
		if entry.Role == "author" {
			authors[proof.Subject] = true
		} else {
			priorReviewers[proof.Subject] = true
		}
		out.History = append(out.History, proof)
	}
	if len(history) > 0 && len(authors) == 0 || len(priorReviewers) > 0 && frozen.Reviewer == nil {
		return out, invalidSuccessor()
	}
	slots, err := successorSlots(frozen.Spec, frozen.Reviewer)
	if err != nil {
		return out, err
	}
	reviewers := make(map[string]bool)
	for _, slot := range slots {
		proof, err := resolver.Launch(ctx, target, slot)
		if err != nil {
			return out, err
		}
		if !proofMatches(proof, slot) || proof.Policy != policy || proof.Repository != target.Repository.Key ||
			proof.Site.Authority != caller.Authority || !sameNode(proof.Site, target.Node) ||
			domain != "" && proof.Domain != domain {
			return out, successorDenied()
		}
		domain = proof.Domain
		if slot.Role == "author" {
			if authors[proof.Subject] || priorReviewers[proof.Subject] && change.Reviewer == nil {
				return out, successorDenied()
			}
			authors[proof.Subject] = true
			out.Author = proof
			subject := ports.Caller{Authority: caller.Authority, Principal: proof.Principal, Origin: caller.Origin}
			if err = checkSubmitGrant(ctx, auth, subject, target); err != nil {
				return out, err
			}
		} else {
			if authors[proof.Subject] || reviewers[proof.Subject] || proof.Site != out.Author.Site {
				return out, successorDenied()
			}
			reviewers[proof.Subject] = true
			out.Reviewers = append(out.Reviewers, proof)
		}
		revision, err := resolver.CheckPlacement(ctx, caller, target, frozen.Spec, proof)
		if err != nil {
			return out, err
		}
		if revision != policy {
			return out, staleSuccessor()
		}
	}
	out.replacedReviewer = change.Reviewer != nil
	out.subject, out.operator, out.lineage, out.inventory = target, caller.Principal, lineage, slices.Clone(history)
	out.Digest, err = out.identityDigest()
	if err != nil {
		return SuccessorWitness{}, err
	}
	out.confirmed = out.Digest
	return out, nil
}

// SuccessorIdentity is the immutable audit record of one transfer. It
// carries actual dispatches separately from the proposed assignments.
// Reading it never recreates a launch witness.
type SuccessorIdentity struct {
	Subject                 ports.TaskBinding
	Operator                ports.PrincipalID
	ReplacedReviewer        bool
	Policy, Lineage, Cursor ports.SHA256
	Inventory               []ports.Participation
	History                 []ports.ParticipantProof
	Author                  ports.ParticipantProof
	Reviewers               []ports.ParticipantProof
	Diff                    ports.SHA256
	Alias                   ports.RepoAlias
	BaseTree                ports.GitOID
}

func (s SuccessorWitness) IdentityArchive() SuccessorIdentity {
	return SuccessorIdentity{
		Subject: s.subject, Operator: s.operator, ReplacedReviewer: s.replacedReviewer,
		Policy: s.PolicySHA, Lineage: s.lineage, Cursor: s.HistorySHA,
		Inventory: slices.Clone(s.inventory), History: slices.Clone(s.History), Author: s.Author, Reviewers: slices.Clone(s.Reviewers),
		Diff: s.Contract.DiffSHA, Alias: s.Contract.Spec.Repo.Alias, BaseTree: s.Contract.Spec.BaseTree,
	}
}

func (s SuccessorIdentity) Digest() (ports.SHA256, error) {
	// ReadFrozenTask receives the repository alias and base tree from
	// storage. The document digest alone cannot bind either value.
	return EvidenceDigest("successor_participants/v1", []any{s.Subject, s.Operator, s.ReplacedReviewer, s.Policy, s.Lineage, s.Cursor,
		s.Inventory, s.History, s.Author, s.Reviewers, s.Diff, s.Alias, s.BaseTree})
}

func (s SuccessorWitness) identityDigest() (ports.SHA256, error) {
	return s.IdentityArchive().Digest()
}

// MatchAncestors compares the entire previously sealed prefix, including
// the historical identities. Only the new standalone task's own dispatches
// may follow it. Members retain a stable task ID across generations.
func (s SuccessorWitness) MatchAncestors(prior SuccessorIdentity) error {
	n := len(prior.Inventory)
	if len(prior.History) != n || n > len(s.inventory) || len(s.inventory) != len(s.History) ||
		!slices.Equal(prior.Inventory, s.inventory[:n]) || !slices.Equal(prior.History, s.History[:n]) {
		return invalidSuccessor()
	}
	for _, entry := range s.inventory[n:] {
		if entry.Source.Key.Task != s.subject.ID {
			return invalidSuccessor()
		}
	}
	return nil
}

// MatchSource verifies that the fresh witness covers the actual producing
// dispatch. An empty inventory is meaningful only for proven non-dispatch.
func (s SuccessorWitness) MatchSource(source TakeoverSource, old ports.TaskRecord, next ports.ExecutionSite) error {
	e := source.Evidence
	actual, err := s.identityDigest()
	if err != nil || !contract.ValidSHA(s.confirmed) || s.confirmed != actual || actual != s.Digest || e.Identity != actual ||
		e.Policy != s.PolicySHA || s.Author.Site != next || !reflect.DeepEqual(old.Summary.Task, s.subject) ||
		old.Stop && old.Summary.State != "stopped" || old.Summary.State != e.State || old.Revision != e.Version.Revision ||
		old.Spec.Base != e.Binding.Base || old.Acceptance != nil || old.Summary.PendingAcceptance ||
		old.Summary.ForegroundClosure != nil || old.Product == nil && e.Product != nil && !e.Product.SnapshotOnly ||
		old.Product != nil && (e.Product == nil || e.Product.ID != old.Product.ID || e.Product.SnapshotOnly || old.Product.InputSHA256 == nil || *old.Product.InputSHA256 != e.Binding.InputDigest || !ports.Equal(old.Product.InputRevision, e.Binding.InputRevision)) ||
		!validSourceEvidence(e) || source.Version != 1 || !contract.ValidSHA(source.DiagnosisDigest) ||
		!contract.ValidSHA(source.BriefDigest) || !contract.ValidSHA(source.HandoffDigest) ||
		len(e.References) == 0 || e.Materials != e.Binding.InputDigest || s.lineage != e.Version.History {
		return successorDenied()
	}
	// A run with no dispatch can still have earlier authors or reviewers.
	// Even an empty inventory needs the authority's explicit digest.
	// The execution database attests only its own task. The budget
	// authority checks the immutable predecessor prefix under the head lock.
	local := s.inventory
	if e.Location.Key.Parent == "" {
		for len(local) > 0 && local[0].Source.Key.Task != e.Location.Key.Task {
			local = local[1:]
		}
	}
	inventory, err := EvidenceDigest("successor_inventory/v1", local)
	if err != nil || inventory != e.Participants {
		return invalidSuccessor()
	}
	for _, gap := range e.Missing {
		if gap.Critical {
			return invalidSuccessor()
		}
	}
	dispatch := func(run ports.RunID, attempt ports.Attempt, id ports.EventID) bool {
		return slices.ContainsFunc(s.inventory, func(p ports.Participation) bool {
			return p.Role == "author" && p.Source == e.Location && p.Run == run && p.Attempt == attempt && p.Dispatch == id &&
				p.Input == e.Binding.InputDigest && p.Config == e.Spec &&
				(e.Product == nil || id != e.Product.Dispatch || p.Product == e.Product.ID)
		})
	}
	if e.Binding.Dispatch != 0 && !dispatch(e.Binding.Run, e.Binding.Attempt, e.Binding.Dispatch) ||
		e.Product != nil && !dispatch(e.Product.Producer, e.Product.Attempt, e.Product.Dispatch) {
		return invalidSuccessor()
	}
	for _, item := range source.Handoff {
		if item.ApprovedBy != s.operator || item.Role == "author" && item.Recipient != s.Author.Subject ||
			item.Role == "reviewer" && !slices.ContainsFunc(s.Reviewers, func(r ports.ParticipantProof) bool { return r.Subject == item.Recipient }) {
			return successorDenied()
		}
	}
	return nil
}

func sameNode(site ports.ExecutionSite, node *ports.NodeBinding) bool {
	if node == nil {
		return site.Node == (ports.NodeBinding{})
	}
	return site.Node == *node
}

// CheckLaunchParticipant must be repeated for each actual invocation, including
// response phases, session reuse, format retries and provider fallback.
func (s SuccessorWitness) CheckLaunchParticipant(proof ports.ParticipantProof) error {
	_, err := s.launchContract(proof)
	return err
}

// A valid document can still be a different contract. Reconstruct every
// participant slot, including the effective reviewer override, and compare
// it with the ordered assignments covered by the confirmed identity.
func (s SuccessorWitness) launchContract(proof ports.ParticipantProof) (ports.FrozenSpec, error) {
	var zero ports.FrozenSpec
	actual, err := s.identityDigest()
	if err != nil || !contract.ValidSHA(s.confirmed) || s.Digest != s.confirmed || actual != s.Digest ||
		!proofMatches(proof, proof.ParticipantSlot) || proof.Policy != s.PolicySHA ||
		proof != s.Author && !slices.Contains(s.Reviewers, proof) {
		return zero, successorDenied()
	}
	spec := s.Contract.Spec
	frozen, err := contract.ReadFrozenTask(spec.Document, spec.Digest, spec.Repo, spec.BaseTree)
	if err != nil || !reflect.DeepEqual(spec, frozen) {
		return zero, invalidSuccessor()
	}
	cfg := s.Contract.Reviewer
	if cfg != nil {
		verified, err := contract.ReadFrozenReviewer(cfg.Document, cfg.Digest)
		if err != nil || !reflect.DeepEqual(cfg, verified) {
			return zero, invalidSuccessor()
		}
	}
	slots, err := successorSlots(frozen, cfg)
	if err != nil || len(slots) != len(s.Reviewers)+1 || slots[0] != s.Author.ParticipantSlot {
		return zero, successorDenied()
	}
	for i, reviewer := range s.Reviewers {
		if slots[i+1] != reviewer.ParticipantSlot {
			return zero, successorDenied()
		}
	}
	return frozen, nil
}

// RecheckInvocation runs inside the host's dispatch or receipt fence. It
// refreshes grants and placement independently of a cached identity receipt.
// The adapter verifies the actual session and returns its pinned slot.
func (s SuccessorWitness) RecheckInvocation(ctx context.Context, auth ports.Authorizer, resolver ports.ParticipantResolver,
	caller ports.Caller, actual ports.ParticipantProof) error {
	if caller.Principal != s.operator || resolver == nil {
		return successorDenied()
	}
	frozen, err := s.launchContract(actual)
	if err != nil {
		return err
	}
	if err := checkSuccessorScope(ctx, auth, caller, s.subject, s.replacedReviewer); err != nil {
		return err
	}
	if actual.Role == "author" {
		runner := ports.Caller{Authority: caller.Authority, Principal: actual.Principal, Origin: caller.Origin}
		if err := checkSubmitGrant(ctx, auth, runner, s.subject); err != nil {
			return err
		}
	}
	fresh, err := resolver.Launch(ctx, s.subject, actual.ParticipantSlot)
	if err != nil {
		return err
	}
	if fresh != actual {
		return staleSuccessor()
	}
	revision, err := resolver.CheckPlacement(ctx, caller, s.subject, frozen, fresh)
	if err != nil {
		return err
	}
	if revision != s.PolicySHA {
		return staleSuccessor()
	}
	return nil
}
