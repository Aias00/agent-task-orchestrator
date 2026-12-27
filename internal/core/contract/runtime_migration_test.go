package contract

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRuntimeReviewFieldDiagnostics(t *testing.T) {
	good := func() object {
		return object{"id": "F_1", "severity": "blocker", "category": "correctness", "file": "app.py", "lines": "L1", "title": "Title", "evidence": "Evidence", "required_fix": "Fix"}
	}
	result := func(findings ...any) object {
		return object{"verdict": "request_changes", "summary": "Summary", "findings": findings, "checked_items": []any{}, "residual_risks": []any{}}
	}
	check := func(input object, field string) {
		t.Helper()
		data, err := Encode(input)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ValidateReviewVerdict(data, false)
		if field == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || PublicError(err).Code != ports.ErrInvalidEvidence || !strings.Contains(err.Error(), field) {
			t.Fatalf("expected %q diagnostic, got %v", field, err)
		}
	}
	for field, invalid := range map[string]any{"id": "bad id", "severity": "critical", "category": "other", "file": "../escape",
		"lines": "L0", "title": "  ", "evidence": "\x00", "required_fix": 5} {
		f := good()
		f[field] = invalid
		check(result(f), "findings[0]."+field)
	}
	f := good()
	f["file"] = strings.Repeat("a", 1025)
	check(result(f), "findings[0].file")
	check(result(good(), good()), "duplicate id")
	empty := result()
	empty["findings"] = []any{}
	check(empty, "requires at least one blocker")
	for field, invalid := range map[string]any{"verdict": "approve", "summary": " ", "findings": object{},
		"checked_items": []string{""}, "residual_risks": []string{" "}, "extra": 1} {
		input := result(good())
		input[field] = invalid
		detail := field
		switch field {
		case "checked_items", "residual_risks":
			detail += "[0]"
		case "extra":
			detail = "exactly these fields"
		}
		check(input, detail)
	}
	input := result(good())
	input["summary"] = strings.Repeat("中", 8192)
	check(input, "")
}
