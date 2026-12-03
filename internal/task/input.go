// Package task provides pure task, run, input and evidence rules. Authorities
// apply them to a consistent snapshot and own all storage and external effects.
package task

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const MaxInputRecords = 64
const MaxInputBytes = 24 * 1024

var materialPath = regexp.MustCompile(`^[A-Za-z0-9_.-][A-Za-z0-9_./ -]{0,511}$`)
var credentialPattern = regexp.MustCompile(`(?i)\b(?:sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|bearer\s+[a-z0-9._~+/=-]{16,}|eyJ[a-z0-9_-]{8,}\.[a-z0-9_-]{8,}\.[a-z0-9_-]{8,})`)

var sensitivePaths = []string{".git", ".codex", ".cursor", ".ato", ".pi", ".aws", ".ssh",
	".claude", ".gemini", ".mcp.json", ".env", ".env.*", ".envrc"}

func inputWhitespace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

func validMaterialPath(path string) bool {
	if !materialPath.MatchString(path) || strings.HasPrefix(path, "-") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		lower := strings.ToLower(part)
		if part == "" || part == "." || part == ".." || slices.Contains(sensitivePaths, lower) || strings.HasPrefix(lower, ".env.") {
			return false
		}
	}
	return true
}

func sourceRefObject(ref *ports.SourceRef) map[string]any {
	return map[string]any{"version": ref.Version, "system": ref.System, "project": ref.Project, "scope": ref.Scope,
		"locator": ref.Locator, "checksum": ref.Checksum, "applicability": ref.Applicability,
		"witness": ref.Witness, "excerpt_sha256": ref.ExcerptSHA256}
}

func inputObject(text string, refs []ports.MaterialRef, source *ports.SourceRef, withdraws, supersedes string, repair *ports.RepairInputSource) map[string]any {
	materials := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		entry := make(map[string]any, 2)
		if ref.Path != nil {
			entry["path"] = *ref.Path
		}
		if ref.Commit != nil {
			entry["commit"] = *ref.Commit
		}
		materials = append(materials, entry)
	}
	doc := map[string]any{"text": text, "materials": materials}
	if source != nil {
		doc["source_ref"] = sourceRefObject(source)
	}
	if repair != nil {
		fields := map[string]any{"task_id": repair.Task}
		if repair.Generation != nil {
			fields["generation"] = *repair.Generation
		}
		if repair.Run != "" {
			fields["run_id"] = repair.Run
		}
		if repair.Product != "" {
			fields["product_id"] = repair.Product
		}
		doc["repair_source"] = fields
	}
	if withdraws != "" {
		doc["withdraw_input_id"] = withdraws
	}
	if supersedes != "" {
		doc["supersedes_input_id"] = supersedes
	}
	return doc
}

func secretForms(values []string) []string {
	forms := make([]string, 0, len(values)*3)
	for _, value := range values {
		if value == "" {
			continue
		}
		forms = append(forms, value)
		doc, err := contract.Encode(value)
		if err != nil {
			continue
		}
		literal := string(doc[1 : len(doc)-1])
		forms = append(forms, literal)
		var ascii strings.Builder
		for _, r := range literal {
			switch {
			case r < 127:
				ascii.WriteRune(r)
			case r < 0x10000:
				fmt.Fprintf(&ascii, "\\u%04x", r)
			default:
				high, low := utf16.EncodeRune(r)
				fmt.Fprintf(&ascii, "\\u%04x\\u%04x", high, low)
			}
		}
		forms = append(forms, ascii.String())
	}
	return forms
}

// InputPayload freezes the exact input digest domain. The authorized caller
// passes the configured protected values. The function does no environment I/O.
func InputPayload(request ports.InputAddRequest, protectedValues []string) (ports.JSONDocument, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	if !contract.ValidRepairInputSource(request.RepairSource) || !contract.ValidInputAmendment(request) || !utf8.ValidString(request.Text) || len(request.Text) > 8192 || strings.ContainsRune(request.Text, 0) ||
		request.Withdraws == "" && strings.TrimFunc(request.Text, inputWhitespace) == "" || len(request.Materials) > 8 {
		return nil, bad
	}
	values := []string{request.Text}
	for _, ref := range request.Materials {
		if ref.Path == nil && ref.Commit == nil || ref.Path != nil && !validMaterialPath(*ref.Path) ||
			ref.Commit != nil && !contract.ValidOID(*ref.Commit) {
			return nil, bad
		}
		if ref.Path != nil {
			values = append(values, *ref.Path)
		}
		if ref.Commit != nil {
			values = append(values, string(*ref.Commit))
		}
	}
	if request.SourceRef != nil {
		doc, err := contract.Encode(sourceRefObject(request.SourceRef))
		if err != nil {
			return nil, bad
		}
		if _, err := contract.ValidateSourceReference(doc); err != nil {
			return nil, err
		}
		ref := request.SourceRef
		values = append(values, ref.System, ref.Project, ref.Scope, ref.Locator,
			ref.Checksum, ref.Applicability, ref.Witness, string(ref.ExcerptSHA256))
	}
	forms := secretForms(protectedValues)
	for _, value := range values {
		if credentialPattern.MatchString(value) || slices.ContainsFunc(forms, func(v string) bool {
			return strings.Contains(value, v)
		}) {
			return nil, contract.Error(ports.ErrInvalidEvidence, nil)
		}
	}
	return contract.Encode(inputObject(request.Text, request.Materials, request.SourceRef, request.Withdraws, request.Supersedes, request.RepairSource))
}

// AppendInput is evaluated inside the owner's admission transaction.
// Duplicate natural keys return the original receipt before the state gate.
func AppendInput(records []ports.InputRecord, request ports.InputAddRequest, actor ports.PrincipalID,
	origin ports.Origin, id string, at time.Time, admissionError error, protectedValues []string) (ports.InputRecord, bool, error) {
	var empty ports.InputRecord
	taskID := request.Target.TaskID
	if request.Target.ChildTaskID != nil {
		taskID = *request.Target.ChildTaskID
	}
	payload, err := InputPayload(request, protectedValues)
	if err != nil {
		return empty, false, err
	}
	if request.Key == nil || !contract.ValidRequestKey(string(*request.Key)) || !contract.ValidID(string(taskID), "task") {
		return empty, false, contract.Error(ports.ErrUsage, nil)
	}
	digest := contract.SHA256(payload)
	total := len(payload)
	for i, row := range records {
		if row.TaskID != taskID || row.Revision != ports.Revision(i+1) || row.Bytes < 0 || row.Bytes > MaxInputBytes {
			return empty, false, contract.Error(ports.ErrStateCorrupt, &taskID)
		}
		if row.Actor == actor && row.Key == *request.Key {
			if row.Digest != digest {
				return empty, false, contract.Error(ports.ErrRequestConflict, &taskID)
			}
			return row, false, nil
		}
		total += row.Bytes
	}
	if _, err := contract.ValidateInputTarget(records, request.Withdraws, request.Supersedes); err != nil {
		return empty, false, err
	}
	if admissionError != nil {
		return empty, false, admissionError
	}
	if len(records) >= MaxInputRecords || total > MaxInputBytes {
		return empty, false, contract.Error(ports.ErrInputLimit, &taskID)
	}
	if !contract.ValidID(id, "input") || at.IsZero() || actor == "" || origin == "" {
		return empty, false, contract.Error(ports.ErrStateCorrupt, &taskID)
	}
	materials := make([]ports.MaterialRef, len(request.Materials))
	for i, ref := range request.Materials {
		if ref.Path != nil {
			path := *ref.Path
			materials[i].Path = &path
		}
		if ref.Commit != nil {
			commit := *ref.Commit
			materials[i].Commit = &commit
		}
	}
	var source *ports.SourceRef
	if request.SourceRef != nil {
		copy := *request.SourceRef
		source = &copy
	}
	return ports.InputRecord{ID: id, TaskID: taskID, Revision: ports.Revision(len(records) + 1),
		Actor: actor, Origin: origin, Key: *request.Key, Text: request.Text, Materials: materials,
		SourceRef: source, Repair: request.RepairSource, Withdraws: request.Withdraws, Supersedes: request.Supersedes, At: at, Digest: digest, Bytes: len(payload)}, true, nil
}

func InputRecordDocument(record ports.InputRecord) (ports.JSONDocument, error) {
	doc := inputObject(record.Text, record.Materials, record.SourceRef, record.Withdraws, record.Supersedes, record.Repair)
	doc["task_id"], doc["input_id"], doc["actor"], doc["source"] = record.TaskID, record.ID, record.Actor, record.Origin
	doc["request_id"], doc["revision"], doc["sha256"], doc["bytes"] = record.Key, record.Revision, record.Digest, record.Bytes
	doc["created_at"], doc["state"] = float64(record.At.Unix())+float64(record.At.Nanosecond())/1e9, "stored"
	return contract.Encode(doc)
}

func InputRecordFromDocument(doc ports.JSONDocument) (ports.InputRecord, error) {
	var out ports.InputRecord
	bad := contract.Error(ports.ErrStateCorrupt, nil)
	checked, err := (contract.Codec{}).StrictObject(doc, ports.ErrStateCorrupt)
	if err != nil {
		return out, err
	}
	var fields struct {
		ID        string            `json:"input_id"`
		TaskID    ports.TaskID      `json:"task_id"`
		Revision  ports.Revision    `json:"revision"`
		Actor     ports.PrincipalID `json:"actor"`
		Origin    ports.Origin      `json:"source"`
		Key       ports.RequestKey  `json:"request_id"`
		At        *float64          `json:"created_at"`
		Text      string            `json:"text"`
		Materials []struct {
			Path   *string       `json:"path"`
			Commit *ports.GitOID `json:"commit"`
		} `json:"materials"`
		Withdraws  string                   `json:"withdraw_input_id"`
		Supersedes string                   `json:"supersedes_input_id"`
		Source     ports.JSONDocument       `json:"source_ref"`
		Repair     *ports.RepairInputSource `json:"repair_source"`
		Digest     ports.SHA256             `json:"sha256"`
		Bytes      int                      `json:"bytes"`
		State      string                   `json:"state"`
	}
	decoder := json.NewDecoder(bytes.NewReader(checked))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil || fields.At == nil || fields.State != "stored" ||
		fields.Revision < 1 || fields.Revision > MaxInputRecords || !contract.ValidID(fields.ID, "input") ||
		!contract.ValidID(string(fields.TaskID), "task") || fields.Actor == "" || fields.Origin == "" ||
		fields.Key == "" || fields.Materials == nil || len(fields.Materials) > 8 ||
		fields.Bytes < 1 || fields.Bytes > MaxInputBytes || !contract.ValidRepairInputSource(fields.Repair) {
		return out, bad
	}
	seconds, frac := math.Modf(*fields.At)
	if seconds < -0x1p63 || seconds >= 0x1p63 {
		return out, bad
	}
	out = ports.InputRecord{ID: fields.ID, TaskID: fields.TaskID, Revision: fields.Revision, Actor: fields.Actor,
		Origin: fields.Origin, Key: fields.Key, At: time.Unix(int64(seconds), int64(math.Round(frac*1e9))).UTC(),
		Text: fields.Text, Repair: fields.Repair, Withdraws: fields.Withdraws, Supersedes: fields.Supersedes, Digest: fields.Digest, Bytes: fields.Bytes, Materials: make([]ports.MaterialRef, 0, len(fields.Materials))}
	for _, ref := range fields.Materials {
		if ref.Path == nil && ref.Commit == nil || ref.Path != nil && !validMaterialPath(*ref.Path) ||
			ref.Commit != nil && !contract.ValidOID(*ref.Commit) {
			return ports.InputRecord{}, bad
		}
		out.Materials = append(out.Materials, ports.MaterialRef{Path: ref.Path, Commit: ref.Commit})
	}
	if fields.Source != nil {
		out.SourceRef, err = contract.ValidateSourceReference(fields.Source)
		if err != nil {
			return ports.InputRecord{}, bad
		}
	}
	payload, err := contract.Encode(inputObject(out.Text, out.Materials, out.SourceRef, out.Withdraws, out.Supersedes, out.Repair))
	if err != nil || !contract.ValidInputAmendment(ports.InputAddRequest{Text: out.Text, Materials: out.Materials, SourceRef: out.SourceRef, Withdraws: out.Withdraws, Supersedes: out.Supersedes}) || len(payload) != fields.Bytes || contract.SHA256(payload) != fields.Digest {
		return ports.InputRecord{}, bad
	}
	return out, nil
}

// FreezeInputDocuments hashes the persisted prefix, including an empty prefix.
// Pass the authoritative record documents so older timestamp lexemes and
// optional fields keep their original canonical meaning.
func FreezeInputDocuments(id ports.TaskID, docs []ports.JSONDocument, selected *ports.Revision) (ports.InputSnapshot, error) {
	count := ports.Revision(len(docs))
	if selected != nil {
		count = *selected
	}
	bad := contract.Error(ports.ErrStateCorrupt, &id)
	if count < 0 || count > ports.Revision(len(docs)) || count > MaxInputRecords {
		return ports.InputSnapshot{}, bad
	}
	rows := make([]ports.InputRecord, 0, count)
	values := make([]ports.JSONDocument, 0, count)
	total := 0
	for i, doc := range docs[:count] {
		record, err := InputRecordFromDocument(doc)
		if err != nil || record.TaskID != id || record.Revision != ports.Revision(i+1) {
			return ports.InputSnapshot{}, bad
		}
		total += record.Bytes
		if total > MaxInputBytes {
			return ports.InputSnapshot{}, bad
		}
		values = append(values, doc)
		rows = append(rows, record)
	}
	digest, err := contract.Digest(values)
	if err != nil {
		return ports.InputSnapshot{}, err
	}
	return ports.InputSnapshot{Revision: count, Digest: digest, Records: rows}, nil
}

func InputPrefixMatches(previous, incoming []ports.JSONDocument) bool {
	if len(previous) > len(incoming) {
		return false
	}
	for i, doc := range previous {
		left, err := contract.CanonicalJSON(doc)
		right, incomingErr := contract.CanonicalJSON(incoming[i])
		if err != nil || incomingErr != nil || string(left) != string(right) {
			return false
		}
	}
	return true
}

func InputProgress(stored ports.Revision, selected, prepared, ack, consumed, covered *ports.Revision) ports.InputProgress {
	prefix := ports.Revision(0)
	if selected != nil {
		prefix = *selected
	} else if covered != nil {
		prefix = *covered
	}
	return ports.InputProgress{Stored: stored, Selected: selected, Prepared: prepared, NativeAck: ack,
		Consumed: consumed, Covered: covered, Pending: stored > prefix}
}

func CoveredInput(product *ports.Product) ports.Revision {
	if product == nil || product.InputRevision == nil {
		return 0
	}
	return *product.InputRevision
}

func FreshCompletion(stored ports.Revision, product *ports.Product, stop bool) (ports.TaskState, ports.ErrorCode, bool) {
	if stored <= CoveredInput(product) {
		return "", "", true
	}
	if stop {
		return "stopped", ports.ErrStopped, false
	}
	return "blocked", ports.ErrInputPending, false
}
