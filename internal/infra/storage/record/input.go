package record

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type material struct {
	Path   *string       `json:"path,omitempty"`
	Commit *ports.GitOID `json:"commit,omitempty"`
}

type source struct {
	Version       int          `json:"version"`
	System        string       `json:"system"`
	Project       string       `json:"project"`
	Scope         string       `json:"scope"`
	Locator       string       `json:"locator"`
	Checksum      string       `json:"checksum"`
	Applicability string       `json:"applicability"`
	Witness       string       `json:"witness"`
	ExcerptSHA256 ports.SHA256 `json:"excerpt_sha256"`
}

type inputPayload struct {
	Text       string                   `json:"text"`
	Materials  []material               `json:"materials"`
	Withdraws  string                   `json:"withdraw_input_id,omitempty"`
	Supersedes string                   `json:"supersedes_input_id,omitempty"`
	Source     *source                  `json:"source_ref,omitempty"`
	Repair     *ports.RepairInputSource `json:"repair_source,omitempty"`
}

func payload(text string, materials []ports.MaterialRef, ref *ports.SourceRef, withdraws, supersedes string, repair *ports.RepairInputSource) inputPayload {
	p := inputPayload{Text: text, Repair: repair, Withdraws: withdraws, Supersedes: supersedes, Materials: make([]material, len(materials))}
	for i, m := range materials {
		p.Materials[i] = material(m)
	}
	if ref != nil {
		v := source(*ref)
		p.Source = &v
	}
	return p
}

type inputWire struct {
	inputPayload
	ID       string            `json:"input_id"`
	Task     ports.TaskID      `json:"task_id"`
	Revision ports.Revision    `json:"revision"`
	Actor    ports.PrincipalID `json:"actor"`
	Origin   ports.Origin      `json:"source"`
	Key      ports.RequestKey  `json:"request_id"`
	At       json.Number       `json:"created_at"`
	Digest   ports.SHA256      `json:"sha256"`
	Bytes    int               `json:"bytes"`
	State    string            `json:"state"`
}

func EncodeInput(r ports.InputRecord) (string, error) {
	at := fmt.Sprintf("%.9f", Unix(r.At))
	at = strings.TrimRight(at, "0")
	if strings.HasSuffix(at, ".") {
		at += "0"
	}
	return JSON(inputWire{inputPayload: payload(r.Text, r.Materials, r.SourceRef, r.Withdraws, r.Supersedes, r.Repair), ID: r.ID, Task: r.TaskID, Revision: r.Revision, Actor: r.Actor, Origin: r.Origin, Key: r.Key,
		At: json.Number(at), Digest: r.Digest, Bytes: r.Bytes, State: "stored"})
}

func DecodeInput(s string) (ports.InputRecord, error) {
	var r ports.InputRecord
	w, err := Decode[inputWire](s)
	if err != nil {
		return r, err
	}
	at, err := w.At.Float64()
	if err != nil || w.State != "stored" {
		return r, Error(ports.ErrStateCorrupt)
	}
	r = ports.InputRecord{ID: w.ID, TaskID: w.Task, Revision: w.Revision, Actor: w.Actor, Origin: w.Origin, Key: w.Key, At: Time(at), Text: w.Text, Repair: w.Repair, Withdraws: w.Withdraws, Supersedes: w.Supersedes, Digest: w.Digest, Bytes: w.Bytes,
		Materials: make([]ports.MaterialRef, len(w.Materials))}
	for i, m := range w.Materials {
		r.Materials[i] = ports.MaterialRef(m)
	}
	if w.Source != nil {
		v := ports.SourceRef(*w.Source)
		r.SourceRef = &v
	}
	return r, nil
}

func inputDigest(codec ports.ContractCodec, p inputPayload) (ports.SHA256, int, error) {
	if codec == nil {
		return "", 0, Error(ports.ErrInvalidJSON)
	}
	doc, err := JSON(p)
	if err != nil {
		return "", 0, err
	}
	b, err := codec.CanonicalJSON(Document(doc))
	if err != nil {
		return "", 0, err
	}
	return Digest(b), len(b), nil
}

func VerifyInput(codec ports.ContractCodec, r ports.InputRecord, id ports.TaskID, rev ports.Revision) error {
	d, n, err := inputDigest(codec, payload(r.Text, r.Materials, r.SourceRef, r.Withdraws, r.Supersedes, r.Repair))
	if err != nil {
		return err
	}
	if !contract.ValidRepairInputSource(r.Repair) || !contract.ValidInputAmendment(ports.InputAddRequest{Text: r.Text, Materials: r.Materials, SourceRef: r.SourceRef, Withdraws: r.Withdraws, Supersedes: r.Supersedes}) || id != r.TaskID || rev != r.Revision || r.ID == "" || r.Actor == "" || r.Key == "" || d != r.Digest || n != r.Bytes {
		return Error(ports.ErrBindingChanged)
	}
	return nil
}

func AppendInput(codec ports.ContractCodec, rows []ports.InputRecord, id ports.TaskID, actor ports.PrincipalID, origin ports.Origin, req ports.InputAddRequest, allowed func() error) (ports.InputRecord, bool, error) {
	if ref := req.SourceRef; ref != nil && contract.AcceptanceInputReference(ref) &&
		(ref.Project != string(id) || ref.ExcerptSHA256 != Digest([]byte(req.Text))) {
		return ports.InputRecord{}, false, Error(ports.ErrBindingChanged)
	}
	if req.Key == nil || *req.Key == "" || actor == "" || !contract.ValidInputAmendment(req) || req.Withdraws == "" && strings.TrimSpace(req.Text) == "" || strings.ContainsRune(req.Text, 0) || len(req.Text) > 8192 || len(req.Materials) > 8 {
		return ports.InputRecord{}, false, Error(ports.ErrUsage)
	}
	repair := req.RepairSource
	if p := req.ExpectedProduct; p != nil {
		repair = &ports.RepairInputSource{Task: id, Run: p.RunID, Product: p.ProductID}
	}
	if !contract.ValidRepairInputSource(repair) {
		return ports.InputRecord{}, false, Error(ports.ErrUsage)
	}
	p := payload(req.Text, req.Materials, req.SourceRef, req.Withdraws, req.Supersedes, repair)
	d, n, err := inputDigest(codec, p)
	if err != nil {
		return ports.InputRecord{}, false, err
	}
	total := n
	for _, r := range rows {
		if r.Actor == actor && r.Key == *req.Key {
			if r.Digest != d {
				// Preserve replay of an approved repair stored before provenance was added.
				if repair != nil && r.Repair == nil {
					p.Repair = nil
					legacy, _, err := inputDigest(codec, p)
					if err == nil && r.Digest == legacy {
						return r, false, nil
					}
				}
				return ports.InputRecord{}, false, Error(ports.ErrRequestConflict)
			}
			return r, false, nil
		}
		total += r.Bytes
	}
	if _, err := contract.ValidateInputTarget(rows, req.Withdraws, req.Supersedes); err != nil {
		return ports.InputRecord{}, false, err
	}
	if req.HostCheckRevision != nil && *req.HostCheckRevision != ports.Revision(len(rows)) {
		return ports.InputRecord{}, false, Error(ports.ErrInputPending)
	}
	if err := allowed(); err != nil {
		return ports.InputRecord{}, false, err
	}
	if len(rows) >= 64 || total > 24*1024 {
		return ports.InputRecord{}, false, Error(ports.ErrInputLimit)
	}
	key, err := ID("input")
	if err != nil {
		return ports.InputRecord{}, false, err
	}
	return ports.InputRecord{ID: key, TaskID: id, Revision: ports.Revision(len(rows) + 1), Actor: actor, Origin: origin, Key: *req.Key, At: Time(Now()),
		Text: req.Text, Materials: req.Materials, SourceRef: req.SourceRef, Repair: repair, Withdraws: req.Withdraws, Supersedes: req.Supersedes, Digest: d, Bytes: n}, true, nil
}
