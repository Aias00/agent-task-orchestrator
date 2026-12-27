package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
)

// ExecutionBoard reads the authorized persisted view through the active authority.
type ExecutionBoard struct {
	Reader ports.ExecutionBoardReader
}

var _ ports.ExecutionBoardService = ExecutionBoard{}

func (b ExecutionBoard) Page(ctx context.Context, caller ports.Caller, query ports.ExecutionBoardQuery) (ports.ExecutionBoardPage, error) {
	if b.Reader == nil {
		return ports.ExecutionBoardPage{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	snapshot, err := b.Reader.ReadExecutionBoard(ctx, caller, query)
	if err != nil {
		return ports.ExecutionBoardPage{}, err
	}
	return execution.ProjectExecutionBoard(snapshot), nil
}

// Group reads the execution phases for one root across its member pages.
func (b ExecutionBoard) Group(ctx context.Context, caller ports.Caller, root ports.TaskID) (ports.ExecutionBoardGroup, error) {
	q := ports.ExecutionBoardQuery{RootTaskID: &root, MemberLimit: ports.ExecutionBoardMaxLimit}
	var group ports.ExecutionBoardGroup
	for {
		page, err := b.Page(ctx, caller, q)
		if err != nil {
			return group, err
		}
		if len(page.Groups) != 1 || page.Groups[0].Root.TaskID != root {
			return group, contract.Error(ports.ErrNotFound, nil)
		}
		current := page.Groups[0]
		if q.MemberCursor == "" {
			group = current
		} else {
			group.Members = append(group.Members, current.Members...)
		}
		if current.NextMemberCursor == nil {
			group.NextMemberCursor = nil
			return group, nil
		}
		if len(current.Members) == 0 || *current.NextMemberCursor == q.MemberCursor {
			return group, contract.Error(ports.ErrStaleRequest, nil)
		}
		q.MemberCursor = *current.NextMemberCursor
	}
}
