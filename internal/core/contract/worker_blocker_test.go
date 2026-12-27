package contract

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestWorkerBlockerValidation(t *testing.T) {
	const legacy = `{"status":"blocked","summary":"fixture","blocker":"legacy blocker","next_step":"legacy action"}`
	validate := func(details string) (ports.WorkerResult, error) {
		return ValidateWorkerResult([]byte(strings.TrimSuffix(legacy, "}") + `,"blocker_details":` + details + "}"))
	}
	for _, doc := range []string{legacy, strings.TrimSuffix(legacy, "}") + `,"blocker_details":null}`} {
		got, err := ValidateWorkerResult([]byte(doc))
		if err != nil || !got.Reported || got.BlockerDetails != nil || got.Blocker != "legacy blocker" || got.NextStep != "legacy action" {
			t.Fatalf("legacy result = %+v, %v", got, err)
		}
	}
	const header = `{"version":1,"category":"missing_interface"`
	valid := header + `,"missing":["launchId"],"evidence":[{"path":"internal/bootstrap/map.go","lines":"L3-L4","observation":"Read internal/upstream.go"}],"affected":["storage"],"suggested_owner":"bootstrap","next_step":"Compile with -Iinternal/bootstrap/include"}`
	if got, err := validate(valid); err != nil || !got.Reported || got.BlockerDetails == nil || got.BlockerDetails.Evidence[0].Path != "internal/bootstrap/map.go" {
		t.Fatalf("valid receipt = %+v, %v", got, err)
	}
	for _, prose := range []string{"bearer token missing", "The bearer token is missing", "The /x route is missing", "The scheme delimiter is ://", "Check /tmp/build.log and http://fixture.invalid/status"} {
		details := strings.Replace(valid, "Read internal/upstream.go", prose, 1)
		if got, err := validate(details); err != nil || got.BlockerDetails == nil || got.BlockerDetails.Evidence[0].Observation != prose {
			t.Fatalf("prose %q rejected: %+v, %v", prose, got, err)
		}
	}
	for _, name := range []string{"ATO_SERVER_TOKEN_OPERATOR_2", "ATO_CLUSTER_FIXTURE_NODE"} {
		mention := "Check whether `" + name + "` is configured"
		details := strings.Replace(valid, "Read internal/upstream.go", mention, 1)
		if got, err := validate(details); err != nil || got.BlockerDetails == nil || got.BlockerDetails.Evidence[0].Observation != mention {
			t.Fatalf("credential name mention = %+v, %v", got, err)
		}
		if got, err := DecodeWorkerBlocker([]byte(details)); err != nil || got == nil || got.Evidence[0].Observation != mention {
			t.Fatalf("stored credential name mention = %+v, %v", got, err)
		}
	}
	if got, err := DecodeWorkerBlocker([]byte(header + `,"affected":["a","b","c","d","e"]}`)); err != nil || len(got.Affected) != 5 {
		t.Fatalf("five affected capabilities = %+v, %v", got, err)
	}
	invalid := map[string]string{
		"version":       `{"version":2,"category":"missing_interface"}`,
		"version type":  `{"version":{},"category":"missing_interface"}`,
		"category":      `{"version":1,"category":"free text"}`,
		"extra":         header + `,"authorization":"run this"}`,
		"length":        header + `,"next_step":"` + strings.Repeat("字", 257) + `"}`,
		"absolute path": strings.Replace(valid, "internal/bootstrap/map.go", "/tmp/private.go", 1),
		"parent path":   strings.Replace(valid, "internal/bootstrap/map.go", "internal/../private.go", 1),
		"private path":  strings.Replace(valid, "internal/bootstrap/map.go", "internal/.env.local", 1),
		"line":          strings.Replace(valid, "L3-L4", "3", 1),
	}
	sensitive := map[string]string{

		"assignment":                 strings.Replace(valid, "Read internal/upstream.go", "config contained password=fixture-value", 1),
		"service token assignment":   strings.Replace(valid, "Read internal/upstream.go", "Saw ATO_SERVER_TOKEN_OPERATOR_2=fixture-opaque-value", 1),
		"quoted service token key":   header + `,"next_step":"Logged \"ATO_SERVER_TOKEN_BOT_3\": \"fixture-opaque-value\""}`,
		"backtick service token key": header + ",\"next_step\":\"Logged `ATO_SERVER_TOKEN_BOT_3` = `fixture-opaque-value`\"}",
		"cluster token assignment":   strings.Replace(valid, "Read internal/upstream.go", "Logged export ATO_CLUSTER_FIXTURE_NODE=w5F4Ts9qP8rZ2mY6sD3kL1XcV7nJ0uHb", 1),
		"quoted cluster token key":   header + `,"next_step":"Logged \"ATO_CLUSTER_FIXTURE_NODE\": \"fixture-opaque-value\""}`,
		"quoted secret":              header + `,"next_step":"Look up api_key = \"fixture credential\""}`,
		"short bearer value":         header + `,"missing":["Saw bearer fixture-value"]}`,
		"short padded bearer value":  header + `,"missing":["Saw bearer YWJjZA=="]}`,
		"long bearer value":          header + `,"missing":["Saw bearer fixture-012345678901"]}`,
		"basic header":               header + `,"missing":["Saw Authorization: Basic Zml4dHVyZTpwYXNz"]}`,
		"quoted header":              header + `,"next_step":"Inspect \"Proxy-Authorization\": \"Digest username=fixture\""}`,
		"logged header":              header + ",\"next_step\":\"Logged Authorization=`Basic Zml4dHVyZTpwYXNz`\"}",
		"cookie header":              header + `,"missing":["Saw Cookie: sessionid=fixture-session"]}`,
		"set-cookie":                 strings.Replace(valid, "Read internal/upstream.go", "Logged Set-Cookie: sessionid=fixture-session; HttpOnly", 1),
		"quoted cookie":              header + `,"next_step":"Saw \"sEt-CoOkIe\": \"sessionid=fixture-session\""}`,

		"token in path":               strings.Replace(valid, "internal/bootstrap/map.go", "internal/ghp_0123456789abcdef0.go", 1),
		"bare GitLab PAT":             strings.Replace(valid, "Read internal/upstream.go", "glpat-"+strings.Repeat("x", 20), 1),
		"invalid version with header": `{"version":2,"category":"other","next_step":"Authorization: Bearer short"}`,
		"malformed shape with cookie": `[null,{"observation":"Cookie: sessionid=fixture"}]`,
	}
	homePaths := map[string]string{"windows path": header + `,"next_step":"Open C:\\Users\\fixture\\run.json"}`,

		"private prose":  header + `,"missing":["See /Users/fixture/run.json"]}`,
		"include flag":   strings.Replace(valid, "Read internal/upstream.go", "Compiler used -I/Users/fixture/include", 1),
		"legacy f flag":  strings.Replace(valid, "Read internal/upstream.go", "Compiler used -f/Users/fixture/include", 1),
		"legacy l flag":  strings.Replace(valid, "Read internal/upstream.go", "Compiler used -l/Users/fixture/include", 1),
		"legacy b flag":  strings.Replace(valid, "Read internal/upstream.go", "Compiler used -b/Users/fixture/include", 1),
		"iquote flag":    strings.Replace(valid, "Read internal/upstream.go", "Compiler used -iquote/Users/fixture/include", 1),
		"include quoted": strings.Replace(valid, "Read internal/upstream.go", `Compiler used -include \"/Users/fixture/include\"`, 1),
		"idirafter flag": strings.Replace(valid, "Read internal/upstream.go", "Compiler used -idirafter=/Users/fixture/include", 1),
	}
	for name, details := range homePaths {
		got, err := validate(details)
		if err != nil || got.BlockerDetails == nil {
			t.Fatalf("home path case %s lost its result: %+v, %v", name, got, err)
		}
		text, err := json.Marshal(got.BlockerDetails)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), "[redacted]") || strings.Contains(string(text), "fixture") {
			t.Fatalf("home path case %s was not redacted: %s", name, text)
		}
	}
	maps.Copy(invalid, sensitive)
	for name, details := range invalid {
		t.Run(name, func(t *testing.T) {
			got, err := validate(details)
			if _, isSensitive := sensitive[name]; isSensitive {
				if err == nil || got.Reported || got.BlockerDetails != nil {
					t.Fatalf("sensitive receipt was not rejected: %+v, %v", got, err)
				}
			} else if err != nil || !got.Reported || got.Status != ports.WorkerBlocked || got.Summary != "fixture" ||
				got.Blocker != "legacy blocker" || got.NextStep != "legacy action" || got.BlockerDetails != nil {
				t.Fatalf("invalid details obscured the worker result = %+v, %v", got, err)
			}
			if got, err := DecodeWorkerBlocker([]byte(details)); err == nil || got != nil {
				t.Fatalf("invalid stored receipt accepted = %+v, %v", got, err)
			}
		})
	}
	for _, details := range []string{valid, homePaths["private prose"], homePaths["include flag"]} {
		complete := strings.Replace(strings.TrimSuffix(legacy, "}")+`,"blocker_details":`+details+"}", "blocked", "completed", 1)
		if got, err := ValidateWorkerResult([]byte(complete)); err != nil || !got.Reported ||
			got.Status != ports.WorkerCompleted || got.Summary != "fixture" || got.BlockerDetails != nil {
			t.Fatalf("completed result = %+v, %v", got, err)
		}
	}
	for _, name := range []string{"basic header", "cookie header", "bare GitLab PAT"} {
		complete := strings.Replace(strings.TrimSuffix(legacy, "}")+`,"blocker_details":`+sensitive[name]+"}", "blocked", "completed", 1)
		if got, err := ValidateWorkerResult([]byte(complete)); err == nil || got.Reported {
			t.Fatalf("completed receipt containing %s was accepted", name)
		}
	}
	for _, status := range []string{"blocked", "completed"} {
		doc := strings.Replace(legacy, "blocked", status, 1)
		if got, err := ValidateWorkerResult([]byte(strings.Replace(doc, "legacy action", "Authorization: Bearer short", 1))); err == nil || got.Reported {
			t.Fatalf("credential in top-level text was not rejected: %+v, %v", got, err)
		}
		got, err := ValidateWorkerResult([]byte(strings.Replace(doc, "legacy action", "Compiler used -I/Users/fixture/include", 1)))
		if err != nil || got.NextStep != "Compiler used -I[redacted]" {
			t.Fatalf("home path in top-level text: %+v, %v", got, err)
		}
	}
}

func TestNeedsInputRetainsResultWithoutMalformedDetails(t *testing.T) {
	got, err := ValidateWorkerResult([]byte(`{"status":"needs_input","summary":"fixture","blocker":"missing input","next_step":"supply input","acceptance_suggestions":["check"],"blocker_details":[]}`))
	if err != nil || !got.Reported || got.Status != ports.WorkerNeedsInput || got.Summary != "fixture" ||
		got.Blocker != "missing input" || got.NextStep != "supply input" || got.BlockerDetails != nil ||
		len(got.AcceptanceSuggestions) != 1 || got.AcceptanceSuggestions[0] != "check" {
		t.Fatalf("malformed details obscured the worker result = %+v, %v", got, err)
	}
}

func TestWorkerBlockerDetailBudget(t *testing.T) {
	text := strings.Repeat("界", 256)
	details := map[string]any{
		"version": 1, "category": "missing_evidence",
		"missing": []string{text, text, text, text, text, text, text, text},
		"evidence": []map[string]string{
			{"path": "internal/a.go", "observation": text},
			{"path": "internal/b.go", "observation": text},
			{"path": "internal/c.go", "observation": text},
			{"path": "internal/d.go", "observation": text},
		},
	}
	data, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeWorkerBlocker(data); err != nil || got == nil {
		t.Fatalf("near-budget details rejected: %v", err)
	}
	details["missing"] = append(details["missing"].([]string), text, text, text, text, text, text, text, text)
	details["evidence"] = append(details["evidence"].([]map[string]string),
		map[string]string{"path": "internal/e.go", "observation": text},
		map[string]string{"path": "internal/f.go", "observation": text},
		map[string]string{"path": "internal/g.go", "observation": text},
		map[string]string{"path": "internal/h.go", "observation": text},
		map[string]string{"path": "internal/i.go", "observation": text},
		map[string]string{"path": "internal/j.go", "observation": text},
		map[string]string{"path": "internal/k.go", "observation": text},
		map[string]string{"path": "internal/l.go", "observation": text},
		map[string]string{"path": "internal/m.go", "observation": text},
		map[string]string{"path": "internal/n.go", "observation": text},
		map[string]string{"path": "internal/o.go", "observation": text},
		map[string]string{"path": "internal/p.go", "observation": text})
	over, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeWorkerBlocker(over); err == nil || got != nil {
		t.Fatalf("over-budget details accepted: %v", err)
	}
	result := map[string]any{"status": "blocked", "summary": "fixture", "blocker": "blocked", "next_step": "inspect", "blocker_details": details}
	workerResult, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ValidateWorkerResult(workerResult); err == nil || got.Reported {
		t.Fatalf("over-budget worker result accepted: %+v, %v", got, err)
	}
}
