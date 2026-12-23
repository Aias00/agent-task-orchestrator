package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckImportsAllowsLegacyAndTestImports(t *testing.T) {
	const module = "example.org/ato"
	root := fixture(t, map[string]string{
		"internal/cluster/queries.go":          "import p `example.org/ato/internal/presentation`",
		"internal/cluster/query_evidence.go":   "import . \"example.org/ato/internal/presentation\"",
		"internal/storage/sqlite/runs_test.go": "import _ \"example.org/ato/internal/transport/auth\"",
		"internal/storage/postgres/queries.go": `import (
			"example.org/ato/internal/presentationextra"
			"example.org/ato/internal/transportation"
			"other.org/internal/transport"
		)
		// import "example.org/ato/internal/presentation"`,
	})
	if err := checkImportsWithLegacy(root, module, map[string][]string{
		"internal/cluster/queries.go":        {"internal/presentation"},
		"internal/cluster/query_evidence.go": {"internal/presentation"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckImportsRejectsUnusedExemptions(t *testing.T) {
	const module = "example.org/ato"
	root := fixture(t, map[string]string{
		"internal/cluster/queries.go": `// import "example.org/ato/internal/presentation"`,
	})
	err := checkImportsWithLegacy(root, module, map[string][]string{
		"internal/cluster/queries.go": {"internal/presentation"},
		"internal/cluster/missing.go": {"internal/presentation"},
	})
	for _, path := range []string{"internal/cluster/queries.go", "internal/cluster/missing.go"} {
		if err == nil || !strings.Contains(err.Error(), path+": unused legacy import exemption") {
			t.Fatalf("missing diagnostic for %s: %v", path, err)
		}
	}
}

func TestCheckImportsRejectsNewProductionEdges(t *testing.T) {
	const module = "example.org/ato"
	for _, test := range []struct {
		path       string
		source     string
		importPath string
	}{
		{"internal/cluster/query_new.go", `import p "example.org/ato/internal/presentation"`, "internal/presentation"},
		{"internal/cluster/queries.go", `import _ "example.org/ato/internal/presentation/execution"`, "internal/presentation/execution"},
		{"internal/storage/sqlite/query_linux.go", "import (\n_ `example.org/ato/internal/transport/auth`\n)", "internal/transport/auth"},
		{"internal/storage/postgres/sub/query.go", `import _ "example.org/ato/internal/\x74ransport"`, "internal/transport"},
		{"internal/runtime/chat.go", `import "example.org/ato/internal/chatbot/adapter"`, "internal/chatbot/adapter"},
		{"internal/gitops/hook.go", `import "example.org/ato/internal/webhook"`, "internal/webhook"},
		{"internal/task/http.go", `import "example.org/ato/internal/transport/http"`, "internal/transport/http"},
		{"internal/contract/runtime.go", `import "example.org/ato/internal/runtime"`, "internal/runtime"},
		{"internal/contract/another.go", `import "example.org/ato/internal/credential"`, "internal/credential"},
	} {
		t.Run(test.path, func(t *testing.T) {
			err := checkImportsWithLegacy(fixture(t, map[string]string{test.path: test.source}), module, nil)
			if err == nil || !strings.Contains(err.Error(), test.path+":") ||
				!strings.Contains(err.Error(), "forbidden direct dependency on "+module+"/"+test.importPath) {
				t.Fatalf("expected diagnostic for %s, got %v", test.importPath, err)
			}
		})
	}
}

func TestCheckImportsRejectsNewLayerEdges(t *testing.T) {
	const module = "example.org/ato"
	for _, test := range []struct {
		path       string
		importPath string
	}{
		{"internal/application/storage.go", "internal/storage/sqlite"},
		{"internal/application/record.go", "internal/storage/record"},
		{"internal/runtime/provider_new.go", "internal/provider"},
		{"internal/task/transport.go", "internal/transport/http"},
		{"internal/parent/presentation.go", "internal/presentation"},
		{"internal/cluster/storage.go", "internal/storage/sqlite"},
		{"internal/projectenv/storage.go", "internal/storage/postgres"},
		{"internal/observer/storage.go", "internal/storage/projectsql"},
		{"internal/storage/record/transport.go", "internal/transport/http"},
		{"internal/storage/projectsql/transport.go", "internal/transport/auth"},
	} {
		t.Run(test.path, func(t *testing.T) {
			source := `import _ "example.org/ato/` + test.importPath + `"`
			err := checkImports(fixture(t, map[string]string{test.path: source}), module)
			if err == nil || !strings.Contains(err.Error(), test.path+":") ||
				!strings.Contains(err.Error(), "forbidden direct dependency on "+module+"/"+test.importPath) {
				t.Fatalf("expected diagnostic for %s, got %v", test.importPath, err)
			}
		})
	}
}

func TestCheckImportsAllowsCompositionRootAndRecordedExceptions(t *testing.T) {
	const module = "example.org/ato"
	root := fixture(t, map[string]string{
		"internal/transport/host/wiring.go": `import (
			"example.org/ato/internal/storage/sqlite"
			"example.org/ato/internal/provider"
		)`,
		"internal/application/team_resources.go": `import "example.org/ato/internal/provider"`,
		"internal/runtime/worker.go":             `import "example.org/ato/internal/provider"`,
		"internal/parent/state.go":               `import "example.org/ato/internal/storage/record"`,
		"internal/cluster/record.go":             `import "example.org/ato/internal/storage/record"`,
	})
	exemptions := map[string][]string{
		"internal/application/team_resources.go": legacyImports["internal/application/team_resources.go"],
		"internal/runtime/worker.go":             legacyImports["internal/runtime/worker.go"],
		"internal/parent/state.go":               legacyImports["internal/parent/state.go"],
	}
	if err := checkImportsWithLegacy(root, module, exemptions); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, sources map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range sourceRoots {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, source := range sources {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package fixture\n"+source+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
