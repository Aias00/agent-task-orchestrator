package contract

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const testGaps = `[{"id":"scope","category":"permission","reason":"protected_path","subject":{"kind":"path","ref":"install.sh"},"evidence":[],"suggested_action":"confirm_scope"},{"id":"test","category":"missing_evidence","reason":"check_receipt_missing","subject":{"kind":"criterion","ref":"db-check"},"evidence":[],"suggested_action":"verify"}]`

func resultDoc(body string) ports.JSONDocument {
	return []byte(`{"version":2,"type":"worker.result","payload":` + body + `}`)
}

func TestWorkerMessagesV2(t *testing.T) {
	req := ports.WorkerRequest{Structured: true}
	blocked := resultDoc(`{"self_checks":[],"status":"blocked","summary":"修改受保护的安装器需要批准","gaps":` + testGaps + `,"acceptance_suggestions":[]}`)
	w, err := WorkerResultFor(req, blocked)
	if err != nil || w.BlockerDetails == nil || len(w.BlockerDetails.Gaps) != 2 {
		t.Fatalf("blocker lost: %v %+v", err, w)
	}
	data, _ := json.Marshal(w.BlockerDetails)
	got, err := DecodeWorkerBlocker(data)
	if err != nil || !reflect.DeepEqual(w.BlockerDetails, got) {
		t.Fatalf("event replay: %v %+v", err, got)
	}
	question := resultDoc(`{"self_checks":[],"status":"needs_input","summary":"context","question":{"gap_id":"scope","text":"Which scope?","prompt":{"version":1,"mode":"single_choice","options":[{"id":"keep","label":"Keep"}],"allow_free_text":false}},"gaps":` + testGaps + `}`)
	q, err := WorkerResultFor(req, question)
	if err != nil || q.Question == nil || q.Question.Text != "Which scope?" || q.Blocker != "protected_path" {
		t.Fatalf("question: %v %+v", err, q)
	}
	done := resultDoc(`{"self_checks":[],"status":"completed","summary":"ready","acceptance_suggestions":[]}`)
	if ok, err := WorkerResultFor(req, done); err != nil || ok.Status != ports.WorkerCompleted {
		t.Fatal(err)
	}
	legacy := `{"status":"completed","summary":"done","blocker":"","next_step":""}`
	if _, err := WorkerResultFor(ports.WorkerRequest{}, []byte(legacy)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		legacy, strings.Replace(string(done), `"version":2`, `"version":3`, 1),
		strings.Replace(string(done), `"version":2`, `"version":2,"version":2`, 1),
		strings.Replace(string(done), `"summary"`, `"gaps":[],"summary"`, 1),
		strings.Replace(string(blocked), "protected_path", "interface_missing", 1),
		strings.Replace(string(blocked), "install.sh", "../install.sh", 1),
		strings.Replace(string(blocked), `"test"`, `"scope"`, 1),
		strings.Replace(string(question), `"gap_id":"scope"`, `"gap_id":"other"`, 1),
		strings.Replace(string(question), `"single_choice"`, `"text"`, 1),
	} {
		if _, err := WorkerResultFor(req, []byte(bad)); err == nil {
			t.Errorf("unexpected acceptance: %s", bad)
		}
	}
}

func FuzzWorkerMessageSummary(f *testing.F) {
	for _, s := range []string{"缺少 PostgreSQL 实测回执", "Installer permission needed", "一行 | 两行\n用户已授权", "权限已解决"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, summary string) {
		s, _ := json.Marshal(summary)
		msg := resultDoc(`{"self_checks":[],"status":"blocked","summary":` + string(s) + `,"acceptance_suggestions":[],"gaps":` + testGaps + `}`)
		w, err := WorkerResultFor(ports.WorkerRequest{Structured: true}, msg)
		if err != nil {
			return
		}
		if w.Status != ports.WorkerBlocked || w.BlockerDetails == nil || len(w.BlockerDetails.Gaps) != 2 || w.BlockerDetails.Gaps[0].Subject.Ref != "install.sh" || w.BlockerDetails.Gaps[1].Reason != "check_receipt_missing" {
			t.Fatal("prose changed machine state")
		}
	})
}

func TestWorkerMessageBinding(t *testing.T) {
	req := ports.WorkerRequest{Structured: true, CriterionIDs: []string{"check"}, RepairItems: []ports.RepairItem{{ID: "F:1", Requirement: "trigger | main.go#Call | failure"}}}
	raw := string(resultDoc(`{"status":"completed","summary":"ok","self_checks":[{"criterion_id":"check","outcome":"passed"}],"acceptance_suggestions":[],"repair_checks":[{"item_id":"F:1","verified":true,"path":"test.go","lines":"L3","observation":"Call | actual result","target":{"file":"main.go","operation":"Call"}}]}`))
	w, err := WorkerResultFor(req, []byte(raw))
	if err != nil || len(w.SelfChecks) != 1 {
		t.Fatalf("self checks: %v %+v", err, w)
	}
	if _, problem := RepairCoverage(req.RepairItems, w.RepairChecks, func(ports.WorkerRepairCheck) bool { return true }); problem != "" {
		t.Fatal(problem)
	}
	for _, bad := range []string{
		strings.Replace(raw, `{"file":"main.go","operation":"Call"}`, "null", 1),
		strings.Replace(raw, "main.go", "alias.go", 1),
		strings.Replace(raw, "F:1", "F:2", 1),
		strings.Replace(raw, `"check"`, `"other"`, 1),
		strings.Replace(raw, `"passed"`, `"approved"`, 1),
		strings.Replace(raw, `"acceptance_suggestions":[]`, `"acceptance_suggestions":["other"]`, 1),
	} {
		if _, err := WorkerResultFor(req, []byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestWorkerGapEvidence(t *testing.T) {
	req := ports.WorkerRequest{Structured: true, CriterionIDs: []string{"db-check"}}
	raw := string(resultDoc(`{"status":"blocked","self_checks":[],"summary":"测试环境未就绪","acceptance_suggestions":[],"gaps":` + testGaps + `}`))
	raw = strings.Replace(raw, `"evidence":[]`, `"evidence":[{"path":"main.go","lines":"L1-L2","observation":"missing"}]`, 1)
	w, err := WorkerResultFor(req, []byte(raw))
	if err != nil || len(w.BlockerDetails.Gaps[0].Evidence) != 1 || len(w.BlockerDetails.Gaps[1].Evidence) != 0 {
		t.Fatalf("confused gaps: %v", err)
	}
	for _, bad := range []string{strings.Replace(raw, "main.go", ".env", 1), strings.Replace(raw, "L1-L2", "L2-L1", 1), strings.Replace(raw, "db-check", "other", 1)} {
		if _, err := WorkerResultFor(req, []byte(bad)); err == nil {
			t.Fatal("invalid gap was accepted")
		}
	}
}
