package nativeevidence

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
)

func TestNativeEvidenceMissingAndStalePrecedeClient(t *testing.T) {
	f := newEvidenceFixture(t)
	if err := f.verify(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing manifest error = %v", err)
	}
	f.requireInvocations("")
	f.doc.Source = map[string]string{}
	f.save()
	requireError(t, f.verify(), "Stale source identity")
	f.requireInvocations("")

	// A current manifest backed by the same source checkout reaches the same
	// fake binary, proving that the earlier commands would have been observable.
	f.doc.Source = f.source
	f.save()
	requireError(t, f.verify(), "Missing/unknown native session")
	f.requireInvocations("--version\n")
}

func TestNativeEvidenceUnhashedArtifact(t *testing.T) {
	f := newEvidenceFixture(t)
	// Merely being present on disk cannot stand in for a manifest hash.
	writeFixture(t, filepath.Join(f.dir, "real-submit.intent.json"), "{}")
	for _, name := range []string{"stdio-submit", "stdio-final", "http-replay", "http-lifecycle"} {
		f.doc.Sessions = append(f.doc.Sessions, session{Name: name})
	}
	f.save()
	requireError(t, f.verify(), "Unhashed/missing required evidence: real-submit.intent.json")
	f.requireInvocations("--version\n")
}

func TestNativeEvidenceRawEventHashTamper(t *testing.T) {
	f := newEvidenceFixture(t)
	f.artifact("raw.jsonl", "original")
	f.save()
	path := filepath.Join(f.dir, "raw.jsonl")
	writeFixture(t, path, "modified")
	requireError(t, f.verify(), "Missing/changed artifact: raw.jsonl")
	f.requireInvocations("--version\n")
	if data, err := os.ReadFile(path); err != nil || string(data) != "modified" {
		t.Fatalf("artifact changed during verification: %q, %v", data, err)
	}
}

type evidenceFixture struct {
	t      *testing.T
	root   string
	dir    string
	log    string
	source map[string]string
	doc    manifest
}

func newEvidenceFixture(t *testing.T) *evidenceFixture {
	t.Helper()
	base := t.TempDir()
	for _, name := range []string{"home", "ato", "codex-home", "source", "capture", "bin"} {
		if err := os.Mkdir(filepath.Join(base, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("ATO_HOME", filepath.Join(base, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(base, "codex-home"))
	t.Setenv("PATH", filepath.Join(base, "bin"))

	f := &evidenceFixture{t: t, root: filepath.Join(base, "source"), dir: filepath.Join(base, "capture"), log: filepath.Join(base, "invocations")}
	t.Setenv("ATO_EVIDENCE_FIXTURE_INVOCATIONS", f.log)
	exe := filepath.Join(base, "bin", "codex")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ATO_EVIDENCE_FIXTURE_INVOCATIONS\"\n" +
		"[ \"$#\" = 1 ] && [ \"$1\" = --version ] || exit 97\nprintf '%s\\n' 'codex synthetic fixture'\n"
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.source = make(map[string]string)
	for name, content := range map[string]string{
		"pyproject.toml":                        "[project]\nname = 'fixture'\n",
		"ato/store.py":                          "pass\n",
		"ato/nested/module.py":                  "# synthetic\n",
		"scripts/check_codex_mcp.py":            "# synthetic script\n",
		"skills/ato/templates/codex-stdio.toml": "# synthetic config\n",
	} {
		writeFixture(t, filepath.Join(f.root, name), content)
		f.source[name] = string(contract.SHA256([]byte(content)))
	}
	f.doc = manifest{
		Baseline:  baseline,
		Source:    f.source,
		Client:    clientIdentity{Version: "codex synthetic fixture", SHA256: string(contract.SHA256([]byte(script)))},
		Artifacts: make(map[string]string),
	}
	return f
}

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *evidenceFixture) verify() error {
	return Verify(f.t.Context(), f.root, f.dir)
}

func (f *evidenceFixture) save() {
	f.t.Helper()
	writeFixture(f.t, filepath.Join(f.dir, "manifest.json"), fixtureJSON(f.t, f.doc))
}

func (f *evidenceFixture) artifact(name, content string) {
	f.t.Helper()
	writeFixture(f.t, filepath.Join(f.dir, name), content)
	f.doc.Artifacts[name] = string(contract.SHA256([]byte(content)))
}

func (f *evidenceFixture) requireInvocations(want string) {
	f.t.Helper()
	data, err := os.ReadFile(f.log)
	if want == "" && errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || string(data) != want {
		f.t.Fatalf("fake client invocations = %q, %v, want %q", data, err, want)
	}
}

func fixtureJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func requireError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
}
