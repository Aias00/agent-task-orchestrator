// Package notice projects settled task facts into bounded intervention messages.
package notice

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// WorkerReport receives only the detail admitted to worker_finished. A report
// can select a fixed topic, never supply message text, a command or an owner.
func WorkerReport(d *ports.WorkerBlockerDetails) string {
	if d == nil || d.Version != 1 || len(d.Missing) == 0 {
		return ""
	}
	// Only a current gap can select a topic. Affected names and observations
	// may describe completed work, other dependencies or a rejected hypothesis.
	topic := ""
	for _, field := range d.Missing {
		lower := strings.ToLower(strings.TrimSpace(field))
		if utf8.RuneCountInString(field) > 128 || strings.Contains(lower, "[redacted]") || strings.Contains(lower, "[masked]") || strings.Contains(lower, "***") {
			return ""
		}
		if gap := missingTopic(d.Category, lower); gap != "" {
			if topic != "" && topic != gap {
				return ""
			}
			topic = gap
		}
	}
	if topic != "" {
		return topic
	}
	switch d.Category {
	case "permission", "missing_evidence", "missing_interface", "dependency":
		return d.Category
	}
	return ""
}

// Match whole, affirmative gaps. Combining independent keywords (even within
// one sentence) can turn a negation or an unrelated example into a diagnosis.
func missingTopic(category, gap string) string {
	switch category {
	case "permission":
		switch gap {
		case "protected installer", "protected installer change", "protected installer needs a scope decision",
			"protected install.sh change", "安装器受保护", "安装器受保护，需确认范围", "安装脚本受保护":
			return "installer_scope"
		case "installer permission", "installer permission required", "安装器修改权限":
			return "installer_permission"
		case "protected scope", "protected path change", "受保护范围授权":
			return "protected_scope"
		}
	case "missing_evidence":
		switch gap {
		case "postgresql reproduction required", "postgresql environment verification", "postgresql verification required",
			"postgresql 实测证据", "postgresql 环境实测证据", "缺少 postgresql 环境实测证据", "另需 postgresql 实库验证":
			return "postgres_evidence"
		}
	case "dependency":
		switch gap {
		case "postgresql environment", "postgresql unavailable", "postgresql environment required",
			"缺少 postgresql 环境", "postgresql 环境未就绪":
			return "postgres_environment"
		}
	}
	return ""
}

// DecisionTopic accepts only a small vocabulary of specific public questions.
// Neither a suggested decision nor a path, quote or free-form command is copied.
func DecisionTopic(q ports.Question) string {
	if q.Kind == "action_policy" {
		switch q.Reason {
		case "ACTION_POLICY_APPROVAL:" + string(ports.PolicyHostCheck):
			return "host_check"
		case "ACTION_POLICY_APPROVAL:" + string(ports.PolicyGitPublication):
			return "git_publication"
		case "ACTION_POLICY_APPROVAL:" + string(ports.PolicyTaskAdmission):
			return "task_admission"
		}
		return "policy"
	}
	if q.Kind == "clarification" && len(q.Text) <= 256 && installerQuestion.MatchString(strings.ToLower(strings.TrimSpace(q.Text))) {
		return "installer"
	}
	return ""
}

var installerQuestion = regexp.MustCompile(
	`^(?:(?:may|can|should) (?:i|we|the worker) (?:edit|change|modify|update) (?:the )?(?:protected )?(?:installer|install[.]sh)` +
		`|(?:is )?(?:the )?(?:protected )?installer(?: change)? (?:in scope|editable|allowed)` +
		`|(?:请确认)?(?:能否|是否允许|可以|可否)(?:修改|调整|变更)(?:受保护的)?(?:安装器|安装脚本|安装程序)(?:吗)?` +
		`|(?:安装器|安装脚本|安装程序)(?:是否允许修改|修改范围待确认|是否可改|是否在范围内|是否需要修改))[?？。]?$`)

// RunFacts requires a settled blocker and rejects STOP and partial records.
func RunFacts(run *ports.RunRecord, reason *ports.ErrorCode) ports.NoticeEvidence {
	if run == nil || run.State != ports.RunSettled || run.Stop || run.FinishedAt == nil ||
		run.Outcome == nil || *run.Outcome != "blocked" || reason == nil || !ports.Equal(run.Reason, reason) {
		return ports.NoticeEvidence{}
	}
	return Settled(run.Stage, &run.Binding.RunID, *reason)
}

// Settled reads the optional projection from the stage written with settlement.
// A retry, a reason change or a legacy stage cannot inherit a previous report.
func Settled(raw ports.JSONDocument, run *ports.RunID, reason ports.ErrorCode) ports.NoticeEvidence {
	var doc struct {
		Run   ports.RunID          `json:"run_id"`
		State string               `json:"state"`
		Facts ports.NoticeEvidence `json:"notice_evidence"`
	}
	if run == nil || *run == "" || len(raw) > 64<<10 || json.Unmarshal(raw, &doc) != nil ||
		doc.Run != *run || doc.State != "blocked" || doc.Facts.Reason != reason {
		return ports.NoticeEvidence{}
	}
	return Normalize(doc.Facts)
}

// Normalize removes unrelated facts before they cross the run boundary.
func Normalize(f ports.NoticeEvidence) ports.NoticeEvidence {
	out := ports.NoticeEvidence{Reason: f.Reason}
	switch f.Reason {
	case ports.ErrForbidden:
		if f.Policy == ports.PolicyHostCheck || f.Policy == ports.PolicyGitPublication {
			out.Policy = f.Policy
		}
	case ports.ErrLandingRepairBlocked:
		if landingStages[f.Landing] != "" {
			out.Landing = f.Landing
		}
		fallthrough
	case "WORKER_BLOCKED":
		if workerReports[f.Worker] != "" {
			out.Worker = f.Worker
		}
	case "REVIEW_CHANGES_REQUESTED", "REVIEW_FEEDBACK_TOO_LARGE", "REVIEW_BLOCKED", "REVIEW_REQUIRED":
		out.ReviewBudget = f.Reason == "REVIEW_CHANGES_REQUESTED" && f.ReviewBudget
		if f.Checks == "passed" {
			out.Checks = f.Checks
		}
	case "REPEATED_NO_PROGRESS":
		if repeatedStages[f.Repeat] != "" {
			out.Repeat = f.Repeat
		}
	case "WORKER_FAILED":
		if f.Repeat == "repair_exhausted" {
			out.Repeat = f.Repeat
		}
	case "CHECKS_FAILED":
		if f.Checks == "failed" {
			out.Checks = f.Checks
		}
	default:
		return ports.NoticeEvidence{}
	}
	return out
}

// Observation carries only public enums across the DAG checkpoint.
// Parent incidents can outlive the run which supplied their evidence.
type Observation struct {
	Run        ports.RunID          `json:"run_id"`
	Generation ports.Generation     `json:"generation"`
	Evidence   ports.NoticeEvidence `json:"facts"`
}

// ReadObservation isolates optional evidence from the authoritative checkpoint.
// A typed decoder can populate some fields even when it returns an error.
func ReadObservation(raw []byte, run *ports.RunID, generation ports.Generation, reason ports.ErrorCode) ports.NoticeEvidence {
	var o Observation
	if len(raw) == 0 || len(raw) > 4096 || json.Unmarshal(raw, &o) != nil {
		return ports.NoticeEvidence{}
	}
	return o.For(run, generation, reason)
}

func (o Observation) For(run *ports.RunID, generation ports.Generation, reason ports.ErrorCode) ports.NoticeEvidence {
	if run == nil || *run == "" || *run != o.Run || o.Generation != generation || o.Evidence.Reason != reason {
		return ports.NoticeEvidence{}
	}
	return Normalize(o.Evidence)
}
