package presentation

import (
	"testing"
)

func TestParentRuntimeEvidenceKeepsUnknownUsageAndGroupsFinalIncidents(t *testing.T) {
	worker := MemberRuntimeEvidence{Task: "worker", Document: []byte(`{
		"usage":{"input_tokens":5,"native_cost":1.25,"currency":"USD","historical_unknown":false},
		"incidents":[{"fingerprint":"same","latest_event":3,"first_seen":1,"last_seen":3,"occurrences":2}]
	}`)}
	final := MemberRuntimeEvidence{Task: "final", Final: true, Document: []byte(`{
		"usage":{"input_tokens":20},
		"incidents":[{"fingerprint":"same","latest_event":4,"first_seen":2,"last_seen":4,"occurrences":1}],
		"incidents_truncated":true
	}`)}
	report := ParentRuntimeEvidence("parent", []MemberRuntimeEvidence{worker, final})
	usage := report["usage"].(map[string]any)
	if usage["input_tokens"] != int64(5) || usage["native_cost"] != 1.25 || usage["currency"] != "USD" {
		t.Fatalf("incorrect worker totals: %v", usage)
	}
	incidents := report["incidents"].([]*groupedIncident)
	if len(incidents) != 1 || incidents[0].Occurrences != 3 || len(incidents[0].Evidence) != 2 || report["incidents_truncated"] != true {
		t.Fatalf("incorrect grouped incidents: %+v", report)
	}
	report = ParentRuntimeEvidence("parent", []MemberRuntimeEvidence{worker, {Task: "offline"}, final})
	if report["usage"].(map[string]any)["input_tokens"] != nil {
		t.Fatalf("missing child evidence produced a complete total: %v", report)
	}
}

func TestParentRuntimeEvidenceKeepsExactTokensAndIndependentIncidents(t *testing.T) {
	report := ParentRuntimeEvidence("parent", []MemberRuntimeEvidence{
		{Task: "worker", Document: []byte(`{"usage":{"input_tokens":9007199254740993,"native_cost":2}}`)},
		{Task: "final", Final: true, Document: []byte(`{"incidents":[{"fingerprint":"fixture","latest_event":9,"first_seen":1,"last_seen":2,"occurrences":1}]}`)},
	})
	usage := report["usage"].(map[string]any)
	incidents := report["incidents"].([]*groupedIncident)
	if usage["input_tokens"] != int64(9007199254740993) || usage["currency"] != nil || len(incidents) != 1 {
		t.Fatalf("invalid report: %#v", report)
	}
}
