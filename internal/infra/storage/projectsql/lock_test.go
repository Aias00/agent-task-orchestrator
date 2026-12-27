package projectsql

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const (
	sharedMaintenance    = "SELECT pg_advisory_xact_lock_shared($1)"
	exclusiveMaintenance = "SELECT pg_advisory_xact_lock($1)"
	exclusiveProject     = "SELECT pg_advisory_xact_lock($1::bigint)"
	lockCursor           = "UPDATE collab_meta SET position=position WHERE singleton=1"
	allocateCursor       = "UPDATE collab_meta SET position=position+1 WHERE singleton=1 RETURNING position"
	readMode             = "SELECT version,mode,authority,control_id FROM collab_meta WHERE singleton=1"
)

var lockTestBinding = ports.TaskControl{Authority: ports.ClusterAuthority, ID: "fixture"}

type advisoryFixture struct {
	maintenance sync.RWMutex
	projects    sync.Map
	cursor      sync.Mutex
	position    int64
	mode        ports.ProjectMode
}

func (f *advisoryFixture) store(blocked chan<- string) Store {
	return Store{
		Binding: lockTestBinding,
		Lock:    LockPostgresWrites,
		Tx: func(_ context.Context, _ bool, fn func(Executor) error) error {
			tx := &advisoryExecutor{fixture: f, blocked: blocked}
			defer func() {
				for _, release := range slices.Backward(tx.release) {
					release()
				}
			}()
			if err := fn(tx); err != nil {
				return err
			}
			if tx.cursorLocked {
				f.position = tx.position
			}
			if tx.mode != "" {
				f.mode = tx.mode
			}
			return nil
		},
	}
}

type advisoryExecutor struct {
	Executor
	fixture      *advisoryFixture
	blocked      chan<- string
	release      []func()
	cursorLocked bool
	position     int64
	mode         ports.ProjectMode
}

func (e *advisoryExecutor) lock(name string, try func() bool, wait, release func()) {
	if !try() {
		if e.blocked != nil {
			e.blocked <- name
		}
		wait()
	}
	e.release = append(e.release, release)
}

func (e *advisoryExecutor) lockCursor(query string) {
	if !e.cursorLocked {
		m := &e.fixture.cursor
		e.lock(query, m.TryLock, m.Lock, m.Unlock)
		e.cursorLocked = true
		e.position = e.fixture.position
	}
}

func (e *advisoryExecutor) Exec(_ context.Context, query string, args ...any) (int64, error) {
	if query == sharedMaintenance || query == exclusiveMaintenance {
		if len(args) != 1 || args[0] != postgresMaintenanceLock {
			return 0, fmt.Errorf("unexpected maintenance lock key %v", args)
		}
	}
	switch query {
	case sharedMaintenance:
		m := &e.fixture.maintenance
		e.lock(query, m.TryRLock, m.RLock, m.RUnlock)
	case exclusiveMaintenance:
		m := &e.fixture.maintenance
		e.lock(query, m.TryLock, m.Lock, m.Unlock)
	case exclusiveProject:
		value, _ := e.fixture.projects.LoadOrStore(args[0].(int64), &sync.Mutex{})
		m := value.(*sync.Mutex)
		e.lock(query, m.TryLock, m.Lock, m.Unlock)
	case lockCursor:
		e.lockCursor(query)
	case "UPDATE collab_meta SET mode=$1 WHERE singleton=1":
		e.mode = args[0].(ports.ProjectMode)
	case "INSERT INTO collab_requests(principal,request_key,digest,receipt) VALUES($1,$2,$3,$4)":
	default:
		return 0, fmt.Errorf("unexpected exec %q", query)
	}
	return 1, nil
}

type lockTestRow func(...any) error

func (r lockTestRow) Scan(args ...any) error { return r(args...) }

func (e *advisoryExecutor) QueryRow(_ context.Context, query string, _ ...any) Row {
	return lockTestRow(func(args ...any) error {
		switch query {
		case readMode:
			*args[0].(*int) = ports.ProjectSchemaVersion
			*args[1].(*ports.ProjectMode) = e.fixture.mode
			*args[2].(*ports.Authority) = lockTestBinding.Authority
			*args[3].(*string) = lockTestBinding.ID
		case allocateCursor:
			e.lockCursor(query)
			e.position++
			*args[0].(*int64) = e.position
		default:
			return fmt.Errorf("unexpected query %q", query)
		}
		return nil
	})
}

func lockResult[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for transaction")
		var zero T
		return zero
	}
}

func runLockTest(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	return done
}

func lockOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func holdLockTest(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	release := make(chan struct{})
	closeOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(closeOnce)
	return release, closeOnce
}

type recordedLockSQL struct {
	Executor
	queries []string
	keys    []int64
}

func (r *recordedLockSQL) Exec(_ context.Context, query string, args ...any) (int64, error) {
	r.queries = append(r.queries, query)
	if query == exclusiveProject {
		r.keys = append(r.keys, args[0].(int64))
	}
	return 1, nil
}

func TestCanonicalProjectScope(t *testing.T) {
	ctx := t.Context()
	f := advisoryFixture{mode: ports.ProjectsActive}
	first := []ports.ProjectID{"B", "", "A", "B"}
	second := []ports.ProjectID{"A", "B"}
	var keys []int64
	for _, input := range [][]ports.ProjectID{first, second} {
		s := f.store(nil)
		s.Lock = func(ctx context.Context, _ Executor, scope []ports.ProjectID) error {
			if !slices.Equal(scope, second) {
				t.Fatalf("canonical scope = %v", scope)
			}
			db := &recordedLockSQL{}
			lockOK(t, LockPostgresWrites(ctx, db, scope))
			if !slices.Equal(db.queries, []string{sharedMaintenance, exclusiveProject, exclusiveProject}) ||
				len(db.keys) != 2 || db.keys[0] >= db.keys[1] || db.keys[1] >= 0 {
				t.Fatalf("unexpected scoped lock sequence %v with keys %v", db.queries, db.keys)
			}
			if keys != nil && !slices.Equal(keys, db.keys) {
				t.Fatalf("lock keys changed from %v to %v", keys, db.keys)
			}
			keys = db.keys
			return nil
		}
		lockOK(t, s.WriteProjects(ctx, input, func(ports.ProjectWriteTx) error { return nil }))
	}
	if !slices.Equal(first, []ports.ProjectID{"B", "", "A", "B"}) {
		t.Fatalf("input mutated to %v", first)
	}

	global := &recordedLockSQL{}
	lockOK(t, LockPostgresWrites(ctx, global, canonicalProjects([]ports.ProjectID{"", ""})))
	if !slices.Equal(global.queries, []string{exclusiveMaintenance, lockCursor}) {
		t.Fatalf("global lock sequence = %v", global.queries)
	}

	entered := make(chan struct{})
	release, unblock := holdLockTest(t)
	both := runLockTest(func() error {
		return f.store(nil).WriteProjects(ctx, first, func(ports.ProjectWriteTx) error {
			close(entered)
			<-release
			return nil
		})
	})
	lockResult(t, entered)
	blocked := make(chan string, 1)
	reverse := runLockTest(func() error {
		return f.store(blocked).WriteProjects(ctx, second, func(ports.ProjectWriteTx) error { return nil })
	})
	if got := lockResult(t, blocked); got != exclusiveProject {
		t.Fatalf("reverse-order write blocked on %q", got)
	}
	unblock()
	lockOK(t, lockResult(t, both))
	lockOK(t, lockResult(t, reverse))
}

func TestScopedProjectWritesAndMaintenance(t *testing.T) {
	ctx := t.Context()
	f := advisoryFixture{mode: ports.ProjectsActive}
	projectA, projectB := []ports.ProjectID{"A"}, []ports.ProjectID{"B"}
	startWrite := func(blocked chan<- string) (<-chan struct{}, func(), <-chan error) {
		entered := make(chan struct{})
		release, unblock := holdLockTest(t)
		done := runLockTest(func() error {
			return f.store(blocked).WriteProjects(ctx, projectA, func(ports.ProjectWriteTx) error {
				close(entered)
				<-release
				return nil
			})
		})
		return entered, unblock, done
	}
	first, releaseFirst, doneFirst := startWrite(nil)
	lockResult(t, first)

	// A dispatch write for B completes while A still holds its transaction.
	lockOK(t, lockResult(t, runLockTest(func() error {
		return f.store(nil).DispatchWriteProjects(ctx, projectB, func(ports.ProjectWriteTx) error { return nil })
	})))

	projectBlocked := make(chan string, 1)
	second, releaseSecond, doneSecond := startWrite(projectBlocked)
	if got := lockResult(t, projectBlocked); got != exclusiveProject {
		t.Fatalf("second project write blocked on %q", got)
	}

	maintenanceBlocked := make(chan string, 1)
	drain := runLockTest(func() error {
		return f.store(maintenanceBlocked).Tx(ctx, true, func(db Executor) error {
			if err := LockPostgresMaintenance(ctx, db); err != nil {
				return err
			}
			return ChangeMode(ctx, db, lockTestBinding, ports.ProjectsDraining, false)
		})
	})
	if got := lockResult(t, maintenanceBlocked); got != exclusiveMaintenance {
		t.Fatalf("drain blocked on %q", got)
	}
	releaseFirst()
	lockOK(t, lockResult(t, doneFirst))
	lockResult(t, second)
	select {
	case err := <-drain:
		t.Fatalf("drain finished with project A still active: %v", err)
	default:
	}
	releaseSecond()
	lockOK(t, lockResult(t, doneSecond))
	lockOK(t, lockResult(t, drain))

	s := f.store(nil)
	if err := s.WriteProjects(ctx, projectB, func(ports.ProjectWriteTx) error {
		t.Fatal("ordinary write entered during drain")
		return nil
	}); !record.Is(err, ports.ErrRuntimeDraining) {
		t.Fatalf("write during drain = %v", err)
	}
	lockOK(t, s.DispatchWriteProjects(ctx, projectB, func(tx ports.ProjectWriteTx) error {
		if tx.Mode() != ports.ProjectsDraining {
			t.Fatalf("dispatch transaction mode = %s", tx.Mode())
		}
		return nil
	}))
}

func TestScopedCursorWaitsForEarlierTransaction(t *testing.T) {
	ctx := t.Context()
	f := advisoryFixture{mode: ports.ProjectsActive}
	for _, rollback := range []bool{false, true} {
		start := f.position
		release, unblock := holdLockTest(t)
		first := make(chan int64, 1)
		abort := fmt.Errorf("rollback cursor")
		a := runLockTest(func() error {
			return f.store(nil).WriteProjects(ctx, []ports.ProjectID{"A"}, func(tx ports.ProjectWriteTx) error {
				pos, err := tx.(*transaction).nextPosition()
				if err != nil {
					return err
				}
				first <- pos
				<-release
				if rollback {
					return abort
				}
				return nil
			})
		})
		if got := lockResult(t, first); got != start+1 {
			t.Fatalf("first position = %d, want %d", got, start+1)
		}

		// B enters despite the pending cursor update and blocks only when it
		// requests its own position.
		blocked := make(chan string, 1)
		second := make(chan int64, 1)
		b := runLockTest(func() error {
			return f.store(blocked).WriteProjects(ctx, []ports.ProjectID{"B"}, func(tx ports.ProjectWriteTx) error {
				pos, err := tx.(*transaction).nextPosition()
				if err == nil {
					second <- pos
				}
				return err
			})
		})
		if got := lockResult(t, blocked); got != allocateCursor {
			t.Fatalf("second cursor blocked on %q", got)
		}
		unblock()
		if err := lockResult(t, a); rollback && err != abort || !rollback && err != nil {
			t.Fatalf("first transaction = %v", err)
		}
		lockOK(t, lockResult(t, b))
		want := start + 2
		if rollback {
			want--
		}
		if got := lockResult(t, second); got != want || f.position != want {
			t.Fatalf("second cursor = %d, committed = %d, want %d", got, f.position, want)
		}
	}
}

func TestScopedCursorBeforeSaveRequestOrder(t *testing.T) {
	ctx := t.Context()
	f := advisoryFixture{mode: ports.ProjectsActive}
	// Allocating a global cursor AFTER saving a request receipt in a scoped tx
	// would permit an AB/BA deadlock cycle between collab_requests and collab_meta.
	err := f.store(nil).WriteProjects(ctx, []ports.ProjectID{"A"}, func(tx ports.ProjectWriteTx) error {
		if err := tx.SaveRequest("alice", "req-1", "deadbeef", ports.JSONDocument(`{}`)); err != nil {
			return err
		}
		_, err := tx.(*transaction).nextPosition()
		return err
	})
	if !record.Is(err, ports.ErrUsage) {
		t.Fatalf("expected ErrUsage when nextPosition follows SaveRequest in scoped tx, got %v", err)
	}
	// Allocating the cursor BEFORE saving the request receipt succeeds.
	lockOK(t, f.store(nil).WriteProjects(ctx, []ports.ProjectID{"A"}, func(tx ports.ProjectWriteTx) error {
		if _, err := tx.(*transaction).nextPosition(); err != nil {
			return err
		}
		return tx.SaveRequest("alice", "req-2", "deadbeef", ports.JSONDocument(`{}`))
	}))
}

func TestPostgresAdvisoryLockKeysAreUnique(t *testing.T) {
	seen := map[int64]string{}
	for name, key := range map[string]int64{
		"cluster schema":           PostgresClusterSchemaLock,
		"cluster policy":           PostgresClusterPolicyLock,
		"project maintenance":      postgresMaintenanceLock,
		"parent observer":          PostgresParentObserverLock,
		"lifecycle schema":         PostgresLifecycleSchemaLock,
		"ingress bucket namespace": PostgresIngressNamespace,
	} {
		if other, ok := seen[key]; ok {
			t.Errorf("%s and %s share advisory lock key %d", name, other, key)
		}
		seen[key] = name
	}
}
