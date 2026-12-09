package ports

import (
	"context"
	"time"
)

const WorkerPromptLimitBytes = 128 * 1024

// DispatchAssemblyView contains only metadata from a worker dispatch event.
type DispatchAssemblyView struct {
	EventID          EventID
	RunID            RunID
	Attempt          Attempt
	CreatedAt        time.Time
	PromptSHA256     *SHA256
	InputRevision    *Revision
	InputSHA256      *SHA256
	PromptLimitBytes int
	Assembly         *ContextAssembly
}

type DispatchAssemblyReader interface {
	// A nil attempt selects all recorded attempts for this run in event order.
	DispatchAssembly(context.Context, TaskID, RunID, *Attempt) ([]DispatchAssemblyView, error)
}
