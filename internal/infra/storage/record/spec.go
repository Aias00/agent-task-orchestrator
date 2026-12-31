package record

import (
	"bytes"
	"encoding/json"
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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

// VerifySpec validates the admitted document and any executable check file binding.
func VerifySpec(spec ports.FrozenSpec) error {
	if spec.CheckFiles == nil {
		canonical, err := contract.CanonicalJSON(spec.Document)
		// A persisted spec digest is part of the admission binding. Treat an
		// absent or malformed digest as corruption instead of allowing the
		// short-circuit below to accept an unverifiable document.
		if err != nil || !contract.ValidSHA(spec.Digest) ||
			(contract.SHA256(canonical) != spec.Digest && contract.SHA256(spec.Document) != spec.Digest) {
			return Error(ports.ErrStateCorrupt)
		}
		if !bytes.Contains(canonical, []byte(`"frozen_check_files":`)) {
			return nil
		}
	}
	frozen, err := contract.ReadFrozenTask(spec.Document, spec.Digest, spec.Repo, spec.BaseTree)
	if err != nil {
		return err
	}
	if frozen.CheckFiles == nil || frozen.Base != spec.Base {
		return Error(ports.ErrBindingChanged)
	}
	return nil
}

func Frozen(codec ports.ContractCodec, repo ports.Repository, base ports.GitOID, digest ports.SHA256, raw json.RawMessage) (ports.FrozenSpec, error) {
	var w struct {
		Root       string          `json:"repo"`
		Key        ports.RepoKey   `json:"repo_key"`
		Base       ports.GitOID    `json:"base_ref"`
		BaseTree   ports.GitOID    `json:"base_tree"`
		Version    int             `json:"schema_version"`
		CheckFiles json.RawMessage `json:"frozen_check_files"`
		Worker     struct {
			ExpectedWritePaths *[]string `json:"expected_write_paths"`
			ExpectedReadPaths  *[]string `json:"expected_read_paths"`
			Objective          string
			Scope              string
			Authorization      string
			Agent              agentWire
			Model              *string
			Sandbox            ports.SandboxMode
			QuotaRecovery      bool `json:"quota_recovery"`
			MaxAttempts        int  `json:"max_attempts"`
			MaxNoProgress      *int `json:"max_no_progress_rounds"`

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
	// Older rows may identify either the serialized bytes or canonical JSON.
	if digest != "" && (w.Version == 1 || contract.ValidSHA(digest)) && contract.SHA256(raw) != digest {
		canonical, err := contract.CanonicalJSON(raw)
		if err != nil || contract.SHA256(canonical) != digest {
			return out, Error(ports.ErrStateCorrupt)
		}
	}
	if w.Base != "" {
		if base != "" && base != w.Base {
			return out, Error(ports.ErrBindingChanged)
		}
		out.Base = w.Base
	}
	if w.CheckFiles != nil {
		manifest, err := contract.ReadCheckFileManifest(w.CheckFiles)
		if err != nil {
			return out, err
		}
		if w.Version != 1 || !contract.ValidOID(out.Base) || w.Root == "" || w.Key == "" ||
			repo.Root != "" && repo.Root != w.Root || repo.Key != "" && repo.Key != w.Key {
			return out, Error(ports.ErrBindingChanged)
		}
		// A rebased DAG member retains the manifest from the original commit.
		out.CheckFiles = manifest
		out.Repo.Root, out.Repo.Key = w.Root, w.Key
	}
	out.BaseTree = w.BaseTree

	out.Contract = ports.WorkerContract{Objective: w.Worker.Objective, Scope: w.Worker.Scope, Authorization: w.Worker.Authorization,
		Agent: w.Worker.Agent.agent(), LegacyModel: w.Worker.Model, QuotaRecovery: w.Worker.QuotaRecovery, Sandbox: ports.SandboxPolicy{Mode: w.Worker.Sandbox,
			NetworkAccess: w.Worker.Permissions.Network, WritableRoots: w.Worker.Permissions.Roots},
		ValidationScope: w.Worker.ValidationScope, Acceptance: w.Worker.Acceptance, CommitOnCompletion: w.Worker.Commit, MaxAttempts: w.Worker.MaxAttempts,
		ExpectedWritePaths: w.Worker.ExpectedWritePaths, ExpectedReadPaths: w.Worker.ExpectedReadPaths,
		MaxNoProgress: w.Worker.MaxNoProgress}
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
	}
	var w struct {
		member
		Max         int  `json:"max_review_rounds"`
		AutoLimit   int  `json:"auto_rework_limit"`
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
	r := &ports.ReviewerConfig{Agent: w.Agent.agent(), AllowedKinds: w.Allowed, SessionMode: w.Session, MaxRounds: w.Max, AutoReworkLimit: w.AutoLimit, Checklist: w.Checklist,
		CrossReview: w.Cross, AssessmentRequired: w.Assessments, Document: d}
	if r.Agent.Kind == "" {
		r.Agent.Kind = w.Kind
	}
	for _, doc := range w.DesignDocs {
		r.DesignDocs = append(r.DesignDocs, ports.FrozenDesignDoc{Path: doc.Path, Digest: doc.Digest})
	}
	for _, raw := range w.Members {
		var m member
		if e := json.Unmarshal(raw, &m); e != nil {
			return nil, Error(ports.ErrStateCorrupt)
		}
		v := ports.ReviewMemberConfig{ID: m.ID, Agent: m.Agent.agent(), AllowedKinds: m.Allowed, SessionMode: m.Session, Checklist: m.Checklist}
		if v.Agent.Kind == "" {
			v.Agent.Kind = m.Kind
		}
		r.Members = append(r.Members, v)
	}
	if codec != nil {
		if err := bindReviewer(codec, r); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// bindReviewer adds digest fields to an already decoded reviewer.
func bindReviewer(codec ports.ContractCodec, r *ports.ReviewerConfig) error {
	canonical, err := codec.CanonicalJSON(r.Document)
	if err != nil {
		return err
	}
	r.Digest = Digest(canonical)
	if len(r.Members) == 0 {
		return nil
	}
	panel, err := Decode[Object](string(r.Document))
	if err != nil {
		return err
	}
	members := Get[[]Object](panel, "members")
	if len(members) != len(r.Members) {
		return Error(ports.ErrStateCorrupt)
	}
	for i, member := range members {
		_, r.Members[i].ConfigSHA, err = EffectiveReviewMember(codec, panel, member)
		if err != nil {
			return err
		}
	}
	return nil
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
