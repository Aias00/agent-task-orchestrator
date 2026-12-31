package task

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestMaterialPathUsesRepositoryFilenames(t *testing.T) {
	for _, path := range []string{"设计/阶段 (1) [draft]+@.md", "a b/c.json"} {
		if !validMaterialPath(path) {
			t.Errorf("rejected repository file %q", path)
		}
	}
	for _, path := range []string{"/tmp/report", "D:/report", "../report", "a/.git/config", "a/.env.local", "a/private.key", "a/\x00", "a/\n", "a/\xff"} {
		if validMaterialPath(path) {
			t.Errorf("accepted material path %q", path)
		}
	}
}

func TestFreezeHistoricalInputWithMultibyteSource(t *testing.T) {
	source := &ports.SourceRef{Version: 1, System: "fixture", Project: strings.Repeat("项", 256),
		Scope: "project", Locator: "note.md", Checksum: "abc123", Applicability: "v1",
		Witness: strings.Repeat("证", 100), ExcerptSHA256: ports.SHA256(strings.Repeat("a", 64))}
	row := ports.InputRecord{TaskID: "task-0123456789abcdef0123456789abcdef",
		ID: "input-0123456789abcdef0123456789abcdef", Revision: 1, Actor: "fixture", Origin: ports.OriginCLI,
		Key: "once", At: time.Unix(123, 0).UTC(), Text: "input material", SourceRef: source}
	// Form the persisted payload without running the current request validation.
	payload, err := contract.Encode(inputObject(row.Text, nil, source, "", "", nil))
	if err != nil {
		t.Fatal(err)
	}
	row.Digest, row.Bytes = contract.SHA256(payload), len(payload)
	doc, err := InputRecordDocument(row)
	if err != nil {
		t.Fatal(err)
	}
	docs := []ports.JSONDocument{doc}
	want, err := contract.Digest(docs)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := FreezeInputRecords(row.TaskID, []ports.InputRecord{row})
	if err != nil || verified.Digest != want || verified.Revision != 1 || len(verified.Records) != 1 {
		t.Fatalf("verify typed input: digest %q, revision %d, error %v", verified.Digest, verified.Revision, err)
	}
	got := verified.Records[0]
	if got.SourceRef == nil || *got.SourceRef != *source || got.Digest != row.Digest || got.Bytes != row.Bytes {
		t.Fatal("source reference or payload checksum changed")
	}
}

func TestFreezeRepairInputIncludesPersistedFinalSource(t *testing.T) {
	const id = "task-0123456789abcdef0123456789abcdef"
	const run = "run-0123456789abcdef0123456789abcdef"
	for _, key := range []string{"group_id", "review_id"} {
		t.Run(key, func(t *testing.T) {
			// Use the stored wire form, independent of the task encoder.
			wire := []byte(`{"materials":[],"repair_source":{"final":{"final_generation":0,"final_run_id":"` + run +
				`","finding_id":"empty_page","` + key + `":"7"},"generation":1,"task_id":"` + id + `"},"text":"Review"}`)
			var doc struct {
				Repair *ports.RepairInputSource `json:"repair_source"`
			}
			if err := json.Unmarshal(wire, &doc); err != nil {
				t.Fatal(err)
			}
			row := ports.InputRecord{TaskID: id, ID: "input-0123456789abcdef0123456789abcdef",
				Revision: 1, Actor: "fixture", Origin: ports.OriginCLI, Key: "repair", At: time.Unix(123, 0).UTC(),
				Text: "Review", Repair: doc.Repair, Digest: contract.SHA256(wire), Bytes: len(wire)}
			if _, err := FreezeInputRecords(id, []ports.InputRecord{row}); err != nil {
				t.Fatalf("persisted final review no longer matches: %v", err)
			}
			row.Repair.Final.FindingID = "wrong_page"
			if _, err := FreezeInputRecords(id, []ports.InputRecord{row}); !ports.Is(err, ports.ErrStateCorrupt) {
				t.Fatalf("accepted changed finding: %v", err)
			}
		})
	}
}
