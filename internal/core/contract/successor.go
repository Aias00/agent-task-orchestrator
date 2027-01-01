package contract

import (
	"bytes"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// SuccessorChange has no field for a submit document, a policy or a budget.
// Reviewer, when present, must be the complete effective frozen configuration.
type SuccessorChange struct {
	Agent    ports.JSONDocument
	Reviewer ports.JSONDocument `json:",omitempty"`
}

type SuccessorField struct {
	Path                string
	Before, After       ports.JSONDocument
	BeforeSHA, AfterSHA ports.SHA256
	Authorization       ports.SHA256
}

type SuccessorContract struct {
	Spec                           ports.FrozenSpec
	Reviewer                       *ports.ReviewerConfig
	PreviousSpec, PreviousReviewer ports.SHA256
	Changes                        []SuccessorField
	DiffSHA                        ports.SHA256
}

// FreezeSuccessor derives a new document from verified stored bytes. The
// task-level reviewer may supersede the reviewer embedded in the original spec.
func FreezeSuccessor(source ports.FrozenSpec, effective *ports.ReviewerConfig, change SuccessorChange, authorization ports.SHA256) (SuccessorContract, error) {
	var out SuccessorContract
	bad := Error(ports.ErrInvalidSpec, nil)
	if !ValidSHA(authorization) {
		return out, Error(ports.ErrForbidden, nil)
	}
	old, err := ReadFrozenTask(source.Document, source.Digest, source.Repo, source.BaseTree)
	if err != nil {
		return out, err
	}
	raw, err := parseObject(old.Document, ports.ErrStateCorrupt)
	if err != nil {
		return out, err
	}
	worker := raw["worker_contract"].(object)
	agent, err := parseObject(change.Agent, ports.ErrInvalidSpec)
	if err != nil {
		return out, err
	}
	if _, _, err = normalizeAgent(agent, false); err != nil {
		return out, err
	}
	for _, value := range agent {
		if value == nil {
			return out, bad
		}
	}
	out.PreviousSpec = old.Digest
	if err = out.replace("worker_contract.agent", worker, agent, authorization); err != nil {
		return out, err
	}
	if effective == nil && old.Reviewer != nil {
		return out, Error(ports.ErrInvalidEvidence, nil)
	}
	if effective != nil {
		if !ValidSHA(effective.Digest) {
			return out, Error(ports.ErrInvalidEvidence, nil)
		}
		out.Reviewer, err = ReadFrozenReviewer(effective.Document, effective.Digest)
		if err != nil {
			return out, err
		}
		out.PreviousReviewer = effective.Digest
	}
	if change.Reviewer != nil {
		if out.Reviewer == nil {
			return out, bad
		}
		cfg, err := NormalizeReviewerOverride(change.Reviewer)
		if err != nil || cfg == nil {
			return out, bad
		}
		// Require explicit, complete normalized fields. Default insertion
		// could otherwise silently expand the authorized change.
		canonical, err := CanonicalJSON(change.Reviewer)
		if err != nil || !bytes.Equal(canonical, cfg.Document) {
			return out, bad
		}
		prior, err := parseObject(out.Reviewer.Document, ports.ErrStateCorrupt)
		if err != nil {
			return out, err
		}
		next, err := parseObject(cfg.Document, ports.ErrInvalidSpec)
		if err != nil {
			return out, err
		}
		first := len(out.Changes)
		if len(cfg.Members) == 0 {
			if err = out.replace("reviewer.agent", prior, next["agent"], authorization); err != nil {
				return out, err
			}
		} else {
			members, _ := prior["members"].([]any)
			if len(members) != len(cfg.Members) {
				return out, bad
			}
			for i, m := range cfg.Members {
				entry := members[i].(object)
				if entry["id"] != m.ID {
					return out, bad
				}
				replacement := next["members"].([]any)[i].(object)
				if err = out.replace("reviewer.members["+m.ID+"].agent", entry, replacement["agent"], authorization); err != nil {
					return out, err
				}
			}
		}
		wanted, err := Encode(prior)
		if err != nil || !bytes.Equal(wanted, cfg.Document) || len(out.Changes) == first {
			return out, bad
		}
		out.Reviewer = cfg
		// An existing override stays a distinct document. Do not copy its
		// unrelated fields into the execution contract.
		if old.Reviewer != nil && old.Reviewer.Digest == effective.Digest {
			raw["reviewer"] = next
		}
	}
	doc, err := Encode(raw)
	if err != nil {
		return out, err
	}
	out.Spec, err = ReadFrozenTask(doc, SHA256(doc), old.Repo, old.BaseTree)
	if err != nil {
		return out, err
	}
	diffs := make([]any, 0, len(out.Changes))
	for _, d := range out.Changes {
		diffs = append(diffs, []any{d.Path, d.BeforeSHA, d.AfterSHA, d.Authorization})
	}
	out.DiffSHA, err = Digest([]any{"successor_diff/v1", old.Digest, out.PreviousReviewer, out.Spec.Digest, diffs})
	return out, err
}

func (s *SuccessorContract) replace(path string, target object, replacement any, auth ports.SHA256) error {
	before, err := Encode(target["agent"])
	if err != nil {
		return err
	}
	after, err := Encode(replacement)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		s.Changes = append(s.Changes, SuccessorField{Path: path, Before: before, After: after,
			BeforeSHA: SHA256(before), AfterSHA: SHA256(after), Authorization: auth})
		target["agent"] = replacement
	}
	return nil
}
