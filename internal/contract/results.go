package contract

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/text/cases"
)

var verdictChoices = []string{"approve", "request_changes", "blocked"}
var severityChoices = []string{"blocker", "major", "minor", "nit"}
var categoryChoices = []string{"security", "correctness", "architecture", "tests", "scope", "docs"}
var assessmentChoices = []string{"pass", "fail", "needs_evidence"}
var dispositionChoices = []string{"agree", "disagree", "needs_evidence"}
var findingFields = []string{"id", "severity", "file", "lines", "category", "title", "evidence", "required_fix"}
var verdictFields = []string{"verdict", "summary", "findings", "checked_items", "residual_risks"}

const linePattern = `L[1-9][0-9]*(?:-L[1-9][0-9]*)?`

var lineRE = fullPattern(linePattern)

func ReviewSchema(response, assessmentsRequired bool) (ports.JSONDocument, error) {
	finding := object{}
	for _, key := range findingFields {
		finding[key] = stringRule(1, 8192, "")
	}
	finding["id"], finding["file"], finding["lines"] = memberRule, stringRule(1, 1024, ""), stringRule(1, 8192, pattern(linePattern))
	finding["severity"], finding["category"] = choice(severityChoices...), choice(categoryChoices...)
	list := arrayRule(stringRule(1, 8192, ""), 0, 128)
	props := object{"verdict": choice(verdictChoices...), "summary": stringRule(1, 8192, ""),
		"findings": arrayRule(schema(finding, findingFields...), 0, 128), "checked_items": list, "residual_risks": list}
	required := verdictFields
	if assessmentsRequired {
		assessment := schema(object{"conclusion": choice(assessmentChoices...), "summary": stringRule(1, 8192, "")}, "conclusion", "summary")
		props["assessments"] = schema(object{"requirements": assessment, "code_quality": assessment, "missing_evidence": list},
			"requirements", "code_quality", "missing_evidence")
		required = append(slices.Clone(required), "assessments")
	}
	verdict := schema(props, required...)
	if !response {
		return Encode(verdict)
	}
	reply := schema(object{"finding_id": memberRule, "disposition": choice(dispositionChoices...), "rationale": stringRule(1, 8192, "")},
		"finding_id", "disposition", "rationale")
	return Encode(schema(object{"responses": arrayRule(reply, 0, 128), "verdict": verdict}, "responses", "verdict"))
}

func ValidateWorkerResult(doc ports.JSONDocument) (ports.WorkerResult, error) {
	var out ports.WorkerResult
	raw, err := parseObject(doc, ports.ErrInvalidEvidence)
	if err != nil {
		return out, err
	}
	if !hasFields(raw, []string{"status", "summary", "blocker", "next_step"}, []string{"acceptance_suggestions", "blocker_details"}) {
		return out, Error(ports.ErrInvalidEvidence, nil)
	}
	status, _ := raw["status"].(string)
	// Completed outcomes never consume blocker details. Continue screening
	// their credentials, but ignore compiler paths in the discarded field.
	if status == string(ports.WorkerCompleted) {
		if workerTextMatches(raw["blocker_details"], credential.Contains) {
			return out, Error(ports.ErrInvalidEvidence, nil)
		}
		delete(raw, "blocker_details")
	}
	if containsSensitiveWorkerText(raw) {
		return out, Error(ports.ErrInvalidEvidence, nil)
	}
	summary, summaryOK := raw["summary"].(string)
	blocker, blockerOK := raw["blocker"].(string)
	next, nextOK := raw["next_step"].(string)
	if !slices.Contains([]string{"completed", "blocked", "needs_input"}, status) ||
		!summaryOK || utf8.RuneCountInString(summary) > 8192 || strings.TrimFunc(summary, whitespace) == "" ||
		!blockerOK || utf8.RuneCountInString(blocker) > 4096 || !nextOK || utf8.RuneCountInString(next) > 4096 {
		return out, Error(ports.ErrInvalidEvidence, nil)
	}
	var suggestions []string
	if value, exists := raw["acceptance_suggestions"]; exists {
		var ok bool
		suggestions, ok = textList(value, 16, ValidToken, true)
		if !ok {
			return out, Error(ports.ErrInvalidEvidence, nil)
		}
	}
	result := ports.WorkerResult{AcceptanceSuggestions: suggestions, Status: ports.WorkerStatus(status), Summary: summary, Blocker: blocker, NextStep: next, Reported: true}
	if details := raw["blocker_details"]; details != nil {
		result.BlockerDetails, _ = workerBlockerDetails(details)
	}
	return result, nil
}

func ValidateReviewVerdict(doc ports.JSONDocument, assessmentsRequired bool) (ports.ReviewVerdict, error) {
	raw, err := parseObject(doc, ports.ErrInvalidEvidence)
	if err != nil {
		return ports.ReviewVerdict{}, err
	}
	return reviewVerdict(raw, assessmentsRequired)
}

func reviewErr(field, rule string) error {
	return ErrorDetail(ports.ErrInvalidEvidence, nil, field+": "+rule)
}

func reviewText(v any, max int) (string, bool) {
	s, ok := v.(string)
	return s, ok && validChars(s, 1, max) && strings.TrimFunc(s, whitespace) != ""
}

func reviewList(v any, field string) ([]string, error) {
	items, ok := v.([]any)
	if !ok || len(items) > 128 {
		return nil, reviewErr(field, "must be an array of at most 128 items")
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		s, ok := reviewText(item, 8192)
		if !ok {
			return nil, reviewErr(fmt.Sprintf("%s[%d]", field, i), "must be nonblank text of 1..8192 characters")
		}
		out = append(out, s)
	}
	return out, nil
}

func reviewVerdict(raw object, assessmentsRequired bool) (ports.ReviewVerdict, error) {
	var out ports.ReviewVerdict
	_, hasAssessments := raw["assessments"]
	fields := verdictFields
	if assessmentsRequired || hasAssessments {
		fields = append(slices.Clone(fields), "assessments")
	}
	if !hasFields(raw, fields, nil) {
		return out, reviewErr("receipt", "must contain exactly these fields: "+strings.Join(fields, ", "))
	}
	out.Verdict, _ = raw["verdict"].(string)
	if !slices.Contains(verdictChoices, out.Verdict) {
		return out, reviewErr("verdict", "must be approve, request_changes, or blocked")
	}
	var ok bool
	out.Summary, ok = reviewText(raw["summary"], 8192)
	if !ok {
		return out, reviewErr("summary", "must be nonblank text of 1..8192 characters")
	}
	findings, ok := raw["findings"].([]any)
	if !ok || len(findings) > 128 {
		return out, reviewErr("findings", "must be an array of at most 128 items")
	}
	out.Findings = make([]ports.Finding, 0, len(findings))
	blocker := false
	seen := make(map[string]bool)
	for i, item := range findings {
		f, _ := item.(object)
		prefix := fmt.Sprintf("findings[%d]", i)
		if !hasFields(f, findingFields, nil) {
			return out, reviewErr(prefix, "must contain exactly "+strings.Join(findingFields, ", "))
		}
		var finding ports.Finding
		fields := []*string{&finding.ID, &finding.Severity, &finding.File, &finding.Lines, &finding.Category,
			&finding.Title, &finding.Evidence, &finding.RequiredFix}
		for j, field := range findingFields {
			maximum := 8192
			if field == "file" {
				maximum = 1024
			}
			s, ok := reviewText(f[field], maximum)
			if !ok {
				return out, reviewErr(prefix+"."+field, "must be bounded nonblank text")
			}
			*fields[j] = s
		}
		if !ValidToken(finding.ID) {
			return out, reviewErr(prefix+".id", "must be a valid finding ID")
		}
		if seen[finding.ID] {
			return out, reviewErr(prefix+".id", "duplicate id")
		}
		seen[finding.ID] = true
		if !slices.Contains(severityChoices, finding.Severity) {
			return out, reviewErr(prefix+".severity", "must be one of: "+strings.Join(severityChoices, ", "))
		}
		if !slices.Contains(categoryChoices, finding.Category) {
			return out, reviewErr(prefix+".category", "must be one of: "+strings.Join(categoryChoices, ", "))
		}
		if !cleanReviewPath(finding.File) {
			return out, reviewErr(prefix+".file", "must be a repository-relative path")
		}
		if !lineRE.MatchString(finding.Lines) {
			return out, reviewErr(prefix+".lines", "must use L1 or L1-L2 format with positive line numbers")
		}
		var err error
		finding.Document, err = Encode(f)
		if err != nil {
			return out, err
		}
		out.Findings = append(out.Findings, finding)
		blocker = blocker || finding.Severity == "blocker"
	}
	if blocker && out.Verdict == "approve" {
		return out, reviewErr("verdict", "approve must not contain blocker findings")
	}
	if !blocker && out.Verdict == "request_changes" {
		return out, reviewErr("verdict", "request_changes requires at least one blocker finding")
	}
	var err error
	out.CheckedItems, err = reviewList(raw["checked_items"], "checked_items")
	if err != nil {
		return out, err
	}
	out.Risks, err = reviewList(raw["residual_risks"], "residual_risks")
	if err != nil {
		return out, err
	}
	if hasAssessments {
		out.Assessments, err = parseAssessments(raw["assessments"])
	}
	return out, err
}

func cleanReviewPath(path string) bool {
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, "-") || strings.ContainsRune(path, '\\') {
		return false
	}
	return !slices.ContainsFunc(strings.Split(path, "/"), func(part string) bool { return part == "" || part == "." || part == ".." })
}

func parseAssessments(value any) (*ports.ReviewAssessments, error) {
	raw, _ := value.(object)
	if !hasFields(raw, []string{"requirements", "code_quality", "missing_evidence"}, nil) {
		return nil, reviewErr("assessments", "must contain exactly requirements, code_quality, missing_evidence")
	}
	out := &ports.ReviewAssessments{}
	needsEvidence := false
	for i, field := range []string{"requirements", "code_quality"} {
		entry, _ := raw[field].(object)
		conclusion, _ := entry["conclusion"].(string)
		summary, ok := reviewText(entry["summary"], 8192)
		if !hasFields(entry, []string{"conclusion", "summary"}, nil) || !ok || !slices.Contains(assessmentChoices, conclusion) {
			return nil, reviewErr("assessments."+field, "requires a valid conclusion and summary")
		}
		*[]*ports.Assessment{&out.Requirements, &out.CodeQuality}[i] = ports.Assessment{Conclusion: conclusion, Summary: summary}
		needsEvidence = needsEvidence || conclusion == "needs_evidence"
	}
	missing, err := reviewList(raw["missing_evidence"], "assessments.missing_evidence")
	if err != nil {
		return nil, err
	}
	if needsEvidence && len(missing) == 0 {
		return nil, reviewErr("assessments.missing_evidence", "list the evidence needed for the assessment")
	}
	out.MissingEvidence = missing
	return out, nil
}

// peerIDs nil permits decoding a historical response without the peer receipt.
// A non-nil slice, including an empty one, requires an exact ID set match.
func ValidateReviewResponse(doc ports.JSONDocument, peerIDs []string, assessmentsRequired bool) (ports.ReviewVerdict, []ports.FindingResponse, error) {
	var out ports.ReviewVerdict
	raw, err := parseObject(doc, ports.ErrInvalidEvidence)
	if err != nil {
		return out, nil, err
	}
	bad := Error(ports.ErrInvalidEvidence, nil)
	items, ok := raw["responses"].([]any)
	if !hasFields(raw, []string{"responses", "verdict"}, nil) || !ok || len(items) > 128 {
		return out, nil, bad
	}
	replies := make([]ports.FindingResponse, 0, len(items))
	seen := make(map[string]bool)
	for _, item := range items {
		reply, _ := item.(object)
		id, _ := reply["finding_id"].(string)
		disposition, _ := reply["disposition"].(string)
		rationale, ok := reviewText(reply["rationale"], 8192)
		if !hasFields(reply, []string{"finding_id", "disposition", "rationale"}, nil) ||
			!ok || !ValidToken(id) || seen[id] || !slices.Contains(dispositionChoices, disposition) {
			return out, nil, bad
		}
		seen[id] = true
		replies = append(replies, ports.FindingResponse{FindingID: id, Disposition: disposition, Rationale: rationale})
	}
	if peerIDs != nil {
		for _, id := range peerIDs {
			if !seen[id] {
				return out, nil, reviewErr("responses", "reply to every finding ID in the frozen peer receipt exactly once")
			}
			delete(seen, id)
		}
		if len(seen) != 0 {
			return out, nil, reviewErr("responses", "reply to every finding ID in the frozen peer receipt exactly once")
		}
	}
	v, _ := raw["verdict"].(object)
	out, err = reviewVerdict(v, assessmentsRequired)
	return out, replies, err
}

func BlockerFingerprint(tree string, doc ports.JSONDocument) (ports.SHA256, error) {
	verdict, err := ValidateReviewVerdict(doc, false)
	if err != nil {
		return "", err
	}
	rows := make([][]string, 0)
	fold := cases.Fold()
	for _, finding := range verdict.Findings {
		if finding.Severity == "blocker" {
			title := strings.Join(strings.FieldsFunc(fold.String(finding.Title), whitespace), " ")
			rows = append(rows, []string{finding.File, finding.Category, title})
		}
	}
	slices.SortFunc(rows, slices.Compare[[]string])
	return Digest([]any{tree, rows})
}
