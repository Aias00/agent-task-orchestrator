package integrationtests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestWave2ConfigHotReloadInvalidatesSessionAndPinsInFlight(t *testing.T) {
	f := newLocal(t)
	_ = newIssueWorkbench(t, f)
	f.seed(t, taskOne, "", f.repo)

	initial := f.cfg
	initial.AllowedHosts = map[string]bool{"127.0.0.1:8765": true}
	initial.AllowedOrigins = map[string]bool{"http://127.0.0.1:8765": true}
	oldToken := initial.Principals["fixture"].Token
	newToken := strings.Repeat("r", 32)

	store := auth.NewConfigStore(initial)
	ops := catalog.ServerOperations(ports.LocalAuthority, false)
	svc := &rest.Service{
		ConfigSource: store.Current,
		Gateway:      f.gw,
		Ops:          ops,
		MCPPath:      "/mcp",
		Role:         "standalone",
	}
	handler := svc.NewHandler()

	// 1. Login with initial token to mint stateless HMAC cookie.
	loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/workbench",
		strings.NewReader(url.Values{"action": {"login"}, "credential": {oldToken}}.Encode()))
	loginReq.Header.Set("Origin", "http://127.0.0.1:8765")
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusSeeOther || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("initial login failed: HTTP %d", loginRec.Code)
	}
	oldCookie := loginRec.Result().Cookies()[0]

	// Confirm cookie works before reload.
	wbReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/workbench", nil)
	wbReq.AddCookie(oldCookie)
	wbRec := httptest.NewRecorder()
	handler.ServeHTTP(wbRec, wbReq)
	if wbRec.Code != http.StatusOK || !strings.Contains(wbRec.Body.String(), "fixture") {
		t.Fatalf("workbench access before reload failed: HTTP %d", wbRec.Code)
	}

	// 2. Start an in-flight request through auth.Boundary that pauses across store.Reload.
	entered := make(chan struct{})
	release := make(chan struct{})
	var pinnedToken string
	boundary := &auth.Boundary{
		ConfigSource: store.Current,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			pinned, ok := auth.ConfigFromContext(r.Context())
			if !ok {
				http.Error(w, "missing pinned config", http.StatusInternalServerError)
				return
			}
			pinnedToken = pinned.Principals["fixture"].Token
			w.WriteHeader(http.StatusOK)
		}),
	}
	inFlightDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/health", nil)
		req.Header.Set("Authorization", "Bearer "+oldToken)
		rec := httptest.NewRecorder()
		boundary.ServeHTTP(rec, req)
		inFlightDone <- rec.Code
	}()
	<-entered

	// 3. Hot-reload credential while the in-flight request is active.
	ver, err := store.Reload(t.Context(), func(context.Context) (auth.Config, error) {
		rotated := initial
		rotated.Principals = make(map[ports.PrincipalID]auth.Principal, len(initial.Principals))
		for k, p := range initial.Principals {
			if k == "fixture" {
				p.Token = newToken
			}
			rotated.Principals[k] = p
		}
		return rotated, nil
	})
	if err != nil || ver != 2 {
		t.Fatalf("reload failed: ver=%d err=%v", ver, err)
	}
	close(release)
	if code := <-inFlightDone; code != http.StatusOK || pinnedToken != oldToken {
		t.Fatalf("in-flight request did not retain pre-reload pinned snapshot: code=%d tokenMatch=%v", code, pinnedToken == oldToken)
	}

	// 4. Old bearer token and old HMAC browser cookie are immediately invalidated.
	oldBearerReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/tasks", nil)
	oldBearerReq.Header.Set("Authorization", "Bearer "+oldToken)
	oldBearerRec := httptest.NewRecorder()
	handler.ServeHTTP(oldBearerRec, oldBearerReq)
	if oldBearerRec.Code != http.StatusUnauthorized {
		t.Fatalf("old bearer token accepted after reload: HTTP %d", oldBearerRec.Code)
	}

	oldCookieReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/workbench", nil)
	oldCookieReq.AddCookie(oldCookie)
	oldCookieRec := httptest.NewRecorder()
	handler.ServeHTTP(oldCookieRec, oldCookieReq)
	if strings.Contains(oldCookieRec.Body.String(), `data-principal="fixture"`) {
		t.Fatalf("old stateless HMAC cookie remained authenticated after token rotation")
	}

	// 5. New bearer token succeeds immediately without restart, and a new login cookie works on a peer controller.
	newBearerReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/tasks", nil)
	newBearerReq.Header.Set("Authorization", "Bearer "+newToken)
	newBearerRec := httptest.NewRecorder()
	handler.ServeHTTP(newBearerRec, newBearerReq)
	if newBearerRec.Code != http.StatusOK {
		t.Fatalf("new bearer token rejected after reload: HTTP %d body=%s", newBearerRec.Code, newBearerRec.Body.String())
	}

	loginNewReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/workbench",
		strings.NewReader(url.Values{"action": {"login"}, "credential": {newToken}}.Encode()))
	loginNewReq.Header.Set("Origin", "http://127.0.0.1:8765")
	loginNewReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginNewRec := httptest.NewRecorder()
	handler.ServeHTTP(loginNewRec, loginNewReq)
	if loginNewRec.Code != http.StatusSeeOther || len(loginNewRec.Result().Cookies()) == 0 {
		t.Fatalf("reloaded login failed: HTTP %d", loginNewRec.Code)
	}
	peer := (&rest.Service{Config: store.Current(), Gateway: f.gw, Ops: ops, MCPPath: "/mcp", Role: "standalone"}).NewHandler()
	peerReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/workbench", nil)
	peerReq.AddCookie(loginNewRec.Result().Cookies()[0])
	peerRec := httptest.NewRecorder()
	peer.ServeHTTP(peerRec, peerReq)
	if peerRec.Code != http.StatusOK || !strings.Contains(peerRec.Body.String(), `data-principal="fixture"`) {
		t.Fatalf("peer controller rejected post-reload stateless cookie: HTTP %d", peerRec.Code)
	}
}

type wave2ProxyAuthority struct {
	cluster.NodeAuthorityBackend
	clusterID  ports.ClusterID
	task       ports.ClusterTask
	command    ports.CommandRecord
	heartbeats atomic.Int32
	inFence    atomic.Int32
	outcomes   chan error
}

func (a *wave2ProxyAuthority) ClusterID() ports.ClusterID { return a.clusterID }
func (a *wave2ProxyAuthority) Close() error               { return nil }
func (a *wave2ProxyAuthority) BindNodeHeartbeat(context.Context, ports.NodeObservation, []ports.Repository, ports.SHA256) error {
	a.heartbeats.Add(1)
	return nil
}
func (a *wave2ProxyAuthority) RecordNodeHeartbeat(context.Context, ports.NodeObservation) error {
	a.heartbeats.Add(1)
	return nil
}
func (a *wave2ProxyAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id != a.task.Task.ID {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.task, nil
}
func (a *wave2ProxyAuthority) WithTaskCommandFence(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) (err error) {
	a.inFence.Add(1)
	defer func() {
		a.inFence.Add(-1)
		a.outcomes <- err
	}()
	return fn(ctx, a.task, a.command)
}

func TestWave2ControllerProxiedNodeAuthorityEndToEnd(t *testing.T) {
	nodeA := ports.NodeBinding{Cluster: "wave2", Node: "node-a", Instance: "inst-a"}
	nodeB := ports.NodeBinding{Cluster: "wave2", Node: "node-b", Instance: "inst-b"}
	tokenA := strings.Repeat("a", 32)
	tokenB := strings.Repeat("b", 32)

	backend := &wave2ProxyAuthority{
		clusterID: "wave2",
		task: ports.ClusterTask{
			Task:      ports.TaskBinding{ID: taskOne, Node: &nodeA},
			Placement: ports.Placement{Node: nodeA, LocalTaskID: "local-1", Reserved: true},
			RawSpec:   json.RawMessage(`{"purpose":"wave2"}`),
			Desired:   "run",
			Version:   1,
		},
		command:  ports.CommandRecord{ID: "cmd-1", TaskID: taskOne, State: ports.CommandPending},
		outcomes: make(chan error, 8),
	}

	var srv *httptest.Server
	store := auth.NewConfigStore(auth.Config{AllowedHosts: map[string]bool{"placeholder.invalid": true}, MaxBodyBytes: 65536})
	proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{
		Backend: backend,
		NodeTokens: map[ports.NodeID]string{
			nodeA.Node: tokenA,
			nodeB.Node: tokenB,
		},
		PolicySource: func() (map[string]bool, int64) {
			cur := store.Current()
			return cur.AllowedHosts, cur.MaxBodyBytes
		},
		FenceTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	srv = httptest.NewServer(proxy)
	t.Cleanup(srv.Close)

	// Hot-reload AllowedHosts on the running controller proxy to admit the listener host.
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(t.Context(), func(context.Context) (auth.Config, error) {
		return auth.Config{AllowedHosts: map[string]bool{u.Host: true}, MaxBodyBytes: 65536}, nil
	}); err != nil {
		t.Fatal(err)
	}

	clientA, err := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{
		Cluster:       "wave2",
		Node:          nodeA.Node,
		ControllerURL: srv.URL,
		Token:         tokenA,
		AllowHTTP:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clientA.Close() })

	clientB, err := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{
		Cluster:       "wave2",
		Node:          nodeB.Node,
		ControllerURL: srv.URL,
		Token:         tokenB,
		AllowHTTP:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clientB.Close() })

	ctx := t.Context()
	obsA := ports.NodeObservation{Binding: nodeA}
	if err := clientA.BindNodeHeartbeat(ctx, obsA, []ports.Repository{{Alias: "demo"}}, contract.SHA256([]byte(tokenA))); err != nil {
		t.Fatalf("bind heartbeat over proxy: %v", err)
	}
	if err := clientA.RecordNodeHeartbeat(ctx, obsA); err != nil {
		t.Fatalf("record heartbeat over proxy: %v", err)
	}
	if backend.heartbeats.Load() != 2 {
		t.Fatalf("expected 2 heartbeats, got %d", backend.heartbeats.Load())
	}

	// Fenced command commit + rollback.
	lease := ports.TaskLease{TaskID: taskOne, Owner: "controller", Epoch: 1, Until: time.Now().Add(time.Minute)}
	qA := ports.LeaseCommand{Node: nodeA, Lease: lease, Command: backend.command.ID, Version: 1}
	if err := clientA.WithTaskCommandFence(ctx, qA, func(_ context.Context, task ports.ClusterTask, cmd ports.CommandRecord) error {
		if backend.inFence.Load() != 1 || task.Task.ID != taskOne || cmd.ID != backend.command.ID {
			t.Errorf("unexpected fenced state: inFence=%d task=%s cmd=%s", backend.inFence.Load(), task.Task.ID, cmd.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("fenced commit: %v", err)
	}
	if err := <-backend.outcomes; err != nil {
		t.Fatalf("expected nil commit outcome, got %v", err)
	}

	localErr := contract.Error(ports.ErrStopped, nil)
	if err := clientA.WithTaskCommandFence(ctx, qA, func(context.Context, ports.ClusterTask, ports.CommandRecord) error {
		return localErr
	}); !errors.Is(err, localErr) {
		t.Fatalf("expected local rollback error, got %v", err)
	}
	if err := <-backend.outcomes; err == nil {
		t.Fatal("expected backend transaction rollback on callback error")
	}

	// Cross-node impersonation from node-b MUST be rejected with FORBIDDEN.
	if _, err := clientB.ClusterTask(ctx, taskOne); !isAPIError(err, ports.ErrForbidden) {
		t.Fatalf("node-b read of node-a task: got %v, want FORBIDDEN", err)
	}
	qB := ports.LeaseCommand{Node: nodeB, Lease: lease, Command: backend.command.ID, Version: 1}
	if err := clientB.WithTaskCommandFence(ctx, qB, func(context.Context, ports.ClusterTask, ports.CommandRecord) error {
		t.Error("node-b callback must never execute for node-a task")
		return nil
	}); !isAPIError(err, ports.ErrForbidden) {
		t.Fatalf("node-b fence of node-a task: got %v, want FORBIDDEN", err)
	}

	// Shutdown rolls back any active fence cleanly.
	started := make(chan struct{})
	fenceErr := make(chan error, 1)
	go func() {
		fenceErr <- clientA.WithTaskCommandFence(ctx, qA, func(fctx context.Context, _ ports.ClusterTask, _ ports.CommandRecord) error {
			close(started)
			<-fctx.Done()
			return fctx.Err()
		})
	}()
	<-started
	if err := proxy.Shutdown(ctx); err != nil {
		t.Fatalf("proxy shutdown: %v", err)
	}
	if err := <-backend.outcomes; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled transaction on shutdown, got %v", err)
	}
	if err := <-fenceErr; err == nil {
		t.Fatal("expected fence call to fail after proxy shutdown")
	}
	if backend.inFence.Load() != 0 {
		t.Fatalf("active fence leaked after shutdown: %d", backend.inFence.Load())
	}
}

type wave2ScopedObserver struct {
	ports.ScopedProjectRepository
	mu          sync.Mutex
	scopedCalls int
	globalCalls int
}

func (o *wave2ScopedObserver) Write(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	o.mu.Lock()
	o.globalCalls++
	o.mu.Unlock()
	return o.ScopedProjectRepository.Write(ctx, fn)
}

func (o *wave2ScopedObserver) WriteProjects(ctx context.Context, ids []ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	o.mu.Lock()
	o.scopedCalls++
	o.mu.Unlock()
	return o.ScopedProjectRepository.WriteProjects(ctx, ids, fn)
}

func TestWave2ConcurrentPerProjectCollaborationWrites(t *testing.T) {
	f := newLocal(t)
	wb := newIssueWorkbench(t, f)
	caller := auth.LocalCaller()

	scopedRepo, ok := wb.projects.Repository.(ports.ScopedProjectRepository)
	if !ok {
		t.Fatalf("expected collaboration repository (%T) to implement ports.ScopedProjectRepository", wb.projects.Repository)
	}
	obs := &wave2ScopedObserver{ScopedProjectRepository: scopedRepo}
	wb.projects.Repository = obs

	ctx := t.Context()
	projA := wb.project
	projB, err := wb.projects.CreateProject(ctx, caller, "req-create-proj-b", projA.Workspace, "Project Beta", []ports.RepoAlias{"demo"})
	if err != nil {
		t.Fatalf("create project beta: %v", err)
	}
	// Reset counters after project creation (which legitimately uses a global write).
	obs.mu.Lock()
	obs.scopedCalls, obs.globalCalls = 0, 0
	obs.mu.Unlock()

	const perProject = 6
	var wg sync.WaitGroup
	errs := make(chan error, perProject*2)
	writeIssues := func(projectID ports.ProjectID, prefix string) {
		defer wg.Done()
		for i := 0; i < perProject; i++ {
			_, err := wb.projects.CreateIssue(ctx, caller, ports.CreateIssue{
				Key:       ports.RequestKey(fmt.Sprintf("req-%s-%d", prefix, i)),
				Project:   projectID,
				Title:     fmt.Sprintf("%s issue %d", prefix, i),
				Objective: "wave 2 concurrent scoped write",
			})
			if err != nil {
				errs <- fmt.Errorf("%s issue %d: %w", prefix, i, err)
			}
		}
	}
	wg.Add(2)
	go writeIssues(projA.ID, "alpha")
	go writeIssues(projB.ID, "beta")
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	obs.mu.Lock()
	scopedCalls, globalCalls := obs.scopedCalls, obs.globalCalls
	obs.mu.Unlock()
	if scopedCalls != perProject*2 || globalCalls != 0 {
		t.Fatalf("expected %d scoped writes and 0 global writes, got scoped=%d global=%d", perProject*2, scopedCalls, globalCalls)
	}

	listA, err := wb.projects.FindIssues(ctx, caller, ports.FindIssues{Project: projA.ID, Limit: 20})
	if err != nil || len(listA.Items) != perProject {
		t.Fatalf("project alpha issues: len=%d err=%v", len(listA.Items), err)
	}
	listB, err := wb.projects.FindIssues(ctx, caller, ports.FindIssues{Project: projB.ID, Limit: 20})
	if err != nil || len(listB.Items) != perProject {
		t.Fatalf("project beta issues: len=%d err=%v", len(listB.Items), err)
	}

	// Idempotent replay of an earlier request returns the original issue without duplicating it.
	replay, err := wb.projects.CreateIssue(ctx, caller, ports.CreateIssue{
		Key:       "req-alpha-0",
		Project:   projA.ID,
		Title:     "alpha issue 0",
		Objective: "wave 2 concurrent scoped write",
	})
	if err != nil || replay.Project != projA.ID || replay.Title != "alpha issue 0" {
		t.Fatalf("idempotent replay mismatch: %+v err=%v", replay, err)
	}
	listAAfter, err := wb.projects.FindIssues(ctx, caller, ports.FindIssues{Project: projA.ID, Limit: 20})
	if err != nil || len(listAAfter.Items) != perProject {
		t.Fatalf("idempotent replay changed issue count: len=%d err=%v", len(listAAfter.Items), err)
	}
}

func isAPIError(err error, code ports.ErrorCode) bool {
	var api *ports.APIError
	return errors.As(err, &api) && api.Code == code
}
