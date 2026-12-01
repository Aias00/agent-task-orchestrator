package contract

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func regressionPanel(count int) object {
	members := make([]any, count)
	for i := range members {
		members[i] = object{"id": fmt.Sprintf("member-%d", i), "agent": object{"kind": "codex"}, "timeout_seconds": 30}
	}
	return object{"members": members}
}

func regressionSpec(t *testing.T, reviewer object, limits object) (ports.FrozenSpec, ports.SpecNormalization, error) {
	t.Helper()
	raw, err := parseObject(fixture(t, "core", "spec-input.json"), ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	raw["reviewer"] = reviewer
	for k, v := range limits {
		raw["worker_contract"].(object)[k] = v
	}
	doc, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = parseObject(doc, ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := freezeTask(raw, ports.Repository{Root: "/fixture/repo", Key: "/fixture/repo.git"}, fixtureBase, fixtureTree, false, false, nil)
	return spec, ports.SpecNormalization{Source: ports.SpecSource{RawSpec: doc}}, err
}

func TestReviewPanelBoundsAndPreviewProvenance(t *testing.T) {
	for _, n := range []int{2, 8} {
		p := regressionPanel(n)
		delete(p["members"].([]any)[0].(object), "timeout_seconds")
		spec, req, err := regressionSpec(t, p, nil)
		if err != nil {
			t.Fatal(err)
		}
		view, err := ValidationPreview(spec, req)
		if err != nil {
			t.Fatal(err)
		}
		var preview struct {
			Reviewer struct {
				Policy, Execution string
				Members           []map[string]any
			}
		}
		if err := json.Unmarshal(view, &preview); err != nil {
			t.Fatal(err)
		}
		group := preview.Reviewer
		if group.Policy != "all" || group.Execution != "sequential" || len(group.Members) != n {
			t.Fatalf("unexpected panel: %s", view)
		}
		first, second := group.Members[0], group.Members[1]
		if _, ok := first["timeout_seconds"]; ok || first["timeout_source"] != nil || second["timeout_source"] != "spec" || second["timeout_seconds"] != float64(30) {
			t.Fatalf("bad timeout provenance: %s", view)
		}
	}
}

func TestReviewPanelRejectsInvalidMemberAndGroupFields(t *testing.T) {
	tests := []struct {
		group bool
		key   string
		value any
	}{
		{true, "policy", "majority"}, {true, "agent", object{"kind": "codex"}}, {true, "timeout_seconds", 60}, {true, "max_review_rounds", true}, {true, "max_review_rounds", 51},
		{false, "id", "../x"}, {false, "id", "member-1"}, {false, "timeout_seconds", true}, {false, "max_review_rounds", 2}, {false, "design_docs", []any{}},
		{false, "agent", object{"kind": "cursor"}}, {false, "agent", object{"kind": "codex_acpx", "model": "x"}}, {false, "allowed_kinds", []any{"agy"}},
	}
	invalid := []object{regressionPanel(1), regressionPanel(9)}
	for _, tc := range tests {
		p := regressionPanel(2)
		target := p
		if !tc.group {
			target = p["members"].([]any)[0].(object)
		}
		target[tc.key] = tc.value
		invalid = append(invalid, p)
	}
	acp := regressionPanel(2)
	member := acp["members"].([]any)[0].(object)
	member["agent"] = object{"kind": "codex_acpx"}
	member["session_mode"] = "require_resume"
	invalid = append(invalid, acp)
	for _, p := range invalid {
		if _, _, err := regressionSpec(t, p, nil); err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
			t.Fatalf("accepted or misclassified %v: %v", p, err)
		}
	}
}

func TestReviewLegacySingleDocumentAndDigest(t *testing.T) {
	reviewer := object{"agent": object{"kind": "codex"}}
	spec, req, err := regressionSpec(t, reviewer, nil)
	if err != nil {
		t.Fatal(err)
	}
	var norm object
	if err := json.Unmarshal(spec.Document, &norm); err != nil {
		t.Fatal(err)
	}
	expected := object{"agent": object{"kind": "codex"}, "allowed_kinds": []any{"codex"}, "session_mode": "fresh_only", "max_review_rounds": float64(10), "checklist": []any{}, "design_docs": []any{}}
	if !reflect.DeepEqual(norm["reviewer"], expected) || expectedSHA(spec.Document) != spec.Digest {
		t.Fatalf("legacy spec changed: %s %s", spec.Document, spec.Digest)
	}
	view, err := ValidationPreview(spec, req)
	if err != nil {
		t.Fatal(err)
	}
	var preview object
	if err := json.Unmarshal(view, &preview); err != nil {
		t.Fatal(err)
	}
	if _, ok := preview["reviewer"]; ok {
		t.Fatalf("unexpected panel view: %s", view)
	}
	reviewer["timeout_seconds"] = 300
	modified, _, err := regressionSpec(t, reviewer, nil)
	if err != nil || modified.Digest == spec.Digest {
		t.Fatalf("timeout not bound: %s %v", modified.Document, err)
	}
}

func TestReviewAndNoProgressLimitsBindOnlyExplicitFields(t *testing.T) {
	reviewer := func() object { return object{"agent": object{"kind": "claude"}} }
	baseline, _, err := regressionSpec(t, reviewer(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Worker map[string]any `json:"worker_contract"`
	}
	if err := json.Unmarshal(baseline.Document, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Worker["max_no_progress_rounds"]; ok {
		t.Fatal("absent optional limit changed the contract")
	}
	for _, tc := range []struct {
		key string
		max int
	}{{"max_review_rounds", 50}, {"max_no_progress_rounds", 10}} {
		for _, v := range []any{1, tc.max, 0, tc.max + 1, true, 1.5, "2", nil} {
			cfg, limits := reviewer(), object{}
			if tc.key == "max_review_rounds" {
				cfg[tc.key] = v
			} else {
				limits[tc.key] = v
			}
			spec, _, err := regressionSpec(t, cfg, limits)
			n, integer := v.(int)
			if integer && n >= 1 && n <= tc.max {
				if err != nil {
					t.Fatal(err)
				}
				actual := spec.Reviewer.MaxRounds
				if tc.key == "max_no_progress_rounds" {
					actual = *spec.Contract.MaxNoProgress
				}
				if actual != n || spec.Digest == baseline.Digest {
					t.Fatalf("limit %s=%v not bound", tc.key, v)
				}
			} else if err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
				t.Fatalf("invalid %s=%v: %v", tc.key, v, err)
			}
		}
	}
}
