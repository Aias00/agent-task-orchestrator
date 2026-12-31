package contract

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// A new failure references the finding and its one-based repair item. No
// second copy of the condition or operation is supplied by the reviewer.
func reviewMessageSchema(response, assessments, recheck bool) object {
	text := stringRule(1, 8192, "")
	short := stringRule(1, blockerTextMax, "")
	id := stringRule(1, 140, "")
	target := closed(object{"condition": short, "file": stringRule(1, 1024, ""), "operation": short, "expected": text})
	fixes := []object{
		closed(object{"items": arrayRule(target, 1, 128), "original": short, "variant": short}),
		closed(object{"advice": text}),
	}
	if recheck {
		fixes = append(fixes, closed(object{"previous_id": memberRule}))
	}
	finding := object{"id": memberRule, "severity": choice(severityChoices...), "category": choice(categoryChoices...),
		"file": stringRule(1, 1024, ""), "lines": stringRule(1, 8192, pattern(linePattern)),
		"title": text, "evidence": text, "required_fix": object{"anyOf": fixes}}
	var check object
	if recheck {
		exception := closed(object{"kind": choice("regression", "security", "authorization", "data_integrity"), "criterion_id": memberRule,
			"cause": text, "reproduction": text, "impact": text})
		finding["exception"] = object{"anyOf": []object{exception, {"type": "null"}}}
		row := closed(object{"item_id": id, "outcome": choice("pass", "fail", "gap"), "observation": text,
			"exception_id": object{"anyOf": []object{memberRule, {"type": "null"}}}})
		check = closed(object{"finding_id": memberRule, "disposition": choice("resolved", "unresolved", "variant", "unverified"),
			"results": arrayRule(row, 1, 128), "original": text, "variant": text})
	} else {
		entry := object{"anyOf": []object{
			closed(object{"outcome": choice("pass", "not_applicable", "unverified"), "condition": short, "path": text, "observation": text}),
			closed(object{"outcome": choice("fail"), "item_id": id, "observation": text}),
		}}
		check = closed(object{"criterion_id": memberRule, "rule": text, "original": arrayRule(entry, 1, 128), "variants": arrayRule(entry, 1, 128)})
	}
	list := arrayRule(text, 0, 128)
	props := object{"verdict": choice(verdictChoices...), "summary": text, "findings": arrayRule(closed(finding), 0, 128),
		"checked_items": arrayRule(check, 0, 128), "residual_risks": list}
	if assessments {
		assessment := closed(object{"conclusion": choice(assessmentChoices...), "summary": text})
		props["assessments"] = closed(object{"requirements": assessment, "code_quality": assessment, "missing_evidence": list})
	}
	if !response {
		return messageSchema("review.verdict", closed(props))
	}
	reply := closed(object{"finding_id": memberRule, "disposition": choice(dispositionChoices...), "rationale": text})
	return messageSchema("review.response", closed(object{"responses": arrayRule(reply, 0, 128), "verdict": closed(props)}))
}

func ReviewSchemaFor(req ports.ReviewRequest) (ports.JSONDocument, error) {
	response := req.Binding.Phase == ports.ReviewResponse
	if !req.Structured {
		return ReviewSchema(response, req.AssessmentsRequired)
	}
	return Encode(reviewMessageSchema(response, req.AssessmentsRequired, slices.ContainsFunc(req.Previous, IsBlockingFinding)))
}

// Only the compatibility projection uses the legacy separators. Escape them
// in data so a label or an observation cannot create another row or header.
const encodedCell = "@v2:"

func reviewCell(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	if !strings.ContainsAny(s, "\r\n|") && strings.TrimSpace(s) == s && !strings.HasPrefix(s, encodedCell) && !strings.HasPrefix(s, "remaining ") {
		return s
	}
	raw, _ := json.Marshal(s)
	return encodedCell + strings.ReplaceAll(string(raw), "|", `\u007c`)
}

// Decode only our own canonical escaping when presenting a ledger field.
// Never interpret the decoded text as a directive or another ledger record.
func displayCell(s string) string {
	var value string
	if raw, ok := strings.CutPrefix(s, encodedCell); ok && json.Unmarshal([]byte(raw), &value) == nil && reviewCell(value) == s {
		return value
	}
	return s
}

type reviewItem struct {
	Condition string
	File      string
	Operation string
	Expected  string
}
type wireFinding struct {
	ID, Severity, Category, File, Lines, Title, Evidence string
	Fix                                                  struct {
		Items                     []reviewItem
		Original, Variant, Advice string
		PreviousID                string `json:"previous_id"`
	} `json:"required_fix"`
	Exception *struct {
		Kind, Cause, Reproduction, Impact string
		CriterionID                       string `json:"criterion_id"`
	}
}

type caseReport struct {
	Outcome, Observation, Condition, Path string
	ItemID                                string `json:"item_id"`
	ExceptionID                           string `json:"exception_id"`
}

type initialCoverage struct {
	CriterionID        string `json:"criterion_id"`
	Rule               string
	Original, Variants []caseReport
}
type followupCoverage struct {
	FindingID                      string `json:"finding_id"`
	Disposition, Original, Variant string
	Results                        []caseReport
}

// Convert at the provider boundary to the existing immutable review ledger.
// Host scope, file existence, panel, and acceptance checks still run on it.
func DecodeReviewMessage(req ports.ReviewRequest, doc ports.JSONDocument) (ports.ReviewVerdict, []ports.FindingResponse, error) {
	var empty ports.ReviewVerdict
	response := req.Binding.Phase == ports.ReviewResponse
	old := map[string]ports.Finding{}
	for _, f := range req.Previous {
		if IsBlockingFinding(f) {
			old[f.ID] = f
		}
	}
	payload, err := messagePayload(doc, reviewMessageSchema(response, req.AssessmentsRequired, len(old) > 0))
	if err != nil {
		return empty, nil, reviewErr("receipt", "invalid v2 shape or message type")
	}
	body := payload
	if response {
		body = payload["verdict"].(object)
	}
	raw, err := Encode(body)
	if err != nil {
		return empty, nil, err
	}
	var report struct {
		Findings []wireFinding
		Checks   []json.RawMessage `json:"checked_items"`
	}
	if err = json.Unmarshal(raw, &report); err != nil {
		return empty, nil, reviewErr("receipt", "invalid report")
	}
	paths := map[string]repairPath{}
	remaining := map[string][]string{}
	checks := make([]any, 0, len(report.Checks))
	if len(old) > 0 {
		for _, row := range report.Checks {
			var check followupCoverage
			if json.Unmarshal(row, &check) != nil {
				return empty, nil, reviewErr("checked_items", "invalid recheck")
			}
			line, pending, e := check.render(old[check.FindingID])
			if e != nil {
				return empty, nil, e
			}
			remaining[check.FindingID] = pending
			checks = append(checks, line)
		}
	}
	entries := make([]any, 0, len(report.Findings))
	for _, f := range report.Findings {
		entry, e := f.render(paths, old, remaining)
		if e != nil {
			return empty, nil, e
		}
		entries = append(entries, entry)
	}
	if len(old) == 0 {
		seen := map[string]bool{}
		for _, row := range report.Checks {
			var check initialCoverage
			if json.Unmarshal(row, &check) != nil {
				return empty, nil, reviewErr("checked_items", "invalid check")
			}
			line, e := check.render(paths, seen)
			if e != nil {
				return empty, nil, e
			}
			checks = append(checks, line)
		}
		for _, f := range report.Findings {
			if f.Severity != "blocker" {
				continue
			}
			for i := range f.Fix.Items {
				if !seen[fmt.Sprintf("%s:%d", f.ID, i+1)] {
					return empty, nil, reviewErr("checked_items", "missing failed case for a blocking item")
				}
			}
		}
	}
	body["findings"], body["checked_items"] = entries, checks
	if response {
		encoded, err := Encode(payload)
		if err != nil {
			return empty, nil, err
		}
		return ValidateReviewResponse(encoded, nil, req.AssessmentsRequired)
	}
	v, err := reviewVerdict(body, req.AssessmentsRequired)
	return v, nil, err
}

func (f wireFinding) render(paths map[string]repairPath, old map[string]ports.Finding, remaining map[string][]string) (object, error) {
	bad := func(reason string) (object, error) { return nil, reviewErr("required_fix", reason) }
	if strings.TrimSpace(f.Evidence) == "" {
		return bad("missing evidence")
	}
	entry := object{"id": f.ID, "severity": f.Severity, "category": f.Category, "file": f.File, "lines": f.Lines, "title": f.Title, "evidence": f.Evidence}
	if prior, ok := old[f.ID]; ok {
		if f.Fix.PreviousID != f.ID || f.Severity != "blocker" || f.Exception != nil || len(remaining[f.ID]) == 0 {
			return bad("repeated blocker needs its previous ID and failed items")
		}
		entry["required_fix"] = prior.RequiredFix
		entry["evidence"] = "remaining " + strings.Join(remaining[f.ID], ",") + "\n" + f.Evidence
		return entry, nil
	}
	if strings.HasPrefix(strings.TrimSpace(f.Evidence), "remaining ") || strings.HasPrefix(f.Evidence, encodedCell) {
		entry["evidence"] = reviewCell(f.Evidence)
	}
	if f.Fix.PreviousID != "" {
		return bad("unknown previous finding")
	}
	if e := f.Exception; e != nil {
		if f.Severity != "blocker" {
			return bad("only a new blocker can be an exception")
		}
		if strings.TrimSpace(e.Impact) == "" || strings.TrimSpace(e.Cause) == "" || strings.TrimSpace(e.Reproduction) == "" {
			return bad("missing exception detail")
		}
		entry["evidence"] = fmt.Sprintf("exception %s %s\ncause %s\nreproduction %s\nimpact %s", e.Kind, e.CriterionID, reviewCell(e.Cause), reviewCell(e.Reproduction), reviewCell(e.Impact)+" "+reviewCell(f.Evidence))
	} else if len(old) > 0 && f.Severity == "blocker" {
		return bad("new blocker on recheck requires an exception")
	}
	if len(f.Fix.Items) == 0 {
		if f.Severity == "blocker" {
			return bad("blocker needs repair items")
		}
		entry["required_fix"] = reviewCell(f.Fix.Advice)
		return entry, nil
	}
	lines := make([]string, 0, len(f.Fix.Items)+2)
	for i, item := range f.Fix.Items {
		condition, expected := reviewCell(item.Condition), reviewCell(item.Expected)
		if strings.ContainsAny(item.Operation+item.File, "\r\n|#") {
			return bad("invalid target")
		}
		line := condition + " | " + item.File + "#" + item.Operation + " | " + expected
		target, ok := parseRepairPath(line)
		if !ok {
			return bad("invalid repair path or empty condition or expectation")
		}
		paths[fmt.Sprintf("%s:%d", f.ID, i+1)] = target
		lines = append(lines, "item "+line)
	}
	lines = append(lines, "original "+reviewCell(f.Fix.Original), "variant "+reviewCell(f.Fix.Variant))
	entry["required_fix"] = strings.Join(lines, "\n")
	return entry, nil
}

func (c initialCoverage) render(paths map[string]repairPath, seen map[string]bool) (string, error) {
	lines := []string{"criterion " + c.CriterionID, "rule " + reviewCell(c.Rule)}
	for i, group := range [][]caseReport{c.Original, c.Variants} {
		var rows []string
		for _, r := range group {
			p := repairPath{reviewCell(r.Condition), reviewCell(r.Path)}
			if r.Outcome == "fail" {
				var ok bool
				p, ok = paths[r.ItemID]
				if !ok || seen[r.ItemID] {
					return "", reviewErr("item_id", "unknown or duplicate failed item")
				}
				seen[r.ItemID] = true
			}
			if p.condition == "" || p.target == "" || strings.TrimSpace(r.Observation) == "" {
				return "", reviewErr("checked_items", "blank case detail")
			}
			rows = append(rows, "case "+r.Outcome+" | "+p.condition+" | "+p.target+" | "+reviewCell(r.Observation))
		}
		lines = append(lines, []string{"original ", "variant "}[i]+strings.Join(rows, " || "))
	}
	return strings.Join(lines, "\n"), nil
}

func (c followupCoverage) render(f ports.Finding) (string, []string, error) {
	bad := func() (string, []string, error) {
		return "", nil, reviewErr("recheck", "expected exactly one result per frozen numbered item")
	}
	if f.ID == "" || strings.TrimSpace(c.Original) == "" || strings.TrimSpace(c.Variant) == "" {
		return bad()
	}
	items := RepairItems([]ports.Finding{f})
	a, b, fixed := repairCases(f)
	if fixed {
		items = items[:len(items)-2]
	}
	if len(c.Results) != len(items) {
		return bad()
	}
	results := map[string]caseReport{}
	for _, r := range c.Results {
		if _, duplicate := results[r.ItemID]; duplicate {
			return bad()
		}
		results[r.ItemID] = r
	}
	var rows, failures []string
	for i, item := range items {
		r, ok := results[item.ID]
		if !ok || strings.TrimSpace(r.Observation) == "" {
			return bad()
		}
		name := "legacy"
		if p, scoped := parseRepairPath(item.Requirement); scoped {
			name = p.condition + " | " + p.target
		}
		observation := reviewCell(r.Observation)
		if r.ExceptionID != "" {
			if prior := remainingOrdinals(f); r.Outcome != "fail" || prior == nil || slices.Contains(prior, strconv.Itoa(i+1)) {
				return bad()
			}
			observation = "exception " + r.ExceptionID + " | " + observation
		} else if r.Outcome == "fail" {
			failures = append(failures, strconv.Itoa(i+1))
		}
		rows = append(rows, fmt.Sprintf("%d %s | %s | %s", i+1, r.Outcome, name, observation))
	}
	original, variant := reviewCell(c.Original), reviewCell(c.Variant)
	if fixed {
		original = a + " | " + original
		variant = b + " | " + variant
	}
	return fmt.Sprintf("recheck %s %s\nrule %s\noriginal %s\nvariant %s", f.ID, c.Disposition, strings.Join(rows, " || "), original, variant), failures, nil
}

// ReviewReferences reads frozen ledger records for dispatch. Historical
// free-form evidence is never used to infer outcomes or grant permission.
func ReviewReferences(findings []ports.Finding) []map[string]any {
	rows := make([]map[string]any, 0, len(findings))
	for _, f := range findings {
		row := map[string]any{"id": f.ID, "severity": f.Severity, "category": f.Category, "title": f.Title, "file": f.File, "lines": f.Lines, "evidence": displayCell(f.Evidence)}
		if !IsBlockingFinding(f) {
			row["advice"] = displayCell(f.RequiredFix)
		} else {
			row["items"] = RepairAssignments(RepairItems([]ports.Finding{f}))
			if ordinals := remainingOrdinals(f); ordinals != nil {
				ids := make([]string, len(ordinals))
				for i, n := range ordinals {
					ids[i] = f.ID + ":" + n
				}
				row["remaining_item_ids"] = ids
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// ReviewPlan decodes the version-one ledger's explicit labels only.
// Keep older free-form checks as reference text with no inferred status.
func ReviewPlan(checks []string) []any {
	rows := make([]any, 0, len(checks))
	for _, text := range checks {
		check, ok := ParseReviewCheck(text)
		if !ok {
			rows = append(rows, object{"legacy_text": text})
			continue
		}
		if check.CriterionID == "" {
			rows = append(rows, check)
			continue
		}
		rows = append(rows, object{"criterion_id": check.CriterionID, "rule": displayCell(check.Rule), "original": planCases(check.Original), "variants": planCases(check.Variant)})
	}
	return rows
}

func planCases(text string) []object {
	var cases []object
	for _, row := range strings.Split(text, " || ") {
		fields := strings.Split(row, " | ")
		if len(fields) != 4 || !slices.Contains([]string{"case fail", "case pass", "case unverified", "case not_applicable"}, fields[0]) {
			return []object{{"legacy_text": text}}
		}
		cases = append(cases, object{"outcome": strings.TrimPrefix(fields[0], "case "), "condition": displayCell(fields[1]), "path": displayCell(fields[2]), "observation": displayCell(fields[3])})
	}
	return cases
}
