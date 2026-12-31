package contract

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRepairChecklistLegacyAndNew(t *testing.T) {
	old := ports.Finding{ID: "R13", Severity: "blocker", RequiredFix: "读取未确认时隐藏旧内容并禁用写入，恢复相同绑定后使用原键重试，撤权或绑定变化时清除。确认只落账一次。"}
	current := ports.Finding{ID: "R15", Severity: "blocker", RequiredFix: "item denial | app.go#clear | clear stale drafts, including receipts\nitem denial | app.go#abort | abort pending writes\noriginal direct\nvariant expanded"}
	note := ports.Finding{ID: "A1", Severity: "major", RequiredFix: "advisory"}
	items := RepairItems([]ports.Finding{old, note, current})
	if len(items) != 8 || items[2].ID != "R13:3" || items[2].Requirement != "撤权或绑定变化时清除" ||
		items[4].ID != "R15:1" || items[6].ID != "R15:original" || items[7].ID != "R15:variant" ||
		!slices.Equal(items[4:], RepairItems([]ports.Finding{current})) {
		t.Fatalf("unstable items: %+v", items)
	}
	verdict := &ports.ReviewVerdict{Verdict: "request_changes", Findings: []ports.Finding{current}, CheckedItems: []string{"criterion access\nrule deny\noriginal case fail | denial | app.go#clear | stale\nvariant case fail | denial | app.go#abort | ran"}}
	if err := ValidateReviewScope(verdict, []ports.Criterion{{ID: "access"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	verdict.Findings[0].RequiredFix = strings.TrimPrefix(current.RequiredFix, "item ")
	if err := ValidateReviewScope(verdict, []ports.Criterion{{ID: "access"}}, nil, nil); err == nil {
		t.Fatal("unstructured new fix accepted")
	}
}

func TestRepairWorkerWire(t *testing.T) {
	for _, strict := range []bool{false, true} {
		for _, count := range []int{0, 2} {
			doc, err := WorkerResultSchema(strict, count)
			var schema struct {
				Required   []string
				Properties map[string]json.RawMessage
			}
			if err != nil || json.Unmarshal(doc, &schema) != nil || slices.Contains(schema.Required, "repair_checks") != (count > 0) || (schema.Properties["repair_checks"] != nil) != (count > 0) {
				t.Fatalf("wrong schema: %s, %v", doc, err)
			}
		}
	}
	const base = `{"status":"completed","summary":"done","blocker":"","next_step":"","repair_checks":[{"item_id":"R13:1","verified":true,"path":"tests/input.go","lines":"L4-L6","observation":"reauthorized with empty draft"}]}`
	valid := func(ports.WorkerRepairCheck) bool { return true }
	items := []ports.RepairItem{{ID: "R13:1", Requirement: "clear drafts"}}
	for _, tc := range []struct {
		from, to string
		want     bool
	}{
		{"done", "done", true}, {"R13:1", "R13:2", false}, {"true", "false", false}, {"L4-L6", "L0", false}, {"L4-L6", "L6-L4", false}, {"tests/input.go", "../outside", false}, {"tests/input.go", ".env", false}, {"reauthorized with empty draft", " ", false}, {"true", "null", false},
	} {
		result, err := ValidateWorkerResult([]byte(strings.Replace(base, tc.from, tc.to, 1)))
		if err != nil || !result.Reported {
			t.Fatalf("lost transport receipt: %v", err)
		}
		if _, got := RepairCoverage(items, result.RepairChecks, valid); (got == "") != tc.want {
			t.Fatalf("%+v: %v", tc, got)
		}
	}
	w, _ := ValidateWorkerResult([]byte(base))
	_, dup := RepairCoverage(items, append(w.RepairChecks, w.RepairChecks...), valid)
	_, absent := RepairCoverage(items, nil, valid)
	if dup == "" || absent == "" {
		t.Fatal("duplicate or missing item accepted")
	}
	if _, err := ValidateWorkerResult([]byte(strings.Replace(base, "reauthorized with empty draft", "Authorization: Bearer short", 1))); err == nil {
		t.Fatal("credential in evidence accepted")
	}
}

func TestRepairCoverageReportsEveryGapTogether(t *testing.T) {
	items := []ports.RepairItem{{ID: "A:1"}, {ID: "A:2"}, {ID: "A:3"}, {ID: "B:1"}}
	check := func(id string) ports.WorkerRepairCheck {
		return ports.WorkerRepairCheck{ItemID: id, Verified: true, Path: "test.go", Lines: "L1", Observation: "verified transition"}
	}
	checks := []ports.WorkerRepairCheck{check("A:2"), check("A:2"), check("A:3"), check("B:1"), check("unknown-payload")}
	accepted, why := RepairCoverage(items, checks, func(c ports.WorkerRepairCheck) bool { return c.ItemID != "A:3" })
	if len(accepted) != 1 || accepted[0].ItemID != "B:1" || strings.Contains(why, "unknown-payload") {
		t.Fatalf("%v: %s", accepted, why)
	}
	for _, part := range []string{"missing repair items: A:1", "duplicate repair items: A:2", "A:3", "unexpected item IDs"} {
		if !strings.Contains(why, part) {
			t.Errorf("%q missing from %s", part, why)
		}
	}
}
