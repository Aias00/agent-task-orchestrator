// Package presentation assembles authorized read models for CLI/REST/MCP/node surfaces.
// UP-01 unified phase/reason/actions, UP-07A verification sources, and UP-08 capability
// witnesses share one projection path; transport must not duplicate field logic.
package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

const schemaVersion = 1

// Projector holds presentation policy shared by every surface entry point.
type Projector struct {
	// Source labels default response provenance when upstream leaves it empty.
	DefaultSource string
	// ShadowVerificationPlan emits UP-07A shadow rows alongside executed checks.
	ShadowVerificationPlan bool
}

// New returns a projector with v2.4.0-compatible defaults.
func New() *Projector {
	return &Projector{DefaultSource: "local_task", ShadowVerificationPlan: true}
}

// ProgressMeta carries snapshot-bound facts not duplicated in Explanation.
type ProgressMeta struct {
	SnapshotRef           string
	WorkChange            string
	ActivitySource        string
	ObservedAt            *time.Time
	BlockedBy             []string
	LegacyAdvisory        bool
	AcceptanceMilestones  []map[string]any
	AuthenticationWitness string
}
