package postgres

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func frozenPreview(f ports.FrozenSpec, raw json.RawMessage) (record.Object, error) {
	return record.FrozenPreview(f, raw)
}

func admissionPreview(frozen json.RawMessage, c ports.CommandRecord) (record.Object, error) {
	return record.AdmissionPreview(frozen, c)
}
