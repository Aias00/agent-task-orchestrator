package record

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const RepairCleanupUnknown ports.ErrorCode = "REPAIR_CLEANUP_UNVERIFIED"

var repairParentID = regexp.MustCompile(`^task-[0-9a-f]{32}$`)

type ConflictRepair struct {
	Key           string            `json:"key"`
	Epoch         ports.Epoch       `json:"epoch"`
	Owner         ports.PrincipalID `json:"owner"`
	Spec          ports.SHA256      `json:"spec_sha256"`
	Manifest      ports.SHA256      `json:"manifest_sha256"`
	Authorization ports.SHA256      `json:"authorization_sha256"`
	State         string            `json:"state"`
	Reason        ports.ErrorCode   `json:"reason"`
	PID           int               `json:"pid,omitempty"`
	Birth         string            `json:"birth,omitempty"`
	Commit        ports.GitOID      `json:"commit,omitempty"`
	Checks        ports.SHA256      `json:"checks_sha256,omitempty"`
	Witness       string            `json:"witness,omitempty"`
}

func RepairParents() []string {
	var out []string
	for _, id := range strings.Split(os.Getenv("ATO_CONFLICT_REPAIR_PARENTS"), ",") {
		if id = strings.TrimSpace(id); repairParentID.MatchString(id) {
			out = append(out, id)
		}
	}
	return out
}

func ConflictKey(parent ports.TaskID, child ports.ChildSnapshot) string {
	if child.Manifest == nil || child.State != "integration_conflict" {
		return ""
	}
	fields, err := Decode[Object](string(child.Manifest.Document))
	if err != nil {
		return ""
	}
	c := Get[Object](fields, "conflict")
	before, incoming := Get[ports.GitOID](c, "previous_head"), Get[ports.GitOID](c, "commit")
	if before == "" || incoming == "" {
		return ""
	}
	return fmt.Sprintf("parent-conflict:%s:%s:%d:%s:%s", parent, child.Task.ID, child.Generation, before, incoming)
}

func (r ConflictRepair) Terminal() bool {
	switch r.State {
	case "unavailable", "failed", "needs_input", "stale", "unknown":
		return true
	}
	return false
}

func CurrentConflictRepair(id ports.TaskID, child ports.ChildSnapshot, node Object) ConflictRepair {
	return Get[map[string]ConflictRepair](node, "conflict_repairs")[ConflictKey(id, child)]
}

func PublicConflictRepair(id ports.TaskID, child ports.ChildSnapshot, node Object) *ports.ConflictRepairEvidence {
	r := CurrentConflictRepair(id, child, node)
	if r.State == "" && child.Manifest != nil && child.Manifest.Resolution != nil {
		for _, resolved := range Get[map[string]ConflictRepair](node, "conflict_repairs") {
			if resolved.State == "resolved" && resolved.Commit == *child.Manifest.Resolution {
				r = resolved
				break
			}
		}
	}
	if r.State == "" {
		return nil
	}
	return &ports.ConflictRepairEvidence{State: r.State, Reason: r.Reason, Commit: r.Commit, Checks: r.Checks}
}
