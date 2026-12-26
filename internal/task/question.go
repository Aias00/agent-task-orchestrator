package task

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func ReviewBudget(answer string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || n < 1 || n > 50 {
		return 0, contract.Error(ports.ErrUsage, nil)
	}
	return n, nil
}

func ValidateQuestion(req ports.AskRequest) error {
	if req.Kind == ports.ReviewBudgetQuestion || strings.TrimSpace(req.Question) == "" || len(req.Question) > 8192 || strings.ContainsRune(req.Question, 0) ||
		strings.TrimSpace(req.Kind) == "" || len(req.Kind) > 128 || len(req.Reason) > 8192 {
		return contract.Error(ports.ErrUsage, nil)
	}
	if req.Clarification != nil {
		if err := ValidateClarificationPrompt(*req.Clarification); err != nil {
			return err
		}
	}
	return nil
}

// ValidateClarificationPrompt ensures structured clarification metadata is
// well-formed while keeping plain-text fallback compatibility intact.
func ValidateClarificationPrompt(p ports.ClarificationPrompt) error {
	if p.Version < 0 || p.Version > 1 {
		return contract.Error(ports.ErrUsage, nil)
	}
	switch p.Mode {
	case ports.ClarificationText, ports.ClarificationSingleChoice, ports.ClarificationMultiChoice:
	default:
		return contract.Error(ports.ErrUsage, nil)
	}
	if len(p.Options) > 64 || len(p.MissingInfo) > 32 || len(p.ConfirmedFacts) > 32 {
		return contract.Error(ports.ErrUsage, nil)
	}
	seen := map[string]bool{}
	for _, opt := range p.Options {
		id := strings.TrimSpace(opt.ID)
		if id == "" || len(id) > 128 || strings.TrimSpace(opt.Label) == "" || len(opt.Label) > 1024 || seen[id] {
			return contract.Error(ports.ErrUsage, nil)
		}
		seen[id] = true
	}
	if (p.Mode == ports.ClarificationSingleChoice || p.Mode == ports.ClarificationMultiChoice) && len(p.Options) == 0 {
		return contract.Error(ports.ErrUsage, nil)
	}
	if p.RecommendedOption != "" && !seen[p.RecommendedOption] {
		return contract.Error(ports.ErrUsage, nil)
	}
	return nil
}

// ValidateClarificationAnswer checks a submitted answer string against an
// optional structured clarification prompt. Plain questions and prompts with
// AllowFreeText continue accepting ordinary free-text answers.
func ValidateClarificationAnswer(q ports.Question, answer string) error {
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" || len(answer) > 8192 || strings.ContainsRune(answer, 0) {
		return contract.Error(ports.ErrUsage, nil)
	}
	if q.Clarification == nil || q.Clarification.Mode == ports.ClarificationText {
		return nil
	}
	p := q.Clarification
	validIDs := map[string]bool{}
	for _, opt := range p.Options {
		validIDs[opt.ID] = true
	}

	var selected []string
	var payload struct {
		Selected []string `json:"selected"`
		Note     string   `json:"note"`
	}
	if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &payload) == nil && len(payload.Selected) > 0 {
		selected = payload.Selected
	} else if p.Mode == ports.ClarificationSingleChoice {
		selected = []string{trimmed}
	} else {
		for _, part := range strings.Split(trimmed, ",") {
			if s := strings.TrimSpace(part); s != "" {
				selected = append(selected, s)
			}
		}
	}

	allValid := len(selected) > 0
	for _, id := range selected {
		if !validIDs[id] {
			allValid = false
			break
		}
	}
	if p.Mode == ports.ClarificationSingleChoice && len(selected) != 1 {
		allValid = false
	}
	if allValid {
		return nil
	}
	if p.AllowFreeText {
		return nil
	}
	return contract.Error(ports.ErrUsage, nil)
}

// PreviewClarificationSelection builds a pre-submission impact preview for
// structured choices (e.g. picking 2 of 3 review findings for rework). Unselected
// items are explicitly retained as unresolved and never auto-closed, and product
// acceptance always stays a separate operation.
func PreviewClarificationSelection(q ports.Question, selectedIDs []string, freeText string) (ports.ClarificationSelectionPreview, error) {
	preview := ports.ClarificationSelectionPreview{
		QuestionID:             q.ID,
		FreeText:               strings.TrimSpace(freeText),
		UnselectedMarkedSolved: false,
		RequiresSeparateAccept: true,
	}
	if q.Occurrence != nil {
		preview.OccurrenceID = q.Occurrence.ID
	}
	if q.Clarification == nil {
		preview.Mode = ports.ClarificationText
		return preview, nil
	}
	p := q.Clarification
	preview.Mode = p.Mode
	chosen := map[string]bool{}
	for _, id := range selectedIDs {
		chosen[strings.TrimSpace(id)] = true
	}
	if p.Mode == ports.ClarificationSingleChoice && len(chosen) > 1 {
		return preview, contract.Error(ports.ErrUsage, nil)
	}
	validCount := 0
	for _, opt := range p.Options {
		if chosen[opt.ID] {
			preview.SelectedOptions = append(preview.SelectedOptions, opt)
			validCount++
		} else {
			preview.UnselectedOptions = append(preview.UnselectedOptions, opt)
		}
	}
	if validCount != len(chosen) {
		return preview, contract.Error(ports.ErrUsage, nil)
	}
	if len(preview.SelectedOptions) == 0 && (!p.AllowFreeText || preview.FreeText == "") && p.Mode != ports.ClarificationText {
		return preview, contract.Error(ports.ErrUsage, nil)
	}
	slices.SortFunc(preview.SelectedOptions, func(a, b ports.ClarificationOption) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(preview.UnselectedOptions, func(a, b ports.ClarificationOption) int { return strings.Compare(a.ID, b.ID) })
	return preview, nil
}
