package provider

import (
	"context"
	"math"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type usageError struct{ err error }

func (e *usageError) Error() string { return "provider usage could not be journaled" }
func (e *usageError) Unwrap() error { return e.err }

type usageFields struct {
	input, output, cacheRead, cacheWrite, reasoning, total string
}

var usageKeys = map[string]usageFields{
	"codex_exec":       {input: "input_tokens", output: "output_tokens", cacheRead: "cached_input_tokens", reasoning: "reasoning_output_tokens", total: "total_tokens"},
	"codex_app_server": {input: "inputTokens", output: "outputTokens", cacheRead: "cachedInputTokens", cacheWrite: "cacheWriteInputTokens", reasoning: "reasoningOutputTokens", total: "totalTokens"},
	"claude":           {input: "input_tokens", output: "output_tokens", cacheRead: "cache_read_input_tokens", cacheWrite: "cache_creation_input_tokens"},
	"pi":               {input: "input", output: "output", cacheRead: "cacheRead", cacheWrite: "cacheWrite", total: "totalTokens"},
}

func tokens(data object, key string) *int64 {
	value := field[*int64](data, key)
	if value != nil && *value >= 0 && *value < 1<<53 {
		return value
	}
	return nil
}

func cost(value *float64) (*float64, *string) {
	currency := "USD"
	if value != nil && !math.IsNaN(*value) && *value >= 0 && *value < 1<<53 {
		return value, &currency
	}
	return nil, nil
}

func usage(ctx context.Context, req ports.WorkerRequest, source, scope, mode, event, thread string, data object, nativeCost *float64) error {
	if req.Hooks.Usage == nil {
		return nil
	}
	keys := usageKeys[source]
	var threadSHA *ports.SHA256
	if identifier(thread) {
		sum := contract.SHA256([]byte(thread))
		threadSHA = &sum
	}
	var estimated *float64
	if source == "pi" {
		estimated = field[*float64](field[object](data, "cost"), "total")
	}
	nativeCost, currency := cost(nativeCost)
	estimated, estimatedCurrency := cost(estimated)
	sample := ports.UsageSample{Run: req.Dispatch.Run, Provider: req.Agent.Kind, Source: source, ObservedAt: timeNow(),
		Input: tokens(data, keys.input), CachedInput: tokens(data, keys.cacheRead), Output: tokens(data, keys.output),
		Reasoning: tokens(data, keys.reasoning), Total: tokens(data, keys.total)}
	sample.Detail = jsonData(map[string]any{"scope": scope, "mode": mode, "event": event, "thread_sha256": threadSHA,
		"cache_write_tokens": tokens(data, keys.cacheWrite), "native_cost": nativeCost, "currency": currency,
		"estimated_cost": estimated, "estimated_currency": estimatedCurrency})
	return req.Hooks.Usage(ctx, sample)
}

func workerIncident(req ports.WorkerRequest, source, code, category, phase, execution, files, origin string) ports.JSONDocument {
	transport := req.Agent.Transport
	if transport == "" {
		transport = ports.WorkerBatch
	}
	return jsonData(map[string]any{"failure": map[string]any{"provider": req.Agent.Kind,
		"runtime": transport, "source": source, "code": code, "category": category, "phase": phase, "execution": execution,
		"side_effects": files, "origin": origin}})
}
