package presentation

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewCoverageIsOptionalAndMemberScoped(t *testing.T) {
	const item = "criterion access\nrule Hide protected data\noriginal case pass | 401 | details | hidden in replay" +
		"\nvariant case fail | 404 | open form | draft visible in replay || case unverified | late reply | cache | no trace || case not_applicable | read only | submit | no action"
	wantCases := []reportedCase{
		{"original", "pass", "401", "details", "hidden in replay"},
		{"variant", "fail", "404", "open form", "draft visible in replay"},
		{"variant", "unverified", "late reply", "cache", "no trace"},
		{"variant", "not_applicable", "read only", "submit", "no action"},
	}
	quoted, _ := json.Marshal(item)
	panel, _ := json.Marshal(map[string]string{"text": item, "member_id": "reader"})
	member := "reader"
	for _, tc := range []struct {
		section ports.ReviewSection
		raw     ports.JSONDocument
		req     ports.ReviewsRequest
		want    string
	}{
		{ports.ReviewCheckedItems, quoted, ports.ReviewsRequest{ReviewID: new(int64(1))}, ""},
		{ports.ReviewCheckedItems, panel, ports.ReviewsRequest{GroupID: new(int64(2))}, member},
		{"revised_checked_items", quoted, ports.ReviewsRequest{GroupID: new(int64(2)), MemberID: &member}, member},
	} {
		page := ports.ReviewPage{Section: tc.section, Items: []ports.JSONDocument{tc.raw}}
		doc := ReviewDetails(page, tc.req, "task")
		checks, _ := doc["reported_coverage"].([]reportedCheck)
		if len(checks) != 1 || checks[0].MemberID != tc.want || checks[0].CriterionID != "access" ||
			checks[0].Rule != "Hide protected data" || !slices.Equal(checks[0].Cases, wantCases) {
			t.Fatalf("unexpected coverage for %s: %+v", tc.section, checks)
		}
	}
	page := ports.ReviewPage{Section: ports.ReviewCheckedItems, Items: []ports.JSONDocument{
		[]byte(`"legacy prose"`), []byte(`"recheck old resolved\nrule check\noriginal passed\nmissing variant"`),
	}}
	doc := ReviewDetails(page, ports.ReviewsRequest{ReviewID: new(int64(1))}, "task")
	if doc["reported_coverage"] != nil || len(doc["items"].([]ports.JSONDocument)) != 2 {
		t.Fatal("unstructured evidence must remain available without inferring coverage")
	}
}

func TestReviewCoverageKeepsProseAndAmbiguousCasesIntact(t *testing.T) {
	const original = "case pass | 401 | details | hidden"
	const variant = "case fail | 404 | form | visible"
	for _, item := range []string{
		"criterion access\nrule hide\noriginal hidden after 401\nvariant open form hidden",
		"criterion access\nrule hide\noriginal " + original + "\nvariant " + variant + " || case pass | missing evidence",
		"recheck denied resolved\nrule hide\noriginal " + original + "\nvariant " + variant,
	} {
		raw, _ := json.Marshal(item)
		page := ports.ReviewPage{Section: ports.ReviewCheckedItems, Items: []ports.JSONDocument{raw}}
		checks := reportedCoverage(page, ports.ReviewsRequest{ReviewID: new(int64(1))})
		if len(checks) != 1 || checks[0].Cases != nil || checks[0].Original == "" || checks[0].Variant == "" {
			t.Fatalf("unexpected case interpretation: %+v", checks)
		}
	}
}
