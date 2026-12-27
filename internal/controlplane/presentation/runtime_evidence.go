package presentation

import (
	"encoding/json"
	"math"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type MemberRuntimeEvidence struct {
	Task     ports.TaskID
	Final    bool
	Document ports.JSONDocument
}

type runtimeIncident struct {
	Fingerprint string  `json:"fingerprint"`
	Provider    *string `json:"provider"`
	Category    *string `json:"category"`
	Phase       *string `json:"phase"`
	Origin      *string `json:"origin"`
	Code        *string `json:"code"`
	FirstSeen   float64 `json:"first_seen"`
	LastSeen    float64 `json:"last_seen"`
	Occurrences int64   `json:"occurrences"`
}

type incidentReference struct {
	Task  ports.TaskID  `json:"task_id"`
	Event ports.EventID `json:"latest_event"`
}

type groupedIncident struct {
	runtimeIncident
	Evidence []incidentReference `json:"evidence"`
}

// ParentRuntimeEvidence aggregates the member read models. Missing child
// measurements prevent numeric totals. Final verification contributes incidents.
func ParentRuntimeEvidence(task ports.TaskID, members []MemberRuntimeEvidence) map[string]any {
	keys := []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens",
		"native_cost", "estimated_cost"}
	totals := make(map[string]float64, 2)
	tokens := make(map[string]int64, 4)
	usd := map[string]bool{"currency": true, "estimated_currency": true}
	incomplete := make(map[string]bool, len(keys))
	groups := make(map[string]*groupedIncident)
	unobserved := []ports.TaskID{}
	children := 0
	truncated := false
	for _, member := range members {
		var report struct {
			Usage     map[string]json.RawMessage `json:"usage"`
			Incidents []struct {
				runtimeIncident
				Latest ports.EventID `json:"latest_event"`
			} `json:"incidents"`
			Truncated bool `json:"incidents_truncated"`
		}
		if publicObject(member.Document) == nil || json.Unmarshal(member.Document, &report) != nil {
			unobserved = append(unobserved, member.Task)
			report.Usage, report.Incidents, report.Truncated = nil, nil, false
		}
		if !member.Final {
			children++
			for key := range usd {
				usd[key] = usd[key] && stringValue(report.Usage[key]) == "USD"
			}
			for _, key := range keys[:4] {
				var value *int64
				if json.Unmarshal(report.Usage[key], &value) == nil && value != nil && *value >= 0 && *value <= math.MaxInt64-tokens[key] {
					tokens[key] += *value
				} else {
					incomplete[key] = true
				}
			}
			for _, key := range keys[4:] {
				var value *float64
				if json.Unmarshal(report.Usage[key], &value) == nil && value != nil && *value >= 0 && !math.IsInf(totals[key]+*value, 0) {
					totals[key] += *value
				} else {
					incomplete[key] = true
				}
			}
		}
		truncated = truncated || report.Truncated
		for _, row := range report.Incidents {
			if row.Fingerprint == "" || row.Latest <= 0 || row.Occurrences <= 0 {
				continue
			}
			group := groups[row.Fingerprint]
			if group == nil {
				group = &groupedIncident{runtimeIncident: row.runtimeIncident}
				group.Occurrences = 0
				groups[row.Fingerprint] = group
			}
			group.FirstSeen = min(group.FirstSeen, row.FirstSeen)
			group.LastSeen = max(group.LastSeen, row.LastSeen)
			group.Occurrences += row.Occurrences
			group.Evidence = append(group.Evidence, incidentReference{Task: member.Task, Event: row.Latest})
		}
	}
	usage := map[string]any{"currency": nil, "estimated_currency": nil}
	for _, key := range keys {
		usage[key] = nil
		if children > 0 && !incomplete[key] {
			if token, ok := tokens[key]; ok {
				usage[key] = token
			} else {
				usage[key] = totals[key]
			}
		}
	}
	for key, complete := range usd {
		if children > 0 && complete {
			usage[key] = "USD"
		}
	}
	incidents := make([]*groupedIncident, 0, len(groups))
	for _, group := range groups {
		incidents = append(incidents, group)
	}
	slices.SortFunc(incidents, func(a, b *groupedIncident) int {
		if a.LastSeen > b.LastSeen {
			return -1
		}
		if a.LastSeen < b.LastSeen {
			return 1
		}
		return strings.Compare(a.Fingerprint, b.Fingerprint)
	})
	return map[string]any{"task_id": task, "usage": usage, "incidents": incidents[:min(20, len(incidents))],
		"incidents_truncated": truncated || len(incidents) > 20, "unobserved_tasks": unobserved}
}
