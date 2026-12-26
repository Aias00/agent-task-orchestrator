package contract

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// PrepareBlindParallelDispatches validates a blind_parallel isolation group and
// returns per-member dispatch envelopes containing ONLY the original prompt,
// base commit, and neutral background facts—never coordinator drafts or sibling
// outputs.
func PrepareBlindParallelDispatches(group ports.BlindParallelGroup) ([]ports.BlindParallelDispatchEnvelope, error) {
	if strings.TrimSpace(group.GroupID) == "" || strings.TrimSpace(group.OriginalPrompt) == "" || len(group.Members) < 2 {
		return nil, Error(ports.ErrUsage, nil)
	}
	seenMembers := map[string]bool{}
	seenWorktrees := map[string]bool{}
	providers := map[ports.ProviderKind]bool{}
	envelopes := make([]ports.BlindParallelDispatchEnvelope, 0, len(group.Members))

	for _, m := range group.Members {
		id := strings.TrimSpace(m.MemberID)
		if id == "" || seenMembers[id] || m.Agent.Kind == "" {
			return nil, Error(ports.ErrUsage, nil)
		}
		seenMembers[id] = true
		if wt := strings.TrimSpace(m.Worktree); wt != "" {
			if seenWorktrees[wt] {
				// Blind siblings must never share a worktree.
				return nil, Error(ports.ErrUsage, nil)
			}
			seenWorktrees[wt] = true
		}
		providers[m.Agent.Kind] = true
		envelopes = append(envelopes, ports.BlindParallelDispatchEnvelope{
			GroupID:                  group.GroupID,
			MemberID:                 id,
			OriginalPrompt:           group.OriginalPrompt,
			BaseCommit:               group.BaseCommit,
			BackgroundFacts:          slices.Clone(group.BackgroundFacts),
			IsolatedFromSiblings:     true,
			CoordinatorDraftExcluded: true,
		})
	}
	if group.RequireHeteroModel && len(providers) < 2 {
		return nil, Error(ports.ErrUsage, nil)
	}
	return envelopes, nil
}

// JudgeBlindParallelGroup deterministically synthesizes settled blind_parallel
// proposals into agreed items, evidence-backed adoptions, rejected speculative
// or unverified claims, and escalated human decisions when verified positions
// genuinely diverge.
func JudgeBlindParallelGroup(groupID string, proposals []ports.BlindParallelProposal) ports.BlindParallelVerdict {
	verdict := ports.BlindParallelVerdict{
		GroupID:       groupID,
		ReadOnlyJudge: true,
	}
	type topicEntry struct {
		member   string
		passed   bool
		claim    ports.BlindClaim
	}
	byTopic := map[string][]topicEntry{}
	var topics []string
	for _, p := range proposals {
		for _, c := range p.Claims {
			t := strings.TrimSpace(c.Topic)
			if t == "" {
				continue
			}
			if _, ok := byTopic[t]; !ok {
				topics = append(topics, t)
			}
			byTopic[t] = append(byTopic[t], topicEntry{member: p.MemberID, passed: p.HostChecksPassed, claim: c})
		}
	}
	slices.Sort(topics)

	for _, topic := range topics {
		entries := byTopic[topic]
		// Separate verified/non-speculative entries from unverified/speculative ones.
		var valid []topicEntry
		for _, e := range entries {
			if e.claim.Speculative && !e.claim.Verified {
				verdict.RejectedItems = append(verdict.RejectedItems, ports.BlindVerdictItem{
					Topic:       topic,
					Position:    e.claim.Position,
					Members:     []string{e.member},
					EvidenceRef: e.claim.EvidenceRef,
					Reason:      "rejected unverified speculative claim",
				})
				continue
			}
			valid = append(valid, e)
		}
		if len(valid) == 0 {
			continue
		}

		// Group valid entries by normalized position.
		posMembers := map[string][]string{}
		posBest := map[string]topicEntry{}
		for _, e := range valid {
			norm := strings.ToLower(strings.Join(strings.Fields(e.claim.Position), " "))
			posMembers[norm] = append(posMembers[norm], e.member)
			prev, exists := posBest[norm]
			if !exists || (!prev.passed && e.passed) || (!prev.claim.Verified && e.claim.Verified) {
				posBest[norm] = e
			}
		}

		if len(posBest) == 1 {
			for norm, best := range posBest {
				members := slices.Clone(posMembers[norm])
				slices.Sort(members)
				item := ports.BlindVerdictItem{
					Topic:       topic,
					Position:    best.claim.Position,
					Members:     members,
					EvidenceRef: best.claim.EvidenceRef,
				}
				if len(members) > 1 {
					item.Reason = "all isolated members independently converged"
					verdict.AgreedItems = append(verdict.AgreedItems, item)
				} else if best.claim.Verified || best.passed {
					item.Reason = "adopted single-member insight verified against host evidence"
					verdict.AdoptedItems = append(verdict.AdoptedItems, item)
				} else {
					item.Reason = "single-member claim requires verification before adoption"
					verdict.RejectedItems = append(verdict.RejectedItems, item)
				}
			}
			continue
		}

		// Multiple distinct positions: check whether exactly one has stronger host/verified backing.
		var verifiedPositions []topicEntry
		for _, e := range posBest {
			if e.passed && e.claim.Verified {
				verifiedPositions = append(verifiedPositions, e)
			}
		}
		if len(verifiedPositions) == 1 {
			win := verifiedPositions[0]
			winNorm := strings.ToLower(strings.Join(strings.Fields(win.claim.Position), " "))
			members := slices.Clone(posMembers[winNorm])
			slices.Sort(members)
			verdict.AdoptedItems = append(verdict.AdoptedItems, ports.BlindVerdictItem{
				Topic:       topic,
				Position:    win.claim.Position,
				Members:     members,
				EvidenceRef: win.claim.EvidenceRef,
				Reason:      "adopted position backed by passing host checks and verified evidence",
			})
			for norm, e := range posBest {
				if norm == winNorm {
					continue
				}
				m := slices.Clone(posMembers[norm])
				slices.Sort(m)
				verdict.RejectedItems = append(verdict.RejectedItems, ports.BlindVerdictItem{
					Topic:       topic,
					Position:    e.claim.Position,
					Members:     m,
					EvidenceRef: e.claim.EvidenceRef,
					Reason:      "superseded by competing proposal with verified host evidence",
				})
			}
			continue
		}

		// Genuine unresolved disagreement: escalate neutrally for human decision.
		var summaries []string
		var allMembers []string
		keys := make([]string, 0, len(posBest))
		for k := range posBest {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			e := posBest[k]
			m := slices.Clone(posMembers[k])
			slices.Sort(m)
			allMembers = append(allMembers, m...)
			summaries = append(summaries, fmt.Sprintf("%s: %s", strings.Join(m, "+"), e.claim.Position))
		}
		slices.Sort(allMembers)
		verdict.EscalatedDisagreements = append(verdict.EscalatedDisagreements, ports.BlindVerdictItem{
			Topic:    topic,
			Position: strings.Join(summaries, " | "),
			Members:  slices.Compact(allMembers),
			Reason:   "both isolated positions have merit and require human decision",
		})
	}
	return verdict
}

// ValidateReadOnlyAdvisorRequest ensures a lightweight advisor request has zero
// write, network, commit, or push capabilities.
func ValidateReadOnlyAdvisorRequest(req ports.ReadOnlyAdvisorRequest) error {
	if strings.TrimSpace(req.Goal) == "" || strings.TrimSpace(req.CurrentMaterial) == "" {
		return Error(ports.ErrUsage, nil)
	}
	switch req.Purpose {
	case "copy_ux", "architecture_blindspot":
	default:
		return Error(ports.ErrUsage, nil)
	}
	if req.CommitRequested || req.PushRequested {
		return Error(ports.ErrForbidden, nil)
	}
	if req.Sandbox.Mode != "" && req.Sandbox.Mode != ports.SandboxReadOnly {
		return Error(ports.ErrForbidden, nil)
	}
	if req.Sandbox.NetworkAccess != nil && *req.Sandbox.NetworkAccess {
		return Error(ports.ErrForbidden, nil)
	}
	if len(req.Sandbox.WritableRoots) > 0 {
		return Error(ports.ErrForbidden, nil)
	}
	return nil
}

// GateAdvisorSuggestions enforces that every read-only advisor suggestion starts
// unverified and can only be adopted after explicit coordinator verification
// against real code/facts.
func GateAdvisorSuggestions(suggestions []ports.AdvisorSuggestion, verified map[string]bool, notes map[string]string) []ports.AdvisorSuggestion {
	out := make([]ports.AdvisorSuggestion, 0, len(suggestions))
	for _, s := range suggestions {
		item := s
		item.RequiresHostVerification = true
		if note := strings.TrimSpace(notes[s.ID]); note != "" {
			item.VerificationNote = note
		}
		if ok, checked := verified[s.ID]; checked {
			if ok {
				item.VerificationStatus = "verified_adopted"
			} else {
				item.VerificationStatus = "rejected_inaccurate"
			}
		} else {
			item.VerificationStatus = "unverified"
		}
		out = append(out, item)
	}
	slices.SortFunc(out, func(a, b ports.AdvisorSuggestion) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
