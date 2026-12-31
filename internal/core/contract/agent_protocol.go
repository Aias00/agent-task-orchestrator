package contract

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/google/jsonschema-go/jsonschema"
)

// All properties of a v2 message are required. Alternatives are disjoint and
// have a discriminator. This also works with strict provider output schemas.
func closed(fields object) object {
	return schema(fields, slices.Sorted(maps.Keys(fields))...)
}

func messageSchema(kind string, payload object) object {
	return closed(object{"version": intRule(2, 2), "type": choice(kind), "payload": payload})
}

// AgentMessage is encoded before dispatch so the recorded digest covers the
// exact input. Bindings always come from the host, never from a model.
func AgentMessage(kind string, payload any) (string, error) {
	doc, err := json.Marshal(struct {
		Version int    `json:"version"`
		Type    string `json:"type"`
		Payload any    `json:"payload"`
	}{ports.AgentProtocolV2, kind, payload})
	return string(doc), err
}

// Validate the same schema the provider saw, including on transports without
// native output constraints. ParseObject also rejects duplicates and trailing
// JSON. Never echo validator errors containing model text into diagnostics.
func messagePayload(doc ports.JSONDocument, spec object) (object, error) {
	raw, err := parseObject(doc, ports.ErrInvalidEvidence)
	if err != nil {
		return nil, err
	}
	if n, ok := integer(raw["version"]); !ok || n != ports.AgentProtocolV2 {
		return nil, Error(ports.ErrInvalidEvidence, nil)
	}
	if err = validateShape(raw, spec); err != nil {
		return nil, err
	}
	return raw["payload"].(object), nil
}

func validateShape(value any, spec object) error {
	wire, err := Encode(spec)
	if err != nil {
		return err
	}
	var s jsonschema.Schema
	if err = json.Unmarshal(wire, &s); err != nil {
		return err
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return err
	}
	// The strict parser retains number tokens. The schema validator expects
	// JSON numbers in the standard encoding/json representation.
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var instance any
	if err = json.Unmarshal(raw, &instance); err != nil {
		return err
	}
	if err = resolved.Validate(instance); err != nil {
		return Error(ports.ErrInvalidEvidence, nil)
	}
	return nil
}
