package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const capabilityDetail = "ato_capability_witness_v1"

type capabilityEvidence struct {
	Profile ports.SHA256
	Source  ports.InstanceID
	Binding ports.RunBinding
}

func capabilityBinding(b ports.RunBinding, profile ports.SHA256, instance ports.InstanceID) *capabilityEvidence {
	if !contract.ValidSHA(profile) || b.Task.Node == nil || b.Task.Node.Instance == "" || instance == "" ||
		b.Attempt < 1 || b.Owner == "" || b.Task.Repository.Alias == "" {
		return nil
	}
	b.Task.Repository.Root, b.Task.Repository.Key = "", ""
	return &capabilityEvidence{Profile: profile, Source: instance, Binding: b}
}

// CapabilityWitnesses reads bounded, persisted operation receipts. The node
// identity and profile are taken from the receipt's execution, never from
// current configuration. An old receipt without that binding stays unknown.
func (s *Local) CapabilityWitnesses(ctx context.Context, node ports.NodeBinding) (out []ports.CapabilityWitness, err error) {
	if node.Instance == "" || node.Node == "" || node.Cluster == "" {
		return nil, record.Error(ports.ErrNodeIdentityMismatch)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, func(row scanner) (ports.CapabilityWitness, error) {
			var w ports.CapabilityWitness
			var kind, raw string
			var at float64
			var run ports.RunID
			if err := row.Scan(&w.Ref.ID, &w.Ref.TaskID, &run, &kind, &raw, &at); err != nil {
				return w, err
			}
			e, err := record.Decode[capabilityEvidence](raw)
			if err != nil {
				return w, err
			}
			if e.Binding.Task.ID != w.Ref.TaskID || e.Binding.RunID != run || e.Binding.Task.Node == nil ||
				*e.Binding.Task.Node != node || capabilityBinding(e.Binding, e.Profile, e.Source) == nil {
				return ports.CapabilityWitness{}, nil
			}
			w.Ref.SourceInstance, w.Ref.RunID = e.Source, &run
			w.Binding, w.Node, w.State = e.Binding, &node, ports.ObservationWitnessed
			w.At = record.Time(at)
			switch kind {
			case "native_input_ack":
				w.Declaration = ports.CapabilityDeclaration{Name: "live_input", Role: ports.ProcessWorker,
					Provider: ports.ProviderCodex, Protocol: "app_server", Supported: true}
			case "acpx_capability_witness":
				w.Declaration = ports.CapabilityDeclaration{Name: "reviewer", Role: ports.ProcessReviewer,
					Provider: ports.ProviderACPX, Protocol: "acp", Supported: true}
			}
			return w, nil
		}, `SELECT id,task_id,run_id,kind,json_extract(detail_json,'$.ato_capability_witness_v1'),created_at FROM events
			WHERE kind IN ('native_input_ack','acpx_capability_witness')
			AND json_type(detail_json,'$.ato_capability_witness_v1')='object' ORDER BY id DESC LIMIT 64`)
		return err
	})
	if err != nil {
		return nil, err
	}
	valid := out[:0]
	for _, w := range out {
		if w.State == ports.ObservationWitnessed {
			valid = append(valid, w)
		}
	}
	return valid, nil
}
