package host

import (
	"context"
	"database/sql"
	"maps"
	"net/url"
	"regexp"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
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

// WaitForTasks observes task status until the requested states are seen. Each
// cycle uses fresh reads and discards its results if a target loses access.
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
	backend := s.Gateway.Backend
	snapshots := make(map[ports.TaskID]WaitTaskSnapshot, len(req.TaskIDs))
	authorized := make(map[ports.TaskID]bool, len(req.TaskIDs))
	policyChanged := func(policy *auth.Config) bool {
		return policy != nil && policy != req.ConfigStore.Snapshot()
	}
	check := func(ctx context.Context, id ports.TaskID) error {
		if req.Authorize != nil {
			if err := req.Authorize(ctx, caller, id); err != nil {
				return waitAccessError(err, authorized[id])
			}
		}
		_, err := backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{
			Caller: caller, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: id},
		})
		if err != nil {
			return waitAccessError(err, authorized[id])
		}
		authorized[id] = true
		return nil
	}
	verify := func(ctx context.Context, policy *auth.Config) error {
		for _, id := range req.TaskIDs {
			if err := check(ctx, id); err != nil || policyChanged(policy) {
				return err
			}
		}
		return ctx.Err()
	}
	read := func(ctx context.Context, policy *auth.Config) (sample map[ports.TaskID]WaitTaskSnapshot, matched int, err error) {
		if req.Mode == "any" && len(req.TaskIDs) > 1 && len(authorized) < len(req.TaskIDs) {
			// Establish access to siblings even if their first status reads are
			// skipped. Revocation can be reported as not found by the authorizer.
			if err := verify(ctx, policy); err != nil || policyChanged(policy) {
				return nil, 0, err
			}
		}
		sample = make(map[ports.TaskID]WaitTaskSnapshot, len(req.TaskIDs))
		for _, id := range req.TaskIDs {
			if err := check(ctx, id); err != nil {
				return sample, 0, err
			}
			if policyChanged(policy) {
				return nil, 0, nil
			}
			view, err := backend.Queries.Status(ctx, caller, ports.StatusRequest{
				Target: ports.TaskTarget{TaskID: id}, Overview: true,
			})
			if err != nil && contract.PublicError(err).Code != ports.ErrBindingChanged {
				return sample, 0, waitAccessError(err, true)
			}
			if policyChanged(policy) {
				return nil, 0, nil
			}
			if err != nil {
				continue
			}
			if view.Task.Task.ID != id {
				return sample, 0, contract.Error(ports.ErrBindingChanged, nil)
			}
			sample[id] = WaitTaskSnapshot{TaskID: id, State: view.Task.State}
			if until[view.Task.State] {
				matched++
				if req.Mode == "any" {
					// The caller will reauthorize every target before publishing.
					break
				}
			}
		}
		return sample, matched, nil
	}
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
	satisfied := false
	for wait.Err() == nil {
		readCtx, policy, err := waitPolicyContext(wait, caller, req.ConfigStore)
		if err != nil {
			return empty, err
		}
		sample, matched, err := read(readCtx, policy)
		ready := err == nil && matched > 0 && (req.Mode == "any" || matched == len(req.TaskIDs)) && wait.Err() == nil
		if ready && !policyChanged(policy) {
			err = verify(readCtx, policy)
		}
		if err != nil && contract.PublicError(err).Code == ports.ErrForbidden {
			return empty, err
		}
		// Retry a sample invalidated by a reload with the current grants.
		if policyChanged(policy) {
			continue
		}
		if err != nil && wait.Err() == nil {
			return empty, err
		}
		maps.Copy(snapshots, sample)
		if ready && err == nil && wait.Err() == nil {
			satisfied = true
			break
		}
		var retry *time.Timer
		var retryC <-chan time.Time
		if len(sample) < len(req.TaskIDs) {
			// A concurrent transition invalidated a Status sample. Recheck
			// with fresh authorization within the original deadline.
			retry = time.NewTimer(20 * time.Millisecond)
			retryC = retry.C
		}
		select {
		case <-wait.Done():
		case <-ticker.C:
		case <-retryC:
		case _, open := <-req.Wake:
			if !open {
				req.Wake = nil
			}
		}
		if retry != nil {
			retry.Stop()
		}
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	// Recheck before publishing cached snapshots on timeout.
	if !satisfied && len(authorized) != 0 {
		verifyCtx, stopVerify := context.WithTimeout(ctx, time.Second)
		defer stopVerify()
		for {
			checkCtx, policy, err := waitPolicyContext(verifyCtx, caller, req.ConfigStore)
			if err != nil {
				return empty, err
			}
			err = verify(checkCtx, policy)
			if err != nil && contract.PublicError(err).Code == ports.ErrForbidden {
				return empty, err
			}
			if !policyChanged(policy) {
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
		Mode: req.Mode, TimedOut: !satisfied, ElapsedSeconds: time.Since(start).Seconds(),
		Matched: []WaitTaskSnapshot{}, Pending: []WaitTaskSnapshot{},
	}
	for _, id := range req.TaskIDs {
		if snapshot, ok := snapshots[id]; ok {
			if until[snapshot.State] {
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
