// Command coredeps checks the direct imports of production source files.
package main

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

var corePackages = []string{
	"internal/task", "internal/parent", "internal/runtime", "internal/verification", "internal/gitops",
}

var guardedPackages = append([]string{
	"internal/cluster", "internal/storage/sqlite", "internal/storage/postgres", "internal/contract",
}, corePackages...)

// Each exception covers one existing file and import pair. The two query
// entries preserve the status and evidence projections from cluster/queries.go.
var legacyImports = map[string][]string{
	// Move the shared credential naming and classification rules into a leaf
	// package before removing these two exceptions.
	"internal/contract/results.go":                      {"internal/credential"},
	"internal/contract/worker_blocker.go":               {"internal/credential"},
	"internal/cluster/acceptance_sources.go":            {"internal/presentation"},
	"internal/cluster/action_items.go":                  {"internal/transport/auth"},
	"internal/cluster/execution_board.go":               {"internal/presentation", "internal/presentation/execution", "internal/transport/auth"},
	"internal/cluster/execution_board_facts.go":         {"internal/presentation", "internal/presentation/execution"},
	"internal/cluster/grants.go":                        {"internal/transport/catalog"},
	"internal/cluster/queries.go":                       {"internal/presentation"},
	"internal/cluster/query_evidence.go":                {"internal/presentation"},
	"internal/cluster/rpc.go":                           {"internal/transport/envelope"},
	"internal/cluster/run_timeline.go":                  {"internal/presentation"},
	"internal/cluster/worker_blocker.go":                {"internal/presentation"},
	"internal/storage/sqlite/board_observations.go":     {"internal/presentation/execution"},
	"internal/storage/sqlite/execution_board.go":        {"internal/presentation/execution"},
	"internal/storage/sqlite/execution_board_facts.go":  {"internal/presentation/execution"},
	"internal/storage/sqlite/execution_board_parent.go": {"internal/presentation/execution"},
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: coredeps MODULE")
		os.Exit(2)
	}
	if err := checkImports(".", os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func checkImports(root, module string) error {
	var problems []error
	for _, dir := range guardedPackages {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if err := checkFile(path, rel, module); err != nil {
				problems = append(problems, err)
			}
			return nil
		})
		if err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func checkFile(path, rel, module string) error {
	files := token.NewFileSet()
	// Inspect imports regardless of the CI host's GOOS, GOARCH or build tags.
	file, err := parser.ParseFile(files, path, nil, parser.ImportsOnly)
	if err != nil {
		return err
	}
	var problems []error
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}
		local, ok := strings.CutPrefix(importPath, module+"/")
		if !ok || !restrictedImport(rel, local) {
			continue
		}
		if !slices.Contains(legacyImports[rel], local) {
			problems = append(problems, fmt.Errorf("%s:%d: forbidden direct dependency on %s", rel, files.Position(spec.Pos()).Line, importPath))
		}
	}
	return errors.Join(problems...)
}

func restrictedImport(source, dependency string) bool {
	if inLayers(dependency, "internal/presentation", "internal/transport") {
		return true
	}
	if inLayers(source, "internal/contract") {
		return inLayers(dependency, corePackages...) ||
			inLayers(dependency, "internal/credential", "internal/application", "internal/cluster",
				"internal/storage", "internal/provider", "internal/observer", "internal/webhook", "internal/chatbot")
	}
	return inLayers(source, corePackages...) && inLayers(dependency, "internal/webhook", "internal/chatbot")
}

func inLayers(path string, layers ...string) bool {
	for _, layer := range layers {
		if path == layer || strings.HasPrefix(path, layer+"/") {
			return true
		}
	}
	return false
}
