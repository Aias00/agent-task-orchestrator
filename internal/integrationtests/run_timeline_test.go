package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const timelineOtherRun ports.RunID = "run-00000000000000000000000000000003"
const timelineBlockerDetail = `{"reported":true,"status":"blocked","blocker_details":{"version":1,"category":"missing_interface","missing":["launchId"],"affected":["storage"]}}`

func TestRunTimeline(t *testing.T) {
	t.Run("fixed_run_window", testTimelineWindow)
	t.Run("restore_and_replacement", testTimelineRestore)
	t.Run("in_place_restore_with_key_rotation", func(t *testing.T) {
		t.Run("continuation_first", func(t *testing.T) { testTimelineRotation(t, false) })
		t.Run("first_page_first", func(t *testing.T) { testTimelineRotation(t, true) })
	})
	t.Run("node_route_and_reconnect", testTimelineNode)
}

func appendTimelineEvent(t *testing.T, f *localFixture, run ports.RunBinding, kind string) {
	t.Helper()
	must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: run, Event: &ports.Event{
		Kind: kind, Detail: json.RawMessage(`{"fixture_private":"fixture-private-timeline-body"}`),
	}}))
}

func settleTimelineRun(t *testing.T, f *localFixture, run ports.RunBinding) ports.TaskRecord {
	t.Helper()
	row, err := f.store.Task(f.ctx, run.Task.ID)
	must(t, err)
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "blocked"})
	must(t, err)
	row, err = f.store.Task(f.ctx, run.Task.ID)
	must(t, err)
	return row
}

func readTimeline(t *testing.T, result envelope.Result) ports.TimelinePage {
	t.Helper()
	requireReply(t, result, "")
	if bytes.Contains(result.Data, []byte("fixture-private-timeline-body")) || len(result.Data) > 16<<10 {
		t.Fatalf("unbounded or private trace output: %d bytes", len(result.Data))
	}
	return decode[ports.TimelinePage](t, result.Data)
}

func timelineREST(t *testing.T, ctx context.Context, handler http.Handler, task ports.TaskID, trace bool, token string, params url.Values) envelope.Result {
	t.Helper()
	path := "/api/v1/tasks/" + string(task) + "/evidence"
	values := url.Values{}
	for k, v := range params {
		values[k] = v
	}
	if trace {
		path = "/api/v1/tasks/" + string(task) + "/trace"
	} else if !values.Has("section") {
		values.Set("section", "trace")
	}
	r := request(ctx, "GET", path+"?"+values.Encode(), "", "")
	r.Header.Set("Authorization", "Bearer "+token)
	return replyFrom(t, handler, r)
}

func timelineMCP(t *testing.T, f *localFixture, h http.Handler, token string, params map[string]any) envelope.Result {
	t.Helper()
	wire := jsonText(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
		"name": "ato_evidence", "arguments": params,
	}})
	r := request(f.ctx, "POST", "/mcp", wire, "")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	data := decode[struct {
		Result struct{ Content []struct{ Text string } }
		Error  *json.RawMessage
	}](t, w.Body.Bytes())
	if w.Code != 200 || data.Error != nil || len(data.Result.Content) != 1 {
		t.Fatalf("MCP call failed: %d %s", w.Code, w.Body.String())
	}
	return decode[envelope.Result](t, []byte(data.Result.Content[0].Text))
}

func testTimelineWindow(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, timelineOtherRun, f.repo)
	old, foreign := f.claim(t, taskOne, runOne), f.claim(t, taskTwo, timelineOtherRun)
	appendTimelineEvent(t, f, old, "historical_progress")
	row := settleTimelineRun(t, f, old)
	_, err := f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, Frozen: row.Spec,
		RunID: runTwo, Kind: ports.RunResume, ExpectedRowRevision: row.Revision})
	must(t, err)
	run := f.claim(t, taskOne, runTwo)
	run.Attempt = 1
	inputs, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	digest := contract.SHA256([]byte("synthetic dispatch"))
	dispatch, err := f.store.OpenDispatch(f.ctx, ports.DispatchIntent{Run: run, Worker: row.Spec.Contract.Agent,
		SpecSHA: row.Spec.Digest, CriteriaSHA: digest, ContractViewSHA: digest, PromptSHA: digest, Inputs: inputs})
	must(t, err)
	must(t, f.store.ResolveDispatch(f.ctx, dispatch, ports.EffectApplied, nil))
	for range 244 {
		appendTimelineEvent(t, f, run, "fixture_progress")
		appendTimelineEvent(t, f, foreign, "fixture_foreign_progress")
	}
	principal := f.cfg.Principals["fixture"]
	peer := principal
	peer.Name, peer.Token = "peer", "peer-token"
	f.cfg.Principals[peer.Name] = peer
	h := f.handler()
	get := func(values url.Values) envelope.Result {
		return timelineREST(t, f.ctx, h, taskOne, false, principal.Token, values)
	}
	legacy := get(nil)
	requireReply(t, legacy, "")
	legacyFields := decode[map[string]json.RawMessage](t, legacy.Data)
	if len(decode[[]json.RawMessage](t, legacyFields["events"])) != 200 || legacyFields["next_cursor"] != nil || legacyFields["trace_version"] != nil {
		t.Fatalf("legacy window contract changed: %v", legacyFields)
	}
	numeric := get(url.Values{"limit": {"2"}, "cursor": {"0"}})
	requireReply(t, numeric, "")
	legacyFields = decode[map[string]json.RawMessage](t, numeric.Data)
	if n := decode[int64](t, legacyFields["next_cursor"]); n <= 0 || legacyFields["trace_version"] != nil {
		t.Fatalf("legacy cursor was replaced: %s", numeric.Data)
	}
	first := readTimeline(t, get(url.Values{"trace_version": {"1"}, "run_id": {string(runTwo)}, "limit": {"17"}}))
	if first.Version != 1 || first.Source != "local" || first.SourceInstance == "" || first.RunID == nil || *first.RunID != runTwo ||
		first.NextCursor == nil || first.CheckpointCursor != nil || len(first.Events) != 17 || !first.HasMore ||
		first.Lifecycle == nil || first.Lifecycle.Started == nil || first.Lifecycle.Dispatch == nil ||
		first.Lifecycle.Dispatch.EventID != dispatch.Ref.ID || first.Lifecycle.Terminal != nil ||
		!slices.Equal(first.Lifecycle.Gaps, []string{"terminal_unobserved"}) {
		t.Fatalf("first page lacks witnessed lifecycle or range: %+v", first)
	}

	want := timelineEventIDs(t, f, taskOne, runTwo)
	earlier := timelineEventIDs(t, f, taskOne, runOne)
	unrelated := timelineEventIDs(t, f, taskTwo, timelineOtherRun)
	if len(want) <= 200 || want[len(want)-1] != first.HighWatermark {
		t.Fatalf("fixture watermark = %d, events = %v", first.HighWatermark, want)
	}

	point := func(id ports.EventID, selector ports.RunID) envelope.Result {
		return get(url.Values{"event_id": {fmt.Sprint(id)}, "run_id": {string(selector)}, "source_instance": {string(first.SourceInstance)}})
	}
	found := readTimeline(t, point(want[0], runTwo))
	if found.Event == nil || found.Event.ID != want[0] || found.Event.Ref.TaskID != taskOne || found.Event.Ref.SourceInstance != first.SourceInstance ||
		found.NextCursor != nil || found.CheckpointCursor != nil {
		t.Fatalf("out-of-window point lookup: %+v", found)
	}
	requireReply(t, point(earlier[0], runTwo), ports.ErrNotFound)
	requireReply(t, point(unrelated[0], runTwo), ports.ErrNotFound)
	requireReply(t, point(want[0], runOne), ports.ErrNotFound)
	historical := readTimeline(t, get(url.Values{"run_id": {string(runOne)}}))
	if historical.Lifecycle == nil || historical.Lifecycle.Terminal == nil || historical.Lifecycle.Terminal.Outcome != "blocked" {
		t.Fatalf("historical run lost its settled outcome: %+v", historical)
	}

	cursorRequest := url.Values{"page_cursor": {*first.NextCursor}, "limit": {"17"}}
	for _, tc := range []url.Values{
		{"event_id": {"1"}, "limit": {"20"}},
		{"event_id": {"0"}},
		{"page_cursor": {*first.NextCursor}, "cursor": {"0"}},
		{"run_id": {string(runTwo)}, "section": {"usage"}},
		{"trace_version": {"2"}},
		{"limit": {"21"}, "run_id": {string(runTwo)}},
		{"source_instance": {string(first.SourceInstance)}},
	} {
		requireReply(t, get(tc), ports.ErrUsage)
	}
	tampered := *first.NextCursor
	firstByte := "A"
	if tampered[0] == 'A' {
		firstByte = "B"
	}
	requireReply(t, get(url.Values{"page_cursor": {firstByte + tampered[1:]}}), ports.ErrUsage)
	requireReply(t, get(url.Values{"page_cursor": {*first.NextCursor}, "run_id": {string(runOne)}}), ports.ErrForbidden)
	requireReply(t, timelineREST(t, f.ctx, h, taskTwo, false, principal.Token, cursorRequest), ports.ErrForbidden)
	requireReply(t, timelineREST(t, f.ctx, h, taskOne, false, peer.Token, cursorRequest), ports.ErrForbidden)

	appendTimelineEvent(t, f, run, "arrived_after_first_page")
	settleTimelineRun(t, f, run)
	delete(principal.Repos, "demo")
	requireReply(t, get(cursorRequest), ports.ErrNotFound)
	principal.Repos["demo"] = true

	second := readTimeline(t, timelineMCP(t, f, h, principal.Token, map[string]any{
		"task_id": taskOne, "section": "trace", "page_cursor": *first.NextCursor, "limit": 17,
	}))
	replayed := readTimeline(t, timelineREST(t, f.ctx, f.handler(), taskOne, true, principal.Token, cursorRequest))
	if !reflect.DeepEqual(second.Events, replayed.Events) || second.HighWatermark != replayed.HighWatermark {
		t.Fatalf("page replay drifted across REST and MCP: %+v %+v", second, replayed)
	}

	seen := make([]ports.EventID, 0, len(want))
	check := func(page ports.TimelinePage) {
		t.Helper()
		if page.SourceInstance != first.SourceInstance || page.HighWatermark != first.HighWatermark ||
			page.ObservedAt != first.ObservedAt || !reflect.DeepEqual(page.Lifecycle, first.Lifecycle) ||
			page.RunID == nil || *page.RunID != runTwo || page.Gap != nil || len(page.Events) > 17 {
			t.Fatalf("snapshot changed while paging: %+v", page)
		}
		for _, event := range page.Events {
			if event.RunID == nil || *event.RunID != runTwo || event.Ref.EventID != event.ID || event.Ref.TaskID != taskOne {
				t.Fatalf("event crossed its binding: %+v", event)
			}
			seen = append(seen, event.ID)
		}
	}
	check(first)
	page := second
	for {
		check(page)
		if page.NextCursor == nil {
			break
		}
		if !page.HasMore || page.CheckpointCursor != nil || len(seen) >= len(want) {
			t.Fatal("continuation has inconsistent bounds")
		}
		page = readTimeline(t, get(url.Values{"page_cursor": {*page.NextCursor}, "limit": {"17"}}))
	}
	if !slices.Equal(seen, want) || page.CheckpointCursor == nil || page.HasMore {
		t.Fatalf("fixed run window lost or duplicated rows: got %v want %v", seen, want)
	}
	fresh := readTimeline(t, get(url.Values{"page_cursor": {*page.CheckpointCursor}}))
	if len(fresh.Events) != 2 || fresh.Events[0].Kind != "arrived_after_first_page" || fresh.Events[0].ID <= first.HighWatermark ||
		fresh.Events[1].Kind != "run_settled" || fresh.Events[1].ID <= fresh.Events[0].ID ||
		fresh.CheckpointCursor == nil || fresh.Lifecycle == nil || fresh.Lifecycle.Terminal == nil ||
		fresh.Lifecycle.Terminal.Outcome != "blocked" || len(fresh.Lifecycle.Gaps) != 0 {
		t.Fatalf("checkpoint omitted the tail or settlement: %+v", fresh)
	}
	empty := readTimeline(t, get(url.Values{"page_cursor": {*fresh.CheckpointCursor}}))
	if len(empty.Events) != 0 || empty.HighWatermark != fresh.HighWatermark || empty.CheckpointCursor == nil {
		t.Fatalf("empty window failed to preserve checkpoint: %+v", empty)
	}

	var out, stderr bytes.Buffer
	exit := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &out, Err: &stderr}, []string{
		"project", "evidence", string(taskOne), "--section", "trace", "--trace-version", "1", "--run-id", string(runTwo), "--event-id", fmt.Sprint(want[0]),
	})
	cliPoint := readTimeline(t, decode[envelope.Result](t, out.Bytes()))
	if exit != 0 || !reflect.DeepEqual(cliPoint.Event, found.Event) {
		t.Fatalf("CLI point lookup disagrees with REST: %d %s %+v", exit, stderr.String(), cliPoint)
	}

	const largeID ports.EventID = 1<<53 + 1
	db, err := sql.Open("sqlite", f.path)
	must(t, err)
	_, err = db.ExecContext(f.ctx, "UPDATE sqlite_sequence SET seq=? WHERE name='events'", largeID-1)
	must(t, err)
	must(t, db.Close())
	appendTimelineEvent(t, f, foreign, "large_event_id")
	exact := readTimeline(t, timelineMCP(t, f, h, principal.Token, map[string]any{
		"task_id": taskTwo, "section": "trace", "run_id": timelineOtherRun, "event_id": largeID,
	}))
	if exact.Event == nil || exact.Event.ID != largeID {
		t.Fatalf("MCP rounded the exact event ID: %+v", exact.Event)
	}
}

func timelineEventIDs(t *testing.T, f *localFixture, task ports.TaskID, run ports.RunID) []ports.EventID {
	t.Helper()
	var after ports.EventID
	var ids []ports.EventID
	for {
		rows, err := f.store.Events(f.ctx, task, &after, 200)
		must(t, err)
		for _, e := range rows {
			if e.Ref.RunID != nil && *e.Ref.RunID == run {
				ids = append(ids, e.Ref.ID)
			}
			after = e.Ref.ID
		}
		if len(rows) < 200 {
			return ids
		}
	}
}

func useTimelineStore(t *testing.T, f *localFixture) *sqlite.Local {
	t.Helper()
	reopened, err := sqlite.OpenLocal(f.ctx, f.path, contract.Codec{}, "synthetic", false, f.process)
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	trust := host.LocalTrust{Rows: reopened, Repos: f.queries.Repos}
	f.store, f.queries.Store, f.queries.Auth, f.gw.Backend.Authorizer = reopened, reopened, trust, trust
	return reopened
}

func testTimelineRestore(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	run := f.claim(t, taskOne, runOne)
	appendTimelineEvent(t, f, run, "fixture_before_backup")
	// The previous format used the source key to seal its cursors.
	must(t, os.WriteFile(f.path+".timeline-key", bytes.Repeat([]byte{0x42}, 32), 0o600))
	get := func(v url.Values) ports.TimelinePage {
		t.Helper()
		return readTimeline(t, timelineREST(t, f.ctx, f.handler(), taskOne, false, "fixture-token", v))
	}
	query := url.Values{"run_id": {string(runOne)}, "limit": {"1"}}
	old := get(query)
	if old.NextCursor == nil {
		t.Fatal("fixture needs a continuation")
	}
	db, err := sql.Open("sqlite", f.path)
	must(t, err)
	backup := filepath.Join(f.root, "retained.db")
	_, err = db.ExecContext(f.ctx, "VACUUM INTO ?", backup)
	must(t, err)
	must(t, db.Close())
	appendTimelineEvent(t, f, run, "fixture_after_backup")
	latest := get(query)
	if latest.NextCursor == nil || latest.HighWatermark <= old.HighWatermark {
		t.Fatal("fixture did not advance")
	}
	must(t, f.store.Close())
	must(t, os.Remove(f.path+".timeline-cursor-key"))
	reopened := useTimelineStore(t, f)
	replayed := get(url.Values{"page_cursor": {*latest.NextCursor}})
	if replayed.ResyncRequired || replayed.SourceInstance != latest.SourceInstance {
		t.Fatalf("upgrade and restart lost legacy cursor continuity: %+v", replayed)
	}
	must(t, reopened.Close())

	image, err := os.ReadFile(backup)
	must(t, err)
	must(t, os.WriteFile(f.path, image, 0o600))
	reopened = useTimelineStore(t, f)
	rewound := get(url.Values{"page_cursor": {*latest.NextCursor}})
	if !rewound.ResyncRequired || rewound.Gap == nil || rewound.Gap.Reason != "history_changed" ||
		rewound.NextCursor != nil || rewound.CheckpointCursor != nil || len(rewound.Events) != 0 {
		t.Fatalf("in-place restore reused a future watermark: %+v", rewound)
	}
	must(t, reopened.Close())

	must(t, os.Rename(backup, f.path))
	useTimelineStore(t, f)
	replaced := get(url.Values{"page_cursor": {*old.NextCursor}})
	if !replaced.ResyncRequired || replaced.Gap == nil || replaced.Gap.Reason != "source_changed" ||
		replaced.SourceInstance == old.SourceInstance || len(replaced.Events) != 0 {
		t.Fatalf("replacement reused the old source: %+v", replaced)
	}
	mismatch := get(url.Values{"event_id": {fmt.Sprint(old.Events[0].ID)}, "source_instance": {string(old.SourceInstance)}})
	if !mismatch.ResyncRequired || mismatch.Event != nil {
		t.Fatalf("stale reference resolved on a replacement source: %+v", mismatch)
	}
}

func testTimelineRotation(t *testing.T, firstPageFirst bool) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, timelineOtherRun, f.repo)
	run := f.claim(t, taskOne, runOne)
	appendTimelineEvent(t, f, run, "fixture_before_backup")
	principal := f.cfg.Principals["fixture"]
	peer := principal
	peer.Name, peer.Token = "peer", "peer-token"
	f.cfg.Principals[peer.Name] = peer
	get := func(task ports.TaskID, token string, query url.Values) envelope.Result {
		t.Helper()
		return timelineREST(t, f.ctx, f.handler(), task, true, token, query)
	}
	query := url.Values{"trace_version": {"1"}, "run_id": {string(runOne)}, "limit": {"1"}}
	first := readTimeline(t, get(taskOne, principal.Token, query))
	if first.NextCursor == nil || first.SourceInstance == "" {
		t.Fatal("fixture needs a continuation")
	}

	db, err := sql.Open("sqlite", f.path)
	must(t, err)
	backup := filepath.Join(f.root, "retained.db")
	_, err = db.ExecContext(f.ctx, "VACUUM INTO ?", backup)
	must(t, err)
	must(t, db.Close())
	appendTimelineEvent(t, f, run, "fixture_after_backup")
	must(t, f.store.Close())
	image, err := os.ReadFile(backup)
	must(t, err)
	must(t, os.WriteFile(f.path, image, 0o600))
	must(t, os.Remove(f.path+".timeline-key"))
	useTimelineStore(t, f)

	old := *first.NextCursor
	resume := url.Values{"page_cursor": {old}}
	checkResync := func() ports.TimelinePage {
		t.Helper()
		page := readTimeline(t, get(taskOne, principal.Token, resume))
		if !page.ResyncRequired || page.Gap == nil || page.Gap.Reason != "source_changed" ||
			len(page.Events) != 0 || page.HasMore || page.HighWatermark != 0 ||
			page.Event != nil || page.Lifecycle != nil || page.Environment != nil ||
			page.NextCursor != nil || page.CheckpointCursor != nil || page.RunID == nil || *page.RunID != runOne {
			t.Fatalf("stale cursor did not receive an empty resync response: %+v", page)
		}
		return page
	}
	checkRejected := func() {
		t.Helper()
		firstByte := "A"
		if old[0] == 'A' {
			firstByte = "B"
		}
		for _, invalid := range []string{firstByte + old[1:], strings.Repeat("A", len(old))} {
			requireReply(t, get(taskOne, principal.Token, url.Values{"page_cursor": {invalid}}), ports.ErrUsage)
		}
		requireReply(t, get(taskOne, peer.Token, resume), ports.ErrForbidden)
		requireReply(t, get(taskTwo, principal.Token, resume), ports.ErrForbidden)
		requireReply(t, get(taskOne, principal.Token, url.Values{
			"page_cursor": {old}, "run_id": {string(runTwo)},
		}), ports.ErrForbidden)
	}
	checkNewPage := func() ports.TimelinePage {
		t.Helper()
		page := readTimeline(t, get(taskOne, peer.Token, query))
		if page.SourceInstance == "" || page.SourceInstance == first.SourceInstance || page.NextCursor == nil ||
			page.HighWatermark != first.HighWatermark || len(page.Events) != 1 || page.Events[0].ID != first.Events[0].ID {
			t.Fatalf("new initial window did not observe the restored source: %+v", page)
		}
		next := readTimeline(t, get(taskOne, peer.Token, url.Values{"page_cursor": {*page.NextCursor}}))
		if next.ResyncRequired || next.SourceInstance != page.SourceInstance || len(next.Events) == 0 {
			t.Fatalf("new continuation could not read the restored source: %+v", next)
		}
		return page
	}
	if !firstPageFirst {
		checkResync()
		checkRejected()
	}
	rebased := checkNewPage()
	if page := checkResync(); page.SourceInstance != rebased.SourceInstance {
		t.Fatalf("stale cursor returned the wrong source: %+v", page)
	}
	checkRejected()
}

type timelineAuthority struct {
	cluster.ServiceAuthority
	task     ports.ClusterTask
	observed time.Time
	parent   *ports.ParentSnapshot
}

func (a *timelineAuthority) ResolveMember(_ context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	if a.parent != nil {
		for _, member := range append(slices.Clone(a.parent.Children), a.parent.Final) {
			if member.Task.ID == id {
				return &member.Task, nil
			}
		}
	}
	return nil, nil
}

func (a *timelineAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if a.parent != nil && a.parent.Task.ID == id {
		return *a.parent, nil
	}
	return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
}

func (a *timelineAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id != a.task.Task.ID {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.task, nil
}

func (a *timelineAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{{Binding: a.task.Placement.Node, ObservedAt: &a.observed}}, nil
}

type timelineNodeAuthority struct {
	cluster.NodeAuthority
	state *timelineAuthority
}

func (a timelineNodeAuthority) ClusterTask(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	return a.state.ClusterTask(ctx, id)
}

type timelineNodeResponse struct {
	ports.NodeRPC
	rewrite func(*ports.TimelinePage)
}

func (n *timelineNodeResponse) Evidence(ctx context.Context, node ports.NodeBinding, query ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	out, err := n.NodeRPC.Evidence(ctx, node, query)
	if err == nil && n.rewrite != nil {
		if out.Evidence != nil && out.Evidence.Timeline != nil {
			n.rewrite(out.Evidence.Timeline)
		}
		if out.Trace != nil && out.Trace.Timeline != nil {
			n.rewrite(out.Trace.Timeline)
		}
	}
	return out, err
}

func testTimelineNode(t *testing.T) {
	f := newLocal(t)
	binding := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "node-first"}
	public := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo, Node: &binding}
	local := public
	local.ID = taskTwo
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Repo: f.repo, Base: ports.GitOID(strings.Repeat("1", 40)), Document: doc, Digest: contract.SHA256(doc)}
	git := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees")}
	worktree := &ports.Worktree{Task: local, Path: filepath.Join(git.WorktreesDir, string(local.ID)), Ref: "ato/" + string(local.ID), Base: spec.Base}
	a := &timelineAuthority{task: ports.ClusterTask{Task: public, Spec: spec, Placement: ports.Placement{
		Node: binding, Repo: f.repo.Alias, LocalTaskID: local.ID,
	}}, observed: time.Now().UTC()}
	n := &cluster.Node{Binding: binding, Authority: timelineNodeAuthority{state: a}, Repositories: f.queries.Repos,
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Git: git, Host: &host.RuntimeHost{App: f.app, Queries: f.queries}}}
	nh := cluster.RPCHandler{Node: n, ControllerToken: fixtureNodeToken, AllowedHosts: map[string]bool{fixtureNodeHost: true}}
	disconnected, calls := false, 0
	client := cluster.RPCClient{Cluster: binding.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{
		binding.Node: {URL: "https://" + fixtureNodeHost, Token: fixtureNodeToken},
	}, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if disconnected {
			return nil, errors.New("synthetic disconnect")
		}
		w := httptest.NewRecorder()
		nh.ServeHTTP(w, r)
		return w.Result(), nil
	})}}
	grant := cluster.PrincipalGrant{Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{binding.Node: {f.repo.Alias: true}}}
	grants := cluster.Grants{Authority: a, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{"fixture": grant}}
	responses := &timelineNodeResponse{NodeRPC: client}
	service := cluster.Service{Authority: a, Auth: grants, NodesRPC: responses, RPCTimeout: 5 * time.Second}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: service, Authorizer: grants, Projector: presentation.New()}}
	p := f.cfg.Principals["fixture"]
	p.Authority, p.Personal = ports.ClusterAuthority, true
	f.cfg.Principals["fixture"] = p
	f.cfg.AllowedOrigins = map[string]bool{taskBrowserFixtureOrigin: true}
	handler := (&rest.Service{Config: f.cfg, Gateway: gw, Ops: catalog.NetworkOperations(ports.ClusterAuthority)}).NewHandler()
	get := func(v url.Values) envelope.Result {
		return timelineREST(t, f.ctx, handler, public.ID, false, "fixture-token", v)
	}
	initial := url.Values{"run_id": {string(runOne)}, "limit": {"1"}}
	pending := readTimeline(t, get(initial))
	if pending.Source != binding.Node || pending.Gap == nil || pending.Gap.Reason != "source_unobserved" ||
		len(pending.Events) != 0 || pending.NextCursor != nil || pending.CheckpointCursor != nil {
		t.Fatalf("registered node without ledger fabricated evidence: %+v", pending)
	}
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: local},
		Spec: spec, Worktree: worktree, Origin: ports.SubmissionOrigin{Kind: "cluster"}},
		Run: &ports.RunPreparation{Task: local, RunID: runOne, Kind: ports.RunInitial, Frozen: spec}})
	must(t, err)
	run := f.claim(t, local.ID, runOne)
	appendTimelineEvent(t, f, run, "fixture_edge_progress")
	first := readTimeline(t, get(initial))
	if first.TaskID != public.ID || first.Source != binding.Node || first.SourceInstance == "" || first.NextCursor == nil ||
		first.Lifecycle == nil || first.Lifecycle.Started == nil || first.Lifecycle.Terminal != nil ||
		len(first.Events) != 1 || first.Events[0].Ref.TaskID != public.ID {
		t.Fatalf("invalid node page or leaked host identity: %+v", first)
	}
	deliveryArgs := url.Values{"section": {"standalone_delivery"}, "run_id": {string(runOne)}}
	readDelivery := func() ports.StandaloneDelivery {
		t.Helper()
		res := get(deliveryArgs)
		requireReply(t, res, "")
		return decode[ports.StandaloneDelivery](t, res.Data)
	}
	delivery := readDelivery()
	if delivery.Offline || delivery.Run == nil || delivery.Run.ID != runOne || delivery.TraceSource != first.SourceInstance ||
		delivery.Disposition.State != "present" {
		t.Fatalf("delivery lost execution-node binding: %+v", delivery)
	}
	a.task.Snapshot = &ports.StatusView{Document: json.RawMessage(`{"worktree_state":"present"}`)}
	a.task.ObservedAt = &a.observed
	params := url.Values{"page_cursor": {*first.NextCursor}, "limit": {"1"}}
	disconnected = true
	offline := readTimeline(t, get(params))
	if offline.Source != binding.Node || offline.Gap == nil || offline.Gap.Reason != "source_unavailable" ||
		offline.Gap.LastObservedAt == nil || offline.ResyncRequired || offline.NextCursor != nil || offline.CheckpointCursor != nil {
		t.Fatalf("disconnect advanced the cursor or omitted the gap: %+v", offline)
	}
	stale := readDelivery()
	if !stale.Offline || stale.Run != nil || stale.ObservedAt == nil || !stale.ObservedAt.Equal(a.observed) ||
		stale.Disposition.State != "present" {
		t.Fatalf("offline delivery did not preserve the last disposition observation: %+v", stale)
	}
	disconnected = false
	next := readTimeline(t, get(params))
	if next.SourceInstance != first.SourceInstance || next.HighWatermark != first.HighWatermark || len(next.Events) != 1 ||
		next.Events[0].ID <= first.Events[0].ID {
		t.Fatalf("reconnect lost the frozen node window: %+v", next)
	}
	before := calls
	delete(grant.Repositories[binding.Node], f.repo.Alias)
	requireReply(t, get(params), ports.ErrNotFound)
	if calls != before {
		t.Fatal("revoked caller reached the node")
	}
	grant.Repositories[binding.Node][f.repo.Alias] = true

	n.Binding.Instance = "node-second"
	a.task.Placement.Node = n.Binding
	a.task.Task.Node = &a.task.Placement.Node
	swapped := readTimeline(t, get(params))
	if !swapped.ResyncRequired || swapped.Gap == nil || swapped.Gap.Reason != "source_changed" || len(swapped.Events) != 0 {
		t.Fatalf("node incarnation change continued the old stream: %+v", swapped)
	}

	testTimelineNodeReceiptBinding(t, f, local, run, responses, get)
	testTimelineMember(t, f, a, n, handler, spec)
}

func testTimelineNodeReceiptBinding(t *testing.T, f *localFixture, task ports.TaskBinding, old ports.RunBinding,
	responses *timelineNodeResponse, get func(url.Values) envelope.Result) {
	t.Helper()
	for _, run := range []ports.RunID{old.RunID, timelineOtherRun} {
		binding := old
		if run != old.RunID {
			row := settleTimelineRun(t, f, old)
			_, err := f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: task, Frozen: row.Spec,
				RunID: run, Kind: ports.RunResume, ExpectedRowRevision: row.Revision})
			must(t, err)
			binding = f.claim(t, task.ID, run)
		}
		must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: binding, Event: &ports.Event{
			Kind: "worker_finished", Detail: json.RawMessage(timelineBlockerDetail),
		}}))
	}
	history := readTimeline(t, get(url.Values{"trace_version": {"1"}}))
	receipts := make(map[ports.RunID]ports.TimelineEvent)
	for _, event := range history.Events {
		if event.WorkerBlocker != nil {
			receipts[event.WorkerBlocker.Run] = event
		}
	}
	first, foreign := receipts[old.RunID], receipts[timelineOtherRun]
	if history.RunID != nil || len(receipts) != 2 || first.ID == 0 || foreign.ID == 0 {
		t.Fatalf("authorized task timeline lost its cross-run history: %+v", history)
	}
	list := url.Values{"run_id": {string(old.RunID)}}
	point := url.Values{"run_id": {string(old.RunID)}, "event_id": {fmt.Sprint(first.ID)},
		"source_instance": {string(history.SourceInstance)}}
	if page := readTimeline(t, get(point)); page.Event == nil || page.Event.WorkerBlocker == nil {
		t.Fatalf("bound exact event lost its receipt: %+v", page)
	}
	for name, alter := range map[string]func(*ports.TimelineEvent){
		"run": func(e *ports.TimelineEvent) {
			// Keep the event ID so a point lookup must check the run as well.
			id := e.ID
			*e = foreign
			e.ID, e.Ref.EventID = id, id
			receipt := *foreign.WorkerBlocker
			receipt.Event = id
			e.WorkerBlocker = &receipt
		},
		"task":            func(e *ports.TimelineEvent) { e.Ref.TaskID = task.ID },
		"source instance": func(e *ports.TimelineEvent) { e.Ref.SourceInstance = "another-instance" },
		"reference run":   func(e *ports.TimelineEvent) { e.Ref.RunID = foreign.RunID },
		"reference event": func(e *ports.TimelineEvent) { e.Ref.EventID++ },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() { responses.rewrite = nil }()
			responses.rewrite = func(page *ports.TimelinePage) {
				if page.Event != nil {
					alter(page.Event)
					return
				}
				for i := range page.Events {
					if page.Events[i].WorkerBlocker != nil {
						alter(&page.Events[i])
					}
				}
			}
			requireReply(t, get(list), ports.ErrNodeProtocolError)
			requireReply(t, get(point), ports.ErrNodeProtocolError)
		})
	}
	t.Run("page run", func(t *testing.T) {
		defer func() { responses.rewrite = nil }()
		responses.rewrite = func(page *ports.TimelinePage) {
			page.RunID = foreign.RunID
			page.Events = []ports.TimelineEvent{foreign}
		}
		requireReply(t, get(list), ports.ErrBindingChanged)
		requireReply(t, get(point), ports.ErrBindingChanged)
	})
}

type timelineParentAuthority struct {
	cluster.ParentNodeAuthority
	state *timelineAuthority
}

func (a timelineParentAuthority) Parent(ctx context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	return a.state.Parent(ctx, id)
}

func testTimelineMember(t *testing.T, f *localFixture, a *timelineAuthority, n *cluster.Node, handler http.Handler, spec ports.FrozenSpec) {
	t.Helper()
	_, p := seedParentGraph(t, f, []string{"child"}, json.RawMessage(`[
		{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`))
	site := n.Binding.Node
	p.Definition.NodeRepositories = map[ports.NodeID]ports.Repository{site: f.repo}
	p.Definition.Children[0].Execution = &site
	p.Definition.FinalExecution = &site
	member := &p.Children[0]
	b := member.Task
	b.Repository = f.repo
	a.parent = &p
	n.Parent = &cluster.ParentNode{Authority: timelineParentAuthority{state: a}, Runtime: n.Runtime.(cluster.LocalNodeRuntime)}
	wt := &ports.Worktree{Task: b, Path: filepath.Join(f.root, string(b.ID)), Ref: "ato/" + string(b.ID), Base: spec.Base}
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b},
		Spec: spec, Worktree: wt, Origin: ports.SubmissionOrigin{Kind: "child_task"}},
		Run: &ports.RunPreparation{Task: b, RunID: runTwo, Kind: ports.RunInitial, Frozen: spec, Worktree: wt}})
	must(t, err)
	run := f.claim(t, b.ID, runTwo)
	must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: run, Event: &ports.Event{
		Kind: "worker_finished", Detail: json.RawMessage(timelineBlockerDetail),
	}}))
	member.RunID = pointer(runTwo)

	values := url.Values{"child_task_id": {string(b.ID)}, "trace_version": {"1"}, "run_id": {string(runTwo)}, "limit": {"1"}}
	get := func(task ports.TaskID, values url.Values) envelope.Result {
		return timelineREST(t, f.ctx, handler, task, false, "fixture-token", values)
	}
	first := readTimeline(t, get(p.Task.ID, values))
	if first.TaskID != b.ID || first.Source != site || first.Generation == nil || *first.Generation != member.Generation ||
		first.NextCursor == nil || len(first.Events) != 1 || first.Events[0].Ref.TaskID != b.ID {
		t.Fatalf("member timeline lost its node, public identity or generation: %+v", first)
	}

	next := url.Values{"page_cursor": {*first.NextCursor}}
	replayed := readTimeline(t, get(b.ID, next))
	if replayed.SourceInstance != first.SourceInstance || replayed.HighWatermark != first.HighWatermark || len(replayed.Events) == 0 {
		t.Fatalf("direct member route changed the authorized cursor binding: %+v", replayed)
	}
	found := slices.IndexFunc(replayed.Events, func(event ports.TimelineEvent) bool {
		d := event.WorkerBlocker
		return d != nil && d.Run == runTwo && d.Event == event.ID && d.Source == "worker" &&
			slices.Equal(d.Details.Missing, []string{"launchId"})
	})
	if found < 0 {
		t.Fatalf("cluster timeline lost the worker receipt: %+v", replayed.Events)
	}
	requireReply(t, get(taskOne, next), ports.ErrForbidden)
	browserPath := presentation.TaskWebPath(b.ID)
	cookie := signInTaskBrowser(t, handler, browserPath, "fixture-token")
	oldRunPath := browserPath + "?run_id=" + string(runTwo)
	before := readTaskBrowser(handler, oldRunPath, cookie)
	if before.Code != 200 || !strings.Contains(before.Body.String(), fmt.Sprintf("当前授权绑定代次 %d", member.Generation)) {
		t.Fatalf("browser did not show the initial authorization binding: %d %s", before.Code, before.Body)
	}
	member.Generation++
	member.Task.Generation = &member.Generation
	member.RunID = pointer(timelineOtherRun)
	requireReply(t, get(b.ID, next), ports.ErrForbidden)
	history := readTaskBrowser(handler, oldRunPath, cookie)
	body := history.Body.String()
	if history.Code != 200 || !strings.Contains(body, string(runTwo)) || !strings.Contains(body, "worker_finished") ||
		!strings.Contains(body, fmt.Sprintf("当前授权绑定代次 %d", member.Generation)) || strings.Contains(body, "</code> · 代次 ") {
		t.Fatalf("historical timeline did not distinguish its current authorization binding: %d %s", history.Code, body)
	}
}
