package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const maxReceiptBytes = 64 << 10

type outcome struct {
	state, code, taskID string
	ambiguous           bool
}

type submitter struct {
	endpoint, token string
	client          *http.Client
}

func newSubmitter(endpoint, token string) submitter {
	// ATO is a fixed private destination. Use direct connections and let the
	// durable worker account for any replay of the POST.
	return submitter{endpoint, token, directClient(20*time.Second, 17*time.Second)}
}

func directClient(timeout, headers time.Duration) *http.Client {
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		TLSHandshakeTimeout:    4 * time.Second,
		ResponseHeaderTimeout:  headers,
		MaxResponseHeaderBytes: 16 << 10,
		IdleConnTimeout:        30 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s submitter) request(ctx context.Context, method, suffix, key string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint+suffix, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+s.token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
	}
	return req, nil
}

func (s submitter) submit(ctx context.Context, j job) outcome {
	key := j.key
	if j.chatScope != "" {
		key = chatResultKey(key)
	}
	req, err := s.request(ctx, http.MethodPost, "", key, j.request)
	if err != nil {
		return outcome{state: rejected, code: "invalid_destination"}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return retryOutcome("transport_error", "")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return outcome{state: uncertain, code: "redirect_refused", ambiguous: true}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	if err != nil || len(raw) > maxReceiptBytes {
		return retryOutcome("unreadable_receipt", "")
	}
	return receipt(resp.StatusCode, raw)
}

func chatResultKey(key string) string {
	return contract.FeishuResultKeyPrefix + strings.TrimPrefix(key, webhookKeyPrefix)
}

func (cfg settings) submitOnRoute(ctx context.Context, s submitter, j job) outcome {
	current, ok := cfg.messageRoute(j.message)
	if group := cfg.groupFor(j.message); group != nil {
		current, ok = group[j.repo]
	}
	var frozen struct {
		Node string `json:"node"`
	}
	if !ok || current.repo != j.repo ||
		!decodeObject(j.request, &frozen) || current.node != frozen.Node {
		return outcome{state: rejected, code: "route_changed"}
	}
	return s.submit(ctx, j)
}

func receipt(status int, raw []byte) outcome {
	var res envelope.Result
	if !decodeObject(raw, &res) || res.SchemaVersion != ports.EnvelopeVersion {
		return retryOutcome("invalid_receipt", "")
	}
	if status == http.StatusAccepted && res.OK && res.Error == nil {
		var data struct {
			TaskID string `json:"task_id"`
			Detail struct {
				Dispatch    string            `json:"dispatch"`
				LaunchState ports.EffectState `json:"launch_state"`
			}
		}
		if json.Unmarshal(res.Data, &data) != nil || !contract.ValidID(data.TaskID, "task") {
			return retryOutcome("invalid_receipt", "")
		}
		switch data.Detail.LaunchState {
		case ports.EffectNotIssued, ports.EffectRejected:
			return outcome{state: dispatchFailed, code: "dispatch_failed", taskID: data.TaskID}
		case ports.EffectApplied:
			return outcome{state: submitted, code: "dispatch_started", taskID: data.TaskID}
		}
		if data.Detail.Dispatch == "failed" {
			return outcome{state: dispatchFailed, code: "dispatch_failed", taskID: data.TaskID}
		}
		return outcome{state: submitted, code: "ato_accepted", taskID: data.TaskID}
	}
	if res.OK || res.Error == nil || status != envelope.HTTPStatus(res) {
		return retryOutcome("unexpected_response", "")
	}
	var taskID string
	if id := res.Error.TaskID; id != nil && contract.ValidID(string(*id), "task") {
		taskID = string(*id)
	}
	code := res.Error.Code
	switch code {
	case ports.ErrRequestConflict:
		return outcome{state: conflict, code: string(code), taskID: taskID}
	case ports.ErrUsage, ports.ErrInvalidRepo, ports.ErrInvalidSpec, ports.ErrInvalidJSON,
		ports.ErrBodyTooLarge, ports.ErrUnsupportedVersion, ports.ErrAuthRequired, ports.ErrForbidden:
		return outcome{state: rejected, code: string(code), taskID: taskID}
	case ports.ErrRequestUnresolved, ports.ErrBusy, ports.ErrInternal, ports.ErrExecutionUnknown:
		return retryOutcome(string(code), taskID)
	default:
		return retryOutcome("ato_error", taskID)
	}
}

func retryOutcome(code, taskID string) outcome {
	return outcome{state: retry, code: code, taskID: taskID, ambiguous: true}
}

type worker struct {
	store  *store
	submit func(context.Context, job) outcome
	now    func() time.Time
}

func (w worker) run(ctx context.Context, messaging *conversationWorker) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		worked, err := w.step(ctx)
		if err == nil && messaging != nil && ctx.Err() == nil {
			var handled bool
			handled, err = messaging.step(ctx)
			worked = worked || handled
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if !worked {
			select {
			case <-tick.C:
			case <-ctx.Done():
			}
		}
	}
	return nil
}

func (w worker) step(ctx context.Context) (bool, error) {
	now := w.now()
	j, err := w.store.due(ctx, now)
	if err != nil || j.key == "" {
		return false, err
	}
	if j.attempts >= maxAttempts {
		result := outcome{state: uncertain, code: "attempt_interrupted", ambiguous: true}
		return true, w.store.settle(ctx, j, result, now, now)
	}
	if err := w.store.reserve(ctx, j, now); err != nil {
		return false, err
	}
	j.ambiguous = j.ambiguous || j.state == inFlight
	j.attempts++
	result := w.submit(ctx, j)
	if err := ctx.Err(); err != nil {
		return false, err // The reserved attempt remains recoverable.
	}
	now = w.now()
	next := now
	switch result.state {
	case retry:
		if j.attempts >= maxAttempts {
			result.state = uncertain
		} else {
			next = now.Add(time.Duration(1<<j.attempts) * time.Second)
		}
	case rejected:
		if j.ambiguous {
			result.state = uncertain
			result.ambiguous = true
		}
	case conflict:
		result.ambiguous = j.ambiguous
	}
	return true, w.store.settle(ctx, j, result, next, now)
}
