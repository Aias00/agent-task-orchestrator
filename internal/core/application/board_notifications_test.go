package application

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type notificationPageStore struct {
	ports.BoardNotificationStore
	route              ports.NotificationRoute
	routes             []ports.NotificationRoute
	receipts           []ports.BoardNotice
	afterRouteSnapshot func()
}

func (s notificationPageStore) NotificationRoute(_ context.Context, id string) (ports.NotificationRoute, error) {
	if s.route.ID == id {
		return s.route, nil
	}
	for _, route := range s.routes {
		if route.ID == id {
			return route, nil
		}
	}
	return ports.NotificationRoute{}, record.Error(ports.ErrNotFound)
}

func (s notificationPageStore) NotificationRoutes(_ context.Context, _ ports.PrincipalID, _ ports.NotificationChannel, after string, limit int) ([]ports.NotificationRoute, error) {
	return notificationRowsAfter(s.routes, after, limit, func(r ports.NotificationRoute) string { return r.ID }), nil
}

func (s notificationPageStore) NotificationRoutesActive(ctx context.Context, owner ports.PrincipalID, channel ports.NotificationChannel, ids []string) (bool, error) {
	for _, id := range ids {
		route, err := s.NotificationRoute(ctx, id)
		if record.Is(err, ports.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if route.Revoked || route.Owner != owner || route.Channel != channel {
			return false, nil
		}
	}
	if s.afterRouteSnapshot != nil {
		s.afterRouteSnapshot()
	}
	return true, nil
}

func (s notificationPageStore) BoardNoticeReceipts(_ context.Context, _ string, _ ports.BoardNoticeState, after string, limit int) ([]ports.BoardNotice, error) {
	return notificationRowsAfter(s.receipts, after, limit, func(n ports.BoardNotice) string { return n.ID }), nil
}

func notificationRowsAfter[T any](rows []T, after string, limit int, id func(T) string) []T {
	for i, row := range rows {
		if id(row) > after {
			return rows[i:min(i+limit, len(rows))]
		}
	}
	return nil
}

type notificationPageBoard struct{}

func (notificationPageBoard) ReadExecutionBoard(_ context.Context, _ ports.Caller, q ports.ExecutionBoardQuery) (ports.ExecutionBoardSnapshot, error) {
	return ports.ExecutionBoardSnapshot{Groups: []ports.ExecutionBoardGroupSnapshot{{
		Root: ports.ExecutionPhaseFacts{TaskID: *q.RootTaskID, Kind: ports.StandaloneTask},
	}}}, nil
}

func TestNotificationPagesFillAfterAuthorization(t *testing.T) {
	caller := ports.Caller{Principal: "owner"}
	route := ports.NotificationRoute{
		ID: fmt.Sprintf("%064x", 0), Root: "fixture-root", Task: "fixture-root", Owner: caller.Principal, Channel: ports.ChannelCodex,
	}
	for _, tc := range []struct {
		name string
		ids  []int
	}{
		{name: "all hidden"},
		{name: "sparse", ids: []int{60, 130, 190}},
		{name: "exact page with hidden tail", ids: notificationPageIDs(109)},
		{name: "visible lookahead after hidden batches", ids: append(notificationPageIDs(109), 190)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := notificationPageStore{route: route}
			visibleRoutes := map[string]bool{route.ID: true}
			decisions := map[ports.TaskID]ports.Operation{}
			var want []string
			for i := 1; i <= 210; i++ {
				id, task := fmt.Sprintf("%064x", i), ports.TaskID(fmt.Sprintf("task-%032x", i))
				r := route
				r.ID, r.Revoked = id, i == 51
				store.routes = append(store.routes, r)
				kind, operation := ports.BoardNoticeQuestion, ports.OpAnswer
				if i%2 == 0 {
					kind, operation = ports.BoardNoticeAcceptance, ports.OpAccept
				}
				store.receipts = append(store.receipts, ports.BoardNotice{ID: id, RouteID: route.ID, Kind: kind,
					ExecutionBinding: ports.ExecutionBinding{TaskID: task}, State: ports.BoardNoticeSent})
				if slices.Contains(tc.ids, i) {
					want = append(want, id)
					visibleRoutes[id], decisions[task] = true, operation
				}
				if r.Revoked {
					visibleRoutes[id] = true
				}
			}
			service := BoardNotifications{Store: store, Board: ExecutionBoard{Reader: notificationPageBoard{}},
				AuthorizeTarget: func(_ context.Context, _ ports.Caller, r ports.NotificationRoute) bool { return visibleRoutes[r.ID] },
				CanDecide: func(_ context.Context, _ ports.Caller, _ ports.NotificationRoute, id ports.TaskID, op ports.Operation) bool {
					return decisions[id] == op
				},
			}
			type readPage func(string) ([]string, string, error)
			for name, read := range map[string]readPage{
				"routes": func(after string) ([]string, string, error) {
					p, err := service.Routes(t.Context(), caller, ports.ChannelCodex, after)
					ids := make([]string, len(p.Routes))
					for i, row := range p.Routes {
						ids[i] = row.ID
					}
					return ids, p.Next, err
				},
				"receipts": func(after string) ([]string, string, error) {
					p, err := service.Receipts(t.Context(), caller, route.ID, ports.BoardNoticeSent, after)
					ids := make([]string, len(p.Deliveries))
					for i, row := range p.Deliveries {
						ids[i] = row.ID
					}
					return ids, p.Next, err
				},
			} {
				t.Run(name, func(t *testing.T) {
					ids, next, err := read("")
					end := min(50, len(want))
					if err != nil || !slices.Equal(ids, want[:end]) {
						t.Fatalf("first page = %v, %v, want %v", ids, err, want[:end])
					}
					if len(want) == end {
						if next != "" {
							t.Fatalf("cursor %q without a visible next row", next)
						}
						return
					}
					if next != want[end-1] {
						t.Fatalf("next cursor = %q, want last visible ID %q", next, want[end-1])
					}
					ids, next, err = read(next)
					if err != nil || next != "" || !slices.Equal(ids, want[end:]) {
						t.Fatalf("continuation = %v, cursor %q, %v, want %v", ids, next, err, want[end:])
					}
				})
			}
		})
	}
}

func notificationPageIDs(last int) []int {
	ids := make([]int, 0, 50)
	for i := 60; i <= last; i++ {
		ids = append(ids, i)
	}
	return ids
}

func TestNotificationReceiptScanRejectsReload(t *testing.T) {
	id := fmt.Sprintf("%064x", 0)
	caller := ports.Caller{Principal: "owner"}
	route := ports.NotificationRoute{ID: id, Owner: caller.Principal, Root: "fixture", Task: "fixture"}
	current := true
	service := BoardNotifications{
		Store:           notificationPageStore{route: route, receipts: []ports.BoardNotice{{ID: id, Kind: ports.BoardNoticeQuestion}}},
		Board:           ExecutionBoard{Reader: notificationPageBoard{}},
		AuthorizeTarget: func(context.Context, ports.Caller, ports.NotificationRoute) bool { return true },
		CanDecide: func(context.Context, ports.Caller, ports.NotificationRoute, ports.TaskID, ports.Operation) bool {
			current = false
			return true
		},
		PolicyCurrent: func(context.Context) bool { return current },
	}
	page, err := service.Receipts(t.Context(), caller, id, ports.BoardNoticeSent, "")
	if !record.Is(err, ports.ErrStaleRequest) || len(page.Deliveries) != 0 || page.Next != "" {
		t.Fatalf("receipts across reload: %+v, %v", page, err)
	}
}

type notificationReceiptBatchStore struct {
	notificationPageStore
	batches int
	between func()
}

func (s *notificationReceiptBatchStore) BoardNoticeReceipts(ctx context.Context, routeID string, state ports.BoardNoticeState, after string, limit int) ([]ports.BoardNotice, error) {
	s.batches++
	if s.batches == 2 {
		s.between()
	}
	return s.notificationPageStore.BoardNoticeReceipts(ctx, routeID, state, after, limit)
}

func TestNotificationReceiptScanRevalidatesRoute(t *testing.T) {
	caller := ports.Caller{Principal: "owner"}
	route := ports.NotificationRoute{ID: fmt.Sprintf("%064x", 0), Owner: caller.Principal, Root: "fixture", Task: "fixture"}
	for _, change := range []string{"revoked", "access removed"} {
		t.Run(change, func(t *testing.T) {
			allowed := true
			store := &notificationReceiptBatchStore{notificationPageStore: notificationPageStore{route: route}}
			store.between = func() {
				if change == "revoked" {
					store.route.Revoked = true
				} else {
					allowed = false
				}
			}
			// One hidden receipt means the scan fills the page in the first
			// batch and finds an authorized lookahead in the second.
			for i := 1; i <= notificationPageSize+2; i++ {
				kind := ports.BoardNoticeCompleted
				if i == 1 {
					kind = ports.BoardNoticeQuestion
				}
				store.receipts = append(store.receipts, ports.BoardNotice{
					ID: fmt.Sprintf("%064x", i), RouteID: route.ID, Kind: kind, State: ports.BoardNoticeSent,
				})
			}
			service := BoardNotifications{
				Store:           store,
				Board:           ExecutionBoard{Reader: notificationPageBoard{}},
				AuthorizeTarget: func(context.Context, ports.Caller, ports.NotificationRoute) bool { return allowed },
				PolicyCurrent:   func(context.Context) bool { return true },
			}
			page, err := service.Receipts(t.Context(), caller, route.ID, ports.BoardNoticeSent, "")
			if store.batches != 2 || !record.Is(err, ports.ErrNotFound) || len(page.Deliveries) != 0 || page.Next != "" {
				t.Fatalf("receipts across %s after %d batches: %+v, %v", change, store.batches, page, err)
			}
		})
	}
}

type notificationRouteBatchStore struct {
	notificationPageStore
	batches     int
	secondBatch func()
}

func (s *notificationRouteBatchStore) NotificationRoutes(ctx context.Context, owner ports.PrincipalID, channel ports.NotificationChannel, after string, limit int) ([]ports.NotificationRoute, error) {
	s.batches++
	if s.batches == 2 {
		s.secondBatch()
	}
	return s.notificationPageStore.NotificationRoutes(ctx, owner, channel, after, limit)
}

func TestNotificationRouteScanRevalidatesSelection(t *testing.T) {
	caller := ports.Caller{Principal: "owner"}
	for _, change := range []string{
		"cursor revoked between batches", "page access removed",
		"first row revoked during lookahead check", "cursor revoked during lookahead check", "lookahead revoked during lookahead check",
	} {
		t.Run(change, func(t *testing.T) {
			store := &notificationRouteBatchStore{}
			for i := range notificationPageSize + 2 {
				store.routes = append(store.routes, ports.NotificationRoute{
					ID: fmt.Sprintf("%064x", i+1), Owner: caller.Principal, Root: "fixture", Task: "fixture", Channel: ports.ChannelCodex,
				})
			}
			first, cursor := &store.routes[0], &store.routes[notificationPageSize-1]
			hidden, lookahead := store.routes[notificationPageSize], &store.routes[notificationPageSize+1]
			denied := hidden.ID
			lookaheadChecks := 0
			store.secondBatch = func() {
				switch change {
				case "cursor revoked between batches":
					cursor.Revoked = true
				case "page access removed":
					denied = first.ID
				}
			}
			service := BoardNotifications{
				Store: store,
				Board: ExecutionBoard{Reader: notificationPageBoard{}},
				AuthorizeTarget: func(_ context.Context, _ ports.Caller, route ports.NotificationRoute) bool {
					if route.ID == lookahead.ID {
						lookaheadChecks++
						if lookaheadChecks == 2 {
							switch change {
							case "first row revoked during lookahead check":
								first.Revoked = true
							case "cursor revoked during lookahead check":
								cursor.Revoked = true
							case "lookahead revoked during lookahead check":
								lookahead.Revoked = true
							}
						}
					}
					return route.ID != hidden.ID && route.ID != denied
				},
				PolicyCurrent: func(context.Context) bool { return true },
			}
			page, err := service.Routes(t.Context(), caller, ports.ChannelCodex, "")
			if store.batches != 2 || !record.Is(err, ports.ErrStaleRequest) || len(page.Routes) != 0 || page.Next != "" {
				t.Fatalf("routes across %s after %d batches: %+v, %v", change, store.batches, page, err)
			}
		})
	}
}

func TestNotificationReceiptScanRevalidatesDecision(t *testing.T) {
	caller := ports.Caller{Principal: "owner"}
	route := ports.NotificationRoute{ID: fmt.Sprintf("%064x", 0), Owner: caller.Principal, Root: "fixture", Task: "fixture"}
	store := &notificationReceiptBatchStore{notificationPageStore: notificationPageStore{route: route}}
	allowed := true
	store.between = func() { allowed = false }
	for i := 1; i <= notificationPageSize+2; i++ {
		kind := ports.BoardNoticeCompleted
		if i == 1 || i == notificationPageSize+1 {
			kind = ports.BoardNoticeQuestion
		}
		store.receipts = append(store.receipts, ports.BoardNotice{
			ID: fmt.Sprintf("%064x", i), RouteID: route.ID, Kind: kind, State: ports.BoardNoticeSent,
			ExecutionBinding: ports.ExecutionBinding{TaskID: ports.TaskID(fmt.Sprintf("fixture-%d", i))},
		})
	}
	service := BoardNotifications{
		Store:           store,
		Board:           ExecutionBoard{Reader: notificationPageBoard{}},
		AuthorizeTarget: func(context.Context, ports.Caller, ports.NotificationRoute) bool { return true },
		CanDecide: func(_ context.Context, _ ports.Caller, _ ports.NotificationRoute, task ports.TaskID, _ ports.Operation) bool {
			return allowed && task == "fixture-1"
		},
		PolicyCurrent: func(context.Context) bool { return true },
	}
	page, err := service.Receipts(t.Context(), caller, route.ID, ports.BoardNoticeSent, "")
	if store.batches != 2 || !record.Is(err, ports.ErrStaleRequest) || len(page.Deliveries) != 0 || page.Next != "" {
		t.Fatalf("receipts across decision access loss after %d batches: %+v, %v", store.batches, page, err)
	}
}

func TestNotificationReceiptScanRejectsRevocationDuringFinalDecision(t *testing.T) {
	caller := ports.Caller{Principal: "owner"}
	route := ports.NotificationRoute{
		ID: fmt.Sprintf("%064x", 0), Owner: caller.Principal, Root: "fixture", Task: "fixture", Channel: ports.ChannelCodex,
	}
	store := &notificationPageStore{route: route}
	for i := 1; i <= notificationPageSize+1; i++ {
		kind := ports.BoardNoticeCompleted
		if i == notificationPageSize+1 {
			kind = ports.BoardNoticeQuestion
		}
		store.receipts = append(store.receipts, ports.BoardNotice{
			ID: fmt.Sprintf("%064x", i), RouteID: route.ID, Kind: kind, State: ports.BoardNoticeSent,
		})
	}
	checks := 0
	service := BoardNotifications{
		Store:           store,
		Board:           ExecutionBoard{Reader: notificationPageBoard{}},
		AuthorizeTarget: func(context.Context, ports.Caller, ports.NotificationRoute) bool { return true },
		CanDecide: func(context.Context, ports.Caller, ports.NotificationRoute, ports.TaskID, ports.Operation) bool {
			checks++
			if checks == 2 {
				store.route.Revoked = true
			}
			return true
		},
		PolicyCurrent: func(context.Context) bool { return true },
	}
	page, err := service.Receipts(t.Context(), caller, route.ID, ports.BoardNoticeSent, "")
	if checks != 2 || !record.Is(err, ports.ErrNotFound) || len(page.Deliveries) != 0 || page.Next != "" {
		t.Fatalf("receipts after %d decision checks: %+v, %v", checks, page, err)
	}
}

func TestNotificationRouteScanRejectsReloadAfterRouteSnapshot(t *testing.T) {
	caller := ports.Caller{Principal: "owner"}
	route := ports.NotificationRoute{
		ID: fmt.Sprintf("%064x", 1), Owner: caller.Principal, Root: "fixture", Task: "fixture", Channel: ports.ChannelCodex,
	}
	hidden := route
	hidden.ID = fmt.Sprintf("%064x", 2)
	current := true
	service := BoardNotifications{
		Store: notificationPageStore{
			routes:             []ports.NotificationRoute{route, hidden},
			afterRouteSnapshot: func() { current = false },
		},
		Board: ExecutionBoard{Reader: notificationPageBoard{}},
		AuthorizeTarget: func(_ context.Context, _ ports.Caller, r ports.NotificationRoute) bool {
			return r.ID == route.ID
		},
		PolicyCurrent: func(context.Context) bool { return current },
	}
	page, err := service.Routes(t.Context(), caller, ports.ChannelCodex, "")
	if current || !record.Is(err, ports.ErrStaleRequest) || len(page.Routes) != 0 || page.Next != "" {
		t.Fatalf("routes across reload: %+v, %v", page, err)
	}
}

func TestActionableNoticeEvidenceRoutedFacts(t *testing.T) {
	now := time.Now()
	const failed = "REPAIR_CHECKS_FAILED"
	for _, tc := range []struct {
		name  string
		card  ports.ExecutionCard
		event ports.BoardNotice
		want  string
	}{
		{"public repair", ports.ExecutionCard{RawStatus: "integration_conflict", Reason: failed},
			ports.BoardNotice{Kind: ports.BoardNoticeBlocked, Reason: failed}, failed},
		{"bound repair", ports.ExecutionCard{RawStatus: "integration_conflict", NoticeEvidence: ports.NoticeEvidence{Reason: failed}},
			ports.BoardNotice{Kind: ports.BoardNoticeBlocked, Reason: "INTEGRATION_CONFLICT"}, failed},
		{"host receipt", ports.ExecutionCard{ProductID: "sealed", ChecksPassedAt: &now, NoticeEvidence: ports.NoticeEvidence{Checks: "passed"}},
			ports.BoardNotice{Kind: ports.BoardNoticeAcceptance, ProductID: "sealed"}, "宿主检查通过"},
		{"prior product", ports.ExecutionCard{ProductID: "other", ChecksPassedAt: &now, NoticeEvidence: ports.NoticeEvidence{Checks: "passed"}},
			ports.BoardNotice{Kind: ports.BoardNoticeAcceptance, ProductID: "sealed"}, "人工验收"},
	} {
		event := tc.event
		event.Summary = routedSummary(tc.card, event)
		if !strings.Contains(event.Summary, tc.want) || notice.DeliverySummary(event) != event.Summary ||
			tc.name == "prior product" && strings.Contains(event.Summary, "宿主检查通过") {
			t.Fatalf("%s: %s", tc.name, event.Summary)
		}
		event.Summary += " PRIVATE_FIXTURE"
		if strings.Contains(notice.DeliverySummary(event), "PRIVATE_FIXTURE") {
			t.Fatal("unverified text reached the delivery copy")
		}
	}
}

func TestActionableNoticeEvidenceRepairBindings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		code          ports.ErrorCode
		want, exclude string
	}{
		{"request size", "REPAIR_UNSUPPORTED_PATH", "修复输入受限", "路径类型不支持"},
		{"file count", "REPAIR_UNSUPPORTED_PATH", "文件数量", "路径类型不支持"},
		{"absent base", "REPAIR_UNSUPPORTED_PATH", "共同基版", "路径类型不支持"},
		{"large text", "REPAIR_UNSUPPORTED_PATH", "内容大小", "路径类型不支持"},
		{"authorization withdrawn", "REPAIR_STALE", "适用条件", "检出状态变化"},
		{"built-in marker", "REPAIR_INVALID_CONTENT", "候选内容无效", "外部修复器"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const root ports.TaskID = "task-11111111111111111111111111111111"
			const reason = "INTEGRATION_CONFLICT"
			node := record.Object{"error": record.Document(`"INTEGRATION_CONFLICT"`), "state": record.Document(`"integration_conflict"`)}
			p := record.Parent{Backend: "local", ParentSnapshot: ports.ParentSnapshot{
				Task: ports.TaskBinding{ID: root, Owner: "fixture", Kind: ports.ParentTask}, Status: "blocked", Epoch: 1,
				Document: record.Document(`{"reason":"INTEGRATION_CONFLICT"}`),
				Final: ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-22222222222222222222222222222222", ChildName: record.Final, Kind: ports.FinalTask},
					State: "integration_conflict", Generation: 1, Manifest: &ports.IntegrationManifest{
						Document: record.Document(`{"conflict":{"commit":"right","previous_head":"left"}}`)}},
			}, Nodes: map[string]record.Object{record.Final: node}, State: record.Object{"origin": record.Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}}
			p.Final.Manifest.Digest = record.Digest(p.Final.Manifest.Document)
			key := record.ConflictKey(root, p.Final)
			repair := record.ConflictRepair{Key: key, Owner: p.Task.Owner, Epoch: p.Epoch, Manifest: p.Final.Manifest.Digest, State: "failed", Reason: tc.code}
			if err := node.Set("conflict_repairs", map[string]record.ConflictRepair{key: repair}); err != nil {
				t.Fatal(err)
			}
			var err error
			p.Final.Document, err = json.Marshal(node)
			if err != nil {
				t.Fatal(err)
			}
			p.CaptureParentNotifications(contract.Codec{}, time.Now())
			if len(p.Notifications) != 1 {
				t.Fatalf("missing repair notice: %+v", p.Notifications)
			}
			check := func(where, body string) {
				t.Helper()
				if !strings.Contains(body, string(tc.code)) || !strings.Contains(body, tc.want) || strings.Contains(body, tc.exclude) {
					t.Fatalf("%s: %s", where, body)
				}
			}
			for _, n := range p.Notifications {
				check("parent", n.Notice.Body)
			}
			group := ports.ExecutionBoardGroup{
				Root:            execution.ProjectExecutionPhase(root, execution.ParentExecutionPhaseFacts(p.ParentSnapshot)),
				FinalAcceptance: new(execution.ProjectExecutionPhase(root, execution.MemberExecutionPhaseFacts(p.ParentSnapshot, p.Final, true))),
			}
			cache := map[ports.TaskID]boardGroupCache{root: {group: group}}
			s := BoardNotifications{Store: notificationPageStore{}, AuthorizeTarget: func(context.Context, ports.Caller, ports.NotificationRoute) bool { return true }}
			for _, id := range []ports.TaskID{p.Final.Task.ID, root} {
				route := ports.NotificationRoute{Root: root, Task: id, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}}
				card, final, err := s.currentWithGroups(t.Context(), ports.Caller{Principal: p.Task.Owner}, route, cache)
				if err != nil {
					t.Fatal(err)
				}
				events, _, err := boardNoticeEvents(route, card, final)
				if err != nil || len(events) != 1 {
					t.Fatalf("route %s: %+v %v", id, card, err)
				}
				if id == root && events[0].Reason != reason {
					t.Fatal("root lost its original incident binding")
				}
				check(string(id), notice.DeliverySummary(events[0]))
			}
		})
	}
}

func TestActionableNoticeSignalBoardFacts(t *testing.T) {
	run, generation, epoch := ports.RunID("run-fixture"), ports.Generation(1), ports.Epoch(2)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	root, child := ports.TaskID("task-root"), ports.TaskID("task-child")
	member := ports.ExecutionCard{RootTaskID: root, ControlEpoch: &epoch, Kind: ports.ChildTask,
		ExecutionBinding: ports.ExecutionBinding{TaskID: child, RunID: &run, Generation: &generation},
		RawStatus:        "blocked", RawReason: "WORKER_BLOCKED", Reason: "WORKER_BLOCKED", DisplayPhase: ports.PhaseBlocked,
		PhaseSince: &at, Responsible: ports.ResponsibleController,
		NoticeEvidence: ports.NoticeEvidence{Reason: "WORKER_BLOCKED", Worker: "postgres_evidence"}}
	parent := ports.ExecutionCard{RootTaskID: root, Kind: ports.ParentTask,
		ExecutionBinding: ports.ExecutionBinding{TaskID: root}, BlockingMember: &member.ExecutionBinding,
		RawStatus: "blocked", RawReason: "WORKER_BLOCKED", Reason: "WORKER_BLOCKED", DisplayPhase: ports.PhaseBlocked}
	project := func(card ports.ExecutionCard) ports.BoardNotice {
		t.Helper()
		card.BlockerIncident, card.BlockerBinding = boardBlockerIncident(ports.ExecutionBoardGroup{Root: parent, Members: []ports.ExecutionCard{member}}, card)
		if card.BlockerBinding == nil || card.BlockerIncident == "" {
			t.Fatalf("no current bound incident: %+v", card)
		}
		events, sendable, err := boardNoticeEvents(ports.NotificationRoute{ID: "fixture", Root: root, Task: card.TaskID,
			Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}}, card, nil)
		if err != nil || !sendable || len(events) != 1 {
			t.Fatalf("events=%+v sendable=%t error=%v", events, sendable, err)
		}
		return events[0]
	}
	first := project(member)
	if aggregate := project(parent); aggregate.Incident != first.Incident {
		t.Fatal("parent and member projected different incidents to the same destination")
	}
	member.LastObservedAt = new(at.Add(time.Minute))
	member.NextStep = "private prose"
	same := project(member)
	if same.ID != first.ID || same.Incident != first.Incident || same.Summary != first.Summary ||
		!strings.Contains(same.Summary, "PostgreSQL") || !strings.Contains(same.Summary, "主控") {
		t.Fatalf("sampling or prose changed bound check evidence: %+v", same)
	}
	member.NoticeEvidence.Worker = "installer_scope"
	second := project(member)
	if second.ID == first.ID || second.Incident == first.Incident ||
		!strings.Contains(second.Summary, "安装器") || !strings.Contains(second.Summary, "请你确认") {
		t.Fatalf("different bound object was consumed by same error code: %+v", second)
	}
	member.Responsible = ports.ResponsibleHuman
	third := project(member)
	if third.Incident == second.Incident || third.ID == second.ID || third.Summary != second.Summary {
		t.Fatalf("responsibility change should use the current structured binding: %+v", third)
	}
}
