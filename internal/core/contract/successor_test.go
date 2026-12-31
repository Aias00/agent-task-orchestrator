package contract

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestSuccessorFreezeRoleOnly(t *testing.T) {
	permit := SHA256([]byte("authorization"))
	spec, _, err := regressionSpec(t, object{"agent": object{"kind": "codex"}, "allowed_kinds": []any{"codex", "claude"}}, object{"max_attempts": 4})
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(spec.Document)
	replacement := bytes.Replace(spec.Reviewer.Document, []byte(`"kind":"codex"`), []byte(`"kind":"claude"`), 1)
	c := SuccessorChange{Agent: ports.JSONDocument(`{"kind":"claude","model":"selected"}`), Reviewer: replacement}
	frozen, err := FreezeSuccessor(spec, spec.Reviewer, c, permit)
	if err != nil {
		t.Fatal(err)
	}
	if len(frozen.Changes) != 2 || frozen.Changes[0].Path != "worker_contract.agent" || frozen.Changes[1].Path != "reviewer.agent" ||
		!ValidSHA(frozen.DiffSHA) || frozen.PreviousSpec != spec.Digest || frozen.PreviousReviewer != spec.Reviewer.Digest ||
		frozen.Spec.Contract.MaxAttempts != 4 || frozen.Spec.Contract.Agent.Kind != ports.ProviderClaude ||
		frozen.Reviewer.Agent.Kind != ports.ProviderClaude || frozen.Spec.Reviewer.Digest != frozen.Reviewer.Digest ||
		!bytes.Equal(original, spec.Document) || SHA256(original) != spec.Digest {
		t.Fatalf("role diff %+v", frozen.Changes)
	}
	for _, field := range frozen.Changes {
		if field.Authorization != permit || field.BeforeSHA != SHA256(field.Before) || field.AfterSHA != SHA256(field.After) || field.BeforeSHA == field.AfterSHA {
			t.Fatalf("audit %+v", field)
		}
	}
	// Replaying a proposed execution document against the old digest is
	// forbidden even if it is another syntactically valid frozen contract.
	raw, err := parseObject(spec.Document, ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"scope", "authorization", "acceptance", "max_attempts", "permissions", "sandbox", "agent"} {
		work := raw["worker_contract"].(object)
		original, present := work[key]
		work[key] = "replacement"
		forged := spec
		forged.Document, err = Encode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = FreezeSuccessor(forged, spec.Reviewer, c, permit); err == nil {
			t.Errorf("forged %s", key)
		}
		if present {
			work[key] = original
		} else {
			delete(work, key)
		}
	}
	for _, replacement := range []string{
		`{"kind":"codex","max_attempts":10}`, `{"kind":"codex","authorization":"other"}`,
		`{"kind":"codex","transport":"unknown"}`, `{"kind":"claude","model":null}`,
		`{"kind":"claude","kind":"codex"}`, `null`, `{"kind":"missing"}`,
	} {
		if _, err := FreezeSuccessor(spec, spec.Reviewer, SuccessorChange{Agent: ports.JSONDocument(replacement)}, permit); err == nil {
			t.Fatalf("accepted %s", replacement)
		}
	}
	for _, key := range []string{"allowed_kinds", "max_review_rounds", "auto_rework_limit", "design_docs", "checklist", "session_mode", "unknown"} {
		cfg := map[string]any{}
		if err = json.Unmarshal(c.Reviewer, &cfg); err != nil {
			t.Fatal(err)
		}
		cfg[key] = map[string]any{"max_review_rounds": 15, "auto_rework_limit": 4, "allowed_kinds": []string{"codex", "agy", "claude"},
			"session_mode": "resume_if_supported", "checklist": []string{"replacement"}, "design_docs": []any{object{"path": "scope.md", "sha256": permit}}}[key]
		tampered, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = FreezeSuccessor(spec, spec.Reviewer, SuccessorChange{Agent: c.Agent, Reviewer: tampered}, permit); err == nil {
			t.Errorf("accepted %s", key)
		}
	}
	if _, err = FreezeSuccessor(spec, spec.Reviewer, c, ""); err == nil {
		t.Fatal("missing authorization")
	}
}

func TestSuccessorPanelEffectiveOverride(t *testing.T) {
	panel := regressionPanel(2)
	for _, v := range panel["members"].([]any) {
		v.(object)["allowed_kinds"] = []string{"codex", "claude"}
	}
	spec, _, err := regressionSpec(t, panel, nil)
	if err != nil {
		t.Fatal(err)
	}
	change := SuccessorChange{Agent: ports.JSONDocument(`{"kind":"codex","model":"next"}`)}
	change.Reviewer = bytes.Replace(spec.Reviewer.Document, []byte(`"kind":"codex"`), []byte(`"kind":"claude"`), 1)
	authorization := SHA256([]byte("authorization"))
	got, err := FreezeSuccessor(spec, spec.Reviewer, change, authorization)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Changes) != 2 || got.Changes[1].Path != "reviewer.members[member-0].agent" ||
		got.Reviewer.Members[0].ConfigSHA == spec.Reviewer.Members[0].ConfigSHA ||
		!reflect.DeepEqual(got.Reviewer.Members[1], spec.Reviewer.Members[1]) {
		t.Fatal("incorrect panel derivation")
	}
	change.Reviewer = nil
	derived, err := FreezeSuccessor(spec, got.Reviewer, change, authorization)
	if err != nil || derived.Reviewer.Digest != got.Reviewer.Digest || derived.Spec.Reviewer.Digest != spec.Reviewer.Digest {
		t.Fatalf("override %v", err)
	}
	change.Reviewer = bytes.Replace(got.Reviewer.Document, []byte("member-0"), []byte("replacement"), 1)
	if _, err = FreezeSuccessor(spec, spec.Reviewer, change, authorization); err == nil {
		t.Fatal("renamed panel member")
	}
	single, _, err := regressionSpec(t, object{"agent": object{"kind": "codex"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	change.Reviewer = bytes.Replace(single.Reviewer.Document, []byte(`"kind":"codex"`), []byte(`"kind":"claude"`), 1)
	if _, err = FreezeSuccessor(single, single.Reviewer, change, authorization); err == nil {
		t.Fatal("agent outside allowed kinds")
	}
}
