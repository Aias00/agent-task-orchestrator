package host

import (
	"context"
	"database/sql"
	"maps"
	"net/url"
	"regexp"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type WaitTasksRequest struct {
	TaskIDs      []ports.TaskID
	Mode         string
	Until        []ports.TaskState
	Timeout      time.Duration
	PollInterval time.Duration
	// ConfigStore refreshes the principal and grants for authenticated callers.
	ConfigStore *auth.ConfigStore
	// Authorize must check a live grant if used in place of ConfigStore for a
	// revocable caller. It can also impose additional per-target restrictions.
	Authorize func(context.Context, ports.Caller, ports.TaskID) error
	// Wake can signal task state or permission changes ahead of the polling cadence.
	Wake <-chan struct{}
}

type WaitTaskSnapshot struct {
	TaskID ports.TaskID    `json:"task_id"`
	State  ports.TaskState `json:"state"`
}

type WaitTasksResult struct {
	Matched        []WaitTaskSnapshot `json:"matched"`
	Pending        []WaitTaskSnapshot `json:"pending"`
	TimedOut       bool               `json:"timed_out"`
	ElapsedSeconds float64            `json:"elapsed_seconds"`
	Mode           string             `json:"mode"`
}

var waitStateToken = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const waitBindingRetry = 20 * time.Millisecond

func (req WaitTasksRequest) Validate() error {
	if len(req.TaskIDs) < 1 || len(req.TaskIDs) > 32 || req.Mode != "" && req.Mode != "any" && req.Mode != "all" ||
		req.Timeout < 0 || req.Timeout > 10*time.Minute ||
		req.PollInterval != 0 && (req.PollInterval < 20*time.Millisecond || req.PollInterval > 5*time.Second) {
		return contract.Error(ports.ErrUsage, nil)
	}
	ids := make(map[ports.TaskID]bool, len(req.TaskIDs))
	for _, id := range req.TaskIDs {
		if err := contract.RequireID(string(id), "task"); err != nil {
			return err
		}
		if ids[id] {
			return contract.Error(ports.ErrUsage, nil)
		}
		ids[id] = true
	}
	for _, state := range req.Until {
		if !waitStateToken.MatchString(string(state)) {
			return contract.Error(ports.ErrUsage, nil)
		}
	}
	return nil
}

// WaitForTasks observes task status until the requested states are seen. It
// checks access before sampling and again before returning snapshots.
func (s *Services) WaitForTasks(ctx context.Context, caller ports.Caller, req WaitTasksRequest) (WaitTasksResult, error) {
	var empty WaitTasksResult
	if err := req.Validate(); err != nil {
		return empty, err
	}
	if caller != auth.LocalCaller() && req.Authorize == nil && req.ConfigStore == nil {
		return empty, contract.Error(ports.ErrForbidden, nil)
	}
	if req.Mode == "" {
		req.Mode = "any"
	}
	if req.Timeout == 0 {
		req.Timeout = time.Minute
	}
	if req.PollInterval == 0 {
		req.PollInterval = 250 * time.Millisecond
	}
	if len(req.Until) == 0 {
		req.Until = []ports.TaskState{"completed", "failed", "stopped", "waiting_input", "blocked", "awaiting_acceptance"}
	}
	until := make(map[ports.TaskState]bool, len(req.Until))
	for _, state := range req.Until {
		until[state] = true
	}
	if s == nil || s.Gateway == nil || s.Gateway.Backend.Queries == nil || s.Gateway.Backend.Authorizer == nil {
		return empty, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	w := taskWaiter{req: req, caller: caller, backend: s.Gateway.Backend, until: until,
		authorized: make(map[ports.TaskID]bool, len(req.TaskIDs)), snapshots: make(map[ports.TaskID]WaitTaskSnapshot, len(req.TaskIDs))}
	start := time.Now()
	wait, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	if req.Wake == nil {
		var stop func()
		req.Wake, stop = watchWaitLedgerChanges(wait, s.waitLedgers)
		defer stop()
	}
	ticker := time.NewTicker(req.PollInterval)
	defer ticker.Stop()

	w.req.Wake, w.ticker = req.Wake, ticker
	if req.Mode == "any" && len(req.TaskIDs) > 1 {
		// Keep tracking canceled reads across policy refreshes until they
		// finish. Each target can have one outstanding read or result.
		w.results = make(chan asyncStatusResult, len(req.TaskIDs))
		w.inFlight = make(map[int]context.Context, len(req.TaskIDs))
	}
	return w.wait(ctx, wait, start)
}

type taskWaiter struct {
	req        WaitTasksRequest
	caller     ports.Caller
	backend    gateway.Backend
	until      map[ports.TaskState]bool
	authorized map[ports.TaskID]bool
	snapshots  map[ports.TaskID]WaitTaskSnapshot
	results    chan asyncStatusResult
	inFlight   map[int]context.Context
	ticker     *time.Ticker
}

type asyncStatusResult struct {
	index int
	statusResult
}
type targetRead struct {
	lastRound int
	retryAt   time.Time
}

func (w *taskWaiter) policyChanged(policy *auth.Config) bool {
	return policy != nil && policy != w.req.ConfigStore.Snapshot()
}

// Rebind after a grant refresh and before the final visibility check.
// Keep w.caller in its authenticated transport authority for policy reloads.
func (w *taskWaiter) deployment(ctx context.Context) (gateway.Backend, ports.Caller, func(), error) {
	caller := w.caller
	if w.backend.OpenTasks == nil {
		return w.backend, caller, func() {}, nil
	}
	b, release, err := w.backend.OpenTasks(ctx, caller, ports.OpStatus, nil)
	if err != nil {
		return b, caller, nil, err
	}
	caller.Authority = ports.ClusterAuthority
	return b, caller, func() { _ = release() }, nil
}

func (w *taskWaiter) check(ctx context.Context, id ports.TaskID) error {
	if w.req.Authorize != nil {
		if err := w.req.Authorize(ctx, w.caller, id); err != nil {
			return waitAccessError(err, w.authorized[id])
		}
	}
	backend, caller, release, err := w.deployment(ctx)
	if err != nil {
		return waitAccessError(err, w.authorized[id])
	}
	defer release()
	_, err = backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{
		Caller: caller, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: id},
	})
	if err != nil {
		return waitAccessError(err, w.authorized[id])
	}
	w.authorized[id] = true
	return nil
}
func (w *taskWaiter) verify(ctx context.Context, policy *auth.Config) error {
	for _, id := range w.req.TaskIDs {
		if err := w.check(ctx, id); err != nil || w.policyChanged(policy) {
			return err
		}
	}
	return ctx.Err()
}

type statusResult struct {
	snapshot WaitTaskSnapshot
	err      error
}

func (w *taskWaiter) status(ctx context.Context, id ports.TaskID) statusResult {
	backend, caller, release, err := w.deployment(ctx)
	if err != nil {
		return statusResult{err: waitAccessError(err, true)}
	}
	defer release()
	view, err := backend.Queries.Status(ctx, caller, ports.StatusRequest{
		Target: ports.TaskTarget{TaskID: id}, Overview: true,
	})
	if err != nil {
		if contract.PublicError(err).Code == ports.ErrBindingChanged {
			return statusResult{}
		}
		return statusResult{err: waitAccessError(err, true)}
	}
	if view.Task.Task.ID != id {
		return statusResult{err: contract.Error(ports.ErrBindingChanged, nil)}
	}
	return statusResult{snapshot: WaitTaskSnapshot{TaskID: id, State: view.Task.State}}
}
func (w *taskWaiter) read(ctx context.Context, policy *auth.Config) (map[ports.TaskID]WaitTaskSnapshot, int, error) {
	if len(w.req.TaskIDs) > 1 && len(w.authorized) < len(w.req.TaskIDs) {
		// Establish access to every target before a read can race with a
		// revocation that the authorizer reports as not found.
		if err := w.verify(ctx, policy); err != nil || w.policyChanged(policy) {
			return nil, 0, err
		}
	}
	sample := make(map[ports.TaskID]WaitTaskSnapshot, len(w.req.TaskIDs))
	matched := 0
	var grace <-chan time.Time
	var reads []targetRead
	var retryTimer *time.Timer
	round := 1
	if w.results != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		// Give quick reads a chance to finish in request order. If a read
		// stalls, start the remaining reads within the sampling deadline.
		deadline, _ := ctx.Deadline()
		timer := time.NewTimer(min(20*time.Millisecond, time.Until(deadline)/2))
		defer timer.Stop()
		grace = timer.C
		reads = make([]targetRead, len(w.req.TaskIDs))
	}
	for next := 0; ; {
		if w.policyChanged(policy) {
			return nil, 0, nil
		}
		index := -1
		var nextRetry time.Time
		if w.results == nil {
			if next < len(w.req.TaskIDs) {
				index = next
			}
		} else if len(w.inFlight) == 0 || grace == nil {
			// Rotate through eligible targets so a refresh cannot keep
			// restarting the first target while others are ready to read.
			now := time.Now()
			for offset := range w.req.TaskIDs {
				candidate := (next + offset) % len(w.req.TaskIDs)
				if w.inFlight[candidate] != nil {
					continue
				}
				read := reads[candidate]
				if read.lastRound != round || (!read.retryAt.IsZero() && !now.Before(read.retryAt)) {
					index = candidate
					break
				}
				if !read.retryAt.IsZero() && (nextRetry.IsZero() || read.retryAt.Before(nextRetry)) {
					nextRetry = read.retryAt
				}
			}
		}
		var result statusResult
		if index >= 0 {
			id := w.req.TaskIDs[index]
			next = index + 1
			if err := w.check(ctx, id); err != nil || w.policyChanged(policy) {
				return sample, 0, err
			}
			if err := ctx.Err(); err != nil {
				return sample, 0, err
			}
			if w.results != nil {
				reads[index] = targetRead{lastRound: round}
				w.inFlight[index] = ctx
				go func() { w.results <- asyncStatusResult{index, w.status(ctx, id)} }()
				continue
			}
			result = w.status(ctx, id)
		} else {
			if len(w.inFlight) == 0 && nextRetry.IsZero() {
				break
			}
			var retryC <-chan time.Time
			if !nextRetry.IsZero() {
				delay := time.Until(nextRetry)
				if retryTimer == nil {
					retryTimer = time.NewTimer(delay)
					defer retryTimer.Stop()
				} else {
					retryTimer.Reset(delay)
				}
				retryC = retryTimer.C
			}
			select {
			case finished := <-w.results:
				readCtx := w.inFlight[finished.index]
				delete(w.inFlight, finished.index)
				if readCtx != ctx {
					continue
				}
				index = finished.index
				result = finished.statusResult
			case <-retryC:
				continue
			case <-grace:
				grace = nil
				continue
			case <-w.ticker.C:
				round++
				continue
			case _, open := <-w.req.Wake:
				if open {
					round++
				} else {
					w.req.Wake = nil
				}
				continue
			case <-ctx.Done():
				return sample, 0, ctx.Err()
			}
		}
		if result.err != nil {
			return sample, 0, result.err
		}
		if w.policyChanged(policy) {
			return nil, 0, nil
		}
		snapshot := result.snapshot
		if snapshot.TaskID == "" {
			if w.results != nil {
				// Retry this target even while a sibling is still reading.
				reads[index].retryAt = time.Now().Add(waitBindingRetry)
			}
			continue
		}
		sample[snapshot.TaskID] = snapshot
		if w.until[snapshot.State] {
			matched++
			if w.req.Mode == "any" {
				// The caller will reauthorize every target before publishing.
				break
			}
		}
	}
	return sample, matched, nil
}

func (w *taskWaiter) wait(ctx, wait context.Context, start time.Time) (WaitTasksResult, error) {
	var empty WaitTasksResult
	satisfied := false
	for wait.Err() == nil {
		readCtx, policy, err := waitPolicyContext(wait, w.caller, w.req.ConfigStore)
		if err != nil {
			return empty, err
		}
		sample, matched, err := w.read(readCtx, policy)
		ready := err == nil && matched > 0 && (w.req.Mode == "any" || matched == len(w.req.TaskIDs)) && wait.Err() == nil
		if ready && !w.policyChanged(policy) {
			err = w.verify(readCtx, policy)
		}
		if err != nil && contract.PublicError(err).Code == ports.ErrForbidden {
			return empty, err
		}
		// Retry a sample invalidated by a reload with the current grants.
		if w.policyChanged(policy) {
			continue
		}
		if err != nil && wait.Err() == nil {
			return empty, err
		}
		maps.Copy(w.snapshots, sample)
		if ready && err == nil && wait.Err() == nil {
			satisfied = true
			break
		}
		var retry *time.Timer
		var retryC <-chan time.Time
		if len(sample) < len(w.req.TaskIDs) {
			// A concurrent transition invalidated a Status sample. Recheck
			// with fresh authorization within the original deadline.
			retry = time.NewTimer(waitBindingRetry)
			retryC = retry.C
		}
		select {
		case <-wait.Done():
		case <-w.ticker.C:
		case <-retryC:
		case _, open := <-w.req.Wake:
			if !open {
				w.req.Wake = nil
			}
		}
		if retry != nil {
			retry.Stop()
		}
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	// Recheck the caller and every target before publishing a timeout, even
	// if the sampling deadline expired before any authorization completed.
	if !satisfied {
		verifyCtx, stopVerify := context.WithTimeout(ctx, time.Second)
		defer stopVerify()
		for {
			checkCtx, policy, err := waitPolicyContext(verifyCtx, w.caller, w.req.ConfigStore)
			if err != nil {
				return empty, err
			}
			err = w.verify(checkCtx, policy)
			if err != nil && contract.PublicError(err).Code == ports.ErrForbidden {
				return empty, err
			}
			if !w.policyChanged(policy) {
				if err != nil {
					return empty, err
				}
				break
			}
			if err := verifyCtx.Err(); err != nil {
				return empty, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	result := WaitTasksResult{
		Mode: w.req.Mode, TimedOut: !satisfied, ElapsedSeconds: time.Since(start).Seconds(),
		Matched: []WaitTaskSnapshot{}, Pending: []WaitTaskSnapshot{},
	}
	for _, id := range w.req.TaskIDs {
		if snapshot, ok := w.snapshots[id]; ok {
			if w.until[snapshot.State] {
				result.Matched = append(result.Matched, snapshot)
			} else {
				result.Pending = append(result.Pending, snapshot)
			}
		}
	}
	return result, nil
}

func waitPolicyContext(ctx context.Context, caller ports.Caller, store *auth.ConfigStore) (context.Context, *auth.Config, error) {
	if store == nil || caller == auth.LocalCaller() {
		return ctx, nil, nil
	}
	policy := store.Snapshot()
	original, authenticated := auth.PrincipalFromContext(ctx)
	if policy == nil || !authenticated || original.Authority != caller.Authority ||
		auth.NetworkCaller(original, caller.Origin, original.Authority) != caller {
		return ctx, nil, contract.Error(ports.ErrForbidden, nil)
	}
	current, exists := policy.Principals[caller.Principal]
	if !exists || current.Token != original.Token || !current.HasScope(ports.OpStatus) ||
		auth.NetworkCaller(current, caller.Origin, current.Authority) != caller {
		return ctx, nil, contract.Error(ports.ErrForbidden, nil)
	}
	return auth.WithPrincipal(auth.WithConfig(ctx, *policy), current), policy, nil
}

// watchWaitLedgerChanges samples the connection-local SQLite commit counter
// and coalesces changes into a wake signal. A separate cadence checks status
// when the counter cannot be read or a change comes from outside the ledgers.
func watchWaitLedgerChanges(ctx context.Context, paths []string) (<-chan struct{}, func()) {
	type ledger struct {
		db      *sql.DB
		conn    *sql.Conn
		version int64
	}
	const dataVersion = "PRAGMA data_version"
	var ledgers []ledger
	for _, path := range paths {
		uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
		db, err := sql.Open("sqlite", uri.String())
		if err != nil {
			continue
		}
		conn, err := db.Conn(ctx)
		if err == nil {
			var version int64
			if err := conn.QueryRowContext(ctx, dataVersion).Scan(&version); err == nil {
				ledgers = append(ledgers, ledger{db, conn, version})
				continue
			}
			_ = conn.Close()
		}
		_ = db.Close()
	}
	if len(ledgers) == 0 {
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(wake)
		defer func() {
			for _, ledger := range ledgers {
				_ = ledger.conn.Close()
				_ = ledger.db.Close()
			}
		}()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			for i := range ledgers {
				ledger := &ledgers[i]
				var version int64
				if err := ledger.conn.QueryRowContext(ctx, dataVersion).Scan(&version); err == nil && version != ledger.version {
					ledger.version = version
					select {
					case wake <- struct{}{}:
					default:
					}
				}
			}
		}
	}()
	return wake, func() {
		cancel()
		<-done
	}
}

func waitAccessError(err error, previouslyVisible bool) error {
	if err != nil {
		switch contract.PublicError(err).Code {
		case ports.ErrForbidden, ports.ErrAuthRequired:
			return contract.Error(ports.ErrForbidden, nil)
		case ports.ErrNotFound:
			if previouslyVisible {
				return contract.Error(ports.ErrForbidden, nil)
			}
		}
	}
	return err
}
