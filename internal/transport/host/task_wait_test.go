package host

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

const waitFirst ports.TaskID = "task-00000000000000000000000000000001"
const waitSecond ports.TaskID = "task-00000000000000000000000000000002"

type waitQueries struct {
	ports.TaskQueries
	status func(context.Context, ports.TaskID) (ports.TaskState, error)
}

func (q waitQueries) Status(ctx context.Context, _ ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	id := req.Target.TaskID
	state, err := q.status(ctx, id)
	return ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: id}, State: state}}, err
}

type waitAuthorize func(context.Context, ports.AuthorityRequest) (ports.AuthorizedScope, error)

func (authorize waitAuthorize) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	return authorize(ctx, req)
}

func waitFixture(read func(context.Context, ports.TaskID) (ports.TaskState, error)) *Services {
	allow := waitAuthorize(func(context.Context, ports.AuthorityRequest) (ports.AuthorizedScope, error) {
		return ports.AuthorizedScope{}, nil
	})
	return &Services{Gateway: &gateway.Gateway{Backend: gateway.Backend{Authorizer: allow, Queries: waitQueries{status: read}}}}
}

func TestWaitForTasksModesAndTimeout(t *testing.T) {
	s := waitFixture(func(_ context.Context, id ports.TaskID) (ports.TaskState, error) {
		if id == waitFirst {
			return "blocked", nil
		}
		return "running", nil
	})
	req := WaitTasksRequest{TaskIDs: []ports.TaskID{waitSecond, waitFirst}, Timeout: time.Second}
	caller := auth.LocalCaller()
	any, err := s.WaitForTasks(t.Context(), caller, req)
	if err != nil || any.Mode != "any" || any.TimedOut || len(any.Matched) != 1 || len(any.Pending) != 1 ||
		any.Matched[0] != (WaitTaskSnapshot{waitFirst, "blocked"}) || any.Pending[0] != (WaitTaskSnapshot{waitSecond, "running"}) {
		t.Fatalf("any result = %+v, %v", any, err)
	}
	req.Mode, req.Timeout, req.PollInterval = "all", 60*time.Millisecond, 20*time.Millisecond
	timed, err := s.WaitForTasks(t.Context(), caller, req)
	if err != nil || timed.Mode != "all" || !timed.TimedOut || len(timed.Matched) != 1 || len(timed.Pending) != 1 ||
		timed.Matched[0] != any.Matched[0] || timed.Pending[0] != any.Pending[0] || timed.ElapsedSeconds < req.Timeout.Seconds() {
		t.Fatalf("timeout result = %+v, %v", timed, err)
	}
	req.Until, req.Timeout = []ports.TaskState{"running", "blocked"}, time.Second
	all, err := s.WaitForTasks(t.Context(), caller, req)
	if err != nil || all.Mode != "all" || all.TimedOut || len(all.Matched) != 2 || len(all.Pending) != 0 {
		t.Fatalf("all result = %+v, %v", all, err)
	}
}

func TestWaitForTasksCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := waitFixture(func(ctx context.Context, _ ports.TaskID) (ports.TaskState, error) {
		cancel()
		return "", ctx.Err()
	})
	result, err := s.WaitForTasks(ctx, auth.LocalCaller(), WaitTasksRequest{TaskIDs: []ports.TaskID{waitFirst}})
	if !errors.Is(err, context.Canceled) || result.Matched != nil || result.Pending != nil {
		t.Fatalf("cancelled result = %+v, %v", result, err)
	}
}

func TestWaitForTasksTimesOutDuringInitialRead(t *testing.T) {
	s := waitFixture(func(ctx context.Context, _ ports.TaskID) (ports.TaskState, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), WaitTasksRequest{
		TaskIDs: []ports.TaskID{waitFirst}, Timeout: 20 * time.Millisecond,
	})
	if err != nil || !result.TimedOut || len(result.Matched) != 0 || len(result.Pending) != 0 {
		t.Fatalf("timed-out initial read = %+v, %v", result, err)
	}
}

func TestWaitForTasksKeepsLatestSnapshotOnPartialTimeout(t *testing.T) {
	for _, afterFirstCycle := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			reads := 0
			s := waitFixture(func(ctx context.Context, id ports.TaskID) (ports.TaskState, error) {
				reads++
				if afterFirstCycle && reads <= 2 {
					return "running", nil
				}
				if id == waitFirst {
					return "blocked", nil
				}
				<-ctx.Done()
				return "", ctx.Err()
			})
			result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), WaitTasksRequest{
				TaskIDs: []ports.TaskID{waitFirst, waitSecond}, Mode: "all",
				PollInterval: 20 * time.Millisecond, Timeout: 50 * time.Millisecond,
			})
			wantPending := []WaitTaskSnapshot{}
			if afterFirstCycle {
				wantPending = append(wantPending, WaitTaskSnapshot{waitSecond, "running"})
			}
			if err != nil || !result.TimedOut || !slices.Equal(result.Matched, []WaitTaskSnapshot{{waitFirst, "blocked"}}) ||
				!slices.Equal(result.Pending, wantPending) {
				t.Fatalf("afterFirstCycle = %v, result = %+v, %v", afterFirstCycle, result, err)
			}
		})
	}
}

func TestWaitForTasksRetriesConcurrentStatusChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readChecks, reads := 0, 0
		s := waitFixture(func(context.Context, ports.TaskID) (ports.TaskState, error) {
			reads++
			if readChecks != reads {
				t.Errorf("status read %d had %d authorization checks", reads, readChecks)
			}
			if reads == 1 {
				return "", contract.Error(ports.ErrBindingChanged, nil)
			}
			return "completed", nil
		})
		result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), WaitTasksRequest{
			TaskIDs: []ports.TaskID{waitFirst}, Timeout: time.Second, PollInterval: 5 * time.Second,
			Authorize: func(context.Context, ports.Caller, ports.TaskID) error {
				readChecks++
				return nil
			},
		})
		if err != nil || result.TimedOut || !slices.Equal(result.Matched, []WaitTaskSnapshot{{waitFirst, "completed"}}) ||
			reads != 2 || readChecks != 3 {
			t.Fatalf("retry result = %+v, %v, reads = %d, checks = %d", result, err, reads, readChecks)
		}
	})
}

func TestWaitForTasksAnyMatchesDespiteAnotherBindingChange(t *testing.T) {
	for name, revoke := range map[string]ports.TaskID{"authorized": "", "matched revoked": waitFirst, "other revoked": waitSecond} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reads := 0
				revoked := false
				s := waitFixture(func(_ context.Context, id ports.TaskID) (ports.TaskState, error) {
					reads++
					if id == waitFirst {
						revoked = true
						return "completed", nil
					}
					return "", contract.Error(ports.ErrBindingChanged, nil)
				})
				result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), WaitTasksRequest{
					TaskIDs: []ports.TaskID{waitSecond, waitFirst}, Timeout: time.Second,
					Authorize: func(_ context.Context, _ ports.Caller, id ports.TaskID) error {
						if revoked && id == revoke {
							return contract.Error(ports.ErrForbidden, nil)
						}
						return nil
					},
				})
				if reads != 2 {
					t.Fatalf("expected one status read per task, got %d", reads)
				}
				if revoke != "" {
					if err == nil || contract.PublicError(err).Code != ports.ErrForbidden || result.Matched != nil || result.Pending != nil {
						t.Fatalf("revoked result = %+v, %v", result, err)
					}
					return
				}
				if err != nil || result.TimedOut || !slices.Equal(result.Matched, []WaitTaskSnapshot{{waitFirst, "completed"}}) ||
					len(result.Pending) != 0 {
					t.Fatalf("any result = %+v, %v", result, err)
				}
			})
		})
	}
}

func TestWaitForTasksAnySkipsSlowSiblingStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		revokedErr ports.ErrorCode
	}{
		{name: "authorized"},
		{name: "revoked", revokedErr: ports.ErrForbidden},
		{name: "grant hidden after revocation", revokedErr: ports.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				observed, readSibling := false, false
				s := waitFixture(func(ctx context.Context, id ports.TaskID) (ports.TaskState, error) {
					if id == waitFirst {
						observed = true
						return "completed", nil
					}
					readSibling = true
					<-ctx.Done()
					return "", ctx.Err()
				})
				verifiedSibling := false
				start := time.Now()
				const timeout = time.Second
				result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), WaitTasksRequest{
					TaskIDs: []ports.TaskID{waitFirst, waitSecond}, Timeout: timeout,
					Authorize: func(_ context.Context, _ ports.Caller, id ports.TaskID) error {
						if observed && id == waitSecond {
							verifiedSibling = true
							if tc.revokedErr != "" {
								return contract.Error(tc.revokedErr, nil)
							}
						}
						return nil
					},
				})
				if readSibling || !verifiedSibling || time.Since(start) >= timeout {
					t.Fatalf("sibling read = %v, verified = %v, elapsed = %s, result = %+v, %v", readSibling, verifiedSibling, time.Since(start), result, err)
				}
				if tc.revokedErr != "" {
					if contract.PublicError(err).Code != ports.ErrForbidden || result.Matched != nil || result.Pending != nil {
						t.Fatalf("revoked result = %+v, %v", result, err)
					}
					return
				}
				if err != nil || result.TimedOut || !slices.Equal(result.Matched, []WaitTaskSnapshot{{waitFirst, "completed"}}) || len(result.Pending) != 0 {
					t.Fatalf("any result = %+v, %v", result, err)
				}
			})
		})
	}
}

func TestWaitForTasksWakesOnChange(t *testing.T) {
	wake := make(chan struct{}, 1)
	reads := 0
	s := waitFixture(func(context.Context, ports.TaskID) (ports.TaskState, error) {
		reads++
		if reads == 1 {
			wake <- struct{}{}
			return "running", nil
		}
		return "waiting_input", nil
	})
	result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), WaitTasksRequest{
		TaskIDs: []ports.TaskID{waitFirst}, Wake: wake, Timeout: time.Second, PollInterval: 5 * time.Second,
	})
	if err != nil || result.TimedOut || len(result.Matched) != 1 || result.Matched[0].State != "waiting_input" || reads != 2 {
		t.Fatalf("wake result = %+v, %v, reads = %d", result, err, reads)
	}
}

func TestWaitForTasksRevocation(t *testing.T) {
	for _, revokeBefore := range []string{"next read", "publication", "timeout"} {
		t.Run(revokeBefore, func(t *testing.T) {
			var revoked bool
			var reads int
			wake := make(chan struct{}, 1)
			req := WaitTasksRequest{TaskIDs: []ports.TaskID{waitFirst}, PollInterval: 5 * time.Second, Timeout: time.Second, Wake: wake}
			if revokeBefore == "timeout" {
				req.Timeout = 60 * time.Millisecond
			}
			req.Authorize = func(context.Context, ports.Caller, ports.TaskID) error {
				if revoked {
					return contract.Error(ports.ErrAuthRequired, nil)
				}
				return nil
			}
			s := waitFixture(func(context.Context, ports.TaskID) (ports.TaskState, error) {
				reads++
				revoked = true
				switch revokeBefore {
				case "next read":
					if reads == 1 {
						wake <- struct{}{}
					} else {
						return "completed", nil
					}
				case "publication":
					return "completed", nil
				}
				return "running", nil
			})
			if revokeBefore == "publication" {
				authorize := req.Authorize
				req.Authorize = nil
				s.Gateway.Backend.Authorizer = waitAuthorize(func(ctx context.Context, request ports.AuthorityRequest) (ports.AuthorizedScope, error) {
					return ports.AuthorizedScope{}, authorize(ctx, request.Caller, request.Task.TaskID)
				})
			}
			result, err := s.WaitForTasks(t.Context(), auth.LocalCaller(), req)
			if err == nil || contract.PublicError(err).Code != ports.ErrForbidden || result.Matched != nil || result.Pending != nil || reads != 1 {
				t.Fatalf("revoked result = %+v, %v, reads = %d", result, err, reads)
			}
		})
	}
}

type waitTaskRows struct {
	ports.TaskRows
	repo ports.Repository
}

func (r waitTaskRows) Task(_ context.Context, id ports.TaskID) (ports.TaskRecord, error) {
	return ports.TaskRecord{Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: id, Repository: r.repo}}}, nil
}

func TestWaitForTasksReloadsRealPolicyGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := auth.Principal{
			Name: "fixture", Token: "fixture-token", Authority: ports.LocalAuthority,
			Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"fixture": true},
		}
		cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}}
		store := auth.NewConfigStore(cfg)
		ctx := auth.WithPrincipal(auth.WithConfig(t.Context(), store.Current()), p)
		caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
		repo := ports.Repository{Root: "/fixture", Key: "/fixture/.git"}
		trust := LocalTrust{Rows: waitTaskRows{repo: repo}, Repos: map[ports.RepoAlias]ports.Repository{"fixture": repo}}
		reads := 0
		s := waitFixture(func(read context.Context, id ports.TaskID) (ports.TaskState, error) {
			reads++
			if _, err := trust.Authorize(read, ports.AuthorityRequest{
				Caller: caller, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: id},
			}); err != nil {
				return "", err
			}
			if reads == 1 {
				return "running", nil
			}
			return "completed", nil
		})
		s.Gateway.Backend.Authorizer = trust
		req := WaitTasksRequest{TaskIDs: []ports.TaskID{waitFirst}, PollInterval: 5 * time.Second}
		assertForbidden := func(result WaitTasksResult, err error) {
			t.Helper()
			if contract.PublicError(err).Code != ports.ErrForbidden || result.Matched != nil || result.Pending != nil {
				t.Fatalf("revocable caller got %+v, %v", result, err)
			}
		}
		assertForbidden(s.WaitForTasks(ctx, caller, req))
		if reads != 0 {
			t.Fatalf("read without live policy = %d", reads)
		}

		wake := make(chan struct{}, 1)
		req.ConfigStore, req.Wake = store, wake
		type outcome struct {
			result WaitTasksResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := s.WaitForTasks(ctx, caller, req)
			done <- outcome{result, err}
		}()
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("before reload, reads = %d", reads)
		}
		if _, err := store.Reload(ctx, func(context.Context) (auth.Config, error) {
			revoked := p
			revoked.Repos = nil
			return auth.Config{Principals: map[ports.PrincipalID]auth.Principal{p.Name: revoked}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		// The original attached principal still grants access in LocalTrust.
		if _, err := trust.Authorize(ctx, ports.AuthorityRequest{
			Caller: caller, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: waitFirst},
		}); err != nil {
			t.Fatalf("fixture lost the original pinned grant: %v", err)
		}
		wake <- struct{}{}
		finished := <-done
		assertForbidden(finished.result, finished.err)
		if reads != 1 {
			t.Fatalf("read after reload = %d", reads)
		}
	})
}

func TestWaitForTasksRetriesUnrelatedPolicyReload(t *testing.T) {
	for _, phase := range []string{"status read", "publication check"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader := auth.Principal{
					Name: "reader", Token: "fixture-reader", Authority: ports.LocalAuthority,
					Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
				}
				other := auth.Principal{Name: "other", Token: "fixture-other", Authority: ports.LocalAuthority}
				store := auth.NewConfigStore(auth.Config{Principals: map[ports.PrincipalID]auth.Principal{
					reader.Name: reader, other.Name: other,
				}})
				ctx := auth.WithPrincipal(auth.WithConfig(t.Context(), store.Current()), reader)
				caller := auth.NetworkCaller(reader, ports.OriginREST, reader.Authority)
				reload := func() {
					other.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
					store.Swap(auth.Config{Principals: map[ports.PrincipalID]auth.Principal{
						reader.Name: reader, other.Name: other,
					}})
				}
				checks, reads := 0, 0
				s := waitFixture(func(ctx context.Context, _ ports.TaskID) (ports.TaskState, error) {
					reads++
					cfg, _ := auth.ConfigFromContext(ctx)
					if cfg.Generation() == 1 {
						if phase == "status read" {
							reload()
						}
						return "completed", nil
					}
					return "blocked", nil
				})
				result, err := s.WaitForTasks(ctx, caller, WaitTasksRequest{
					TaskIDs: []ports.TaskID{waitFirst}, ConfigStore: store, Timeout: time.Second, PollInterval: 5 * time.Second,
					Authorize: func(context.Context, ports.Caller, ports.TaskID) error {
						checks++
						if phase == "publication check" && checks == 2 {
							reload()
						}
						return nil
					},
				})
				if err != nil || result.TimedOut || !slices.Equal(result.Matched, []WaitTaskSnapshot{{waitFirst, "blocked"}}) || reads != 2 {
					t.Fatalf("wait after policy reload = %+v, %v, reads = %d", result, err, reads)
				}
			})
		})
	}
}
