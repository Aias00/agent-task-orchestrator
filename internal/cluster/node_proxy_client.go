package cluster

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type NodeProxyClientConfig struct {
	Cluster       ports.ClusterID
	Node          ports.NodeID
	ControllerURL string
	Token         string
	AllowHTTP     bool
	CAFile        string
}

// NodeProxyClient uses only the authenticated node authority endpoint.
type NodeProxyClient struct {
	binding ports.NodeBinding
	url     string
	token   string
	http    *http.Client
}

var _ NodeAuthorityBackend = (*NodeProxyClient)(nil)

// A finish response follows transaction cleanup. The PostgreSQL store gives
// rollback up to five seconds even after the fence context has expired.
const nodeAuthorityRequestTimeout = maxFenceTimeout + 6*time.Second

func NewNodeProxyClient(config NodeProxyClientConfig) (*NodeProxyClient, error) {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	u, err := url.Parse(config.ControllerURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" ||
		strings.Contains(config.ControllerURL, "#") || u.RawPath != "" || u.Path != "" && u.Path != "/" ||
		!contract.ValidAlias(string(config.Cluster)) || !contract.ValidAlias(string(config.Node)) || !validProxyToken(config.Token) {
		return nil, bad
	}
	if config.AllowHTTP && !net.ParseIP(u.Hostname()).IsLoopback() ||
		u.Scheme != "https" && !(config.AllowHTTP && u.Scheme == "http") {
		return nil, bad
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if config.CAFile != "" {
		if u.Scheme != "https" || !filepath.IsAbs(config.CAFile) {
			return nil, bad
		}
		pem, err := readProxyCAFile(config.CAFile, 1<<20)
		if err != nil {
			return nil, bad
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, bad
		}
		tlsConfig.RootCAs = pool
	}
	u.Path = NodeAuthorityPath
	return &NodeProxyClient{
		binding: ports.NodeBinding{Cluster: config.Cluster, Node: config.Node}, url: u.String(), token: config.Token,
		http: &http.Client{
			Transport:     &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true, IdleConnTimeout: 60 * time.Second},
			Timeout:       nodeAuthorityRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func readProxyCAFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, os.ErrInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, os.ErrInvalid
	}
	return raw, nil
}

func (c *NodeProxyClient) ClusterID() ports.ClusterID { return c.binding.Cluster }

func (c *NodeProxyClient) Close() error {
	c.http.CloseIdleConnections()
	return nil
}

func callNodeAuthority[T any](ctx context.Context, c *NodeProxyClient, binding ports.NodeBinding, op string, args any) (T, error) {
	var out T
	if binding.Cluster != c.binding.Cluster || binding.Node != c.binding.Node {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	params, err := json.Marshal(args)
	if err != nil {
		return out, contract.Error(ports.ErrInvalidJSON, nil)
	}
	raw, err := json.Marshal(nodeAuthorityRequest{nodeAuthorityVersion, binding, op, params})
	if err != nil {
		return out, contract.Error(ports.ErrInvalidJSON, nil)
	}
	if len(raw) > maxRPCBytes {
		return out, contract.Error(ports.ErrBodyTooLarge, nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(raw))
	if err != nil {
		return out, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(nodeCapabilitiesHeader, hostCheckV1)
	response, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return out, contract.Error(ports.ErrNodeTimeout, nil)
		}
		return out, contract.Error(ports.ErrClusterUnavailable, nil)
	}
	defer response.Body.Close()
	bad := contract.Error(ports.ErrNodeProtocolError, nil)
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || len(response.Header.Values("Content-Type")) != 1 || media != "application/json" {
		return out, bad
	}
	raw, err = io.ReadAll(io.LimitReader(response.Body, maxRPCBytes+1))
	if err != nil || len(raw) > maxRPCBytes {
		return out, bad
	}
	r, err := decodeNodeAuthorityObject[nodeAuthorityResponse](raw)
	if err != nil || r.OK == nil || *r.OK != (r.Error == nil) || len(r.Data) == 0 {
		return out, bad
	}
	if r.Protocol != nodeAuthorityVersion {
		return out, contract.Error(ports.ErrUnsupportedVersion, nil)
	}
	if r.Error != nil {
		api := contract.Error(r.Error.Code, proxyTaskErrorID(r.Error))
		if r.Error.Code != api.Code || response.StatusCode != contract.HTTPStatus(api) || !bytes.Equal(r.Data, []byte("null")) {
			return out, bad
		}
		// The baseline proxy rejects the unknown capability probe as
		// forbidden. Verify calls preserve the authority's actual decision.
		if (op == opProxyCapabilities || op == opHostCheckDispatch) && !hostCheckOptIn(response.Header) && api.Code == ports.ErrForbidden &&
			r.Error.TaskID == nil {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return out, api
	}
	if response.StatusCode != http.StatusOK || jsonv2.Unmarshal(r.Data, &out) != nil {
		return out, bad
	}
	if (op == opProxyCapabilities || op == opVerifyHostCheck || op == opHostCheckDispatch) && !hostCheckOptIn(response.Header) {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return out, nil
}

func (c *NodeProxyClient) BindNodeHeartbeat(ctx context.Context, o ports.NodeObservation, repos []ports.Repository, digest ports.SHA256) error {
	if subtle.ConstantTimeCompare([]byte(digest), []byte(contract.SHA256([]byte(c.token)))) != 1 {
		return contract.Error(ports.ErrForbidden, nil)
	}
	return c.sendHeartbeat(ctx, opBindHeartbeat, proxyHeartbeat{o, repos})
}

func (c *NodeProxyClient) RecordNodeHeartbeat(ctx context.Context, o ports.NodeObservation) error {
	return c.sendHeartbeat(ctx, opRecordHeartbeat, proxyHeartbeat{Observation: o})
}

func (c *NodeProxyClient) sendHeartbeat(ctx context.Context, op string, heartbeat proxyHeartbeat) error {
	observation := &heartbeat.Observation
	hasHostCheck := slices.ContainsFunc(observation.Board, func(sample ports.BoardObservation) bool { return sample.HostCheck != nil })
	if hasHostCheck {
		extended, err := c.supportsHostCheck(ctx, observation.Binding)
		if err != nil {
			return err
		}
		if !extended {
			observation.Board = baselineCheckBoard(observation.Board)
			hasHostCheck = false
		}
	}
	_, err := callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	if record.Is(err, ports.ErrInvalidJSON) && observation.Capabilities.HasWorkerDiagnostics() {
		observation.Capabilities = observation.Capabilities.WithoutWorkerDiagnostics()
		_, err = callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	}
	if record.Is(err, ports.ErrInvalidJSON) && len(observation.RepositoryStates) > 0 {
		observation.RepositoryStates = nil
		_, err = callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	}
	if record.Is(err, ports.ErrInvalidJSON) && slices.ContainsFunc(observation.Board, func(sample ports.BoardObservation) bool {
		return sample.Stall != nil
	}) {
		observation.Board = slices.Clone(observation.Board)
		for i := range observation.Board {
			observation.Board[i].Stall = nil
		}
		_, err = callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	}
	// The controller can roll back between negotiation and the heartbeat.
	if hasHostCheck && record.Is(err, ports.ErrInvalidJSON) {
		observation.Board = baselineCheckBoard(observation.Board)
		_, err = callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	}
	// Older controllers reject unknown fields while decoding the heartbeat,
	// before recording any observation. Drop fields in reverse release order
	// so a controller that supports worker starts can still receive them.
	if record.Is(err, ports.ErrInvalidJSON) && slices.ContainsFunc(observation.Board, func(sample ports.BoardObservation) bool {
		return sample.DiffUnavailableAt != nil
	}) {
		observation.Board = slices.Clone(observation.Board)
		for i := range observation.Board {
			observation.Board[i].DiffUnavailableAt = nil
		}
		_, err = callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	}
	if record.Is(err, ports.ErrInvalidJSON) && slices.ContainsFunc(observation.Board, func(sample ports.BoardObservation) bool {
		return sample.WorkerStarts != nil
	}) {
		observation.Board = slices.Clone(observation.Board)
		for i := range observation.Board {
			observation.Board[i].WorkerStarts = nil
		}
		_, err = callNodeAuthority[struct{}](ctx, c, observation.Binding, op, heartbeat)
	}
	return err
}

func (c *NodeProxyClient) ClusterTask(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	return callNodeAuthority[ports.ClusterTask](ctx, c, c.binding, opClusterTask, proxyTaskID{id})
}

func (c *NodeProxyClient) ClusterInputs(ctx context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	return callNodeAuthority[[]ports.InputRecord](ctx, c, c.binding, opClusterInputs, proxyTaskID{id})
}

func (c *NodeProxyClient) PendingCommand(ctx context.Context, id ports.TaskID) (*ports.CommandRecord, error) {
	return callNodeAuthority[*ports.CommandRecord](ctx, c, c.binding, opPendingCommand, proxyTaskID{id})
}

func (c *NodeProxyClient) CommandHistory(ctx context.Context, id ports.TaskID, p ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	return callNodeAuthority[ports.Page[ports.CommandRecord]](ctx, c, c.binding, opCommandHistory, proxyHistory{id, p})
}

func (c *NodeProxyClient) FenceTask(ctx context.Context, l ports.TaskLease, node *ports.NodeBinding) (ports.ClusterTask, error) {
	if node == nil {
		return ports.ClusterTask{}, proxyForbidden()
	}
	return callNodeAuthority[ports.ClusterTask](ctx, c, *node, opFenceTask, l)
}

func (c *NodeProxyClient) SettleCommand(ctx context.Context, s ports.ClusterSettlement) error {
	if s.Snapshot != nil {
		extended, err := c.supportsHostCheck(ctx, c.binding)
		if err != nil {
			return err
		}
		if !extended {
			s.Snapshot = baselineCheckStatusPtr(s.Snapshot)
		}
	}
	_, err := callNodeAuthority[struct{}](ctx, c, c.binding, opSettleCommand, s)
	return err
}

func (c *NodeProxyClient) BeginInputPublication(ctx context.Context, l ports.TaskLease, run ports.RunBinding, input ports.InputSnapshot) error {
	if run.Task.Node == nil {
		return proxyForbidden()
	}
	_, err := callNodeAuthority[struct{}](ctx, c, *run.Task.Node, opBeginPublication, proxyPublication{l, run, input})
	return err
}

func (c *NodeProxyClient) Parent(ctx context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	p, err := callNodeAuthority[proxyParentSnapshot](ctx, c, c.binding, opParentSnapshot, proxyTaskID{id})
	p.ParentSnapshot.Graph = p.Graph
	return p.ParentSnapshot, err
}

func (c *NodeProxyClient) FenceParent(ctx context.Context, f ports.ParentFence, node ports.NodeBinding) (ports.ParentSnapshot, error) {
	p, err := callNodeAuthority[proxyParentSnapshot](ctx, c, node, opFenceParent, f)
	p.ParentSnapshot.Graph = p.Graph
	return p.ParentSnapshot, err
}

func (c *NodeProxyClient) ParentCommandHistory(ctx context.Context, id ports.TaskID, p ports.InputPage) (ports.Page[ports.ParentCommand], error) {
	return callNodeAuthority[ports.Page[ports.ParentCommand]](ctx, c, c.binding, opParentHistory, proxyHistory{id, p})
}

func runProxyFence[T any](ctx context.Context, c *NodeProxyClient, binding ports.NodeBinding, op string, args any,
	fn func(context.Context, T) (ports.GitPublication, error)) (pub ports.GitPublication, err error) {
	started := time.Now()
	session, err := callNodeAuthority[proxyFenceStart](ctx, c, binding, op, args)
	if err != nil {
		return pub, err
	}
	key, keyErr := hex.DecodeString(session.Session)
	if keyErr != nil || len(key) != 32 {
		return pub, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	commit := false
	defer func() {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeAuthorityRequestTimeout)
		defer cancel()
		q := proxyFenceFinish{Session: session.Session, Commit: &commit}
		if !commit {
			q.ErrorCode = proxyErrorCode(err)
		} else if op == opPublicationFence {
			q.Publication = &pub
		}
		result, finishErr := callNodeAuthority[*ports.GitPublication](finish, c, binding, opFinishFence, q)
		if commit {
			if finishErr == nil {
				if (result != nil) != (op == opPublicationFence) {
					finishErr = contract.Error(ports.ErrNodeProtocolError, nil)
				} else if result != nil {
					pub = *result
				}
			}
			err = finishErr
		} else if err != nil && finishErr != nil && errorCode(finishErr) != q.ErrorCode &&
			!(q.ErrorCode == ports.ErrNodeTimeout && errorCode(finishErr) == ports.ErrForbidden) {
			err = errors.Join(err, finishErr)
		}
	}()
	timeout := time.Duration(session.Timeout)
	var snapshot T
	if timeout <= 0 || timeout > maxFenceTimeout || len(session.Data) == 0 || bytes.Equal(session.Data, []byte("null")) ||
		jsonv2.Unmarshal(session.Data, &snapshot) != nil {
		return pub, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	// The server starts its timer after the request was sent. Using the local
	// start time gives a conservative deadline without assuming synced clocks.
	fenced, cancel := context.WithDeadline(ctx, started.Add(timeout))
	defer cancel()
	if err = fenced.Err(); err != nil {
		return pub, err
	}
	pub, err = fn(fenced, snapshot)
	if err == nil {
		err = fenced.Err()
	}
	commit = err == nil
	return pub, err
}

func (c *NodeProxyClient) WithTaskCommandFence(ctx context.Context, q ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	if fn == nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	_, err := runProxyFence(ctx, c, q.Node, opTaskCommandFence, q, func(ctx context.Context, s proxyTaskCommandSnapshot) (ports.GitPublication, error) {
		return ports.GitPublication{}, fn(ctx, s.Task, s.Command)
	})
	return err
}

func (c *NodeProxyClient) WithTaskCommandInputs(ctx context.Context, q ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	if fn == nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	_, err := runProxyFence(ctx, c, q.Node, opTaskCommandInputs, q, func(ctx context.Context, s proxyTaskCommandSnapshot) (ports.GitPublication, error) {
		return ports.GitPublication{}, fn(ctx, s.Task, s.Command, s.Inputs)
	})
	return err
}

func (c *NodeProxyClient) WithStandaloneInputs(ctx context.Context, l ports.TaskLease, node ports.NodeBinding, fn func(context.Context, ports.ClusterTask, []ports.InputRecord) error) error {
	if fn == nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	_, err := runProxyFence(ctx, c, node, opStandaloneInputs, l, func(ctx context.Context, s proxyStandaloneSnapshot) (ports.GitPublication, error) {
		return ports.GitPublication{}, fn(ctx, s.Task, s.Inputs)
	})
	return err
}

func (c *NodeProxyClient) WithParentFence(ctx context.Context, f ports.ParentFence, node ports.NodeBinding, allowStop bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	if fn == nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	_, err := runProxyFence(ctx, c, node, opParentFence, proxyParentFence{f, allowStop}, func(ctx context.Context, p proxyParentSnapshot) (ports.GitPublication, error) {
		p.ParentSnapshot.Graph = p.Graph
		return ports.GitPublication{}, fn(ctx, p.ParentSnapshot)
	})
	return err
}

func (c *NodeProxyClient) WithInputPublication(ctx context.Context, l ports.TaskLease, run ports.RunBinding, fn func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error) {
	if fn == nil {
		return ports.GitPublication{}, contract.Error(ports.ErrUsage, nil)
	}
	if run.Task.Node == nil {
		return ports.GitPublication{}, proxyForbidden()
	}
	return runProxyFence(ctx, c, *run.Task.Node, opPublicationFence, proxyPublicationFence{l, run}, func(ctx context.Context, authoritative ports.RunBinding) (ports.GitPublication, error) {
		if authoritative.Task.ID != l.TaskID || authoritative.RunID != run.RunID || authoritative.Task.Node == nil ||
			*authoritative.Task.Node != *run.Task.Node || authoritative.Task.LocalTaskID == nil || *authoritative.Task.LocalTaskID == "" {
			return ports.GitPublication{}, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		return fn(record.WithClusterFence(ctx, l, authoritative))
	})
}

func proxyForbidden() error { return contract.Error(ports.ErrForbidden, nil) }

func (*NodeProxyClient) FindClusterRequest(context.Context, ports.RequestIntent) (*ports.AdmissionReceipt, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) AdmitCommand(context.Context, ports.ClusterAdmission) (ports.AdmissionReceipt, error) {
	return ports.AdmissionReceipt{}, proxyForbidden()
}
func (*NodeProxyClient) ClusterTasks(context.Context, ports.ListRequest) ([]ports.ClusterTask, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) ClaimTask(context.Context, ports.OwnerID, time.Duration) (*ports.TaskLease, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) RenewTask(context.Context, ports.TaskLease, time.Duration) (ports.TaskLease, error) {
	return ports.TaskLease{}, proxyForbidden()
}
func (*NodeProxyClient) ReleaseLease(context.Context, ports.TaskLease) error { return proxyForbidden() }
func (*NodeProxyClient) AppendClusterInput(context.Context, ports.TaskBinding, ports.RequestIntent, ports.InputAddRequest) (ports.InputRecord, error) {
	return ports.InputRecord{}, proxyForbidden()
}
func (*NodeProxyClient) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) CommitClusterDrain(context.Context, ports.RequestIntent, ports.DrainMode) (ports.RuntimeReport, error) {
	return ports.RuntimeReport{}, proxyForbidden()
}
func (*NodeProxyClient) RuntimeInventory(context.Context) (ports.RuntimeReport, error) {
	return ports.RuntimeReport{}, proxyForbidden()
}
func (*NodeProxyClient) FindParentRequest(context.Context, ports.RequestIntent) (*ports.ParentSnapshot, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) CreateParent(context.Context, ports.ParentAdmission) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{}, proxyForbidden()
}
func (*NodeProxyClient) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) ActiveParents(context.Context, *ports.TaskID, int) ([]ports.TaskID, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) SaveTransition(context.Context, ports.ParentTransition) error {
	return proxyForbidden()
}
func (*NodeProxyClient) RequestParentStop(context.Context, ports.TaskID, ports.Epoch) error {
	return proxyForbidden()
}
func (*NodeProxyClient) AppendParentInput(context.Context, ports.TaskBinding, ports.RequestIntent, ports.InputAddRequest) (ports.InputRecord, error) {
	return ports.InputRecord{}, proxyForbidden()
}
func (*NodeProxyClient) ReadParentInputs(context.Context, ports.TaskBinding) ([]ports.InputRecord, error) {
	return nil, proxyForbidden()
}
func (*NodeProxyClient) ReadReceipts(context.Context, ports.PrincipalID, ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	return ports.ReceiptsView{}, proxyForbidden()
}
func (*NodeProxyClient) AcknowledgeReceipt(context.Context, ports.PrincipalID, ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return ports.ConsumerPosition{}, proxyForbidden()
}

func (c *NodeProxyClient) supportsHostCheck(ctx context.Context, b ports.NodeBinding) (bool, error) {
	_, err := callNodeAuthority[struct{}](ctx, c, b, opProxyCapabilities, struct{}{})
	if record.Is(err, ports.ErrUnsupportedCapability) {
		return false, nil
	}
	return err == nil, err
}

func (c *NodeProxyClient) verifyHostCheck(ctx context.Context, b ports.NodeBinding, q checkSiteRequest) error {
	raw, err := json.Marshal(q.Manifest)
	if err != nil {
		return err
	}
	decision, err := callNodeAuthority[proxyCheckSiteDecision](ctx, c, b, opVerifyHostCheck, proxyCheckSite{q.Fence, q.Key, raw, q.Repo})
	if err != nil {
		return err
	}
	// Older proxies advertise host-check-v1 and return null without checking
	// the manifest's input revision. A key-only lookup needs no revision proof.
	if q.Manifest != nil && (decision.VerifiedInputRevision == nil || *decision.VerifiedInputRevision != q.Manifest.Plan.InputRevision) {
		return contract.Error(ports.ErrUnsupportedCapability, &q.Key.Task)
	}
	return nil
}

func (c *NodeProxyClient) withHostCheckDispatch(ctx context.Context, b ports.NodeBinding, q checkSiteRequest, release func(context.Context) error) error {
	raw, err := json.Marshal(q.Manifest)
	if err != nil {
		return err
	}
	_, err = runProxyFence(ctx, c, b, opHostCheckDispatch, proxyCheckSite{q.Fence, q.Key, raw, q.Repo},
		func(ctx context.Context, _ struct{}) (ports.GitPublication, error) {
			return ports.GitPublication{}, release(ctx)
		})
	return err
}
