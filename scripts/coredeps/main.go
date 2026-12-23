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
	"strconv"
	"strings"
)

var corePackages = []string{
	"internal/ports", "internal/contract", "internal/task", "internal/parent", "internal/runtime", "internal/application",
	"internal/verification", "internal/gitops",
}

var contractCorePackages = []string{
	"internal/task", "internal/parent", "internal/runtime", "internal/verification", "internal/gitops",
}

var sourceRoots = []string{
	"internal/ports", "internal/contract", "internal/task", "internal/parent", "internal/runtime", "internal/application",
	"internal/verification", "internal/gitops",
	"internal/cluster", "internal/projectenv", "internal/observer", "internal/presentation",
	"internal/storage", "internal/provider", "internal/webhook", "internal/chatbot", "internal/transport",
}

var compositionRoots = []string{"internal/transport/host"}

// Each exception covers one existing file and import pair. The two query
// entries preserve the status and evidence projections from cluster/queries.go.
var legacyImports = map[string][]string{
	// Move the shared credential naming and classification rules into a leaf
	// package before removing this exception.
	"internal/contract/worker_blocker.go":               {"internal/credential"},
	"internal/cluster/acceptance_sources.go":            {"internal/presentation"},
	"internal/cluster/action_items.go":                  {"internal/transport/auth"},
	"internal/cluster/execution_board.go":               {"internal/presentation/execution", "internal/transport/auth"},
	"internal/cluster/execution_board_facts.go":         {"internal/presentation/execution"},
	"internal/cluster/grants.go":                        {"internal/transport/catalog"},
	"internal/cluster/queries.go":                       {"internal/presentation"},
	"internal/cluster/query_evidence.go":                {"internal/presentation"},
	"internal/cluster/rpc.go":                           {"internal/transport/envelope"},
	"internal/cluster/worker_blocker.go":                {"internal/presentation"},
	"internal/storage/sqlite/board_observations.go":     {"internal/presentation/execution"},
	"internal/storage/sqlite/execution_board.go":        {"internal/presentation/execution"},
	"internal/storage/sqlite/execution_board_facts.go":  {"internal/presentation/execution"},
	"internal/storage/sqlite/execution_board_parent.go": {"internal/presentation/execution"},

	// These edges are retained while the existing Core implementation still
	// uses the persistence record helpers and provider implementations directly.
	// Keep each exception attached to one source file so a new edge cannot hide
	// behind a package-wide allowlist.
	"internal/task/action_items.go":                {"internal/storage/record"},
	"internal/runtime/native.go":                   {"internal/provider"},
	"internal/runtime/worker.go":                   {"internal/provider"},
	"internal/application/team_resources.go":       {"internal/provider"},
	"internal/application/team_placement.go":       {"internal/provider"},
	"internal/application/execution_board.go":      {"internal/presentation/execution"},
	"internal/application/team_native.go":          {"internal/storage/record"},
	"internal/application/project_continuation.go": {"internal/storage/record"},
	"internal/application/control.go":              {"internal/storage/record"},
	"internal/parent/worker_activity.go":           {"internal/storage/record"},
	"internal/parent/terminal_cleanup.go":          {"internal/storage/record"},
	"internal/parent/state.go":                     {"internal/storage/record"},
	"internal/parent/service.go":                   {"internal/storage/record"},
	"internal/parent/requirement_coverage.go":      {"internal/storage/record"},
	"internal/parent/readmission.go":               {"internal/storage/record"},
	"internal/parent/pending_acceptance.go":        {"internal/storage/record"},
	"internal/parent/local_driver.go":              {"internal/storage/record"},
	"internal/parent/local.go":                     {"internal/storage/record"},
	"internal/parent/legacy_query.go":              {"internal/storage/record"},
	"internal/parent/host_check.go":                {"internal/storage/record"},
	"internal/parent/graph.go":                     {"internal/storage/record"},
	"internal/parent/git.go":                       {"internal/storage/record"},
	"internal/parent/final_review_evidence.go":     {"internal/storage/record"},
	"internal/parent/engine.go":                    {"internal/storage/record"},
	"internal/parent/dependency_evidence.go":       {"internal/storage/record"},
	"internal/parent/decision.go":                  {"internal/storage/record"},
	"internal/parent/control.go":                   {"internal/storage/record"},
	"internal/parent/conflict_repair.go":           {"internal/storage/record"},
	"internal/parent/cleanup.go":                   {"internal/storage/record"},
	"internal/parent/action_items.go":              {"internal/storage/record"},
	"internal/parent/acceptance_candidate.go":      {"internal/storage/record"},
	"internal/verification/reviews.go":             {"internal/provider"},
	"internal/verification/checks.go":              {"internal/provider"},
	"internal/verification/package.go":             {"internal/provider"},
	"internal/verification/host_check_receipt.go":  {"internal/storage/record"},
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
	return checkImportsWithLegacy(root, module, legacyImports)
}

func checkImportsWithLegacy(root, module string, exemptions map[string][]string) error {
	type edge struct{ file, dependency string }
	unused := make(map[edge]bool)
	for file, deps := range exemptions {
		for _, dep := range deps {
			unused[edge{file, dep}] = true
		}
	}
	var problems []error
	for _, dir := range sourceRoots {
		if _, err := os.Stat(filepath.Join(root, dir)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			problems = append(problems, err)
			continue
		}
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
			if err := checkFile(path, rel, module, func(dependency string) bool {
				key := edge{rel, dependency}
				_, allowed := unused[key]
				if allowed {
					unused[key] = false
				}
				return allowed
			}); err != nil {
				problems = append(problems, err)
			}
			return nil
		})
		if err != nil {
			problems = append(problems, err)
		}
	}
	for rel, deps := range exemptions {
		for _, dep := range deps {
			if unused[edge{rel, dep}] {
				problems = append(problems, fmt.Errorf("%s: unused legacy import exemption for %s", rel, dep))
			}
		}
	}
	return errors.Join(problems...)
}

func checkFile(path, rel, module string, allowed func(string) bool) error {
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
		if !allowed(local) {
			problems = append(problems, fmt.Errorf("%s:%d: forbidden direct dependency on %s", rel, files.Position(spec.Pos()).Line, importPath))
		}
	}
	return errors.Join(problems...)
}

func restrictedImport(source, dependency string) bool {
	if inLayers(source, compositionRoots...) {
		return false
	}

	if inLayers(source, "internal/contract") {
		return inLayers(dependency, contractCorePackages...) ||
			inLayers(dependency, "internal/credential", "internal/application", "internal/cluster",
				"internal/storage", "internal/provider", "internal/observer", "internal/webhook", "internal/chatbot",
				"internal/presentation", "internal/transport")
	}

	if inLayers(source, corePackages...) {
		return inLayers(dependency, "internal/presentation", "internal/transport", "internal/storage",
			"internal/provider", "internal/webhook", "internal/chatbot", "internal/cluster",
			"internal/projectenv", "internal/observer")
	}

	if inLayers(source, "internal/cluster", "internal/projectenv", "internal/observer", "internal/presentation") {
		if concreteStorageImport(dependency) {
			return true
		}
		return inLayers(dependency, "internal/presentation", "internal/transport")
	}

	return inLayers(source, "internal/storage") && inLayers(dependency, "internal/presentation", "internal/transport")
}

func concreteStorageImport(path string) bool {
	return inLayers(path, "internal/storage") && !inLayers(path, "internal/storage/record")
}

func inLayers(path string, layers ...string) bool {
	for _, layer := range layers {
		if path == layer || strings.HasPrefix(path, layer+"/") {
			return true
		}
	}
	return false
}
