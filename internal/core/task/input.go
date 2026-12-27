// Package task provides pure task, run, input and evidence rules. Authorities
// apply them to a consistent snapshot and own all storage and external effects.
package task

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const MaxInputRecords = 64
const MaxInputBytes = 24 * 1024

var credentialPattern = regexp.MustCompile(`(?i)\b(?:sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|bearer\s+[a-z0-9._~+/=-]{16,}|eyJ[a-z0-9_-]{8,}\.[a-z0-9_-]{8,}\.[a-z0-9_-]{8,})`)

func inputWhitespace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

func validMaterialPath(path string) bool {
	if len(path) > 512 || !contract.ValidRepositoryFile(path, true) ||
		len(path) >= 3 && path[1:3] == ":/" && (path[0] >= 'A' && path[0] <= 'Z' || path[0] >= 'a' && path[0] <= 'z') {
		return false
	}
	return contract.ValidRelativePath(path, true, contract.PublicEvidencePathComponent)
}

func InputArguments(request ports.InputAddRequest) (map[string]any, error) {
	if err := validateInput(request); err != nil {
		return nil, err
	}
	return inputObject(request.Text, request.Materials, request.SourceRef, request.Withdraws, request.Supersedes, nil), nil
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
		doc["source_ref"] = contract.SourceReferenceFields(source)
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

func validateInput(request ports.InputAddRequest) error {
	bad := contract.Error(ports.ErrUsage, nil)
	if !contract.ValidRepairInputSource(request.RepairSource) || !contract.ValidInputAmendment(request) || !utf8.ValidString(request.Text) || len(request.Text) > 8192 || strings.ContainsRune(request.Text, 0) ||
		request.Withdraws == "" && strings.TrimFunc(request.Text, inputWhitespace) == "" || len(request.Materials) > 8 {
		return bad
	}
	for _, ref := range request.Materials {
		if !validMaterial(ref) {
			return bad
		}
	}
	if request.SourceRef != nil {
		_, err := contract.ParseSourceReference(contract.SourceReferenceFields(request.SourceRef))
		return err
	}
	return nil
}

func validMaterial(ref ports.MaterialRef) bool {
	return (ref.Path != nil || ref.Commit != nil) && (ref.Path == nil || validMaterialPath(*ref.Path)) &&
		(ref.Commit == nil || contract.ValidOID(*ref.Commit))
}

// InputPayload freezes the exact input digest domain. The authorized caller
// passes the configured protected values. The function does no environment I/O.
func InputPayload(request ports.InputAddRequest, protectedValues []string) (ports.JSONDocument, error) {
	if err := validateInput(request); err != nil {
		return nil, err
	}
	values := []string{request.Text}
	for _, ref := range request.Materials {
		if ref.Path != nil {
			values = append(values, *ref.Path)
		}
		if ref.Commit != nil {
			values = append(values, string(*ref.Commit))
		}
	}
	if ref := request.SourceRef; ref != nil {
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

func InputRecordDocument(record ports.InputRecord) (ports.JSONDocument, error) {
	return contract.Encode(inputRecordFields(record, inputObject(record.Text, record.Materials, record.SourceRef, record.Withdraws, record.Supersedes, record.Repair)))
}

func inputRecordFields(record ports.InputRecord, doc map[string]any) map[string]any {
	doc["task_id"], doc["input_id"], doc["actor"], doc["source"] = record.TaskID, record.ID, record.Actor, record.Origin
	doc["request_id"], doc["revision"], doc["sha256"], doc["bytes"] = record.Key, record.Revision, record.Digest, record.Bytes
	doc["created_at"], doc["state"] = float64(record.At.Unix())+float64(record.At.Nanosecond())/1e9, "stored"
	return doc
}

// FreezeInputRecords checks a typed input prefix and hashes its canonical record form.
func FreezeInputRecords(id ports.TaskID, rows []ports.InputRecord) (ports.InputSnapshot, error) {
	bad := contract.Error(ports.ErrStateCorrupt, &id)
	if len(rows) > MaxInputRecords {
		return ports.InputSnapshot{}, bad
	}
	values := make([]map[string]any, 0, len(rows))
	total := 0
	for i, r := range rows {
		req := ports.InputAddRequest{Text: r.Text, Materials: r.Materials, SourceRef: r.SourceRef,
			Withdraws: r.Withdraws, Supersedes: r.Supersedes, RepairSource: r.Repair}
		total += r.Bytes
		if r.TaskID != id || r.Revision != ports.Revision(i+1) || !contract.ValidID(r.ID, "input") ||
			r.Actor == "" || r.Origin == "" || r.Key == "" || r.Bytes < 1 || total > MaxInputBytes || validateInput(req) != nil {
			return ports.InputSnapshot{}, bad
		}
		fields := inputObject(r.Text, r.Materials, r.SourceRef, r.Withdraws, r.Supersedes, r.Repair)
		payload, err := contract.Encode(fields)
		if err != nil || len(payload) != r.Bytes || contract.SHA256(payload) != r.Digest {
			return ports.InputSnapshot{}, bad
		}
		values = append(values, inputRecordFields(r, fields))
	}
	digest, err := contract.Digest(values)
	if err != nil {
		return ports.InputSnapshot{}, err
	}
	return ports.InputSnapshot{Revision: ports.Revision(len(rows)), Digest: digest, Records: rows}, nil
}

func CoveredInput(product *ports.Product) ports.Revision {
	if product == nil || product.InputRevision == nil {
		return 0
	}
	return *product.InputRevision
}
