package notice

import (
	"fmt"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ParentOutcome(p ports.ParentSnapshot, technical ports.NoticeOutcome) ports.NoticeOutcome {
	o := ports.NoticeOutcome{Stage: ports.NoticeParentPassed}
	f := p.Final
	if f.RunID == nil || f.Artifact == nil || f.Artifact.TaskID != f.Task.ID || f.Artifact.RunID != *f.RunID || f.Artifact.Generation != f.Generation {
		return o
	}
	o.Product = f.Artifact.ProductID
	if contract.ValidOID(f.Artifact.Commit) {
		o.Commit, o.CommitID = ports.NoticeStepPassed, f.Artifact.Commit
	}
	if slices.ContainsFunc(p.Definition.Spec.Contract.Acceptance, func(c ports.Criterion) bool { return c.Kind == ports.CommandCriterion }) {
		o.Checks = ports.NoticeStepUnverified
	}
	if p.Definition.Spec.Reviewer != nil {
		o.Review = ports.NoticeStepUnverified
	}
	if technical.Product == o.Product {
		if o.Checks != "" && technical.Checks != "" {
			o.Checks, o.CheckAttempt = technical.Checks, technical.CheckAttempt
		}
		if o.Review != "" && technical.Review != "" {
			o.Review = technical.Review
		}
	}
	for _, c := range p.Definition.Spec.Contract.Acceptance {
		if c.Kind == ports.ManualCriterion {
			o.ManualCount++
		}
	}
	if o.ManualCount > 0 {
		o.Manual = ports.NoticeStepUnverified
		if f.Manifest != nil && f.Approval != nil && *f.Approval == (ports.AcceptanceBinding{
			ProductID: o.Product, RunID: *f.RunID, Generation: f.Generation, InputSHA256: f.Manifest.Digest,
		}) {
			o.Manual = ports.NoticeStepPassed
		}
	}
	return o
}

// Outcome describes only the steps applicable to the current result. All copy
// is rendered from closed values. Empty fields represent steps outside the
// recorded contract or outside the source's visibility.
func Outcome(o ports.NoticeOutcome) string {
	var body string
	switch o.Stage {
	case ports.NoticeRunFinished:
		body = "本轮执行已结算。"
	case ports.NoticeMemberPassed:
		body = "当前阶段已通过。父任务最终验收请查看父任务状态。"
	case ports.NoticeParentPassed:
		body = "父任务已通过最终验收。"
	default:
		return ""
	}
	switch o.Checks {
	case ports.NoticeStepPassed:
		if o.CheckAttempt > 0 {
			body += fmt.Sprintf("第 %d 轮宿主检查通过。", o.CheckAttempt)
		} else {
			body += "当前产物的宿主检查通过。"
		}
	case ports.NoticeStepFailed:
		body += "当前产物的宿主检查失败。"
	case ports.NoticeStepUnverified:
		body += "本轮宿主检查结果未知。"
	}
	switch o.Review {
	case ports.NoticeStepPassed:
		body += "审阅通过。"
	case ports.NoticeStepFailed:
		body += "审阅未通过。"
	case ports.NoticeStepUnverified:
		body += "审阅结论待核实。"
	}
	if contract.ValidProduct(o.Product) {
		body += "产物 " + string(o.Product) + "。"
	} else {
		body += "当前产物标识待核实。"
	}
	switch o.Commit {
	case ports.NoticeStepPassed:
		if contract.ValidOID(o.CommitID) {
			body += "已记录提交 " + string(o.CommitID) + "。"
		}
	case ports.NoticeStepUnverified:
		body += "约定的提交待核实。"
	}
	if o.Landed == ports.NoticeStepPassed {
		body += "已集成到本地目标分支。"
		if contract.ValidRemoteDeliveryRef(o.LandingTarget) && contract.ValidOID(o.LandingHead) {
			body += "目标 " + o.LandingTarget + "，落地提交 " + string(o.LandingHead) + "。"
		}
	} else if o.Landed == ports.NoticeStepUnverified {
		body += "本地集成待核实。"
	}
	switch o.Push {
	case ports.NoticePushSent:
		body += "推送已确认。"
	case ports.NoticePushObserved:
		body += "远端结果已核实。"
	case ports.NoticePushSkipped:
		body += "目标树无待推送变化。"
	case ports.NoticePushUnverified:
		body += "约定的推送待核实。"
	}
	if o.RemoteTargets > 0 && o.RemoteVerified >= 0 && o.RemoteVerified <= o.RemoteTargets {
		body += fmt.Sprintf("已确认 %d/%d 个登记的远端目标包含该提交。", o.RemoteVerified, o.RemoteTargets)
		if o.RemoteMissing > 0 {
			body += fmt.Sprintf("已核实 %d 个目标不含该提交。", o.RemoteMissing)
		}
		if o.RemoteAbsent > 0 {
			body += fmt.Sprintf("已核实 %d 个目标不存在。", o.RemoteAbsent)
		}
		if o.RemoteVerified < o.RemoteTargets {
			body += "请主控核对其余目标的交付回执。"
		}
	}
	if o.Manual == ports.NoticeStepPassed {
		body += "人工验收已确认。"
	}
	if o.Manual == ports.NoticeStepUnverified {
		body += "人工验收对象待核实。"
	}
	if o.Manual == ports.NoticeStepPending {
		if o.ManualCount > 0 {
			body += fmt.Sprintf("还有 %d 项待人工验收。", o.ManualCount)
		} else {
			body += "当前产物待人工验收。"
		}
		return body + "交付待定。请有验收权限的人核对当前产物和验收条件，决定是否接受。"
	}
	if o.Checks == ports.NoticeStepUnverified || o.Review == ports.NoticeStepUnverified || o.Manual == ports.NoticeStepUnverified ||
		o.Commit == ports.NoticeStepUnverified || o.Landed == ports.NoticeStepUnverified || o.Push == ports.NoticePushUnverified || !contract.ValidProduct(o.Product) {
		return body + "请主控核对尚未证实的回执。暂无需你决定。"
	}
	return body + "暂无需你决定。"
}
