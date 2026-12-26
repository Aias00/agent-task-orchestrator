package presentation

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	// DefaultDeskArchiveThresholdBytes archives raw items longer than 512 bytes
	// into out-of-band storage while keeping concise summary + reference pointers
	// inside the active reasoning context.
	DefaultDeskArchiveThresholdBytes = 512

	// MaxIMBriefRunes keeps IM/Feishu replies crisp and scannable.
	MaxIMBriefRunes = 240
)

// CompactActiveContext organizes active context like a clean desk: short
// conclusions and immutable references remain active, while bulky raw payloads
// are archived for authorized, version-checked on-demand retrieval.
func CompactActiveContext(items []ports.ContextDeskItem, thresholdBytes int) ports.ActiveContextDesk {
	if thresholdBytes <= 0 {
		thresholdBytes = DefaultDeskArchiveThresholdBytes
	}
	desk := ports.ActiveContextDesk{
		ThresholdBytes: thresholdBytes,
		Archive:        map[string]ports.ContextDeskItem{},
	}
	for _, item := range items {
		rawLen := len(item.RawContent)
		desk.TotalRawBytes += rawLen
		summary := strings.TrimSpace(item.Summary)
		if summary == "" {
			r := []rune(strings.TrimSpace(item.RawContent))
			if len(r) > 120 {
				summary = string(r[:120]) + "..."
			} else {
				summary = string(r)
			}
		}
		ref := ports.ArchivedDeskReference{
			RefID:    item.RefID,
			Kind:     item.Kind,
			Summary:  summary,
			Digest:   item.Digest,
			Version:  item.Version,
			RawBytes: rawLen,
		}
		if rawLen > thresholdBytes {
			ref.Archived = true
			desk.ArchivedCount++
			desk.Archive[item.RefID] = item
			desk.ActiveBytes += len(summary) + len(item.RefID) + len(item.Digest)
		} else {
			desk.ActiveBytes += rawLen
		}
		desk.ActiveItems = append(desk.ActiveItems, ref)
	}
	return desk
}

// ExpandArchivedReference retrieves full raw content from an ActiveContextDesk
// ONLY when the caller is authorized AND the expected version & digest match.
func ExpandArchivedReference(
	desk ports.ActiveContextDesk,
	refID string,
	authorized bool,
	expectedVersion int,
	expectedDigest ports.SHA256,
) (ports.ContextDeskItem, error) {
	if !authorized {
		return ports.ContextDeskItem{}, contract.Error(ports.ErrForbidden, nil)
	}
	item, ok := desk.Archive[refID]
	if !ok {
		return ports.ContextDeskItem{}, contract.Error(ports.ErrNotFound, nil)
	}
	if expectedVersion > 0 && item.Version != expectedVersion {
		return ports.ContextDeskItem{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	if expectedDigest != "" && item.Digest != expectedDigest {
		return ports.ContextDeskItem{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return item, nil
}

// ClusterExceptions folds raw exception signals by
// (reason_code, blocker_category, scope_or_criterion) into governance cards
// while preserving every distinct occurrence_id for audited batch action.
func ClusterExceptions(signals []ports.ExceptionSignal) []ports.ExceptionCluster {
	type key struct {
		reason   string
		category string
		scope    string
	}
	byKey := map[key]*ports.ExceptionCluster{}
	for _, s := range signals {
		k := key{
			reason:   strings.TrimSpace(s.ReasonCode),
			category: strings.TrimSpace(s.BlockerCategory),
			scope:    strings.TrimSpace(s.ScopeOrCriterion),
		}
		c, ok := byKey[k]
		if !ok {
			c = &ports.ExceptionCluster{
				ClusterKey:       fmt.Sprintf("%s|%s|%s", k.reason, k.category, k.scope),
				ReasonCode:       k.reason,
				BlockerCategory:  k.category,
				ScopeOrCriterion: k.scope,
			}
			byKey[k] = c
		}
		c.Count++
		c.Items = append(c.Items, s)
		if !slices.Contains(c.AffectedTasks, s.TaskID) {
			c.AffectedTasks = append(c.AffectedTasks, s.TaskID)
		}
		if s.OccurrenceID != "" && !slices.Contains(c.DistinctOccurrences, s.OccurrenceID) {
			c.DistinctOccurrences = append(c.DistinctOccurrences, s.OccurrenceID)
		}
		if s.EvidenceRef != "" && !slices.Contains(c.EvidenceRefs, s.EvidenceRef) {
			c.EvidenceRefs = append(c.EvidenceRefs, s.EvidenceRef)
		}
	}

	out := make([]ports.ExceptionCluster, 0, len(byKey))
	for _, c := range byKey {
		slices.Sort(c.AffectedTasks)
		slices.Sort(c.DistinctOccurrences)
		slices.Sort(c.EvidenceRefs)
		if c.Count == 1 {
			c.Summary = c.Items[0].Summary
		} else {
			c.Summary = fmt.Sprintf("%d tasks hit %s (%s / %s); %d occurrences ready for batch governance.",
				len(c.AffectedTasks), c.ReasonCode, c.BlockerCategory, c.ScopeOrCriterion, len(c.DistinctOccurrences))
		}
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b ports.ExceptionCluster) int {
		if d := cmp.Compare(b.Count, a.Count); d != 0 {
			return d
		}
		return cmp.Compare(a.ClusterKey, b.ClusterKey)
	})
	return out
}

// BuildLayeredSummary separates concise human-readable outcomes (with a short
// IM-friendly brief) from expandable engineering evidence (diff, receipts, trace).
func BuildLayeredSummary(
	whatWasDone string,
	visibleChanges []string,
	decisionPrompt string,
	options []ports.DecisionOptionSummary,
	engineering ports.EngineeringEvidenceLayer,
) ports.LayeredExecutionSummary {
	done := strings.TrimSpace(whatWasDone)
	var imParts []string
	if done != "" {
		imParts = append(imParts, done)
	}
	if len(visibleChanges) > 0 {
		imParts = append(imParts, strings.Join(visibleChanges[:min(len(visibleChanges), 2)], "；"))
	}
	if prompt := strings.TrimSpace(decisionPrompt); prompt != "" {
		imParts = append(imParts, prompt)
	}
	imBrief := strings.Join(imParts, " ")
	runes := []rune(imBrief)
	if len(runes) > MaxIMBriefRunes {
		imBrief = string(runes[:MaxIMBriefRunes-1]) + "…"
	}

	return ports.LayeredExecutionSummary{
		Human: ports.HumanResultSummary{
			WhatWasDone:     done,
			VisibleChanges:  slices.Clone(visibleChanges),
			DecisionPrompt:  strings.TrimSpace(decisionPrompt),
			DecisionOptions: slices.Clone(options),
			IMBrief:         imBrief,
		},
		Engineering: engineering,
	}
}
