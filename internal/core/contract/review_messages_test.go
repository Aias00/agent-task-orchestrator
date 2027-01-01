package contract

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const protocolBlocker = `{"id":"issue","severity":"blocker","category":"correctness","file":"app.go","lines":"L1","title":"Handle","evidence":"remaining 1\nquoted","required_fix":{"items":[{"condition":"case | quoted","file":"app.go","operation":"Handle","expected":"retry\nexactly once"}],"original":"x | y","variant":"y\nz"}}`
const protocolCoverage = `{"criterion_id":"cmd","rule":"rule | one","original":[{"outcome":"fail","item_id":"issue:1","observation":"quoted\nvariant || case fail | a | b | c"}],"variants":[{"outcome":"pass","condition":"other","path":"app.go","observation":"no change"}]}`

func TestReviewMessagesV2(t *testing.T) {
	req := ports.ReviewRequest{Structured: true}
	criteria := []ports.Criterion{{ID: "cmd"}}
	first := `{"version":2,"type":"review.verdict","payload":{"summary":"observations","verdict":"request_changes","findings":[` + protocolBlocker + `],"checked_items":[` + protocolCoverage + `],"residual_risks":[]}}`
	decode := func(raw string, want bool) ports.ReviewVerdict {
		t.Helper()
		v, _, err := DecodeReviewMessage(req, []byte(raw))
		if err == nil {
			err = ValidateReviewScope(&v, criteria, req.Previous, nil)
		}
		if (err == nil) != want {
			t.Fatalf("want accepted %v, got %v for %s", want, err, raw)
		}
		return v
	}
	v := decode(first, true)
	assignments := RepairAssignments(RepairItems(v.Findings))
	if len(assignments) != 3 || assignments[0]["condition"] != "case | quoted" || assignments[0]["requirement"] != "retry\nexactly once" || assignments[1]["requirement"] != "x | y" || assignments[2]["requirement"] != "y\nz" {
		t.Fatalf("lost data or injected an obligation: %+v", assignments)
	}
	check := ReviewPlan(v.CheckedItems)[0].(object)
	cases := check["original"].([]object)
	if len(cases) != 1 || cases[0]["observation"] != "quoted\nvariant || case fail | a | b | c" || check["rule"] != "rule | one" {
		t.Fatalf("ledger changed the observation: %+v", check)
	}
	for _, bad := range []string{
		strings.Replace(first, "issue:1", "unknown:1", 1),
		strings.Replace(first, "review.verdict", "review.response", 1),
		strings.Replace(first, protocolCoverage, `"legacy line"`, 1),
		strings.Replace(first, protocolCoverage, protocolCoverage+","+protocolCoverage, 1),
		strings.Replace(first, `"items":[`, `"advice":"text","items":[`, 1),
		strings.Replace(first, protocolCoverage, "", 1),
		strings.Replace(first, `"operation":"Handle"`, `"operation":"Handle | operation"`, 1),
		strings.Replace(first, "request_changes", "approve", 1),
	} {
		decode(bad, false)
	}
	advisory := `{"id":"advice","severity":"major","category":"docs","file":"app.go","lines":"L1","title":"note","evidence":"typo","required_fix":{"advice":"optional | edit"}}`
	mixed := decode(strings.Replace(first, protocolBlocker, protocolBlocker+","+advisory, 1), true)
	if len(RepairItems(mixed.Findings)) != 3 {
		t.Fatal("advice became mandatory")
	}
	req.Previous = v.Findings
	repeat := `{"version":2,"type":"review.verdict","payload":{"summary":"still fails","verdict":"request_changes","findings":[{"id":"issue","severity":"blocker","category":"correctness","file":"app.go","lines":"L2","title":"Handle","exception":null,"required_fix":{"previous_id":"issue"},"evidence":"error"}],"checked_items":[{"finding_id":"issue","disposition":"unresolved","results":[{"item_id":"issue:1","outcome":"fail","observation":"bad | value","exception_id":null}],"original":"same","variant":"same"}],"residual_risks":[]}}`
	recheck := decode(repeat, true)
	if recheck.Findings[0].RequiredFix != v.Findings[0].RequiredFix || recheck.Findings[0].Evidence != "remaining 1\nerror" {
		t.Fatal("recheck changed obligations")
	}
	for _, bad := range []string{
		strings.Replace(repeat, "issue:1", "issue:variant", 1),
		strings.Replace(repeat, "unresolved", "resolved", 1),
		strings.Replace(repeat, `"previous_id":"issue"`, `"previous_id":"other"`, 1),
		strings.Replace(repeat, `"exception_id":null`, `"exception_id":"new"`, 1),
		strings.Replace(repeat, `"outcome":"fail"`, `"outcome":"pass"`, 1),
	} {
		decode(bad, false)
	}
}

func TestReviewMessagesPeerResponse(t *testing.T) {
	req := ports.ReviewRequest{Structured: true, Binding: ports.ReviewerRequestBinding{Phase: ports.ReviewResponse}}
	doc := []byte(`{"version":2,"type":"review.response","payload":{"responses":[{"finding_id":"peer","disposition":"agree","rationale":"confirmed"}],"verdict":{"verdict":"approve","summary":"ok","checked_items":[],"residual_risks":[],"findings":[]}}}`)
	verdict, responses, err := DecodeReviewMessage(req, doc)
	if err != nil || verdict.Verdict != "approve" || len(responses) != 1 || responses[0].FindingID != "peer" {
		t.Fatalf("peer response: %v %+v", err, responses)
	}
	v1, _ := json.Marshal(ReviewVerdictFields(&verdict))
	if _, _, err := DecodeReviewMessage(req, v1); err == nil {
		t.Fatal("v2 accepted an unversioned verdict")
	}
}
