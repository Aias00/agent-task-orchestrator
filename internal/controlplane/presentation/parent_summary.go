package presentation

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type ParentEvidenceLink struct {
	TaskID  ports.TaskID          `json:"task_id"`
	Section ports.EvidenceSection `json:"section"`
}

type ParentAttention struct {
	Kind        string                 `json:"kind"`
	Member      *OverviewMemberStatus  `json:"member,omitempty"`
	RunID       *ports.RunID           `json:"run_id,omitempty"`
	Generation  *ports.Generation      `json:"generation,omitempty"`
	ProductID   ports.ProductID        `json:"product_id,omitempty"`
	Status      string                 `json:"status"`
	Reason      string                 `json:"reason,omitempty"`
	Responsible string                 `json:"responsible,omitempty"`
	LastKnown   *OverviewMemberStatus  `json:"last_known,omitempty"`
	LastKnownAt *time.Time             `json:"last_known_at,omitempty"`
	At          *time.Time             `json:"at,omitempty"`
	Affected    []OverviewMemberStatus `json:"affected,omitempty"`
	Evidence    *ParentEvidenceLink    `json:"evidence,omitempty"`
}

type ParentActivity struct {
	At       time.Time              `json:"at"`
	Members  int                    `json:"members"`
	FullRace int                    `json:"full_race,omitempty"`
	Repeated bool                   `json:"suspected_duplicate,omitempty"`
	Samples  []ParentActivitySample `json:"samples"`
}

type ParentActivitySample struct {
	TaskID           ports.TaskID     `json:"task_id"`
	ChildKey         string           `json:"child_key"`
	RunID            ports.RunID      `json:"run_id"`
	Generation       ports.Generation `json:"generation"`
	At               time.Time        `json:"at"`
	WorktreeChangeAt *time.Time       `json:"worktree_change_at,omitempty"`
	FullRace         *int             `json:"full_race,omitempty"`
}

type ParentSummary struct {
	Primary     ParentAttention    `json:"primary"`
	Other       []ParentAttention  `json:"other,omitempty"`
	Recent      *ParentAttention   `json:"recent_progress,omitempty"`
	Activity    *ParentActivity    `json:"activity,omitempty"`
	Parallelism *ParentParallelism `json:"parallelism,omitempty"`
}

func checkpointAt(doc ports.JSONDocument, field string) *time.Time {
	return record.Get[*time.Time](publicObject(doc), field)
}

func parentMembers(p ports.ParentSnapshot) []ports.ChildSnapshot {
	members := slices.Clone(p.Children)
	if p.Final.Task.ID != "" {
		members = append(members, p.Final)
	}
	return members
}

func parentSummary(p ports.ParentSnapshot, overview ParentOverview, allowed func(ports.ActionHint) bool, now time.Time) *ParentSummary {
	members := parentMembers(p)
	rows := slices.Clone(overview.Children)
	if overview.FinalAcceptance != nil {
		rows = append(rows, *overview.FinalAcceptance)
	}
	summary := &ParentSummary{}
	evidence := func(id ports.TaskID, section ports.EvidenceSection) *ParentEvidenceLink {
		if allowed == nil || !allowed(ports.ActionHint{Operation: ports.OpEvidence, Target: ports.TaskTarget{TaskID: id}}) {
			return nil
		}
		return &ParentEvidenceLink{TaskID: id, Section: section}
	}

	// The reverse edges here are the unsatisfied edges of the visible DAG.
	// Traversing them counts each affected member only once, including in a diamond.
	downstream := make(map[ports.TaskID][]OverviewMemberStatus)
	for _, row := range rows {
		for _, dep := range row.WaitingFor {
			downstream[dep.TaskID] = append(downstream[dep.TaskID], row.OverviewMemberStatus)
		}
	}
	affected := func(root ports.TaskID) []OverviewMemberStatus {
		var result []OverviewMemberStatus
		queue := []ports.TaskID{root}
		seen := map[ports.TaskID]bool{root: true}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			for _, row := range downstream[id] {
				if !seen[row.TaskID] {
					seen[row.TaskID] = true
					result = append(result, row)
					queue = append(queue, row.TaskID)
				}
			}
		}
		return result
	}

	byID := make(map[ports.TaskID]ports.ChildSnapshot, len(members))
	for _, member := range members {
		byID[member.Task.ID] = member
	}
	var attention []ParentAttention
	for _, row := range rows {
		member := byID[row.TaskID]
		isFinal := row.TaskID == p.Final.Task.ID
		kind := row.Category
		switch {
		case isFinal && row.Category != "completed" && row.Category != "waiting_dependencies" && row.Category != "stopped":
			kind = "final_acceptance"
		case row.Category == "blocked", row.Category == "waiting_human", row.Category == "unknown":
		case row.Category == "waiting_dependencies":
			// Prefer a known blocking member over a derivative wait. A wait
			// on a hidden or unavailable source can still explain this row.
			if !slices.ContainsFunc(row.WaitingFor, func(d OverviewMemberStatus) bool { return d.TaskID == "" }) {
				continue
			}
		default:
			continue
		}
		item := ParentAttention{Kind: kind, Member: &row.OverviewMemberStatus, Status: row.Status,
			Reason: row.Reason, Responsible: row.Responsible, At: checkpointAt(member.Document, "state_at"),
			Affected: affected(row.TaskID), Evidence: evidence(row.TaskID, ports.EvidenceTimeline)}
		if row.Category == "unknown" {
			if state, at := lastKnownMemberState(member); state != "" {
				identity := row.OverviewMemberStatus
				identity.Status = state
				item.LastKnown, item.LastKnownAt = &identity, at
			}
		}
		if isFinal && item.Responsible == "unknown" && row.Category == "running" {
			item.Responsible = "execution_host"
		}
		attention = append(attention, item)
	}
	slices.SortStableFunc(attention, func(a, b ParentAttention) int {
		if order := cmp.Compare(len(b.Affected), len(a.Affected)); order != 0 {
			return order
		}
		if (a.Kind == "final_acceptance") != (b.Kind == "final_acceptance") {
			if a.Kind == "final_acceptance" {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Member.TaskID, b.Member.TaskID)
	})

	// Passed receipts are deduplicated. A live downstream member can append
	// arbitrarily many settlements without refreshing its producer's receipt.
	if n := record.Get[record.Object](publicObject(p.Document), "receipt_outbox"); n != nil {
		events := record.Get[[]record.Object](n, "events")
		for i := len(events) - 1; i >= 0; i-- {
			raw := events[i]
			kind := record.Get[string](raw, "type")
			if kind != "passed" && kind != "final_acceptance_passed" {
				continue
			}
			id := record.Get[ports.TaskID](raw, "child_id")
			member, ok := byID[id]
			at := record.StoredTime(record.Get[*float64](raw, "created_at"))
			if !ok || at == nil || at.After(now) || summary.Recent != nil && !at.After(*summary.Recent.At) ||
				(kind == "final_acceptance_passed") != (id == p.Final.Task.ID) ||
				raw["parent_id"] != nil && record.Get[ports.TaskID](raw, "parent_id") != p.Task.ID ||
				raw["child_key"] != nil && record.Get[string](raw, "child_key") != member.Task.ChildName ||
				member.State != "passed" || !currentArtifact(member) ||
				!record.Equal(member.RunID, record.Get[*ports.RunID](raw, "run_id")) ||
				!record.Equal(&member.Generation, record.Get[*ports.Generation](raw, "generation")) ||
				member.Artifact.ProductID != record.Get[ports.ProductID](raw, "product_id") {
				continue
			}
			identity := overviewIdentity(member)
			summary.Recent = &ParentAttention{Kind: "accepted_product", Member: &identity, Status: member.State,
				RunID: member.RunID, Generation: &member.Generation, ProductID: member.Artifact.ProductID,
				At: at, Responsible: "execution_host", Evidence: evidence(id, ports.EvidenceHistory)}
		}
	}
	summary.Activity = parentActivity(members, now)
	switch {
	case p.Stop, p.Status == "completed", p.Status == "stopped", p.Status == "failed":
		summary.Primary = ParentAttention{Kind: "parent_state", Status: overview.Status, Reason: overview.Reason,
			Responsible: "scheduler", At: checkpointAt(p.Document, "state_at"), Evidence: evidence(p.Task.ID, ports.EvidenceManifest)}
		if p.Stop && p.Status != "stopped" {
			summary.Primary.Status = "stop_requested"
			summary.Primary.At = p.StopAt
			for _, row := range rows {
				if row.Category != "completed" && row.Category != "stopped" {
					summary.Primary.Affected = append(summary.Primary.Affected, row.OverviewMemberStatus)
				}
			}
		}
		if summary.Primary.At == nil && !p.Updated.IsZero() {
			summary.Primary.At = &p.Updated
		}
		summary.Recent, summary.Activity = nil, nil
	case len(attention) > 0:
		summary.Primary, summary.Other = attention[0], attention[1:]
	case p.Status == "blocked" || p.Status == "unknown" || p.Status == "waiting_input":
		summary.Primary = ParentAttention{Kind: "parent_state", Status: overview.Status, Reason: overview.Reason,
			Responsible: "controller", At: checkpointAt(p.Document, "state_at"), Evidence: evidence(p.Task.ID, ports.EvidenceManifest)}
	case summary.Activity != nil:
		summary.Primary = ParentAttention{Kind: "activity", Status: overview.Status, Responsible: "execution_host", At: &summary.Activity.At}
		if summary.Activity.Members == 1 {
			sample := summary.Activity.Samples[0]
			identity := overviewIdentity(byID[sample.TaskID])
			summary.Primary.Member = &identity
			summary.Primary.RunID, summary.Primary.Generation = &sample.RunID, &sample.Generation
			summary.Primary.Evidence = evidence(sample.TaskID, ports.EvidenceTimeline)
		}
	default:
		summary.Primary = ParentAttention{Kind: "checkpoint", Status: overview.Status, Responsible: "scheduler"}
		if overview.Counts["running"] == 1 {
			for _, row := range rows {
				if row.Category == "running" {
					summary.Primary.Member = &row.OverviewMemberStatus
					summary.Primary.RunID, summary.Primary.Generation = row.RunID, &row.Generation
					break
				}
			}
		}
	}
	return summary
}

func lastKnownMemberState(member ports.ChildSnapshot) (string, *time.Time) {
	last := record.Get[record.Object](publicObject(member.Document), "last_known_state")
	if !record.Equal(record.Get[*ports.RunID](last, "run_id"), member.RunID) ||
		!record.Equal(record.Get[*ports.Generation](last, "generation"), &member.Generation) {
		return "", nil
	}
	return checkpointCode(record.Get[string](last, "state")), record.Get[*time.Time](last, "at")
}

func currentArtifact(m ports.ChildSnapshot) bool {
	a := m.Artifact
	return a != nil && a.ProductID != "" && m.RunID != nil && a.TaskID == m.Task.ID &&
		a.Generation == m.Generation && a.RunID == *m.RunID
}

// ParentSummaryText is shared by CLI status and progress deliveries.
func ParentSummaryText(v ParentOverview) string {
	if v.Summary == nil {
		return ""
	}
	s := v.Summary
	item := s.Primary
	label := strings.ReplaceAll(item.Kind, "_", " ") + " · " + strings.ReplaceAll(item.Status, "_", " ")
	if item.Member != nil {
		label += " · " + coalesce(item.Member.ChildKey, string(item.Member.TaskID))
	}
	if item.Reason != "" {
		label += " · " + item.Reason
	}
	if item.Responsible != "" {
		label += " · " + strings.ReplaceAll(item.Responsible, "_", " ")
	}
	if item.At != nil {
		label += " · " + item.At.UTC().Format(time.RFC3339)
	}
	if len(item.Affected) > 0 {
		label += fmt.Sprintf(" · %d affected members", len(item.Affected))
	}
	if item.LastKnown != nil {
		label += " · last verified " + item.LastKnown.Status
		if item.LastKnownAt != nil {
			label += " at " + item.LastKnownAt.UTC().Format(time.RFC3339)
		}
	}
	if item.Evidence != nil {
		label += " · " + TaskWebPath(item.Evidence.TaskID)
	}
	label += fmt.Sprintf(" · %d/%d children passed or completed · %d running", v.Counts["completed"], v.ChildCount, v.Counts["running"])
	for _, count := range []string{"queued", "waiting_dependencies", "transitioning", "blocked", "waiting_human", "unknown", "stopped"} {
		if n := v.Counts[count]; n > 0 {
			label += fmt.Sprintf(" · %d %s", n, strings.ReplaceAll(count, "_", " "))
		}
	}
	if s.Recent != nil && s.Recent.Member != nil && s.Recent.At != nil {
		label += " · recent " + strings.ReplaceAll(s.Recent.Kind, "_", " ") + " " + coalesce(s.Recent.Member.ChildKey, string(s.Recent.Member.TaskID)) + " at " + s.Recent.At.UTC().Format(time.RFC3339)
	}
	if a := s.Activity; a != nil {
		label += fmt.Sprintf(" · activity sampled for %d at %s", a.Members, a.At.UTC().Format(time.RFC3339))
		var edited *ParentActivitySample
		for i := range a.Samples {
			sample := &a.Samples[i]
			if sample.WorktreeChangeAt != nil && (edited == nil || sample.WorktreeChangeAt.After(*edited.WorktreeChangeAt)) {
				edited = sample
			}
		}
		if edited != nil {
			label += " · worktree changed " + coalesce(edited.ChildKey, string(edited.TaskID)) + " at " + edited.WorktreeChangeAt.UTC().Format(time.RFC3339)
		}
		if a.FullRace > 0 {
			label += fmt.Sprintf(" · %d observed full race commands", a.FullRace)
		}
		if a.Repeated {
			label += " · suspected duplicate within a member"
		}
	}
	if v.Personal != nil {
		label += PersonalActionsText(*v.Personal)
	}
	// Only the status overview joins graph capacity. Progress deliveries use
	// the same summary formatter without that authorized detail.
	if s.Parallelism != nil && v.Capacity != nil {
		label += " · " + s.Parallelism.text()
	}
	return label
}

func parentActivity(members []ports.ChildSnapshot, now time.Time) *ParentActivity {
	a := &ParentActivity{}
	for _, member := range members {
		sample, ok := currentWorkerActivity(member, now)
		if !ok {
			continue
		}
		a.Members++
		a.Samples = append(a.Samples, ParentActivitySample{TaskID: member.Task.ID, ChildKey: member.Task.ChildName,
			RunID: sample.Run, Generation: member.Generation, At: sample.At, WorktreeChangeAt: sample.WorktreeChangeAt, FullRace: sample.FullRace})
		if sample.At.After(a.At) {
			a.At = sample.At
		}
		if sample.FullRace != nil {
			a.FullRace += *sample.FullRace
			a.Repeated = a.Repeated || *sample.FullRace > 1
		}
	}
	if a.Members == 0 {
		return nil
	}
	return a
}

func currentWorkerActivity(member ports.ChildSnapshot, now time.Time) (ports.WorkerActivity, bool) {
	if member.State != "running" || member.RunID == nil {
		return ports.WorkerActivity{}, false
	}
	sample := record.Get[ports.WorkerActivity](publicObject(member.Document), "worker_activity")
	if obs := member.Observation; obs != nil && matchesProgressRun(obs.Run, member.Task.ID, member.RunID, &member.Generation) {
		if obs.Run.State == ports.RunSettled || obs.Run.StartedAt != nil && sample.At.Before(*obs.Run.StartedAt) {
			return ports.WorkerActivity{}, false
		}
		if obs.Run.StartedAt != nil && sample.WorktreeChangeAt != nil && sample.WorktreeChangeAt.Before(*obs.Run.StartedAt) {
			sample.WorktreeChangeAt = nil
		}
	}
	return sample, sample.Binds(member.Task.ID, *member.RunID, member.Generation, now)
}
