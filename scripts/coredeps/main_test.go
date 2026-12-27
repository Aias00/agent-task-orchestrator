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
		"internal/controlplane/cluster/queries.go":        "import p `example.org/ato/internal/controlplane/presentation`",
		"internal/controlplane/cluster/query_evidence.go": "import . \"example.org/ato/internal/controlplane/presentation\"",
		"internal/infra/storage/sqlite/runs_test.go":      "import _ \"example.org/ato/internal/transport/auth\"",
		"internal/infra/storage/postgres/queries.go": `import (
			"example.org/ato/internal/controlplane/presentationextra"
			"example.org/ato/internal/transportation"
			"other.org/internal/transport"
		)
		// import "example.org/ato/internal/controlplane/presentation"`,
	})
	if err := checkImportsWithLegacy(root, module, map[string][]string{
		"internal/controlplane/cluster/queries.go":        {"internal/controlplane/presentation"},
		"internal/controlplane/cluster/query_evidence.go": {"internal/controlplane/presentation"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckImportsRejectsUnusedExemptions(t *testing.T) {
	const module = "example.org/ato"
	root := fixture(t, map[string]string{
		"internal/controlplane/cluster/queries.go": `// import "example.org/ato/internal/controlplane/presentation"`,
	})
	err := checkImportsWithLegacy(root, module, map[string][]string{
		"internal/controlplane/cluster/queries.go": {"internal/controlplane/presentation"},
		"internal/controlplane/cluster/missing.go": {"internal/controlplane/presentation"},
	})
	for _, path := range []string{"internal/controlplane/cluster/queries.go", "internal/controlplane/cluster/missing.go"} {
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
		{"internal/controlplane/cluster/query_new.go", `import p "example.org/ato/internal/controlplane/presentation"`, "internal/controlplane/presentation"},
		{"internal/controlplane/cluster/queries.go", `import _ "example.org/ato/internal/controlplane/presentation/execution"`, "internal/controlplane/presentation/execution"},
		{"internal/infra/storage/sqlite/query_linux.go", "import (\n_ `example.org/ato/internal/transport/auth`\n)", "internal/transport/auth"},
		{"internal/infra/storage/postgres/sub/query.go", `import _ "example.org/ato/internal/\x74ransport"`, "internal/transport"},
		{"internal/core/runtime/chat.go", `import "example.org/ato/internal/webhook/adapter"`, "internal/webhook/adapter"},
		{"internal/core/gitops/hook.go", `import "example.org/ato/internal/webhook"`, "internal/webhook"},
		{"internal/core/task/http.go", `import "example.org/ato/internal/transport/http"`, "internal/transport/http"},
		{"internal/core/contract/runtime.go", `import "example.org/ato/internal/core/runtime"`, "internal/core/runtime"},
		{"internal/core/contract/another.go", `import "example.org/ato/internal/infra/credential"`, "internal/infra/credential"},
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
		{"internal/core/application/storage.go", "internal/infra/storage/sqlite"},
		{"internal/core/application/record.go", "internal/infra/storage/record"},
		{"internal/core/runtime/provider_new.go", "internal/infra/provider"},
		{"internal/core/task/transport.go", "internal/transport/http"},
		{"internal/core/parent/presentation.go", "internal/controlplane/presentation"},
		{"internal/controlplane/cluster/storage.go", "internal/infra/storage/sqlite"},
		{"internal/controlplane/projectenv/storage.go", "internal/infra/storage/postgres"},
		{"internal/controlplane/observer/storage.go", "internal/infra/storage/projectsql"},
		{"internal/infra/storage/record/transport.go", "internal/transport/http"},
		{"internal/infra/storage/projectsql/transport.go", "internal/transport/auth"},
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
			"example.org/ato/internal/infra/storage/sqlite"
			"example.org/ato/internal/infra/provider"
		)`,
		"internal/core/application/team_resources.go": `import "example.org/ato/internal/infra/provider"`,
		"internal/core/runtime/worker.go":             `import "example.org/ato/internal/infra/provider"`,
		"internal/core/parent/state.go":               `import "example.org/ato/internal/infra/storage/record"`,
		"internal/controlplane/cluster/record.go":     `import "example.org/ato/internal/infra/storage/record"`,
	})
	exemptions := map[string][]string{
		"internal/core/application/team_resources.go": legacyImports["internal/core/application/team_resources.go"],
		"internal/core/runtime/worker.go":             legacyImports["internal/core/runtime/worker.go"],
		"internal/core/parent/state.go":               legacyImports["internal/core/parent/state.go"],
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
