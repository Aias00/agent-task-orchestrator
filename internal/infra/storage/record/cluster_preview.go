package record

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func FrozenPreview(f ports.FrozenSpec, raw json.RawMessage) (Object, error) {
	spec, e := Decode[Object](string(f.Document))
	if e != nil || spec == nil {
		return nil, Error(ports.ErrStateCorrupt)
	}
	original, e := Decode[Object](string(raw))
	if e != nil || original == nil {
		return nil, Error(ports.ErrInvalidSpec)
	}
	worker := Get[Object](spec, "worker_contract")
	originalWorker := Get[Object](original, "worker_contract")
	reviewer := Get[Object](spec, "reviewer")
	originalReviewer := Get[Object](original, "reviewer")
	source := func(fields Object, normalized *int64) *string {
		if normalized == nil {
			return nil
		}
		value := "default"
		if _, exists := fields["timeout_seconds"]; exists {
			value = "spec"
		}
		return &value
	}
	d := Object{}
	timeout := Get[*int64](worker, "timeout_seconds")
	for k, v := range map[string]any{"repo": f.Repo.Root, "base_commit": f.Base, "spec_sha256": f.Digest,
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil, "timeout_seconds": timeout, "timeout_source": source(originalWorker, timeout),
		"commit_on_completion": Get[bool](worker, "commit_on_completion")} {
		if e = d.Set(k, v); e != nil {
			return nil, e
		}
	}
	if members := Get[[]Object](reviewer, "members"); len(members) > 0 {
		byMember := map[string]Object{}
		for _, member := range Get[[]Object](originalReviewer, "members") {
			byMember[Get[string](member, "id")] = member
		}
		for _, member := range members {
			id := Get[string](member, "id")
			if e = member.Set("timeout_source", source(byMember[id], Get[*int64](member, "timeout_seconds"))); e != nil {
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
	} else if timeout := Get[*int64](reviewer, "timeout_seconds"); timeout != nil {
		if e = d.Set("reviewer_timeout_seconds", timeout); e != nil {
			return nil, e
		}
		if e = d.Set("reviewer_timeout_source", source(originalReviewer, timeout)); e != nil {
			return nil, e
		}
	}
	return d, nil
}

func AdmissionPreview(frozen json.RawMessage, c ports.CommandRecord) (Object, error) {
	wire, e := Decode[Object](string(frozen))
	if e != nil {
		return nil, e
	}
	effective := Get[Object](wire, "preview")
	if effective == nil {
		effective = Object{}
	}
	if e = effective.Set("execution_policy", ports.ObserverOnly); e != nil {
		return nil, e
	}
	if e = effective.Set("execution_deadline", nil); e != nil {
		return nil, e
	}
	if c.Kind == ports.CommandResume {
		payload, e := Decode[Object](string(c.Payload))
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
