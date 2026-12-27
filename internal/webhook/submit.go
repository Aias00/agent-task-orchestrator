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

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const maxReceiptBytes = 64 << 10

type outcome struct {
	state, code, taskID string
	ambiguous           bool
	confirmed           bool
	issue               ports.IssueID
	dispatch            ports.DispatchID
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
	return s.requestURL(ctx, method, s.endpoint+suffix, key, body)
}

func (s submitter) requestURL(ctx context.Context, method, url, key string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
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
	if j.message.provider == "github" {
		if cfg.github == nil {
			return outcome{state: rejected, code: "route_changed"}
		}
		route, ok := cfg.github.routes[j.message.chat]
		var frozen struct {
			Repo string `json:"repo"`
		}
		if !ok || route.repo != j.repo || !DecodeObject(j.request, &frozen) || frozen.Repo != j.repo {
			return outcome{state: rejected, code: "route_changed"}
		}
		return s.submit(ctx, j)
	}
	current, ok := cfg.admissionRoute(j.message, j.repo)
	var frozen struct {
		Repo    string          `json:"repo"`
		Node    string          `json:"node"`
		Project ports.ProjectID `json:"project_id"`
	}
	if !ok || !DecodeObject(j.request, &frozen) || frozen.Repo != j.repo ||
		current.node != frozen.Node || current.project != frozen.Project ||
		j.node != frozen.Node || j.project != frozen.Project {
		return outcome{state: rejected, code: "route_changed"}
	}
	if frozen.Project != "" {
		return s.submitProject(ctx, j, frozen.Project)
	}
	return s.submit(ctx, j)
}

func (cfg settings) admissionRoute(m message, repo string) (route, bool) {
	current, ok := cfg.messageRoute(m)
	if group := cfg.groupFor(m); group != nil {
		current, ok = group[repo]
	}
	return current, ok && current.repo == repo
}

func (s submitter) projectCall(ctx context.Context, method, path, key string, body, out any) (outcome, bool) {
	var raw []byte
	var err error
	if body != nil {
		raw, err = json.Marshal(body)
		if err != nil {
			return outcome{state: rejected, code: "invalid_project_request"}, false
		}
	}
	req, err := s.requestURL(ctx, method, strings.TrimSuffix(s.endpoint, submitPath)+"/api/v1"+path, key, raw)
	if err != nil {
		return outcome{state: rejected, code: "invalid_destination"}, false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return retryOutcome("transport_error", ""), false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return outcome{state: uncertain, code: "redirect_refused", ambiguous: true}, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	var result envelope.Result
	if err != nil || len(data) > maxReceiptBytes || !DecodeObject(data, &result) ||
		result.SchemaVersion != ports.EnvelopeVersion || result.OK != (result.Error == nil) || len(result.Data) == 0 {
		return retryOutcome("invalid_receipt", ""), false
	}
	if !result.OK {
		if resp.StatusCode != envelope.HTTPStatus(result) {
			return retryOutcome("unexpected_response", ""), false
		}
		if result.Error.Code == ports.ErrStaleRequest || result.Error.Code == ports.ErrNotFound {
			return outcome{state: rejected, code: string(result.Error.Code)}, false
		}
		return receipt(resp.StatusCode, data), false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || json.Unmarshal(result.Data, out) != nil {
		return retryOutcome("invalid_receipt", ""), false
	}
	return outcome{}, true
}

func (s submitter) submitProject(ctx context.Context, j job, project ports.ProjectID) (result outcome) {
	defer func() { result.issue, result.dispatch = j.issue, j.dispatch }()
	if j.dispatch == "" {
		var frozen struct {
			Spec      json.RawMessage `json:"spec"`
			Objective string          `json:"objective"`
			Node      string          `json:"node"`
		}
		if !DecodeObject(j.request, &frozen) || frozen.Objective == "" || len(frozen.Spec) == 0 {
			return outcome{state: rejected, code: "invalid_project_request"}
		}
		// Replaying creation supplies the original revision even when the
		// dispatch committed before losing its response.
		var issue ports.Issue
		title := "渠道提交"
		if j.repo != "" {
			title += " · " + j.repo
		}
		result, ok := s.projectCall(ctx, http.MethodPost, "/issues", j.key+"-issue", map[string]any{
			"project_id": project, "title": title, "objective": frozen.Objective,
		}, &issue)
		if !ok {
			return result
		}
		if !contract.ValidID(string(issue.ID), "issue") || issue.Project != project || issue.Revision < 1 ||
			j.issue != "" && j.issue != issue.ID {
			return retryOutcome("invalid_issue_receipt", "")
		}
		j.issue = issue.ID
		args := map[string]any{
			"revision": issue.Revision, "spec": frozen.Spec, "purpose": "渠道提交",
		}
		if j.repo != "" {
			args["repo"] = j.repo
		}
		if frozen.Node != "" {
			args["node"] = frozen.Node
		}
		var dispatch ports.DispatchReceipt
		path := "/issues/" + string(issue.ID) + "/dispatches"
		result, ok = s.projectCall(ctx, http.MethodPost, path, j.key+"-dispatch", args, &dispatch)
		if !ok {
			return result
		}
		if !contract.ValidID(string(dispatch.ID), "dispatch") || dispatch.Issue != j.issue {
			return retryOutcome("invalid_dispatch_receipt", "")
		}
		j.dispatch = dispatch.ID
	}
	dispatch, result := s.projectDispatch(ctx, j.issue, j.dispatch)
	if result.state != "" {
		return result
	}
	if dispatch.Root != "" && !contract.ValidID(string(dispatch.Root), "task") {
		return retryOutcome("invalid_dispatch_receipt", "")
	}
	if dispatch.Root != "" && j.taskID != "" && j.taskID != string(dispatch.Root) {
		return outcome{state: rejected, code: "project_task_changed", confirmed: true}
	}
	switch dispatch.State {
	case ports.DispatchAccepted:
		if dispatch.Root != "" {
			return outcome{state: submitted, code: "ato_accepted", taskID: string(dispatch.Root)}
		}
		return outcome{state: rejected, code: "task_unavailable", confirmed: true}
	case ports.DispatchDenied:
		if dispatch.Root == "" && dispatch.Failure != "" {
			return outcome{state: rejected, code: string(dispatch.Failure), confirmed: true}
		}
		return retryOutcome("invalid_dispatch_receipt", "")
	case ports.DispatchLinkBlocked:
		if dispatch.Failure == "" {
			return retryOutcome("invalid_dispatch_receipt", "")
		}
		if dispatch.Root != "" {
			return outcome{state: dispatchFailed, code: string(dispatch.Failure), taskID: string(dispatch.Root)}
		}
		return outcome{state: rejected, code: string(dispatch.Failure), confirmed: true}
	}
	return retryOutcome("project_dispatch_pending", "")
}

func (s submitter) projectDispatch(ctx context.Context, issue ports.IssueID, id ports.DispatchID) (ports.DispatchReceipt, outcome) {
	var dispatch ports.DispatchReceipt
	if !contract.ValidID(string(issue), "issue") || !contract.ValidID(string(id), "dispatch") {
		return dispatch, outcome{state: rejected, code: "missing_project_binding"}
	}
	path := "/issues/" + string(issue) + "/dispatches/" + string(id)
	result, ok := s.projectCall(ctx, http.MethodGet, path, "", nil, &dispatch)
	if !ok {
		return ports.DispatchReceipt{}, result
	}
	if dispatch.ID != id || dispatch.Issue != issue {
		return ports.DispatchReceipt{}, retryOutcome("invalid_dispatch_receipt", "")
	}
	return dispatch, outcome{}
}

func receipt(status int, raw []byte) outcome {
	var res envelope.Result
	if !DecodeObject(raw, &res) || res.SchemaVersion != ports.EnvelopeVersion {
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

func (r *Receiver) run(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		worked, err := r.Step(ctx)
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

func (w worker) stepWithControls(ctx context.Context, messaging *controlWorker) (bool, error) {
	worked, err := w.step(ctx)
	if err == nil && messaging != nil && ctx.Err() == nil {
		handled, err := messaging.step(ctx)
		return worked || handled, err
	}
	return worked, err
}

func (w worker) step(ctx context.Context) (bool, error) {
	now := w.now()
	j, err := w.store.due(ctx, now)
	if err != nil || j.key == "" {
		return false, err
	}
	if j.attempts >= maxAttempts && j.dispatch == "" && (j.project == "" || j.taskID == "") {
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
		if j.attempts >= maxAttempts && j.dispatch == "" && result.dispatch == "" && (j.project == "" || j.taskID == "") {
			result.state = uncertain
		} else {
			next = now.Add(time.Duration(1<<min(j.attempts, maxAttempts)) * time.Second)
		}
	case rejected:
		if j.ambiguous && !result.confirmed {
			result.state = uncertain
			result.ambiguous = true
		}
	case conflict:
		result.ambiguous = j.ambiguous
	}
	return true, w.store.settle(ctx, j, result, next, now)
}
