package integrationtests

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"testing"
)

func TestMixedCumulativeAndDeltaUsageWithRetries(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	b := f.claim(t, taskOne, runOne)
	record := func(attempt int, provider ports.ProviderKind, source, scope, mode string) {
		t.Helper()
		b.Attempt = ports.Attempt(attempt)
		details, err := json.Marshal(map[string]any{"attempt": attempt})
		must(t, err)
		must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: b, Event: &ports.Event{Kind: "worker_dispatch_open", Detail: details}}))
		sample := func(event string, input, output int64) ports.UsageSample {
			d := map[string]any{"event": event, "scope": scope, "mode": mode}
			if provider == ports.ProviderPi {
				d["cache_write_tokens"] = 0
				d["native_cost"] = 0.1
				d["currency"] = "USD"
			}
			detail, err := json.Marshal(d)
			must(t, err)
			return ports.UsageSample{Run: b, Provider: provider, Source: source, Input: &input, Output: &output, CachedInput: pointer(int64(0)), Detail: detail}
		}
		var samples []ports.UsageSample
		if mode == "cumulative" {
			a, z := sample("initial", 2, 3), sample("latest", 5, 3)
			samples = []ports.UsageSample{a, z, a, z}
		} else {
			a, z := sample("turn-1", 3, 4), sample("turn-2", 3, 4)
			samples = []ports.UsageSample{a, a, z}
		}
		must(t, f.store.SaveUsage(f.ctx, b, samples))
	}
	record(1, ports.ProviderCodex, "codex_app_server", "fresh_thread", "cumulative")
	record(2, ports.ProviderPi, "pi", "invocation", "delta")
	raw, err := f.store.RuntimeEvidence(f.ctx, taskOne, ports.EvidenceRuntime, 0, 20)
	must(t, err)
	report := decode[struct{ Usage map[string]any }](t, raw).Usage
	for field, want := range map[string]any{"samples": float64(3), "input_tokens": float64(11), "output_tokens": float64(11), "native_cost": nil, "estimated_cost": nil, "cache_write_tokens": nil} {
		if got, present := report[field]; !present || got != want {
			t.Errorf("usage %s: %v (present %v), want %v", field, got, present, want)
		}
	}
	page, err := f.store.RuntimeEvidence(f.ctx, taskOne, ports.EvidenceUsage, 0, 1)
	must(t, err)
	items := decode[struct {
		Samples []map[string]any
		Next    *int64 `json:"next_cursor"`
	}](t, page)
	if len(items.Samples) != 1 || items.Next == nil || *items.Next <= 0 {
		t.Fatalf("invalid sample cursor: %s", page)
	}
}
