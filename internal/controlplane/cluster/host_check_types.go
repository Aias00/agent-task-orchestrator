package cluster

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

type hostCheckFence struct {
	Task   *ports.TaskLease
	Member *ports.ParentFence
}

type hostCheckKey struct {
	Source ports.NodeBinding
	Site   ports.NodeBinding
	Task   ports.TaskID
	Run    ports.RunID
	Open   ports.EventID
	Lease  ports.EventID
	Plan   ports.SHA256
}

type checkCandidateBytes struct {
	Visible []byte
	Staged  []byte
	Pack    []byte
	Modes   map[string]uint32
}

type checkTransferManifest struct {
	Key    hostCheckKey
	Repo   ports.RepoAlias
	Open   ports.EventRef
	Plan   ports.HostCheckPlan
	Lease  ports.HostCheckLease
	Commit bool
	Push   bool `json:",omitempty"`
	Links  []string
}

type checkTransfer struct {
	checkTransferManifest
	Hash  ports.SHA256
	Bytes checkCandidateBytes
}

type hostCheckRequest struct {
	Operation string
	Fence     *hostCheckFence
	Repo      ports.RepoAlias
	Base      ports.GitOID
	Key       hostCheckKey
	Site      ports.NodeBinding
	Probe     *ports.HostCheckProbe
	Transfer  *checkTransfer
	Manifest  *checkTransferManifest `json:",omitempty"`
	Recovery  ports.ErrorCode        `json:",omitempty"`
	Upload    *checkUpload
	Report    *ports.HostCheckReport
}

type hostCheckResponse struct {
	State    ports.HostCheckHandoffState
	Base     ports.GitOID
	Key      hostCheckKey
	Probe    *ports.HostCheckProbe
	Transfer *checkTransfer
	Report   *ports.HostCheckReport
	Input    *ports.HostCheckInputDraft
	Recovery ports.ErrorCode `json:",omitempty"`
	Expires  *time.Time      `json:",omitempty"`
}

type hostCheckRPC interface {
	HostCheck(context.Context, ports.NodeBinding, hostCheckRequest) (hostCheckResponse, error)
}

type hostCheckStore interface {
	ports.TaskRows
	ports.HostCheckHandoffTx
	ports.HostCheckPlacementTx
}

// NodeHostChecks keeps the running process at its execution node. The
// controller renews its permission to run by polling through the source fence.
type NodeHostChecks struct {
	ActionPolicy contract.ActionPolicy
	Store        hostCheckStore
	Git          *gitops.Repository
	Checks       verification.Checks
	Root         string
	Probe        func(context.Context, string) error
	Locks        ports.HostLocks
	Inspector    ports.ProcessInspector
	Lifetime     context.Context
	Continue     func(context.Context, ports.HostCheckHandoffRef, ports.HostCheckActor, ports.HostCheckActor, func(context.Context, ports.HostCheckObjectRef) ([]byte, error)) (ports.ControlReceipt, error)

	mu    sync.Mutex
	jobs  map[hostCheckKey]*hostCheckJob
	gates map[hostCheckKey]chan struct{}

	afterReservationCreated func(hostCheckKey)
}

type hostCheckJob struct {
	hash   ports.SHA256
	expiry time.Time

	mu     sync.Mutex
	pulse  time.Time
	report *ports.HostCheckReport
	err    error
}

func (j *hostCheckJob) finished() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.report != nil || j.err != nil
}

func (j *hostCheckJob) heartbeatRemaining() time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()
	return time.Until(j.pulse.Add(checkHeartbeat))
}

func checkIdentity(node ports.NodeBinding) ports.HostCheckIdentity {
	return ports.HostCheckIdentity{Principal: "ato-check", Role: ports.ProcessCheck, Node: node}
}

func checkActor(node ports.NodeBinding) ports.HostCheckActor {
	return ports.HostCheckActor{Identity: checkIdentity(node), Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck}}
}

func checkAuthority(node ports.NodeBinding) ports.HostCheckActor {
	return ports.HostCheckActor{
		Identity:     ports.HostCheckIdentity{Principal: "ato-executor", Role: ports.ProcessExecutor, Node: node},
		Capabilities: []ports.CapabilityName{ports.CapabilityImportHostCheck, ports.CapabilityResumeHostCheck},
	}
}

func isDestinationCheck(operation string) bool {
	switch operation {
	case "upload", "start", "start-upload", "poll":
		return true
	}
	return false
}
func (t checkTransfer) digest() (ports.SHA256, error) {
	t.Hash = ""
	doc, err := json.Marshal(t)
	return contract.SHA256(doc), err
}

func (t checkTransfer) validate(node ports.NodeBinding) error {
	hash, err := t.digest()
	if err != nil {
		return err
	}
	if hash != t.Hash || len(t.Bytes.Visible)+len(t.Bytes.Staged)+len(t.Bytes.Pack) > 4<<20 {
		return contract.Error(ports.ErrInvalidEvidence, &t.Key.Task)
	}
	return t.checkTransferManifest.validate(node)
}

func (t checkTransferManifest) validate(node ports.NodeBinding) error {
	plan, err := record.JSON(t.Plan)
	if err != nil {
		return err
	}
	k, p, l := t.Key, t.Plan, t.Lease
	if k.Site != node || k.Source.Cluster != node.Cluster || k.Source.Instance == "" ||
		k.Plan != record.Digest([]byte(plan)) || t.Open.TaskID != k.Task || !record.Equal(t.Open.RunID, &k.Run) ||
		t.Open.ID != k.Open || !record.Equal(p.Dispatch.RunID, &k.Run) || p.Dispatch.TaskID != k.Task ||
		p.Offer.Executor.Node != k.Source || p.Execute.Executor != checkIdentity(node) ||
		l.Executor != checkIdentity(node) || l.Claim.PlanSHA != k.Plan || l.Event.ID != k.Lease ||
		l.Event.TaskID != k.Task || !record.Equal(l.Event.RunID, &k.Run) ||
		t.Open.SourceInstance != p.Dispatch.SourceInstance || l.Event.SourceInstance != t.Open.SourceInstance ||
		k.Open <= 0 || k.Lease <= k.Open || !contract.ValidID(string(k.Task), "task") ||
		!contract.ValidID(string(k.Run), "run") || !task.ValidHostCandidate(p.Candidate) ||
		p.Candidate.Head == "" || p.Candidate.SourceSHA == "" || l.ExpiresAt.Sub(l.ClaimedAt) != time.Hour {
		return contract.Error(ports.ErrInvalidEvidence, &k.Task)
	}
	return verification.ValidateLoopbackWitness(l.Executor, l.Claim.Probe)
}

// Serialize publication and poll authorization for a single lease. The
// watchdog never waits for this gate or the authority behind it.
// The proxy executes this verification on its authority and returns only a
// decision. Ordinary task and parent reads remain scoped to the source node.
type hostCheckSiteAuthority interface {
	VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error)
}

type hostCheckParentAuthority interface {
	FenceHostCheckParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error)
}

type checkSiteRequest struct {
	Fence    hostCheckFence
	Key      hostCheckKey
	Manifest *checkTransferManifest
	Repo     ports.Repository
}

type hostCheckDispatchAuthority interface {
	WithHostCheckDispatch(context.Context, *ports.TaskLease, *ports.ParentFence, ports.NodeBinding, ports.NodeBinding,
		func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error
}

type standaloneCheckRun struct {
	Run          ports.RunID
	Generation   *ports.Generation
	ControlEpoch *ports.Epoch
}

const hostCheckRunField = "host_check_run_binding"

type hostCheckClaim struct {
	Run     ports.RunID
	KeySHA  ports.SHA256
	Expires time.Time
	Version int64
}

func (k hostCheckKey) claimDigest() ports.SHA256 {
	// All fields are scalar IDs or node bindings, so marshaling cannot fail.
	raw, _ := json.Marshal(k)
	return contract.SHA256(raw)
}
