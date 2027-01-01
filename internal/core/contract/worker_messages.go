package contract

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var gapReasons = map[string][]string{
	"permission":        {"protected_path", "access_denied", "scope_required", "unknown"},
	"missing_evidence":  {"check_receipt_missing", "verification_missing", "unknown"},
	"missing_interface": {"interface_missing", "unknown"},
	"dependency":        {"dependency_unavailable", "unknown"},
	"other":             {"unknown"},
}

func gapRule() object {
	var reasons []string
	for _, category := range blockerCategories {
		for _, reason := range gapReasons[category] {
			if !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
	}
	evidence := closed(object{"path": stringRule(1, blockerPathMax, pattern(blockerPathPattern)), "lines": stringRule(1, 32, pattern(linePattern)), "observation": stringRule(1, blockerTextMax, "")})
	return closed(object{
		"evidence": arrayRule(evidence, 0, WorkerBlockerMaxItems),
		"id":       memberRule, "category": choice(blockerCategories...), "reason": choice(reasons...),
		"subject":          closed(object{"kind": choice("path", "criterion", "dependency", "interface", "capability", "task", "unknown"), "ref": stringRule(1, blockerPathMax, "")}),
		"suggested_action": choice("confirm_scope", "verify", "provide_input", "inspect", "wait", "none"),
	})
}

func questionRule() object {
	option := closed(object{"id": memberRule, "label": stringRule(1, blockerTextMax, "")})
	return closed(object{"text": stringRule(1, 8192, ""), "gap_id": memberRule,
		"prompt": closed(object{"version": intRule(1, 1), "mode": choice("text", "single_choice", "multi_choice"),
			"allow_free_text": booleanRule, "options": arrayRule(option, 0, 64)})})
}

func workerMessageSchema(repairs int) object {
	claim := closed(object{"criterion_id": memberRule, "outcome": choice("passed", "failed", "not_run", "unknown")})
	common := object{"summary": stringRule(1, 8192, ""), "self_checks": arrayRule(claim, 0, 64)}
	if repairs > 0 {
		target := closed(object{"file": stringRule(1, 1024, ""), "operation": stringRule(1, blockerTextMax, "")})
		check := closed(object{"item_id": stringRule(1, 140, ""), "verified": booleanRule,
			"path": stringRule(1, 1024, ""), "lines": stringRule(1, 32, pattern(linePattern)),
			"observation": stringRule(1, blockerTextMax, ""), "target": object{"anyOf": []object{target, {"type": "null"}}}})
		common["repair_checks"] = arrayRule(check, 0, repairs)
	}
	gaps := arrayRule(gapRule(), 1, WorkerBlockerMaxItems)
	suggestions := arrayRule(memberRule, 0, 16)
	return messageSchema("worker.result", object{"anyOf": []object{
		closed(combine(common, object{"status": choice("completed"), "acceptance_suggestions": suggestions})),
		closed(combine(common, object{"status": choice("blocked"), "gaps": gaps, "acceptance_suggestions": suggestions})),
		closed(combine(common, object{"status": choice("needs_input"), "gaps": gaps, "question": questionRule()})),
	}})
}

func WorkerSchemaFor(req ports.WorkerRequest) (ports.JSONDocument, error) {
	if !req.Structured {
		return WorkerResultSchema(req.Agent.Kind == ports.ProviderCodex, len(req.RepairItems))
	}
	return Encode(workerMessageSchema(len(req.RepairItems)))
}

func validGaps(gaps []ports.WorkerGap) bool {
	ids := map[string]bool{}
	for _, g := range gaps {
		if ids[g.ID] || !ValidToken(g.ID) || !slices.Contains(gapReasons[g.Category], g.Reason) {
			return false
		}
		ids[g.ID] = true
		for _, e := range g.Evidence {
			if !blockerPath.MatchString(e.Path) || !ValidRelativePath(e.Path, true, PublicEvidencePathComponent) ||
				!blockerTextOK(e.Observation) || privateHomePath.MatchString(e.Observation) || !validEvidenceLines(e.Lines) {
				return false
			}
		}
		if g.Subject.Kind == "path" {
			if !blockerPath.MatchString(g.Subject.Ref) || !ValidRelativePath(g.Subject.Ref, true, PublicEvidencePathComponent) {
				return false
			}
		} else if !ValidRequestKey(g.Subject.Ref) {
			return false
		}
	}
	return len(gaps) > 0
}

// V2 details have a single source for each gap. V1 category and free-form
// fields are never mixed into these records.
func decodeGaps(raw object) (*ports.WorkerBlockerDetails, error) {
	bad := Error(ports.ErrInvalidEvidence, nil)
	fields := object{"version": intRule(2, 2), "gaps": arrayRule(gapRule(), 1, WorkerBlockerMaxItems)}
	if _, present := raw["question_gap_id"]; present {
		fields["question_gap_id"] = memberRule
	}
	if err := validateShape(raw, closed(fields)); err != nil {
		return nil, bad
	}
	doc, err := Encode(raw)
	if err != nil || len(doc) > WorkerBlockerDetailMaxBytes {
		return nil, bad
	}
	var d ports.WorkerBlockerDetails
	if json.Unmarshal(doc, &d) != nil || !validGaps(d.Gaps) {
		return nil, bad
	}
	if d.QuestionGapID != "" && !slices.ContainsFunc(d.Gaps, func(g ports.WorkerGap) bool { return g.ID == d.QuestionGapID }) {
		return nil, bad
	}
	return &d, nil
}

func WorkerResultFor(req ports.WorkerRequest, doc ports.JSONDocument) (ports.WorkerResult, error) {
	if !req.Structured {
		raw, err := parseObject(doc, ports.ErrInvalidEvidence)
		if err != nil {
			return ports.WorkerResult{}, err
		}
		return validateLegacyWorker(raw)
	}
	w, err := decodeWorkerMessage(doc, len(req.RepairItems))
	if err != nil {
		return ports.WorkerResult{}, err
	}
	known := func(id string) bool { return req.CriterionIDs == nil || slices.Contains(req.CriterionIDs, id) }
	for _, c := range w.SelfChecks {
		if !known(c.CriterionID) {
			return ports.WorkerResult{}, Error(ports.ErrInvalidEvidence, nil)
		}
	}
	for _, id := range w.AcceptanceSuggestions {
		if !known(id) {
			return ports.WorkerResult{}, Error(ports.ErrInvalidEvidence, nil)
		}
	}
	if w.BlockerDetails != nil {
		for _, gap := range w.BlockerDetails.Gaps {
			if gap.Subject.Kind == "criterion" && !known(gap.Subject.Ref) {
				return ports.WorkerResult{}, Error(ports.ErrInvalidEvidence, nil)
			}
		}
	}
	targets := make(map[string]*ports.RepairTarget, len(req.RepairItems))
	for _, item := range req.RepairItems {
		targets[item.ID] = repairTarget(item)
	}
	for _, c := range w.RepairChecks {
		expected, known := targets[c.ItemID]
		if !known || !ports.Equal(c.Target, expected) {
			return ports.WorkerResult{}, Error(ports.ErrInvalidEvidence, nil)
		}
		delete(targets, c.ItemID)
	}
	return w, nil
}

func decodeWorkerMessage(doc ports.JSONDocument, repairs int) (ports.WorkerResult, error) {
	var empty ports.WorkerResult
	bad := Error(ports.ErrInvalidEvidence, nil)
	body, err := messagePayload(doc, workerMessageSchema(repairs))
	if err != nil || containsSensitiveWorkerText(body) {
		return empty, bad
	}
	var msg struct {
		SelfChecks []ports.WorkerSelfCheck   `json:"self_checks"`
		Status     ports.WorkerStatus        `json:"status"`
		Summary    string                    `json:"summary"`
		Question   *ports.WorkerQuestion     `json:"question"`
		Checks     []ports.WorkerRepairCheck `json:"repair_checks"`
	}
	encoded, err := Encode(body)
	if err != nil || json.Unmarshal(encoded, &msg) != nil || strings.TrimSpace(msg.Summary) == "" {
		return empty, bad
	}
	seenCriteria := map[string]bool{}
	for _, claim := range msg.SelfChecks {
		if seenCriteria[claim.CriterionID] {
			return empty, bad
		}
		seenCriteria[claim.CriterionID] = true
	}
	w := ports.WorkerResult{SelfChecks: msg.SelfChecks, Status: msg.Status, Reported: true, ProtocolVersion: ports.AgentProtocolV2,
		Summary: redactWorkerHomePath(msg.Summary), RepairChecks: msg.Checks, Question: msg.Question}
	if suggestions, ok := body["acceptance_suggestions"]; ok {
		var valid bool
		if w.AcceptanceSuggestions, valid = textList(suggestions, 16, ValidToken, true); !valid {
			return empty, bad
		}
	}
	if gaps, ok := body["gaps"]; ok {
		details := object{"version": 2, "gaps": gaps}
		if msg.Question != nil {
			details["question_gap_id"] = msg.Question.GapID
		}
		w.BlockerDetails, err = decodeGaps(details)
		if err != nil {
			return empty, bad
		}
	}
	if w.Status == ports.WorkerBlocked {
		w.NextStep = "Inspect the reported gaps in worker_blocker and verify their current status before resuming."
	}
	if q := msg.Question; q != nil {
		i := slices.IndexFunc(w.BlockerDetails.Gaps, func(g ports.WorkerGap) bool { return g.ID == q.GapID })
		if i < 0 || strings.ContainsRune(q.Text, 0) || strings.TrimSpace(q.Text) == "" || len(q.Text) > 8192 || len(msg.Checks) != 0 {
			return empty, bad
		}
		q.Text = redactWorkerHomePath(q.Text)
		p := q.Prompt
		if (p.Mode == ports.ClarificationText) != (len(p.Options) == 0) {
			return empty, bad
		}
		seen := map[string]bool{}
		for i, opt := range p.Options {
			if seen[opt.ID] || !ValidToken(opt.ID) || !blockerTextOK(opt.Label) {
				return empty, bad
			}
			seen[opt.ID] = true
			p.Options[i].Label = redactWorkerHomePath(opt.Label)
		}
		w.Blocker = w.BlockerDetails.Gaps[i].Reason
	}
	return w, nil
}
