package sqlite

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestControllerUpgradeRunBinding(t *testing.T) {
	s := Controller{embedded: "here"}
	var task controlTask
	task.Status = "running"
	task.Placement = ports.Placement{Node: ports.NodeBinding{Node: "here", Instance: "local"}, Reserved: true}
	task.Snapshot = &ports.StatusView{Document: ports.JSONDocument(`{"execution":{"state":"running","verified":true,"run_id":"running-id"}}`)}
	if !s.matchesUpgradeRun(task, "local", "running-id") {
		t.Fatal("live run rejected")
	}
	if s.matchesUpgradeRun(task, "local", "") || s.matchesUpgradeRun(task, "local", "older-id") || s.matchesUpgradeRun(task, "foreign", "running-id") {
		t.Fatal("unbound run accepted")
	}
	for name, change := range map[string]func(*controlTask){
		"foreign node":     func(row *controlTask) { row.Placement.Node.Node = "peer" },
		"released":         func(row *controlTask) { row.Placement.Reserved = false },
		"fault":            func(row *controlTask) { row.Fault = new(ports.ErrExecutionUnknown) },
		"stop":             func(row *controlTask) { row.Desired = "stop" },
		"settled":          func(row *controlTask) { row.Status = "completed" },
		"missing snapshot": func(row *controlTask) { row.Snapshot = nil },
		"unverified": func(row *controlTask) {
			row.Snapshot = &ports.StatusView{Document: ports.JSONDocument(`{"execution":{"state":"running","run_id":"running-id"}}`)}
		},
		"node stop": func(row *controlTask) {
			row.Snapshot = &ports.StatusView{Document: ports.JSONDocument(`{"execution":{"state":"running","verified":true,"stop_requested":true,"run_id":"running-id"}}`)}
		},
	} {
		row := task
		change(&row)
		if s.matchesUpgradeRun(row, "local", "running-id") {
			t.Errorf("%s accepted", name)
		}
	}
}
