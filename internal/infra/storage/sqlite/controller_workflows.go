package sqlite

import (
	"context"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"time"
)

// Standalone controllers have no workflow namespace. Identity lookups must
// fall through to standalone authorization. Never admit a workflow into the
// local parent database or start an unfenced member effect.
func (*Controller) FindParentRequest(context.Context, ports.RequestIntent) (*ports.ParentSnapshot, error) {
	return nil, nil
}
func (*Controller) CreateParent(context.Context, ports.ParentAdmission) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{}, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{}, record.Error(ports.ErrNotFound)
}
func (*Controller) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}
func (*Controller) ActiveParents(context.Context, *ports.TaskID, int) ([]ports.TaskID, error) {
	return nil, nil
}
func (*Controller) SaveTransition(context.Context, ports.ParentTransition) error {
	return record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) RequestParentStop(context.Context, ports.TaskID, ports.Epoch) error {
	return record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) AppendParentInput(context.Context, ports.TaskBinding, ports.RequestIntent, ports.InputAddRequest) (ports.InputRecord, error) {
	return ports.InputRecord{}, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) ReadParentInputs(context.Context, ports.TaskBinding) ([]ports.InputRecord, error) {
	return nil, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) ReadReceipts(context.Context, ports.PrincipalID, ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	return ports.ReceiptsView{}, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) AcknowledgeReceipt(context.Context, ports.PrincipalID, ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return ports.ConsumerPosition{}, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) EnqueueParentControl(context.Context, ports.ParentControlAdmission) (ports.AdmissionReceipt, error) {
	return ports.AdmissionReceipt{}, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) ParentCommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.ParentCommand], error) {
	return ports.Page[ports.ParentCommand]{}, record.Error(ports.ErrNotFound)
}
func (*Controller) ClaimParent(context.Context, ports.OwnerID, *ports.TaskID, time.Duration) (*ports.TaskLease, error) {
	return nil, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) FenceParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{}, record.Error(ports.ErrNotFound)
}
func (*Controller) BeginParentCommand(context.Context, ports.ParentFence) (*ports.ParentCommand, error) {
	return nil, record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) SettleParentCommand(context.Context, ports.ParentFence, ports.ParentCommand) error {
	return record.Error(ports.ErrUnsupportedCapability)
}
func (*Controller) WithParentFence(context.Context, ports.ParentFence, ports.NodeBinding, bool, func(context.Context, ports.ParentSnapshot) error) error {
	return record.Error(ports.ErrNotFound)
}
func (*Controller) ParentCommand(context.Context, ports.TaskID, ports.CommandID) (ports.ParentCommand, error) {
	return ports.ParentCommand{}, record.Error(ports.ErrNotFound)
}
func (*Controller) ParentIDs(context.Context, *ports.TaskID, int) ([]ports.TaskID, error) {
	return nil, nil
}
