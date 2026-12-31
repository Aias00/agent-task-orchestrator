package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func emitTaskStatus(opts Options, res envelope.Result, overview, cluster bool) int {
	if !overview || !res.OK {
		return emit(opts, res)
	}
	return emitOverview(opts, res, cluster, "")
}

func emitOverview(opts Options, res envelope.Result, cluster bool, localSource string) int {
	// Activity is a string on cards and a structured summary on parents.
	var header struct {
		Source     string `json:"source"`
		TaskSource string `json:"task_source"`
	}
	if err := json.Unmarshal(res.Data, &header); err != nil {
		return emit(opts, envelope.Fail(ports.ErrInternal, "", nil))
	}
	var rendered bytes.Buffer
	if header.TaskSource != "" {
		cluster = header.TaskSource != localSource
		fmt.Fprintln(&rendered, "Source", header.TaskSource)
	}
	if header.Source != "parent_checkpoint" {
		var card ports.ExecutionCard
		if json.Unmarshal(res.Data, &card) != nil || card.Kind != ports.StandaloneTask || card.TaskID == "" {
			return emit(opts, envelope.Fail(ports.ErrInternal, "", nil))
		}
		fmt.Fprintf(&rendered, "Task %s  %s [%s]\n", card.TaskID, card.RawStatus, card.DisplayPhase)
	} else {
		var view presentation.ParentOverview
		if json.Unmarshal(res.Data, &view) != nil || writeParentOverview(&rendered, view, cluster) != nil {
			return emit(opts, envelope.Fail(ports.ErrInternal, "", nil))
		}
	}
	out := opts.Out
	if opts.MCPMode {
		out = opts.Err
	}
	if _, err := rendered.WriteTo(out); err != nil {
		return envelope.ExitCode(ports.ErrInternal)
	}
	return 0
}

func writeParentOverview(out io.Writer, view presentation.ParentOverview, cluster bool) error {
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
	if seconds, ok := view.UpdatedAt.(float64); ok && seconds > 0 {
		fmt.Fprintf(table, "Checkpoint %s · control epoch %d\n", time.Unix(int64(seconds), 0).UTC().Format(time.RFC3339), view.ControlEpoch)
	}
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
	if c := view.Capacity; c != nil {
		fmt.Fprintf(table, "Graph slots occupied %d/%d at checkpoint\n", c.Occupied, c.Limit)
	}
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
	if repair := view.FinalRepair; repair != nil {
		writeFinalRepair(table, view.TaskID, *repair, cluster)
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

func writeFinalRepair(out io.Writer, parent ports.TaskID, repair presentation.FinalRepairGuidance, cluster bool) {
	command := func(action string, id ports.TaskID) string {
		if cluster {
			cmd := fmt.Sprintf("ato cluster %s --config CONFIG --task-id %s", action, id)
			switch action {
			case "resume", "input-add", "recheck", "resolve":
				cmd += " --request-id " + strings.ToUpper(strings.ReplaceAll(action, "-", "_")) + "_REQUEST_ID"
			}
			return cmd
		}
		if action == "evidence" || action == "recheck" {
			return fmt.Sprintf("ato project %s %s", action, id)
		}
		return fmt.Sprintf("ato %s %s", action, id)
	}
	fmt.Fprintf(out, "\nFinal acceptance repair (%s)\n", strings.ReplaceAll(repair.Kind, "_", " "))
	if repair.RunID != nil {
		fmt.Fprintf(out, "Final run %s, generation %d\n", *repair.RunID, repair.Generation)
	}
	if cluster {
		fmt.Fprintln(out, "Use a fresh request ID for each new operation. Reuse the ID and arguments when retrying the same operation.")
	}
	evidence := fmt.Sprintf("%s --section %s", command("evidence", repair.Evidence.TaskID), repair.Evidence.Section)
	if repair.ReviewSection != "" {
		evidence += " --review-section " + string(repair.ReviewSection)
	}
	if repair.ReviewID > 0 {
		evidence += fmt.Sprintf(" --review-id %d", repair.ReviewID)
	}
	if repair.ReviewGroupID > 0 {
		evidence += fmt.Sprintf(" --group-id %d", repair.ReviewGroupID)
	}
	fmt.Fprintf(out, "Inspect evidence: %s\n", evidence)
	if repair.Kind == "integration_conflict" {
		fmt.Fprintln(out, "Resolve the Git conflict at the integration site using the manifest.")
		if repair.CanResolve {
			fmt.Fprintf(out, "  %s --commit COMMIT\n", command("resolve", repair.Final.TaskID))
		}
		return
	}
	if repair.Kind == "checks_failed" || repair.Kind == "verification_environment" {
		if repair.CanRecheck {
			fmt.Fprintf(out, "For an environment failure, fix the environment and recheck the integrated tree.\n  %s\n", command("recheck", parent))
		} else {
			fmt.Fprintln(out, "For an environment failure, fix the environment and have an authorized operator recheck the integrated tree.")
		}
		if repair.Kind == "verification_environment" {
			return
		}
		if len(repair.Failures) == 0 {
			fmt.Fprintln(out, "Current criterion receipts are unavailable. Inspect the evidence before choosing a child.")
		}
	} else if repair.ReviewState == "unverified" {
		fmt.Fprintln(out, "Review applicability is unverified. Match the final run ID to run_id in the review history. If needed, pass next_cursor as --cursor to read the next page.")
	} else {
		fmt.Fprintln(out, "Trace the findings for this final run through the DAG to identify the source.")
	}
	fmt.Fprintln(out, "For a code change, choose a child. Mappings are clues and may be incomplete.")
	fmt.Fprintln(out, "A selected rebuild reruns the child and its downstream tasks, then verifies the new integration.")
	for _, failure := range repair.Failures {
		fmt.Fprintf(out, "  %s  failed  %s  (%s)\n", failure.Criterion, failure.ReceiptID, strings.ReplaceAll(failure.Mapping, "_", " "))
		for _, candidate := range failure.Candidates {
			fmt.Fprintf(out, "    %s (%s)\n", candidate.Member.ChildKey, candidate.Member.TaskID)
			var downstream []string
			for _, member := range candidate.Downstream {
				downstream = append(downstream, fmt.Sprintf("%s (%s)", member.ChildKey, member.TaskID))
			}
			if len(downstream) > 0 {
				fmt.Fprintf(out, "      Visible downstream: %s\n", strings.Join(downstream, ", "))
			}
			var retained []string
			for _, member := range candidate.Retained {
				retained = append(retained, member.ChildKey)
			}
			if len(retained) > 0 {
				fmt.Fprintf(out, "      Passed outside this rebuild: %s\n", strings.Join(retained, ", "))
			}
			if candidate.CanResume {
				fmt.Fprintf(out, "      %s --child-task-id %s\n", command("resume", parent), candidate.Member.TaskID)
				if candidate.CanAddInput {
					fmt.Fprintf(out, "      Send feedback after resume applies.\n      %s --text 'Describe the failure and include the receipt ID'\n", command("input-add", candidate.Member.TaskID))
				}
			}
		}
	}
	if repair.Truncated {
		fmt.Fprintln(out, "This list is limited. Use the final evidence and parent dependencies for the full visible scope.")
	}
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
	if h := row.Handoff; h != nil {
		writeHandoff(table, h)
	}
	if cleanup := row.DescendantCleanup; cleanup != nil {
		fmt.Fprintf(table, "  Go test descendants (%s)  %d exited, %d PID reused, %d unverified\n",
			strings.ReplaceAll(cleanup.Coverage, "_", " "), cleanup.Exited, cleanup.Replaced, cleanup.Unverified)
	}
}

func writeHandoff(out io.Writer, h *presentation.MemberHandoff) {
	if h.Wait != "" {
		fmt.Fprintf(out, "  Wait: %s", strings.ReplaceAll(h.Wait, "_", " "))
		if h.Process != "" {
			fmt.Fprintf(out, " · child process %s", h.Process)
		}
		if h.ObservedAt != nil {
			fmt.Fprintf(out, " · observed %s", h.ObservedAt.UTC().Format(time.RFC3339))
		}
		fmt.Fprintln(out)
	}
	if in := h.Input; in != nil && in.Stored > 0 {
		revision := func(v *ports.Revision) string {
			if v == nil {
				return "?"
			}
			return fmt.Sprint(*v)
		}
		fmt.Fprintf(out, "  Input revisions: stored %d, selected %s, prepared %s, covered %s\n",
			in.Stored, revision(in.Selected), revision(in.Prepared), revision(in.Covered))
	}
	if h.Base != "" {
		fmt.Fprintf(out, "  Integration base %s · pins %s\n", h.Base, h.PinState)
	}
	for _, pin := range h.Pins {
		fmt.Fprintf(out, "    %s · %s", pin.Key, pin.State)
		if pin.Generation != nil {
			fmt.Fprintf(out, " · generation %d · %s · %s", *pin.Generation, pin.RunID, pin.Commit)
		}
		fmt.Fprintln(out)
	}
	if r := h.Registration; r != nil {
		fmt.Fprintf(out, "  Parent receipt %s · manifest %s\n", r.ID, r.ManifestState)
	}
	for _, check := range h.Checks {
		fmt.Fprintf(out, "  %s · %s · attempt %d · event %d", check.Criterion, check.Status, check.Attempt, check.Event)
		if check.MaterialState != "" {
			fmt.Fprintf(out, " · input material %s", check.MaterialState)
		}
		fmt.Fprintln(out)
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
