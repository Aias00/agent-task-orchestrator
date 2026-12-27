package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type taskArgumentCapture struct {
	ports.TaskCommands
	ports.TaskQueries
	ports.TaskBriefReader
	lists       []ports.ListRequest
	inputLists  []ports.InputListRequest
	acceptances []ports.AcceptRequest
	stops       []ports.Mutation
	inputs      []ports.InputAddRequest
	briefs      []ports.TaskBriefRequest
	changes     []ports.TaskChangesRequest
	events      []ports.TaskEventRequest
}

func (c *taskArgumentCapture) List(_ context.Context, _ ports.Caller, req ports.ListRequest) (ports.TaskList, error) {
	c.lists = append(c.lists, req)
	return ports.TaskList{}, nil
}

func (c *taskArgumentCapture) InputList(_ context.Context, _ ports.Caller, req ports.InputListRequest) (ports.InputListView, error) {
	c.inputLists = append(c.inputLists, req)
	return ports.InputListView{}, nil
}

func (c *taskArgumentCapture) Accept(_ context.Context, _ ports.Caller, req ports.AcceptRequest) (ports.ControlReceipt, error) {
	c.acceptances = append(c.acceptances, req)
	return ports.ControlReceipt{}, nil
}

func taskArgumentRunner(t *testing.T, capture *taskArgumentCapture) func(ports.ErrorCode, ...string) {
	t.Helper()
	gw := &gateway.Gateway{Backend: gateway.Backend{Commands: capture, Queries: capture}}
	return func(want ports.ErrorCode, args ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		exit := Run(t.Context(), Options{Out: &out, Err: &stderr, Gateway: gw}, args)
		var reply envelope.Result
		if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
			t.Fatalf("%v: invalid envelope %s: %v", args, &out, err)
		}
		if want == "" {
			if exit != 0 || !reply.OK {
				t.Fatalf("%v: exit %d, stdout %s, stderr %s", args, exit, &out, &stderr)
			}
		} else if exit != envelope.ExitCode(want) || reply.Error == nil || reply.Error.Code != want {
			t.Fatalf("%v: want %s, got exit %d, stdout %s, stderr %s", args, want, exit, &out, &stderr)
		}
	}
}

func TestTaskNumericFlagsDistinguishExplicitValuesFromDefaults(t *testing.T) {
	const taskID = "task-0123456789abcdef0123456789abcdef"
	const runID = "run-0123456789abcdef0123456789abcdef"
	product := "product-" + strings.Repeat("a", 64)
	capture := &taskArgumentCapture{}
	run := taskArgumentRunner(t, capture)
	run(ports.ErrUsage, "list", "--limit", "0")
	run(ports.ErrUsage, "list", "--cursor=")
	run(ports.ErrUsage, "input-list", taskID, "--limit=0")
	run(ports.ErrUsage, "task-surface", taskID, "--cursor=0")
	run(ports.ErrUsage, "accept", taskID, "--generation=-1")
	run(ports.ErrUsage, "accept", taskID, "--product-id", product, "--run-id", runID, "--generation=-1")
	if len(capture.lists)+len(capture.inputLists)+len(capture.acceptances) != 0 {
		t.Fatal("invalid numeric flag reached the backend")
	}
	run("", "list")
	run("", "input-list", taskID)
	run("", "input-list", taskID, "--cursor=0")
	run("", "accept", taskID)
	run("", "accept", taskID, "--product-id", product, "--run-id", runID, "--generation=0")
	if len(capture.lists) != 1 || capture.lists[0].Limit != nil ||
		len(capture.inputLists) != 2 || capture.inputLists[0].Page.Limit != nil || capture.inputLists[0].Page.Cursor != nil ||
		capture.inputLists[1].Page.Cursor == nil || *capture.inputLists[1].Page.Cursor != 0 ||
		len(capture.acceptances) != 2 || capture.acceptances[0].Binding != nil ||
		capture.acceptances[1].Binding == nil || capture.acceptances[1].Binding.Generation != 0 {
		t.Fatal("unexpected paging defaults or acceptance binding")
	}
}

func (c *taskArgumentCapture) Stop(_ context.Context, _ ports.Caller, req ports.Mutation) (ports.ControlReceipt, error) {
	c.stops = append(c.stops, req)
	return ports.ControlReceipt{}, nil
}

func (c *taskArgumentCapture) InputAdd(_ context.Context, _ ports.Caller, req ports.InputAddRequest) (ports.InputRecord, error) {
	c.inputs = append(c.inputs, req)
	return ports.InputRecord{}, nil
}

func TestTaskEmptySelectorAndBindingFlagsFailBeforeDispatch(t *testing.T) {
	const taskID = "task-0123456789abcdef0123456789abcdef"
	capture := &taskArgumentCapture{}
	run := taskArgumentRunner(t, capture)
	run(ports.ErrUsage, "stop", taskID, "--child-task-id=")
	run(ports.ErrUsage, "stop", taskID, "--request-id=")
	run(ports.ErrUsage, "accept", taskID, "--product-id=")
	run(ports.ErrUsage, "accept", taskID, "--run-id=")
	run(ports.ErrUsage, "accept", taskID, "--occurrence-id=")
	run(ports.ErrUsage, "accept", taskID, "--input-sha256=")
	run(ports.ErrUsage, "input-add", taskID, "--text=material", "--supersedes-input-id=")
	run(ports.ErrUsage, "input-add", taskID, "--text=material", "--withdraw-input-id=")
	if len(capture.stops)+len(capture.acceptances)+len(capture.inputs) != 0 {
		t.Fatal("explicit empty flag reached the backend")
	}
	run("", "stop", taskID)
	run("", "accept", taskID)
	run("", "input-add", taskID, "--text=material")
	if len(capture.stops) != 1 || capture.stops[0].Target.TaskID != taskID || capture.stops[0].Target.ChildTaskID != nil ||
		len(capture.acceptances) != 1 || capture.acceptances[0].Binding != nil || capture.acceptances[0].OccurrenceID != "" ||
		len(capture.inputs) != 1 || capture.inputs[0].Text != "material" || capture.inputs[0].Supersedes != "" || capture.inputs[0].Withdraws != "" {
		t.Fatal("omitted flags changed the dispatched requests")
	}
}

func TestInputAddRejectsNullMaterials(t *testing.T) {
	const taskID = "task-0123456789abcdef0123456789abcdef"
	const inputID = "input-0123456789abcdef0123456789abcdef"
	capture := &taskArgumentCapture{}
	run := taskArgumentRunner(t, capture)
	run(ports.ErrUsage, "input-add", taskID, "--text=material", "--materials=null")
	run(ports.ErrUsage, "input-add", taskID, "--withdraw-input-id="+inputID, "--materials= null ")
	run(ports.ErrUsage, "input-add", taskID, "--withdraw-input-id="+inputID, "--materials=[]")
	if len(capture.inputs) != 0 {
		t.Fatal("invalid materials reached InputAdd")
	}
	run("", "input-add", taskID, "--text=material")
	run("", "input-add", taskID, "--text=material", "--materials=[]")
	if len(capture.inputs) != 2 || capture.inputs[0].Materials != nil ||
		capture.inputs[1].Materials == nil || len(capture.inputs[1].Materials) != 0 {
		t.Fatal("omitted and empty materials were not preserved")
	}

	config := filepath.Join(t.TempDir(), "missing.json")
	for _, tc := range []struct {
		flag string
		want ports.ErrorCode
	}{
		{"--materials=null", ports.ErrUsage},
		{"--materials= null ", ports.ErrUsage},
		{"--materials=[]", ports.ErrInvalidServerConfig},
		{"", ports.ErrInvalidServerConfig},
	} {
		args := []string{"cluster", "input-add", "--config", config, "--task-id", taskID, "--text=material"}
		if tc.flag != "" {
			args = append(args, tc.flag)
		}
		run(tc.want, args...)
	}
}

func (c *taskArgumentCapture) TaskBrief(_ context.Context, _ ports.Caller, req ports.TaskBriefRequest) (ports.TaskBrief, error) {
	c.briefs = append(c.briefs, req)
	return ports.TaskBrief{}, nil
}

func (c *taskArgumentCapture) TaskChanges(_ context.Context, _ ports.Caller, req ports.TaskChangesRequest) (ports.TaskChanges, error) {
	c.changes = append(c.changes, req)
	return ports.TaskChanges{}, nil
}

func (c *taskArgumentCapture) TaskEvent(_ context.Context, _ ports.Caller, req ports.TaskEventRequest) (ports.LifecycleEntry, error) {
	c.events = append(c.events, req)
	return ports.LifecycleEntry{}, nil
}

func TestEvidenceCLIUsesSharedEventSelectorChecks(t *testing.T) {
	const taskID = "task-0123456789abcdef0123456789abcdef"
	const event = "sqlite:" + taskID + ":1"
	capture := &taskArgumentCapture{}
	run := taskArgumentRunner(t, capture)
	run(ports.ErrUsage, "evidence", event, "--task-id=")
	run(ports.ErrUsage, "evidence", "1", "--task-id=invalid")
	run(ports.ErrUsage, "evidence", strings.Repeat("界", 22), "--task-id="+taskID)
	if len(capture.events) != 0 {
		t.Fatal("invalid evidence selector reached the backend")
	}
	run("", "evidence", event)
	run("", "evidence", "1", "--task-id="+taskID)
	if len(capture.events) != 2 || capture.events[0] != (ports.TaskEventRequest{Event: event}) ||
		capture.events[1] != (ports.TaskEventRequest{Task: taskID, Event: "1"}) {
		t.Fatalf("unexpected evidence selectors: %+v", capture.events)
	}
}

func TestReadOnlyCLILimitDistinguishesExplicitValuesFromDefaults(t *testing.T) {
	const taskID = "task-0123456789abcdef0123456789abcdef"
	capture := &taskArgumentCapture{}
	run := taskArgumentRunner(t, capture)
	for _, tc := range []struct {
		args []string
		max  int
	}{
		{[]string{"brief"}, ports.TaskBriefMaxRows},
		{[]string{"status", taskID, "--since", "0"}, ports.TaskChangesMaxRows},
	} {
		for _, invalid := range []int{0, -1, tc.max + 1} {
			run(ports.ErrUsage, append(tc.args, "--limit", strconv.Itoa(invalid))...)
		}
	}
	if len(capture.briefs)+len(capture.changes) != 0 {
		t.Fatal("invalid limit reached the backend")
	}
	run("", "brief")
	run("", "brief", "--limit", strconv.Itoa(ports.TaskBriefMaxRows))
	run("", "status", taskID, "--since", "0")
	run("", "status", taskID, "--since", "0", "--limit", strconv.Itoa(ports.TaskChangesMaxRows))
	if len(capture.briefs) != 2 || capture.briefs[0].Limit != 0 || capture.briefs[1].Limit != ports.TaskBriefMaxRows ||
		len(capture.changes) != 2 || capture.changes[0].Limit != 0 || capture.changes[1].Limit != ports.TaskChangesMaxRows {
		t.Fatal("default or maximum limit was lost")
	}
}

func TestClusterBooleanFlagsRejectInvalidValuesBeforeConfigLoad(t *testing.T) {
	config := filepath.Join(t.TempDir(), "missing.json")
	for _, tc := range []struct {
		action string
		flag   string
	}{
		{"status", "check-history"}, {"diff", "stat"}, {"recheck", "checks-only"},
		{"task-surface", "details"}, {"worker-versions", "refresh"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			for _, form := range []string{"--" + tc.flag + "=maybe", "--" + tc.flag, "--" + tc.flag + "=false", ""} {
				var out, stderr bytes.Buffer
				args := []string{"cluster", tc.action, "--config", config}
				if form != "" {
					args = append(args, form)
				}
				exit := Run(t.Context(), Options{Out: &out, Err: &stderr}, args)
				var reply envelope.Result
				if err := json.Unmarshal(out.Bytes(), &reply); err != nil || reply.Error == nil {
					t.Fatalf("%q: exit %d, stdout %q, stderr %q", form, exit, &out, &stderr)
				}
				if strings.HasSuffix(form, "=maybe") {
					if exit != envelope.ExitCode(ports.ErrUsage) || reply.Error.Code != ports.ErrUsage ||
						!strings.Contains(stderr.String(), "invalid boolean value") {
						t.Fatalf("%q reached config loading: exit %d, stdout %q, stderr %q", form, exit, &out, &stderr)
					}
				} else if reply.Error.Code != ports.ErrInvalidServerConfig || stderr.Len() != 0 {
					t.Fatalf("%q did not reach config loading: exit %d, stdout %q, stderr %q", form, exit, &out, &stderr)
				}
			}
		})
	}
}
