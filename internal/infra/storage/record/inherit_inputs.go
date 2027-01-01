package record

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

// InheritInputs copies an immutable input prefix. Withdrawals and amendments
// reference the new sequence, while repair provenance stays with its source.
func InheritInputs(codec ports.ContractCodec, rows []ports.InputRecord, from, to ports.TaskID, save func(ports.InputRecord) error) error {
	var records []ports.InputRecord
	remap := map[string]string{"": ""}
	for i, in := range rows {
		if err := VerifyInput(codec, in, from, ports.Revision(i+1)); err != nil {
			return err
		}
		withdraw, ok := remap[in.Withdraws]
		if !ok {
			return Error(ports.ErrInvalidEvidence)
		}
		replace, ok := remap[in.Supersedes]
		if !ok {
			return Error(ports.ErrInvalidEvidence)
		}
		req := ports.InputAddRequest{Mutation: ports.Mutation{Key: &in.Key}, Withdraws: withdraw, Supersedes: replace, Text: in.Text, Materials: in.Materials, SourceRef: in.SourceRef, RepairSource: in.Repair}
		next, added, err := AppendInput(codec, records, to, in.Actor, in.Origin, req, func() error { return nil })
		if err != nil {
			return err
		}
		if !added {
			return Error(ports.ErrBindingChanged)
		}
		if err = save(next); err != nil {
			return err
		}
		remap[in.ID] = next.ID
		records = append(records, next)
	}
	return nil
}
