package postgres

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func frozenPreview(f ports.FrozenSpec, raw json.RawMessage) (record.Object, error) {
	spec, e := record.Decode[record.Object](string(f.Document))
	if e != nil || spec == nil {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	original, e := record.Decode[record.Object](string(raw))
	if e != nil || original == nil {
		return nil, record.Error(ports.ErrInvalidSpec)
	}
	worker := record.Get[record.Object](spec, "worker_contract")
	originalWorker := record.Get[record.Object](original, "worker_contract")
	reviewer := record.Get[record.Object](spec, "reviewer")
	originalReviewer := record.Get[record.Object](original, "reviewer")
	source := func(fields record.Object, normalized *int64) *string {
		if normalized == nil {
			return nil
		}
		value := "default"
		if _, exists := fields["timeout_seconds"]; exists {
			value = "spec"
		}
		return &value
	}
	d := record.Object{}
	timeout := record.Get[*int64](worker, "timeout_seconds")
	for k, v := range map[string]any{"repo": f.Repo.Root, "base_commit": f.Base, "spec_sha256": f.Digest,
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil, "timeout_seconds": timeout, "timeout_source": source(originalWorker, timeout),
		"commit_on_completion": record.Get[bool](worker, "commit_on_completion")} {
		if e = d.Set(k, v); e != nil {
			return nil, e
		}
	}
	if members := record.Get[[]record.Object](reviewer, "members"); len(members) > 0 {
		byMember := map[string]record.Object{}
		for _, member := range record.Get[[]record.Object](originalReviewer, "members") {
			byMember[record.Get[string](member, "id")] = member
		}
		for _, member := range members {
			id := record.Get[string](member, "id")
			if e = member.Set("timeout_source", source(byMember[id], record.Get[*int64](member, "timeout_seconds"))); e != nil {
				return nil, e
			}
			if e = member.Set("execution_policy", ports.ObserverOnly); e != nil {
				return nil, e
			}
			if e = member.Set("execution_deadline", nil); e != nil {
				return nil, e
			}
		}
		if e = reviewer.Set("members", members); e != nil {
			return nil, e
		}
		if e = reviewer.Set("execution", "sequential"); e != nil {
			return nil, e
		}
		if e = d.Set("reviewer", reviewer); e != nil {
			return nil, e
		}
	} else if timeout := record.Get[*int64](reviewer, "timeout_seconds"); timeout != nil {
		if e = d.Set("reviewer_timeout_seconds", timeout); e != nil {
			return nil, e
		}
		if e = d.Set("reviewer_timeout_source", source(originalReviewer, timeout)); e != nil {
			return nil, e
		}
	}
	return d, nil
}

func admissionPreview(frozen json.RawMessage, c ports.CommandRecord) (record.Object, error) {
	wire, e := record.Decode[record.Object](string(frozen))
	if e != nil {
		return nil, e
	}
	effective := record.Get[record.Object](wire, "preview")
	if effective == nil {
		effective = record.Object{}
	}
	if e = effective.Set("execution_policy", ports.ObserverOnly); e != nil {
		return nil, e
	}
	if e = effective.Set("execution_deadline", nil); e != nil {
		return nil, e
	}
	if c.Kind == ports.CommandResume {
		payload, e := record.Decode[record.Object](string(c.Payload))
		if e != nil {
			return nil, e
		}
		if timeout, exists := payload["timeout_seconds"]; exists {
			effective["timeout_seconds"] = timeout
			if e = effective.Set("timeout_source", "resume_override"); e != nil {
				return nil, e
			}
		}
	}
	return effective, nil
}
