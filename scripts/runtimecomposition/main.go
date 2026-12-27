// Command runtimecomposition checks cross-package construction of runtime.Executor.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	root := "."
	if len(os.Args) > 2 {
		fmt.Fprintln(os.Stderr, "usage: runtimecomposition [root]")
		os.Exit(2)
	}
	if len(os.Args) == 2 {
		root = os.Args[1]
	}
	if err := check(root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type listedPackage struct {
	Dir, ImportPath, Export, ForTest string
	DepOnly                          bool
	GoFiles, CgoFiles                []string
	Deps, Imports                    []string
	TestImports, XTestImports        []string
	TestGoFiles, XTestGoFiles        []string
}

func check(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	runtimeDir := filepath.Join(root, "internal", "core", "runtime")
	cmd := exec.Command("go", "list", "-deps", "-test", "-export", "-json", "./internal/...")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			return fmt.Errorf("list internal packages: %w\n%s", err, failure.Stderr)
		}
		return err
	}

	decoder := json.NewDecoder(bytes.NewReader(out))
	packages := make(map[string]listedPackage)
	testExports := make(map[string]string)
	var paths []string
	runtimePath := ""
	for {
		var p listedPackage
		if err := decoder.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("decode Go package list: %w", err)
		}
		if p.ForTest != "" {
			if path, _, _ := strings.Cut(p.ImportPath, " "); path == p.ForTest {
				testExports[path] = p.Export
			}
			continue
		}
		if strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		packages[p.ImportPath] = p
		if !p.DepOnly {
			paths = append(paths, p.ImportPath)
			if p.Dir == runtimeDir {
				runtimePath = p.ImportPath
			}
		}
	}
	if runtimePath == "" {
		return errors.New("internal/core/runtime package missing from Go package list")
	}

	fset := token.NewFileSet()
	baseImporter := func(path string) (io.ReadCloser, error) {
		return os.Open(packages[path].Export)
	}
	imports := importer.ForCompiler(fset, "gc", baseImporter)

	usesRuntime := func(importPaths []string) bool {
		for _, path := range importPaths {
			if path == runtimePath || slices.Contains(packages[path].Deps, runtimePath) {
				return true
			}
		}
		return false
	}
	slices.Sort(paths)
	var problems []error
	for _, path := range paths {
		p := packages[path]
		// The runtime owns Executor. Check its consumers, including tests.
		if path != runtimePath && (usesRuntime(p.Imports) || usesRuntime(p.TestImports)) {
			names := slices.Concat(p.GoFiles, p.CgoFiles, p.TestGoFiles)
			problems = append(problems, checkPackage(root, p.Dir, path, names, fset, imports, runtimePath))
		}
		if usesRuntime(p.XTestImports) {
			externalImports := imports
			if export := testExports[path]; export != "" {
				externalImports = importer.ForCompiler(fset, "gc", func(importPath string) (io.ReadCloser, error) {
					if importPath == path {
						return os.Open(export)
					}
					return baseImporter(importPath)
				})
			}
			problems = append(problems, checkPackage(root, p.Dir, path+"_test", p.XTestGoFiles, fset, externalImports, runtimePath))
		}
	}
	return errors.Join(problems...)
}

func checkPackage(root, dir, importPath string, names []string, fset *token.FileSet, imports types.Importer, runtimePath string) error {
	var files []*ast.File
	for _, name := range names {
		path := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, file)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Uses:       make(map[*ast.Ident]types.Object),
	}
	conf := types.Config{Importer: imports, FakeImportC: true}
	if _, err := conf.Check(importPath, fset, files, info); err != nil {
		return fmt.Errorf("type-check runtime consumer: %w", err)
	}

	var problems []error
	for _, file := range files {
		position := fset.PositionFor(file.Pos(), false)
		rel, err := filepath.Rel(root, position.Filename)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		problems = append(problems, checkFile(fset, file, rel, info, runtimePath))
	}
	return errors.Join(problems...)
}

func checkFile(fset *token.FileSet, file *ast.File, rel string, info *types.Info, runtimePath string) error {
	// These fixtures swap adapters between runs. Keep checking production
	// files in the same directories and tests in other consumer packages.
	if strings.HasSuffix(rel, "_test.go") {
		switch path.Dir(rel) {
		case "internal/core/runtime", "internal/testkit/integrationtests":
			return nil
		}
	}
	var problems []error
	report := func(node ast.Node, message string) {
		line := fset.PositionFor(node.Pos(), false).Line
		problems = append(problems, fmt.Errorf("%s:%d: %s", rel, line, message))
	}
	write := func(expr ast.Expr) {
		if field := writtenField(expr, info, runtimePath); field != nil {
			report(field, "wire runtime.Executor."+field.Sel.Name+" in host.newExecutor")
		}
	}
	remaining := bootstrapAssignments(rel)
	for _, decl := range file.Decls {
		fn, _ := decl.(*ast.FuncDecl)
		hostFactory := rel == "internal/transport/host/executor.go" && fn != nil && fn.Recv == nil && fn.Name.Name == "newExecutor"
		ast.Inspect(decl, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.CompositeLit:
				if !hostFactory && isExecutor(info.TypeOf(n), runtimePath) {
					report(n, "construct runtime.Executor in host.newExecutor")
				}
			case *ast.AssignStmt:
				if fn != nil && fn.Recv == nil && fn.Name.Name == "Bootstrap" &&
					consumeBootstrapAssignment(fset, n, remaining) {
					break
				}
				for _, lhs := range n.Lhs {
					write(lhs)
				}
			case *ast.RangeStmt:
				write(n.Key)
				write(n.Value)
			case *ast.IncDecStmt:
				write(n.X)
			case *ast.UnaryExpr:
				if n.Op == token.AND {
					write(n.X)
				}
			case *ast.CallExpr:
				if ident, ok := ast.Unparen(n.Fun).(*ast.Ident); ok {
					if builtin, ok := info.Uses[ident].(*types.Builtin); ok && (builtin.Name() == "clear" || builtin.Name() == "delete") {
						write(n.Args[0])
					}
				}
			}
			return true
		})
	}
	return errors.Join(problems...)
}

func isExecutor(t types.Type, runtimePath string) bool {
	if t == nil {
		return false
	}
	named, ok := dereference(t).(*types.Named)
	return ok && named.Obj().Name() == "Executor" && named.Obj().Pkg().Path() == runtimePath
}

func dereference(t types.Type) types.Type {
	t = types.Unalias(t)
	if pointer, ok := t.Underlying().(*types.Pointer); ok {
		return types.Unalias(pointer.Elem())
	}
	return t
}

func writtenField(expr ast.Expr, info *types.Info, runtimePath string) *ast.SelectorExpr {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		if selection := info.Selections[expr]; selection != nil && selection.Kind() == types.FieldVal {
			receiver := selection.Recv()
			indices := selection.Index()
			for _, index := range indices[:len(indices)-1] {
				receiver = dereference(receiver).Underlying().(*types.Struct).Field(index).Type()
			}
			if isExecutor(receiver, runtimePath) {
				return expr
			}
		}
		return writtenField(expr.X, info, runtimePath)
	case *ast.IndexExpr:
		return writtenField(expr.X, info, runtimePath)
	case *ast.StarExpr:
		return writtenField(expr.X, info, runtimePath)
	}
	return nil
}

// Bootstrap completes the wiring after creating the application and opening
// parent storage. Each of these assignments is allowed once.
func bootstrapAssignments(path string) map[string]bool {
	if path != "internal/transport/host/bootstrap.go" {
		return nil
	}
	return map[string]bool{
		"services.Executor.ActionPolicy = cfg.actionPolicy":        true,
		"services.Executor.GuestTestConfigured = cfg.Guest != nil": true,
		"services.Executor.HostCheckLauncher = app.Launcher":       true,
		"services.Executor.ParentStopped = parents.ParentStopped":  true,
	}
}

func consumeBootstrapAssignment(fset *token.FileSet, node *ast.AssignStmt, remaining map[string]bool) bool {
	if len(remaining) == 0 {
		return false
	}
	var formatted bytes.Buffer
	if err := format.Node(&formatted, fset, node); err != nil {
		return false
	}
	text := formatted.String()
	if !remaining[text] {
		return false
	}
	delete(remaining, text)
	return true
}
