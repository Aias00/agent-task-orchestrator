package runtime

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"reflect"
	"sync"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"golang.org/x/sys/unix"
)

// BudgetRequest carries no access tokens or connection settings. Only these
// execution operations are available to an authenticated node and executor.
type BudgetRequest struct {
	Operation string
	Location  ports.ExecutionLocation
	Event     *ports.BudgetEvent
	Run       ports.BudgetRun
	Issue     ports.VerificationIssueKey
	Permit    ports.SHA256
	Stage     ports.BudgetStage
	Member    string
	Config    ports.SHA256
}
type BudgetResponse struct {
	Delivery task.ClusterDelivery
	Snapshot ports.BudgetSnapshot
	Decision ports.BudgetDecision
	Issue    ports.VerificationLedgerIssue
	Issued   bool
	Code     ports.ErrorCode
}

type BudgetClient func(context.Context, BudgetRequest) (BudgetResponse, error)
type ExecutionGrantChecker interface {
	CheckExecutionGrant(context.Context, ports.BudgetRun, ports.BudgetStage, string, ports.SHA256) (task.ClusterDelivery, error)
}

func (c BudgetClient) ReadBudget(ctx context.Context, loc ports.ExecutionLocation) (ports.BudgetSnapshot, error) {
	out, err := c(ctx, BudgetRequest{Operation: "read", Location: loc})
	return out.Snapshot, err
}

func (c BudgetClient) IssuedBudgetPermit(ctx context.Context, r ports.BudgetRun, p ports.SHA256) (bool, error) {
	out, err := c(ctx, BudgetRequest{Operation: "permit", Run: r, Location: r.Head.Location, Permit: p})
	return out.Issued, err
}

func (c BudgetClient) BudgetIssueUsage(ctx context.Context, loc ports.ExecutionLocation, k ports.VerificationIssueKey) (ports.VerificationLedgerIssue, error) {
	out, err := c(ctx, BudgetRequest{Operation: "usage", Location: loc, Issue: k})
	return out.Issue, err
}

func (c BudgetClient) ApplyBudgetEvent(ctx context.Context, e ports.BudgetEvent) (ports.BudgetDecision, error) {
	out, err := c(ctx, BudgetRequest{Operation: "apply", Run: e.Run, Location: e.Run.Head.Location, Event: &e})
	return out.Decision, err
}

func (c BudgetClient) SeedBudget(context.Context, ports.BudgetHistory) (ports.BudgetSnapshot, error) {
	return ports.BudgetSnapshot{}, invalid(ports.ErrForbidden)
}

func (c BudgetClient) CheckExecutionGrant(ctx context.Context, r ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) (task.ClusterDelivery, error) {
	out, err := c(ctx, BudgetRequest{Operation: "grant", Run: r, Location: r.Head.Location, Stage: stage, Member: member, Config: config})
	return out.Delivery, err
}

func (q BudgetRequest) Valid() bool {
	if !task.ValidExecutionLocation(q.Location) || q.Location.Site.Authority != ports.ClusterAuthority {
		return false
	}
	if q.Operation == "read" || q.Operation == "usage" {
		return q.Event == nil && q.Run == (ports.BudgetRun{})
	}
	if !task.BudgetRunValid(q.Run) || q.Run.Head.Location != q.Location {
		return false
	}
	switch q.Operation {
	case "apply":
		return q.Event != nil && q.Event.Run == q.Run && task.BudgetEventValid(*q.Event) && q.Event.Step != ports.BudgetAdvance && q.Event.Next == nil
	case "grant":
		return q.Event == nil && (q.Stage == ports.BudgetWorker && q.Member == "" || q.Stage == ports.BudgetReviewCall) && contract.ValidSHA(q.Config)
	case "permit":
		return q.Event == nil && contract.ValidSHA(q.Permit)
	}
	return false
}

func RouteBudget(ctx context.Context, ledger ports.BudgetAuthority, grants ExecutionGrantChecker, q BudgetRequest) (out BudgetResponse, err error) {
	if ledger == nil || !q.Valid() {
		return out, invalid(ports.ErrForbidden)
	}
	switch q.Operation {
	case "read":
		out.Snapshot, err = ledger.ReadBudget(ctx, q.Location)
	case "permit":
		out.Issued, err = ledger.IssuedBudgetPermit(ctx, q.Run, q.Permit)
	case "usage":
		out.Issue, err = ledger.BudgetIssueUsage(ctx, q.Location, q.Issue)
	case "apply":
		out.Decision, err = ledger.ApplyBudgetEvent(ctx, *q.Event)
	case "grant":
		if grants == nil {
			return out, invalid(ports.ErrForbidden)
		}
		out.Delivery, err = grants.CheckExecutionGrant(ctx, q.Run, q.Stage, q.Member, q.Config)
	}
	return
}

// File descriptor 4 is a one-run capability issued alongside the launch gate.
// The node retains the controller connection, its token and the grant checker.
func budgetSocket() (net.Conn, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err == nil {
		unix.CloseOnExec(fds[0])
		unix.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	peer := os.NewFile(uintptr(fds[1]), "budget-peer")
	conn, err := budgetConn(fds[0])
	if err != nil {
		peer.Close()
		return nil, nil, err
	}
	return conn, peer, nil
}

func budgetConn(fd int) (net.Conn, error) {
	unix.CloseOnExec(fd)
	file := os.NewFile(uintptr(fd), "budget")
	if file == nil {
		return nil, invalid(ports.ErrInvalidEvidence)
	}
	defer file.Close()
	return net.FileConn(file)
}

const maxBudgetFrame = 8 << 20

func writeBudgetFrame(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil || len(data) > maxBudgetFrame {
		return invalid(ports.ErrInvalidEvidence)
	}
	if err = binary.Write(w, binary.BigEndian, uint32(len(data))); err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func readBudgetFrame(r io.Reader, v any) error {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return err
	}
	if n == 0 || n > maxBudgetFrame {
		return invalid(ports.ErrInvalidEvidence)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func executorBudgetClient(conn net.Conn) BudgetClient {
	var mu sync.Mutex
	return func(ctx context.Context, q BudgetRequest) (out BudgetResponse, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err = ctx.Err(); err != nil {
			return out, err
		}
		call, cancel := short(ctx)
		defer cancel()
		end, _ := call.Deadline()
		if conn.SetDeadline(end) != nil || writeBudgetFrame(conn, q) != nil || readBudgetFrame(conn, &out) != nil {
			conn.Close()
			return BudgetResponse{}, invalid(ports.ErrClusterUnavailable)
		}
		if out.Code != "" {
			return BudgetResponse{}, invalid(out.Code)
		}
		return
	}
}

func (l *Launcher) brokerBudget(ctx context.Context, r ports.BudgetRun, q BudgetRequest) (BudgetResponse, error) {
	var zero BudgetResponse
	if !q.Valid() || q.Location != r.Head.Location || q.Run != (ports.BudgetRun{}) && q.Run != r {
		return zero, invalid(ports.ErrForbidden)
	}
	if q.Event != nil {
		journal, ok := l.Runs.(ports.BudgetExecutionJournal)
		if !ok {
			return zero, invalid(ports.ErrForbidden)
		}
		pending, err := journal.PendingBudgetEvents(ctx, r)
		if err != nil {
			return zero, err
		}
		if len(pending) == 0 || !reflect.DeepEqual(*q.Event, pending[0].Event) {
			return zero, invalid(ports.ErrForbidden)
		}
	}
	grants, _ := l.EffectAuthority.(ExecutionGrantChecker)
	return RouteBudget(ctx, l.EffectAuthority, grants, q)
}

func (l *Launcher) serveBudget(conn net.Conn, r ports.BudgetRun) {
	defer conn.Close()
	for {
		var q BudgetRequest
		if readBudgetFrame(conn, &q) != nil {
			return
		}
		ctx, cancel := short(context.Background())
		out, err := l.brokerBudget(ctx, r, q)
		cancel()
		if err != nil {
			out = BudgetResponse{Code: codeOf(err, ports.ErrClusterUnavailable)}
		}
		if conn.SetWriteDeadline(time.Now().Add(shortCall)) != nil || writeBudgetFrame(conn, out) != nil {
			return
		}
	}
}
