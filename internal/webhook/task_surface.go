package webhook

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
)

func (s submitter) taskSurface(ctx context.Context, id, repo, origin string) (string, bool) {
	res, ok := s.taskRequest(ctx, http.MethodGet, id, "/surface", "", nil, 256<<10)
	var view presentation.TaskSurface
	if !ok || !res.OK || !DecodeObject(res.Data, &view) || view.Version != 1 ||
		view.Task.ID != ports.TaskID(id) || view.Task.Repo != ports.RepoAlias(repo) {
		return "", false
	}
	return FormatTaskStatus(view, origin), true
}

// FormatTaskStatus renders channel-safe task status and links to the human task page.
func FormatTaskStatus(view presentation.TaskSurface, origin string) string {
	var text strings.Builder
	writeSurfaceRow(&text, view.Task, origin)
	members := slices.Clone(view.Members)
	// A question or manual gate is the first link in a large parent.
	slices.SortStableFunc(members, func(a, b presentation.TaskSurfaceRow) int {
		if (a.Responsible == "human") == (b.Responsible == "human") {
			return 0
		}
		if a.Responsible == "human" {
			return -1
		}
		return 1
	})
	count := 0
	for _, member := range members {
		if member.Parent == nil || *member.Parent != view.Task.ID || !contract.ValidID(string(member.ID), "task") {
			continue
		}
		text.WriteByte('\n')
		writeSurfaceRow(&text, member, origin)
		count++
		if count == 6 {
			break
		}
	}
	if len(members) > count {
		text.WriteString("\n在父任务详情查看全部子任务。")
	}
	return strings.TrimSpace(text.String())
}

func writeSurfaceRow(text *strings.Builder, row presentation.TaskSurfaceRow, origin string) {
	title := string(row.ID)
	if contract.ValidToken(row.Name) {
		title = row.Name
	}
	fmt.Fprintf(text, "%s · %s", title, surfaceCode(row.Status))
	if row.Reason != "" {
		fmt.Fprintf(text, " · %s", surfaceCode(row.Reason))
	}
	if row.Responsible != "" {
		fmt.Fprintf(text, "\n处理方 %s", surfaceCode(row.Responsible))
		if contract.ValidAlias(string(row.Owner)) {
			fmt.Fprintf(text, " · 所有者 %s", row.Owner)
		}
	}
	// Role guidance is distinct from actions authorized for the bot. A human
	// viewing the link receives their own allowed actions from the service.
	if len(row.Questions) > 0 {
		text.WriteString("\n下一步 · 打开问题，由授权人员回答")
	} else if check := row.HostCheckExecution; check != nil && check.NextStep != "" {
		principal := "unknown"
		if contract.ValidAlias(string(check.Executor.Principal)) {
			principal = string(check.Executor.Principal)
		}
		fmt.Fprintf(text, "\n检查主体 · %s", principal)
		if contract.ValidAlias(string(check.Executor.Node.Node)) {
			fmt.Fprintf(text, " · %s", check.Executor.Node.Node)
		}
		if check.Missing != "" {
			fmt.Fprintf(text, "\n缺少证据 · %s", surfaceCode(check.Missing))
		}
		fmt.Fprintf(text, "\n下一步 · %s", surfaceGuidance(check.NextStep))
	} else if g := row.HostCheck; g != nil && g.Next != "" && row.Status == "blocked" {
		if len(g.Missing) != 0 {
			count := min(len(g.Missing), 6)
			missing := make([]string, 0, count)
			for _, item := range g.Missing[:count] {
				missing = append(missing, surfaceGuidance(item))
			}
			fmt.Fprintf(text, "\n缺少证据 · %s", strings.Join(missing, ", "))
		}
		fmt.Fprintf(text, "\n下一步 · %s", surfaceGuidance(g.Next))
	} else if row.NextStep != "" {
		fmt.Fprintf(text, "\n下一步 · %s", surfaceCode(row.NextStep))
	} else if row.Responsible == "human" {
		text.WriteString("\n下一步 · 由授权人员打开任务处理")
	} else if row.Reason == "ANSWER_RECORDED" {
		text.WriteString("\n下一步 · 由有权限的人员恢复任务")
	}
	if row.Generation != nil {
		fmt.Fprintf(text, "\n代次 %d", *row.Generation)
	} else {
		text.WriteString("\n代次未知")
	}
	if row.EvidenceAt != nil {
		fmt.Fprintf(text, " · 最近证据 %s", row.EvidenceAt.UTC().Format(time.RFC3339))
	} else {
		text.WriteString(" · 最近证据时间未知")
	}
	if in := row.Inputs; in != nil {
		fmt.Fprintf(text, "\n输入已存储 %d", in.Stored)
		if in.Covered != nil {
			fmt.Fprintf(text, " · 已覆盖 %d", in.Covered.Revision)
		} else {
			text.WriteString(" · 覆盖未知")
		}
	}
	path := presentation.TaskWebPath(row.ID)
	if len(row.Questions) == 1 {
		path = presentation.TaskQuestionWebPath(row.ID, row.Questions[0].ID)
	}
	fmt.Fprintf(text, "\n%s%s\n", origin, path)
}

func surfaceCode(value string) string {
	if contract.ValidToken(value) {
		return value
	}
	return "unknown"
}

// Guidance can include prose. Periods are allowed at sentence boundaries,
// where they cannot join domain labels. Invalid fields are replaced as a unit.
var surfaceSentence = regexp.MustCompile(`^[\pL\pM\pN _,;!?()'-]+(?:\. [\pL\pM\pN _,;!?()'-]+)*\.?$`)

func surfaceGuidance(value string) string {
	if len(value) > 240 || !surfaceSentence.MatchString(value) {
		return "unknown"
	}
	if value = strings.TrimSpace(value); value == "" {
		return "unknown"
	}
	return value
}
