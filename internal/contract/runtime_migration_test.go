package contract

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestRuntimeReviewSchemaAndFieldDiagnostics(t *testing.T) {
	doc, err := ReviewSchema(false, false)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := parseObject(doc, ports.ErrInvalidEvidence)
	if err != nil {
		t.Fatal(err)
	}
	prop := schema["properties"].(object)
	finding := prop["findings"].(object)["items"].(object)["properties"].(object)
	for field, want := range map[string][]any{
		"severity": {"blocker", "major", "minor", "nit"}, "category": {"security", "correctness", "architecture", "tests", "scope", "docs"},
	} {
		if !slices.Equal(finding[field].(object)["enum"].([]any), want) {
			t.Fatalf("bad %s schema: %v", field, finding[field])
		}
	}
	for _, tc := range []struct{ field, good, bad string }{{"id", "F_1", "has space"}, {"lines", "L1-L10", "1-10"}} {
		re := fullPattern(finding[tc.field].(object)["pattern"].(string))
		if !re.MatchString(tc.good) || re.MatchString(tc.bad) {
			t.Fatalf("bad %s pattern: %s", tc.field, re)
		}
	}
	if n, _ := finding["file"].(object)["maxLength"].(json.Number).Int64(); n != 1024 {
		t.Fatalf("bad file length: %d", n)
	}
	for _, name := range []string{"checked_items", "residual_risks"} {
		item := prop[name].(object)["items"].(object)
		min, _ := item["minLength"].(json.Number).Int64()
		max, _ := item["maxLength"].(json.Number).Int64()
		if item["type"] != "string" || min != 1 || max != 8192 {
			t.Fatalf("bad list items: %v", item)
		}
	}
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
