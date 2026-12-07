package cluster

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const NodeAuthorityPath = "/controller/v1/node-authority"

const (
	nodeAuthorityVersion = 1
	defaultFenceTimeout  = 10 * time.Second
	maxFenceTimeout      = 15 * time.Second
	defaultFenceLimit    = 64

	opProxyCapabilities = "node_authority_capabilities"
	opVerifyHostCheck   = "verify_host_check_site"
	opHostCheckDispatch = "begin_host_check_dispatch_fence"
	opBindHeartbeat     = "bind_node_heartbeat"
	opRecordHeartbeat   = "record_node_heartbeat"
	opClusterTask       = "cluster_task"
	opClusterInputs     = "cluster_inputs"
	opPendingCommand    = "pending_command"
	opCommandHistory    = "command_history"
	opFenceTask         = "fence_task"
	opSettleCommand     = "settle_command"
	opBeginPublication  = "begin_input_publication"
	opParentSnapshot    = "parent_snapshot"
	opFenceParent       = "fence_parent"
	opParentHistory     = "parent_command_history"
	opTaskCommandFence  = "begin_task_command_fence"
	opTaskCommandInputs = "begin_task_command_inputs_fence"
	opStandaloneInputs  = "begin_standalone_inputs_fence"
	opParentFence       = "begin_parent_fence"
	opPublicationFence  = "begin_input_publication_fence"
	opFinishFence       = "finish_fence"
)

// NodeAuthorityBackend is the authority and connection lifetime used by an
// execution node. The proxy handler exposes only its node-scoped operations.
type NodeAuthorityBackend interface {
	NodeAuthority
	ParentNodeAuthority
	HeartbeatAuthority
	ports.ClusterGitFence
	ClusterID() ports.ClusterID
	Close() error
}

type nodeAuthorityRequest struct {
	Protocol  int               `json:"protocol"`
	Binding   ports.NodeBinding `json:"node_binding"`
	Operation string            `json:"operation"`
	Arguments json.RawMessage   `json:"arguments"`
}

type nodeAuthorityResponse struct {
	Protocol int             `json:"protocol"`
	OK       *bool           `json:"ok"`
	Data     json.RawMessage `json:"data"`
	Error    *ports.APIError `json:"error"`
}

// The manifest uses the node RPC's v1 JSON representation of the
// lease duration. Decode it with the same strict typed parser as the RPC.
type proxyCheckSite struct {
	Fence    hostCheckFence
	Key      hostCheckKey
	Manifest json.RawMessage
	Repo     ports.Repository
}

type proxyCheckSiteDecision struct {
	VerifiedInputRevision *ports.Revision `json:"verified_input_revision,omitempty"`
}

func decodeProxyCheckSite(raw json.RawMessage) (checkSiteRequest, error) {
	args, err := decodeNodeAuthorityObject[proxyCheckSite](raw)
	if err != nil {
		return checkSiteRequest{}, err
	}
	q := checkSiteRequest{Fence: args.Fence, Key: args.Key, Repo: args.Repo}
	if len(args.Manifest) > 0 && string(args.Manifest) != "null" {
		manifest, err := rpcArgs[checkTransferManifest](args.Manifest)
		if err != nil {
			return checkSiteRequest{}, contract.Error(ports.ErrInvalidJSON, nil)
		}
		q.Manifest = &manifest
	}
	return q, nil
}

type proxyHeartbeat struct {
	Observation  ports.NodeObservation `json:"observation"`
	Repositories []ports.Repository    `json:"repositories"`
}

type proxyTaskID struct {
	TaskID ports.TaskID `json:"task_id"`
}

type proxyHistory struct {
	TaskID ports.TaskID    `json:"task_id"`
	Page   ports.InputPage `json:"page"`
}

type proxyPublication struct {
	Lease ports.TaskLease     `json:"lease"`
	Run   ports.RunBinding    `json:"run"`
	Input ports.InputSnapshot `json:"input"`
}

type proxyPublicationFence struct {
	Lease ports.TaskLease  `json:"lease"`
	Run   ports.RunBinding `json:"run"`
}

type proxyParentFence struct {
	Fence     ports.ParentFence `json:"fence"`
	AllowStop bool              `json:"allow_stop"`
}

type proxyParentSnapshot struct {
	ports.ParentSnapshot
	Graph []ports.GraphRevision `json:"graph"`
}

type proxyFenceStart struct {
	Session string          `json:"fence_session_id"`
	Timeout int64           `json:"timeout_ns"`
	Data    json.RawMessage `json:"snapshot"`
}

type proxyTaskCommandSnapshot struct {
	Task    ports.ClusterTask   `json:"task"`
	Command ports.CommandRecord `json:"command"`
	Inputs  []ports.InputRecord `json:"inputs"`
}

type proxyStandaloneSnapshot struct {
	Task   ports.ClusterTask   `json:"task"`
	Inputs []ports.InputRecord `json:"inputs"`
}

type proxyFenceFinish struct {
	Session     string                `json:"fence_session_id"`
	Commit      *bool                 `json:"commit"`
	ErrorCode   ports.ErrorCode       `json:"error_code,omitempty"`
	Publication *ports.GitPublication `json:"publication,omitempty"`
}

func decodeNodeAuthorityObject[T any](raw []byte) (T, error) {
	var out T
	if _, err := (contract.Codec{}).StrictObject(raw, ports.ErrInvalidJSON); err != nil {
		return out, err
	}
	if err := jsonv2.Unmarshal(raw, &out, jsonv2.RejectUnknownMembers(true)); err != nil {
		return out, contract.Error(ports.ErrInvalidJSON, nil)
	}
	return out, nil
}

func proxyErrorCode(err error) ports.ErrorCode {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ports.ErrNodeTimeout
	}
	return contract.Error(errorCode(err), nil).Code
}

func proxyTaskErrorID(api *ports.APIError) *ports.TaskID {
	if api != nil && api.TaskID != nil && contract.ValidID(string(*api.TaskID), "task") {
		return api.TaskID
	}
	return nil
}

func baselineNodeAuthorityData(out any) any {
	switch v := out.(type) {
	case ports.ClusterTask:
		return baselineClusterTask(v)
	case proxyParentSnapshot:
		v.ParentSnapshot = baselineCheckParent(v.ParentSnapshot)
		return v
	case proxyTaskCommandSnapshot:
		v.Task = baselineClusterTask(v.Task)
		return v
	case proxyStandaloneSnapshot:
		v.Task = baselineClusterTask(v.Task)
		return v
	}
	return out
}

func baselineClusterTask(v ports.ClusterTask) ports.ClusterTask {
	v.Spec = baselineCheckSpec(v.Spec)
	v.Snapshot = baselineCheckStatusPtr(v.Snapshot)
	return v
}
