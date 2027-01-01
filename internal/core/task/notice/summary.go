package notice

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func reviewCheck(code ports.ErrorCode, facts ports.NoticeEvidence) string {
	if facts.Reason == code && facts.Checks == "passed" {
		return "本轮宿主检查通过。"
	}
	return "本轮宿主检查结果未知。"
}

// Summary uses closed vocabulary across private and routed destinations. Nothing
// from a question, finding, log, suggested owner or next_step is interpolated.
func Summary(code ports.ErrorCode, e ports.NoticeEvidence) string {
	if e.Reason != code {
		e = ports.NoticeEvidence{}
	}
	if e.RetryExhausted {
		return "已用完本次运行允许的临时故障重试。执行暂停。请主控核对最新执行回执和重试余量，再判断后续处置。"
	}
	if fix := repairCauses[code]; fix != "" {
		return "集成冲突修复暂停。" + fix + "（" + string(code) + "）"
	}
	if detail := checkpoints[e.Checkpoint]; detail != "" {
		return detail
	}
	checked := reviewCheck(code, e)
	switch code {
	case ports.ErrLandingRepairBlocked:
		step := landingStages[e.Landing]
		if step == "" {
			step = "交付修复受阻，集成尚未完成。"
		}
		if e.Landing == "budget" {
			return step + "建议主控对照各轮目标版本和修复回执，核实重复冲突的来源。若需扩大修复范围或调整预算，请你决定。"
		}
		if e.Landing == "worker" || e.Worker != "" {
			return step + workerSummary(e.Worker)
		}
		return step + "冲突处置证据不足。建议主控核对目标版本、已保留的修复回执和冲突状态。若需人工取舍，请你确认处理范围。"
	case "WORKER_BLOCKED":
		return workerSummary(e.Worker)
	case "MUTATION_VIOLATION":
		switch e.ReadOnlyFailure {
		case "fingerprint_changed":
			return "审阅期间工作树、索引或 HEAD 的指纹发生变化。请主控核实是否存在违规变更，确认来源和产物后再恢复。"
		case "verification_error":
			return "审阅期间只读校验执行失败，无法判定是否存在违规变更。请主控检查校验环境与回执后再恢复。"
		case "baseline_mismatch":
			return "审阅期间的只读校验基线不一致，无法判定是否存在违规变更。请主控核对产物和各轮回执后再恢复。"
		default:
			return "审阅期间缺少完整的只读校验证据。请主控核对产物和回执，确认是否存在违规变更后再恢复。"
		}
	case ports.ErrForbidden:
		operation := "当前操作"
		switch e.Policy {
		case ports.PolicyHostCheck:
			operation = "宿主检查"
		case ports.PolicyGitPublication:
			operation = "发布"
		}
		return operation + "受授权策略限制，执行暂停。建议主控核对生效的策略与允许范围。若需变更授权，请你确认具体边界。"
	case ports.ErrInputPending:
		return "仍有未覆盖的输入，当前产物尚未覆盖全部要求。建议主控核对输入版本，处理后重新验证。若需调整范围，请你确认。"
	case "REVIEW_CHANGES_REQUESTED":
		if e.Decision == "unconfirmed" {
			return "审阅要求修改。" + checked + "修复仍在暂停，轮次问题的最新答复状态未知。建议主控先核对当前待办和答复回执，再按权限接续。"
		}
		if e.ReviewBudget {
			return "审阅要求修改，已用完本次审阅轮次。" + checked +
				"审阅尚未通过，后续修复暂停。需要你决定是否追加审阅轮次。若继续，请指定追加 1 至 50 轮。请在待办中答复后显式恢复，或停止任务。"
		}
		return "审阅要求修改，产物暂不能通过审阅。" + checked +
			"建议主控核实待修项和剩余轮次。是否需要追加轮次待核实。"
	case "REVIEW_FEEDBACK_TOO_LARGE":
		return "审阅反馈超限，修复交接受阻。" + checked +
			"反馈未能交给 Worker，审阅仍未通过。建议主控核对审阅回执并安排缩减反馈后复验。暂无需你决定。"
	case "CHECKS_FAILED":
		result := "宿主检查未通过，缺少可核实的失败项回执。"
		if e.Checks == "failed" {
			result = "宿主已记录失败的验收检查，当前产物未通过。"
		}
		return result + "建议主控核对失败项和执行环境，区分环境问题与代码问题后安排复验。暂无需你决定。"
	case "REVIEW_BLOCKED":
		return "审阅未能给出通过结论。" + checked + "建议主控核对审阅条件和回执。是否需要你决定待核实。"
	case "NEEDS_INPUT", "HUMAN_REQUIRED":
		if e.Decision == "unconfirmed" {
			return "任务因人工确认暂停。当前问题是否仍待答复未知，建议主控核对最新待办和答复回执，再确认恢复条件。"
		}
		if text := decisions[e.Decision]; text != "" {
			return text
		}
		return "任务暂停，等待人工确认。当前问题对象待核实。需要你在待办中核对问题和影响范围，答复后再按权限恢复。"
	case "MANUAL_REQUIRED":
		return "产物待人工验收，交付尚未确认。请有验收权限的人核对当前产物和验收条件，决定是否接受。"
	case "REPEATED_NO_PROGRESS":
		step := repeatedStages[e.Repeat]
		if step == "" {
			step = "具体停滞阶段未知"
		}
		return step + "，连续多轮没有进展，自动重试已暂停。建议主控比对前后两轮回执，确认原因和新的修复方案后再继续。若需调整预算，请你确认。"
	case ports.ErrLandingRepairRequired:
		return "交付前需要修复集成冲突，当前产物尚未落地。建议主控核对目标版本和修复记录，修复后重新验收。若需变更交付范围，请你确认。"
	case ports.ErrHostGitConflict:
		return "交付时检测到版本冲突，提交状态待核实。建议主控先核对当前产物和目标版本，确认冲突处理方案后再落地。若有取舍，请你确认。"
	case ports.ErrProductChanged:
		return "产物与绑定版本不一致，原验收依据已失效。建议主控核对变更来源，重新绑定后安排复验。若需替换交付版本，请你确认。"
	case ports.ErrCleanupBlocked:
		return "清理受阻，残留执行状态待核实。建议主控先核对进程和清理回执，核实后再恢复。若需额外清理权限，请你确认。"
	case "INTEGRATION_CONFLICT", ports.ErrDecisionConflict:
		return "成员产物集成冲突，依赖阶段暂时等待。建议主控先核对冲突处置回执与当前依赖版本。若需改变集成范围，请你确认边界。"
	case "UNKNOWN", "DISPATCH_UNKNOWN", ports.ErrInternal, ports.ErrExecutionUnknown, ports.ErrInputDeliveryUnknown, ports.ErrACPXDeliveryUnknown:
		return "执行结果不明，缺少可靠的结算或送达证据。建议主控先核对进程、派发回执和副作用，核实前暂停重试。是否需要你决定尚不明确。"
	case ports.ErrInvalidEvidence:
		return "现有回执不足以确认执行结果，当前阶段暂停。建议主控核对本轮绑定和缺失证据，核实后再安排复验。是否需要你决定待核实。"
	case ports.ErrChecksRequired:
		return "验收证据不足，当前产物缺少有效的检查回执。建议主控核对产物绑定和缺失项，安排独立复验。暂无需你决定。"
	case ports.ErrProviderQuota:
		return "执行服务报告配额受限，后续调用暂停。建议主控核对配额和恢复时间。若需新增预算，请你确认范围。"
	case ports.ErrUnsupportedCapability, ports.ErrCodexAppUnsupported:
		return "执行端缺少所需能力，本次调用受阻。建议主控核对工作节点和适配器配置，在授权范围内补齐条件。若需新增授权，再请你确认。"
	case "AUTH_BLOCKED":
		return "执行服务认证受阻，当前调用未完成。建议主控核对执行端访问状态，若需新增权限再请你确认。"
	case "WORKER_FAILED":
		if e.Repeat == "repair_exhausted" {
			return "跨运行的审阅修复已耗尽执行次数，本轮未派发 Worker。建议主控核对上轮修复失败回执和剩余预算。若需增加次数，请你确认。"
		}
		return "Worker 执行失败，未取得可验收的产物。具体失败条件未知，建议主控先核对本轮执行回执和重试记录。是否需要你决定待核实。"
	case "REVIEW_REQUIRED":
		return "宿主要求补齐审阅，当前产物缺少匹配的审阅结论。" + checked + "建议主控核对产物版本，按已冻结的审阅规则安排复验。暂无需你决定。"
	case ports.ErrGuardrailViolation:
		return "宿主检测到变更触及保护规则，验收受阻。建议主控先核对受保护范围并寻找范围内的修复方案。若需扩大范围，请你明确确认。"
	case ports.ErrHostCheckCapabilityMissing:
		return "正在等待授权检查主机。缺少 TCP loopback 监听与连接成功的证据。建议主控核对检查节点并安排授权环境复验。暂无需你决定。"
	case "DISPATCH_FAILED", ports.ErrLaunchFailed:
		return "启动执行进程失败，当前阶段没有完成回执。建议主控核对执行节点和启动记录，确认派发状态后再处理。是否需要你决定待核实。"
	case ports.ErrVerificationEnvironment:
		return "宿主检查环境条件不足，当前验收未完成。建议主控恢复环境后复验原产物。暂无需你决定。"
	case ports.ErrHostCheckHandoffPending:
		return "验收等待宿主接续，缺少有效的检查回执。建议主控核实接续状态和授权范围，按当前交接指引处理。"
	default:
		return "任务已受阻，具体原因和完成情况缺少可核实证据。建议主控先核对本次执行和验收回执，补齐缺失条件。是否需要你决定尚不明确。"
	}
}

// Question renders the decision type without copying the question text,
// an opaque purpose binding, or policy-specific command arguments.
func Question(q ports.Question) string {
	return Summary("NEEDS_INPUT", ports.NoticeEvidence{Reason: "NEEDS_INPUT", Decision: DecisionTopic(q)})
}

var decisions = map[string]string{
	"installer":       "安装器修改等待人工确认，相关工作暂停。请有答复权限的人核对是否允许修改安装器及具体范围，并在待办中答复。答复后仍需显式恢复，保护规则继续生效。",
	"task_admission":  approval("启动本次任务"),
	"host_check":      approval("执行本轮宿主检查"),
	"git_publication": approval("发布当前产物"),
	"policy":          approval("执行待审批操作"),
}

func approval(operation string) string {
	return operation + "需要授权。请在待办中核对本次操作和影响范围，决定批准或拒绝。授权只适用于本次请求，答复后仍需显式恢复。"
}

// RouteSummary returns text from closed templates only. Detailed decisions
// belong to the authorized question or acceptance occurrence.
func RouteSummary(kind ports.BoardNoticeKind, code ports.ErrorCode, e ports.NoticeEvidence) string {
	switch kind {
	case ports.BoardNoticeAcceptance:
		text := Summary("MANUAL_REQUIRED", ports.NoticeEvidence{})
		if e.Checks == "passed" {
			return "当前产物的宿主检查通过。" + text
		}
		return text
	case ports.BoardNoticeQuestion:
		if text := decisions[e.Decision]; text != "" {
			return text
		}
		if code == "REVIEW_CHANGES_REQUESTED" {
			return reviewCheck(code, e) + "审阅要求修改，已达到轮次上限。请有答复权限的人决定是否追加审阅轮次，若继续请选择 1 至 50 轮。答复后仍需显式恢复，也可停止任务。"
		}
		return "执行暂停，等待人工确认。当前问题对象待核实。请有答复权限的人在工作台核对问题和影响范围后作出决定。"
	case ports.BoardNoticeFailed:
		switch code {
		case ports.ErrProductChanged, "MUTATION_VIOLATION", ports.ErrForbidden, ports.ErrInputPending:
			return Summary(code, e)
		}
		return "执行失败，交付暂停。具体失败阶段和完成情况待核实。建议主控核对结算回执和副作用，确认恢复条件。是否需要你决定待核实。"
	case ports.BoardNoticeBlocked:
		// A read-only blocker subscription carries neither decision rights
		// nor the text or existence of any particular question.
		if code == "REVIEW_CHANGES_REQUESTED" {
			return reviewCheck(code, e) + "审阅要求修改，审阅尚未通过。建议主控核对审阅结果和剩余轮次，在工作台确认处理条件。"
		}
		switch code {
		case "NEEDS_INPUT", "HUMAN_REQUIRED", "MANUAL_REQUIRED":
			return "任务正在等待人工处理。请有相应权限的人在工作台核对当前待办和执行状态。"
		}
		if (code == "INTEGRATION_CONFLICT" || code == ports.ErrDecisionConflict) && repairCauses[e.Reason] != "" {
			return Summary(e.Reason, e)
		}
		return Summary(code, e)
	}
	return ""
}

// DeliverySummary checks the bounded copy again at the external boundary.
// Legacy outbox rows and unrecognized text fall back to the typed reason.
func DeliverySummary(n ports.BoardNotice) string {
	base := RouteSummary(n.Kind, n.Reason, ports.NoticeEvidence{})
	if o := n.Outcome; o != nil && !n.InvalidSummary && o.Product == n.ProductID {
		if (n.Kind == ports.BoardNoticeCompleted && o.Manual != ports.NoticeStepPending ||
			n.Kind == ports.BoardNoticeAcceptance && (o.Manual == ports.NoticeStepPending || o.Manual == ports.NoticeStepUnverified)) &&
			n.Summary == Outcome(*o) {
			return n.Summary
		}
	}
	if n.Summary == "" || n.Summary == base {
		return base
	}
	matches := func(code ports.ErrorCode, e ports.NoticeEvidence) bool {
		if e.Reason == "" {
			e.Reason = code
		}
		return n.Summary == RouteSummary(n.Kind, code, e)
	}
	switch n.Kind {
	case ports.BoardNoticeAcceptance:
		if n.ProductID != "" && matches(n.Reason, ports.NoticeEvidence{Checks: "passed"}) {
			return n.Summary
		}
	case ports.BoardNoticeQuestion:
		for decision := range decisions {
			if matches(n.Reason, ports.NoticeEvidence{Decision: decision}) {
				return n.Summary
			}
		}
		if matches("REVIEW_CHANGES_REQUESTED", ports.NoticeEvidence{}) || matches("REVIEW_CHANGES_REQUESTED", ports.NoticeEvidence{Checks: "passed"}) {
			return n.Summary
		}
	case ports.BoardNoticeBlocked, ports.BoardNoticeFailed:
		if n.Reason == ports.ErrForbidden && (matches(n.Reason, ports.NoticeEvidence{Policy: ports.PolicyGitPublication}) ||
			matches(n.Reason, ports.NoticeEvidence{Policy: ports.PolicyHostCheck})) {
			return n.Summary
		}
		if n.Kind == ports.BoardNoticeFailed {
			return base
		}
		for step := range checkpoints {
			if matches(n.Reason, ports.NoticeEvidence{Checkpoint: step}) {
				return n.Summary
			}
		}
		if matches(n.Reason, ports.NoticeEvidence{Checks: "passed"}) || matches(n.Reason, ports.NoticeEvidence{Checks: "failed"}) {
			return n.Summary
		}
		for topic := range workerReports {
			if matches(n.Reason, ports.NoticeEvidence{Worker: topic}) {
				return n.Summary
			}
		}
		if n.Reason == "" || n.Reason == "INTEGRATION_CONFLICT" || n.Reason == ports.ErrDecisionConflict {
			if matches("INTEGRATION_CONFLICT", ports.NoticeEvidence{}) {
				return n.Summary
			}
			for reason := range repairCauses {
				if matches("INTEGRATION_CONFLICT", ports.NoticeEvidence{Reason: reason}) {
					return n.Summary
				}
			}
		}
		if n.Reason == ports.ErrLandingRepairBlocked {
			for step := range landingStages {
				if matches(n.Reason, ports.NoticeEvidence{Landing: step}) {
					return n.Summary
				}
				for topic := range workerReports {
					if matches(n.Reason, ports.NoticeEvidence{Landing: step, Worker: topic}) {
						return n.Summary
					}
				}
			}
		}
		for phase := range repeatedStages {
			if matches(n.Reason, ports.NoticeEvidence{Repeat: phase}) {
				return n.Summary
			}
		}
		if matches(n.Reason, ports.NoticeEvidence{Repeat: "repair_exhausted"}) {
			return n.Summary
		}
	}
	return base
}

// Only explicitly public repair reasons can cross a notification boundary.
var repairCauses = map[ports.ErrorCode]string{
	"REPAIR_AMBIGUOUS":                    "自动合并有歧义，尚缺明确的合并方案。建议主控列出冲突意图，请你确认取舍。",
	"REPAIR_WORKER_UNAVAILABLE":           "修复器不可用，尚无修复结果。建议主控核对修复器配置及可用性，暂无需你决定。",
	"REPAIR_NOT_AUTHORIZED":               "父任务不在授权范围内。建议主控核对既有范围，若需扩大授权，请你明确确认。",
	"REPAIR_AUTHORITY_MISSING":            "缺少共同授权，修复不能继续。建议主控核对各方授权，若需补充授权，请你确认边界。",
	"REPAIR_PROTECTED_CHECKS_UNSUPPORTED": "依赖检查文件受保护，本轮无法自动修复。建议主控核对原验证约束，若需调整范围，请你确认。",
	"REPAIR_GUARDRAILS":                   "候选修复违反保护规则。建议主控寻找范围内方案，若需调整边界，请你确认。",
	"REPAIR_CHECKS_REQUIRED":              "依赖缺少命令检查，修复依据不足。建议主控核对验收条件，请你确认需要补充的检查。",
	"REPAIR_UNSUPPORTED_PATH":             "修复输入受限。建议主控核对路径类型、共同基版、文件数量和内容大小，确认可行方案。若需人工取舍，请你确认。",
	"REPAIR_WORKER_FAILED":                "外部修复器执行失败。建议主控核对执行回执和副作用，重试条件待核实。",
	"REPAIR_INVALID_CONTENT":              "修复候选内容无效。建议主控核对格式、冲突标记和范围，取得有效候选后再复验。暂无需你决定。",
	"REPAIR_CHECKS_FAILED":                "修复检查失败，候选未通过验收。建议主控核对失败项和检查环境，修正后复验。暂无需你决定。",
	"REPAIR_CHECK_SANDBOX_UNAVAILABLE":    "检查沙箱不可用，修复缺少独立检查结果。建议主控恢复已授权环境后复验。暂无需你决定。",
	"REPAIR_INVALID_EVIDENCE":             "候选证据无效。建议主控核对本次修复绑定并补齐有效回执，暂无需你决定。",
	"REPAIR_STALE":                        "原修复候选的适用条件已失效。建议主控核对当前授权、版本绑定和检出状态，若需取舍请你确认。",
	"REPAIR_CLEANUP_UNVERIFIED":           "修复清理尚未确认。建议主控核对残留进程及清理回执，核实前暂停重试。是否需要你决定待核实。",
	"REPAIR_DELIVERY_UNKNOWN":             "清理后修复交付结果未知。建议主控核对投递回执和已产生的变更，核实前暂停重试。是否需要你决定待核实。",
}

var landingStages = map[string]string{
	"budget":      "落地修复次数已耗尽，当前交付暂停。",
	"dispatch":    "交付修复在执行准备或派发阶段受阻，尚缺修复完成回执。",
	"worker":      "交付修复执行受阻，已收到 Worker 的阻塞回执。",
	"verify":      "交付修复在检查前受阻，本轮尚未获得验收结论。",
	"publication": "交付修复在发布前受阻，尚未确认交付结果。",
}

var repeatedStages = map[string]string{
	"execution_failure": "Worker 执行反复失败",
	"guardrail":         "保护规则反复拦截变更",
	"checks":            "宿主检查反复失败",
	"review_blocker":    "审阅阻塞项反复出现",
}

var checkpoints = map[string]string{
	"revalidation": "产物复核读取受阻，尚未确认产物变化。建议主控核对读取条件和复核回执，恢复后复验原产物。暂无需你决定。",
	"binding":      "产物复核绑定无效，当前回执无法证明产物变化。建议主控核对成员版本和原产物绑定后复验。暂无需你决定。",
	"recovery":     "级联清理正在等待停止恢复，退出状态尚未确认。建议主控核对进程和停止回执，确认后再接续。是否需要你决定待核实。",
	"invalidating": "产物失效后的清理受阻。建议主控核对残留进程和清理回执，再恢复依赖阶段。若需扩大清理范围，请你确认。",
	"resetting":    "阶段重置清理受阻，新一轮尚未就绪。建议主控核对残留进程和清理回执。若需扩大清理范围，请你确认。",
}

var workerReports = map[string]string{
	"installer_permission": "安装器权限待核实。Worker 报告相关操作缺少权限，具体保护范围未知。建议主控核对现有授权和替代方案。若确需扩大范围，请你确认具体边界。",
	"installer_scope":      "安装器修改范围待确认。Worker 报告安装器受保护，相关改动受阻。保护边界待宿主核实，验收仍在等待。建议主控先核对保护规则和可行替代方案。若必须改动，请你确认是否允许调整安装器的修改范围。",
	"protected_scope":      "保护范围待确认。Worker 报告所需变更受保护，尚缺宿主核实。建议主控先核对范围内方案。若必须扩大范围，请你确认具体授权边界。",
	"permission":           "Worker 报告权限不足，执行受阻。具体授权对象未知。建议主控核对现有权限，只有需要新增授权时才请你决定。",
	"postgres_environment": "PostgreSQL 环境待核实。Worker 报告依赖未就绪，实测证据待核对。建议主控在已授权的独立环境安排复验。暂无需你决定。",
	"postgres_evidence":    "PostgreSQL 实测证据待补。Worker 报告缺少 PostgreSQL 环境实测回执，验收依据不足。建议主控在已授权的独立环境安排复验并保留宿主回执。暂无需你决定。",
	"missing_evidence":     "Worker 报告缺少验证证据，验收依据不足。具体缺失回执未知。建议主控核对证据，在已授权环境安排独立复验。暂无需你决定。",
	"missing_interface":    "Worker 报告缺少接口，接入受阻。具体接口未知。建议主控核对接口契约和上游实现，再安排责任方补齐并验证。暂无需你决定。",
	"dependency":           "Worker 报告依赖未就绪，本阶段暂停。具体依赖未知。建议主控核对上游交付和依赖绑定。暂无需你决定。",
}

func workerSummary(report string) string {
	if message := workerReports[report]; message != "" {
		return message
	}
	return "Worker 已报告阻塞，具体缺失条件未知，尚无可公开的原因证据。建议主控核对回执并补齐缺失条件。是否需要你决定待核实。"
}

// Parent keeps the actionable text ahead of identifiers. Stage names are
// short, frozen DAG keys, never worker-supplied labels.
func Parent(reason ports.ErrorCode, state, name string, root, member ports.TaskID, facts ports.NoticeEvidence) string {
	switch state {
	case "waiting_input":
		reason = "NEEDS_INPUT"
		facts.Reason = reason
	case "awaiting_acceptance":
		reason = "MANUAL_REQUIRED"
	case "unknown":
		if reason != "MUTATION_VIOLATION" {
			reason = ports.ErrExecutionUnknown
		}
	case "integration_conflict":
		if repairCauses[reason] == "" {
			reason = "INTEGRATION_CONFLICT"
		}
	}
	phase := "父任务"
	if member != "" {
		phase += " · 成员阶段"
		if safeStage(name) {
			phase += " " + name
		}
	}
	body := "ATO " + phase + " · " + Summary(reason, facts)
	if member != "" {
		body += " 该阶段暂停，依赖它的后续阶段可能等待。"
	}
	body += "\n请通过父任务处理，查看父任务 status 和 inbox。父任务 " + string(root)
	if member != "" {
		body += " · 子任务 " + string(member)
	}
	return body
}

func safeStage(key string) bool {
	if key == "" || len(key) > 32 {
		return false
	}
	for _, c := range key {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
