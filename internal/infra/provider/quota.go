package provider

import (
	"context"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var quotaBindingChanged = errors.New("provider account or model binding changed")
var quotaExhausted = errors.New("structured account quota is exhausted")
var quotaUnverified = errors.New("provider did not confirm quota recovery")

// Check before turn/start. A terminal or ambiguous turn error cannot prove
// that the turn had no effect, even if an account reset is known.
func (s *appServer) checkQuota(ctx context.Context) error {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var binding ports.SHA256
	var limits object
	var allowed *bool
	if len(s.modelBinding) != 0 {
		account, accountErr := s.rpc(probe, "account/read", map[string]bool{"refreshToken": false}, false)
		user := field[string](account, "userId")
		if accountErr == nil && nativeID.MatchString(user) && field[string](field[object](account, "account"), "type") == "chatgpt" {
			usage, usageErr := s.rpc(probe, "account/rateLimits/read", nil, false)
			accountID := field[string](usage, "accountId")
			if usageErr == nil && nativeID.MatchString(accountID) {
				binding, _ = contract.Digest([]string{string(s.req.Dispatch.Run.Task.ID), "codex", s.modelBinding[0], s.modelBinding[1], user, accountID})
				allowed = field[*bool](usage, "ordinaryUsageAllowed")
				limits = field[object](field[object](usage, "rateLimitsByLimitId"), "codex")
				if limits == nil {
					limits = field[object](usage, "rateLimits")
				}
			}
		}
	}
	if s.req.QuotaBinding != "" && s.req.QuotaBinding != binding {
		return quotaBindingChanged
	}
	if allowed != nil && !*allowed {
		if reset := quotaReset(limits, timeNow()); reset != nil {
			s.quota = &ports.ProviderQuota{ResetAt: *reset, Binding: binding}
			return quotaExhausted
		}
	}
	if s.req.QuotaBinding != "" && (allowed == nil || !*allowed) {
		return quotaUnverified
	}
	return nil
}

func quotaReset(limits object, now time.Time) *time.Time {
	if limit := field[string](limits, "limitId"); limit != "" && limit != "codex" {
		return nil
	}
	if reason := field[string](limits, "rateLimitReachedType"); reason != "" && reason != "rate_limit_reached" {
		return nil
	}
	credits := field[object](limits, "credits")
	if field[bool](credits, "hasCredits") || field[bool](credits, "unlimited") || field[bool](limits, "spendControlReached") {
		return nil
	}
	var latest time.Time
	for _, key := range []string{"primary", "secondary"} {
		window := field[object](limits, key)
		used := field[*int](window, "usedPercent")
		if used == nil || *used != 100 {
			continue
		}
		reset := time.Unix(field[int64](window, "resetsAt"), 0).UTC()
		if !reset.After(now) || reset.After(now.Add(30*24*time.Hour)) {
			return nil
		}
		if reset.After(latest) {
			latest = reset
		}
	}
	if latest.Sub(now) <= 30*time.Second {
		return nil
	}
	return &latest
}
