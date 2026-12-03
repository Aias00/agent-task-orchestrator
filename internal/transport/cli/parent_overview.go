package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Aias00/agent-task-orchestrator/internal/parentactivity"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func emitTaskStatus(opts Options, res envelope.Result, overview bool) int {
	if !overview || !res.OK {
		return emit(opts, res)
	}
	var view presentation.ParentOverview
	if err := json.Unmarshal(res.Data, &view); err != nil {
		return emit(opts, envelope.Fail(ports.ErrInternal, "", nil))
	}
	out := opts.Out
	if opts.MCPMode {
		out = opts.Err
	}
	if view.Source != "parent_checkpoint" {
		var card ports.ExecutionCard
		if json.Unmarshal(res.Data, &card) != nil || card.Kind != ports.StandaloneTask || card.TaskID == "" {
			return emit(opts, envelope.Fail(ports.ErrInternal, "", nil))
		}
		if _, err := fmt.Fprintf(out, "Task %s  %s [%s]\n", card.TaskID, card.RawStatus, card.DisplayPhase); err != nil {
			return envelope.ExitCode(ports.ErrInternal)
		}
		return 0
	}
	if err := writeParentOverview(out, view); err != nil {
		return envelope.ExitCode(ports.ErrInternal)
	}
	return 0
}

func writeParentOverview(out io.Writer, view presentation.ParentOverview) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	parent := "Parent " + string(view.TaskID) + "  " + view.Status
	if view.DisplayPhase != "" {
		parent += " [" + string(view.DisplayPhase) + "]"
	}
	if view.StopRequested {
		parent += "  STOP requested"
	}
	if view.Reason != "" {
		parent += "  " + view.Reason
	}
	fmt.Fprintln(table, parent)
	if summary := presentation.ParentSummaryText(view); summary != "" {
		fmt.Fprintln(table, summary)
	}
	var counts []string
	for _, category := range []string{"running", "blocked", "waiting_dependencies", "waiting_human", "queued", "transitioning", "completed", "stopped", "unknown"} {
		if n := view.Counts[category]; n > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", n, overviewLabel(category)))
		}
	}
	fmt.Fprintf(table, "Children (%d)  %s\n", view.ChildCount, strings.Join(counts, ", "))
	if activity := view.Activity; activity != nil {
		fmt.Fprintf(table, "Passed %d/%d\n", activity.Passed, activity.ChildCount)
		if activity.FullRace+activity.Focused > 0 {
			fmt.Fprintf(table, "Observed %d full race, %d focused Go tests across %d members", activity.FullRace, activity.Focused, activity.Observed)
			if latest := parentactivity.LatestTest(*activity); latest != nil {
				fmt.Fprintf(table, ", latest test with events has %d packages passed", *latest.PackagesPassed)
			}
			fmt.Fprintln(table)
		}
		if len(activity.Duplicate) > 0 {
			fmt.Fprintln(table, "Overlapping full race tests in the same worktree")
		}
	}
	fmt.Fprintln(table)
	fmt.Fprintln(table, "CHILD / ID\tSTATUS\tREASON\tNEXT / OWNER\tWAITING FOR")
	stages := make(map[ports.TaskID]string)
	if view.Activity != nil {
		for _, m := range view.Activity.Members {
			stages[m.TaskID] = m.Stage
		}
	}
	for _, row := range view.Children {
		writeOverviewMember(table, row.ChildKey, row, view.Personal, stages[row.TaskID])
	}
	if view.FinalAcceptance != nil {
		writeOverviewMember(table, "Final verifier", *view.FinalAcceptance, view.Personal, stages[view.FinalAcceptance.TaskID])
	} else {
		fmt.Fprintln(table, "Final verifier\tunknown")
	}
	if len(view.RequirementCoverage) > 0 {
		fmt.Fprintln(table, "\nREQUIREMENT\tSTATUS\tDESCRIPTION")
		for _, row := range view.RequirementCoverage {
			status := strings.ReplaceAll(row.Status, "_", " ")
			fmt.Fprintf(table, "%s\t%s\t%s\n", row.ID, status, strconv.QuoteToGraphic(row.Description))
			for _, contribution := range row.Contributions {
				fmt.Fprintf(table, "  %s/%s\t%s\t%s\n", contribution.ChildKey, contribution.CriterionID,
					strings.ReplaceAll(contribution.Status, "_", " "), overviewCell(contribution.ReceiptID))
			}
			if row.FinalEvidence != nil && row.FinalEvidence.ReceiptID != "" {
				fmt.Fprintf(table, "  Final verifier\t\t%s\n", row.FinalEvidence.ReceiptID)
			}
		}
	}
	return table.Flush()
}

func writeOverviewMember(table io.Writer, name string, row presentation.MemberOverview, personal *presentation.ParentPersonalActions, stage string) {
	status := row.Status
	if row.DisplayPhase != "" {
		status += " [" + string(row.DisplayPhase) + "]"
	}
	if stage != "" {
		status += " (" + stage + ")"
	}
	if row.Category == "waiting_dependencies" {
		status += " (dependencies)"
	}
	if row.Category == "unknown" && status != "unknown" {
		status += " (unknown)"
	}
	var waiting []string
	for _, dep := range row.WaitingFor {
		waiting = append(waiting, overviewCell(dep.ChildKey, string(dep.TaskID), dep.Status))
	}
	var actions []string
	for _, action := range row.NextActions {
		if action.Operation == "accept" && personal != nil {
			continue
		}
		actions = append(actions, strings.ReplaceAll(action.Operation, "_", " "))
	}
	if personal != nil {
		for _, item := range personal.Items {
			if item.TaskID == row.TaskID && item.Freshness == "current" && (item.Operation == "accept" || item.Operation == "answer") {
				actions = append(actions, item.Operation+" "+item.Path)
			}
		}
	}
	next := overviewCell(strings.Join(actions, ", "), row.NextStep)
	if row.Responsible != "" {
		next += " / " + strings.ReplaceAll(row.Responsible, "_", " ")
	}
	fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", overviewCell(name, string(row.TaskID)), status,
		overviewCell(row.Reason), next, overviewCell(strings.Join(waiting, ", ")))
	if name != "" && row.TaskID != "" {
		fmt.Fprintf(table, "  %s\n", row.TaskID)
	}
	if cleanup := row.DescendantCleanup; cleanup != nil {
		fmt.Fprintf(table, "  Go test descendants (%s)  %d exited, %d PID reused, %d unverified\n",
			strings.ReplaceAll(cleanup.Coverage, "_", " "), cleanup.Exited, cleanup.Replaced, cleanup.Unverified)
	}
}

func overviewLabel(category string) string {
	switch category {
	case "waiting_dependencies":
		return "waiting on deps"
	case "waiting_human":
		return "waiting on human"
	default:
		return category
	}
}

func overviewCell(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return "-"
}
