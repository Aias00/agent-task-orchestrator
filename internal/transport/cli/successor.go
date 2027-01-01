package cli

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const successorUsage = "ato successor preview|create|lookup REQUEST.json\nato cluster successor --config FILE preview|create|lookup REQUEST.json"

type successorService interface {
	Successor(context.Context, ports.Caller, string, task.SuccessorRequest) (any, error)
}

func readSuccessorRequest(path string) (task.SuccessorRequest, error) {
	var req task.SuccessorRequest
	raw, err := readRegularFileLimited(path, contract.MaxJSONBytes)
	if err != nil {
		return req, contract.Error(ports.ErrInvalidJSON, nil)
	}
	obj, err := contract.ParseObject(raw, ports.ErrInvalidJSON)
	if err != nil {
		return req, err
	}
	for _, v := range obj {
		if v == nil {
			return req, contract.Error(ports.ErrUsage, nil)
		}
	}
	canonical, err := contract.Encode(obj)
	if err != nil {
		return req, err
	}
	if err = json.Unmarshal(canonical, &req, json.RejectUnknownMembers(true)); err != nil {
		return req, contract.Error(ports.ErrUsage, nil)
	}
	return req, nil
}

func invokeSuccessor(ctx context.Context, opts Options, svc successorService, c ports.Caller, action string, r task.SuccessorRequest) int {
	result, err := svc.Successor(ctx, c, action, r)
	return emitValue(opts, result, err)
}

func runSuccessor(ctx context.Context, opts Options, args []string) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(opts.Out, successorUsage)
		return 0
	}
	if len(args) != 2 || opts.Host == nil || opts.Host.Queries == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	req, err := readSuccessorRequest(args[1])
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	return invokeSuccessor(ctx, opts, opts.Host.Queries, auth.LocalCaller(), args[0], req)
}
