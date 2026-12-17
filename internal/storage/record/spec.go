package record

import (
	"encoding/json"
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type agentWire struct {
	Kind      ports.ProviderKind    `json:"kind"`
	Model     *string               `json:"model"`
	Effort    *string               `json:"effort"`
	Transport ports.WorkerTransport `json:"transport"`
}

func (a agentWire) agent() ports.AgentSelection {
	return ports.AgentSelection{Kind: a.Kind, Model: a.Model, Effort: a.Effort, Transport: a.Transport}
}

func Frozen(codec ports.ContractCodec, repo ports.Repository, base ports.GitOID, digest ports.SHA256, raw json.RawMessage) (ports.FrozenSpec, error) {
	var w struct {
		Base       ports.GitOID    `json:"base_ref"`
		BaseTree   ports.GitOID    `json:"base_tree"`
		Version    int             `json:"schema_version"`
		CheckFiles json.RawMessage `json:"frozen_check_files"`
		Worker     struct {
			Objective          string
			Scope              string
			Authorization      string
			Agent              agentWire
			Model              *string
			Sandbox            ports.SandboxMode
			QuotaRecovery      bool                  `json:"quota_recovery"`
			MaxAttempts        int                   `json:"max_attempts"`
			MaxNoProgress      *int                  `json:"max_no_progress_rounds"`
			Timeout            *int64                `json:"timeout_seconds"`
			Commit             bool                  `json:"commit_on_completion"`
			ValidationScope    ports.ValidationScope `json:"validation_scope"`
			VerificationPolicy json.RawMessage       `json:"verification_policy"`
			Acceptance         []ports.Criterion
			Permissions        struct {
				Network *bool    `json:"network_access"`
				Roots   []string `json:"writable_roots"`
			}
		} `json:"worker_contract"`
		Worktree struct {
			Links []string `json:"shared_env_links"`
		}
		Guardrails struct {
			Protected []string `json:"protected_paths"`
			Forbid    []string `json:"forbid_delete_paths"`
		}
		Reviewer json.RawMessage
	}
	out := ports.FrozenSpec{Document: raw, Repo: repo, Base: base, Digest: digest}
	if e := json.Unmarshal(raw, &w); e != nil {
		return out, Error(ports.ErrStateCorrupt)
	}
	// Older rows may identify the serialized bytes or their canonical JSON.
	// Check the stored document before choosing a decoder based on its fields.
	canonical, err := contract.CanonicalJSON(raw)
	if err != nil || digest != "" && (w.Version == 1 || contract.ValidSHA(digest)) &&
		contract.SHA256(canonical) != digest && contract.SHA256(raw) != digest {
		return out, Error(ports.ErrStateCorrupt)
	}
	if w.CheckFiles != nil {
		// The containing parent document supplies the digest for embedded specs.
		if digest == "" && codec == nil {
			digest = contract.SHA256(canonical)
		}
		frozen, err := contract.ReadFrozenTask(raw, digest, repo, w.BaseTree)
		if err != nil {
			return out, err
		}
		if base != "" && frozen.Base != base {
			return out, Error(ports.ErrBindingChanged)
		}
		return frozen, nil
	}
	if w.Base != "" {
		if base != "" && base != w.Base {
			return out, Error(ports.ErrBindingChanged)
		}
		out.Base = w.Base
	}
	out.BaseTree = w.BaseTree
	out.Legacy = w.Version != 1 || w.Worker.Timeout != nil
	out.Contract = ports.WorkerContract{Objective: w.Worker.Objective, Scope: w.Worker.Scope, Authorization: w.Worker.Authorization,
		Agent: w.Worker.Agent.agent(), LegacyModel: w.Worker.Model, QuotaRecovery: w.Worker.QuotaRecovery, Sandbox: ports.SandboxPolicy{Mode: w.Worker.Sandbox,
			NetworkAccess: w.Worker.Permissions.Network, WritableRoots: w.Worker.Permissions.Roots},
		ValidationScope: w.Worker.ValidationScope, Acceptance: w.Worker.Acceptance, CommitOnCompletion: w.Worker.Commit, MaxAttempts: w.Worker.MaxAttempts,
		MaxNoProgress: w.Worker.MaxNoProgress, LegacyTimeoutSeconds: w.Worker.Timeout}
	if len(w.Worker.VerificationPolicy) != 0 {
		if err := json.Unmarshal(w.Worker.VerificationPolicy, &out.Contract.VerificationPolicy); err != nil ||
			(out.Contract.VerificationPolicy != ports.VerificationObserveV1 && out.Contract.VerificationPolicy != ports.VerificationFingerprintV1) {
			return out, Error(ports.ErrStateCorrupt)
		}
	}
	if out.Contract.Agent.Transport == "" {
		out.Contract.Agent.Transport = ports.WorkerBatch
	}
	out.Guardrails = ports.Guardrails{ProtectedPaths: w.Guardrails.Protected, ForbidDeletePaths: w.Guardrails.Forbid}
	out.SharedEnvironmentLinks = w.Worktree.Links
	var e error
	if len(w.Reviewer) > 0 && string(w.Reviewer) != "null" {
		out.Reviewer, e = Reviewer(codec, w.Reviewer)
	}
	return out, e
}

func Reviewer(codec ports.ContractCodec, d json.RawMessage) (*ports.ReviewerConfig, error) {
	type member struct {
		ID        string
		Agent     agentWire
		Kind      ports.ProviderKind
		Allowed   []ports.ProviderKind `json:"allowed_kinds"`
		Session   string               `json:"session_mode"`
		Checklist []string
		Timeout   *int64 `json:"timeout_seconds"`
	}
	var w struct {
		member
		Max         int  `json:"max_review_rounds"`
		Cross       bool `json:"cross_review"`
		Assessments bool `json:"assessments_required"`
		DesignDocs  []struct {
			Path   string
			Digest ports.SHA256 `json:"sha256"`
		} `json:"design_docs"`
		Members []json.RawMessage
	}
	if e := json.Unmarshal(d, &w); e != nil {
		return nil, Error(ports.ErrStateCorrupt)
	}
	r := &ports.ReviewerConfig{Agent: w.Agent.agent(), AllowedKinds: w.Allowed, SessionMode: w.Session, MaxRounds: w.Max, Checklist: w.Checklist,
		CrossReview: w.Cross, AssessmentRequired: w.Assessments, LegacyTimeoutSeconds: w.Timeout, Document: d}
	if r.Agent.Kind == "" {
		r.Agent.Kind = w.Kind
	}
	if codec != nil {
		p, e := codec.CanonicalJSON(d)
		if e != nil {
			return nil, e
		}
		r.Digest = Digest(p)
	}
	for _, doc := range w.DesignDocs {
		r.DesignDocs = append(r.DesignDocs, ports.FrozenDesignDoc{Path: doc.Path, Digest: doc.Digest})
	}
	var panel Object
	if codec != nil && len(w.Members) > 0 {
		var err error
		panel, err = Decode[Object](string(d))
		if err != nil {
			return nil, err
		}
	}
	for _, raw := range w.Members {
		var m member
		if e := json.Unmarshal(raw, &m); e != nil {
			return nil, Error(ports.ErrStateCorrupt)
		}
		v := ports.ReviewMemberConfig{ID: m.ID, Agent: m.Agent.agent(), AllowedKinds: m.Allowed, SessionMode: m.Session, Checklist: m.Checklist, LegacyTimeoutSeconds: m.Timeout}
		if v.Agent.Kind == "" {
			v.Agent.Kind = m.Kind
		}
		if codec != nil {
			storedMember, e := Decode[Object](string(raw))
			if e != nil {
				return nil, e
			}
			_, v.ConfigSHA, e = EffectiveReviewMember(codec, panel, storedMember)
			if e != nil {
				return nil, e
			}
		}
		r.Members = append(r.Members, v)
	}
	return r, nil
}

// EffectiveReviewMember builds the same canonical configuration used to bind a
// persisted panel receipt, retaining the fields present in historical documents.
func EffectiveReviewMember(codec ports.ContractCodec, panel, member Object) (string, ports.SHA256, error) {
	if member == nil {
		return "", "", Error(ports.ErrStateCorrupt)
	}
	effective := maps.Clone(member)
	checklist := append([]string{}, Get[[]string](panel, "checklist")...)
	checklist = append(checklist, Get[[]string](member, "checklist")...)
	if err := effective.Set("checklist", checklist); err != nil {
		return "", "", err
	}
	effective["design_docs"] = panel["design_docs"]
	effective["max_review_rounds"] = panel["max_review_rounds"]
	raw, err := JSON(effective)
	if err != nil {
		return "", "", err
	}
	canonical, err := codec.CanonicalJSON(Document(raw))
	if err != nil {
		return "", "", err
	}
	return string(canonical), Digest(canonical), nil
}
