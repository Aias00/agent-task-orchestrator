package cli

import (
	"math"
	"regexp"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var insightCurrency = regexp.MustCompile(`^[A-Z]{3}$`)

func validInsightPricing(p ports.InsightPricing) bool {
	if p.Version == "" && len(p.Rates) == 0 {
		return true
	}
	if !contract.ValidRequestKey(p.Version) || len(p.Rates) == 0 || len(p.Rates) > 128 {
		return false
	}
	seen := map[[2]string]bool{}
	validRate := func(f *float64) bool { return f != nil && *f >= 0 && *f <= 1e9 && !math.IsNaN(*f) }
	for _, rate := range p.Rates {
		key := [2]string{string(rate.Provider), rate.Model}
		if seen[key] || !contract.ValidAlias(key[0]) || !contract.ValidModel(key[1]) ||
			!insightCurrency.MatchString(rate.Currency) || !validRate(rate.Input) || !validRate(rate.Output) {
			return false
		}
		seen[key] = true
	}
	return true
}
