package contract

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	maxCheckFiles     = 64
	MaxCheckFileBytes = 1 << 20
)

func validCheckFile(s string) bool {
	return ValidRepositoryFile(s, true)
}

func (c Codec) freezeCheckFiles(ctx context.Context, spec ports.FrozenSpec, declared any) (object, error) {
	paths, ok := textList(declared, maxCheckFiles, validCheckFile, true)
	if !ok {
		return nil, ErrorDetail(invalidSpec, nil, "check_files must contain unique repository-relative file paths.")
	}
	selected := map[string]bool{}
	for _, name := range paths {
		selected[name] = true
	}
	hasCommand := false
	for _, criterion := range spec.Contract.Acceptance {
		for _, argv := range criterion.Checks {
			hasCommand = true
			if name := directCheckFile(argv); name != "" {
				if !validCheckFile(name) {
					return nil, ErrorDetail(invalidSpec, nil, "A direct check entry must use a repository-relative file path.")
				}
				if !selected[name] && goTestInvocation(argv) {
					absent, err := c.baseCheckFileAbsent(ctx, spec, name)
					if err != nil {
						return nil, ErrorDetail(invalidSpec, nil, "Unable to inspect the frozen Git tree for check_files inference.")
					}
					if absent {
						continue
					}
				}
				selected[name] = true
			}
		}
	}
	if err := c.inferNPMCheckFiles(ctx, spec, selected); err != nil {
		return nil, err
	}
	if !hasCommand || len(selected) == 0 || len(selected) > maxCheckFiles {
		return nil, ErrorDetail(invalidSpec, nil, "check_files requires command acceptance and 1 to 64 declared or inferred files.")
	}
	files := make([]any, 0, len(selected))
	for _, name := range slices.Sorted(maps.Keys(selected)) {
		file, err := c.checkFileBlob(ctx, spec, name)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return object{"base_commit": string(spec.Base), "files": files}, nil
}

// inferNPMCheckFiles follows the root npm test script using only files that
// exist in the frozen Git tree. It deliberately accepts a small, explicit set
// of runners and rejects shell indirection that could point at another file.
func (c Codec) inferNPMCheckFiles(ctx context.Context, spec ports.FrozenSpec, selected map[string]bool) error {
	var packageJSON bool
	for _, criterion := range spec.Contract.Acceptance {
		for _, argv := range criterion.Checks {
			if !npmTestInvocation(argv) {
				continue
			}
			packageJSON = true
			selected["package.json"] = true
			if err := c.inferNPMTestScript(ctx, spec, selected); err != nil {
				return err
			}
		}
	}
	if packageJSON {
		selected["package.json"] = true
	}
	return nil
}

func npmTestInvocation(argv []string) bool {
	if len(argv) >= 2 && path.Base(argv[0]) == "npm" && argv[1] == "test" {
		return true
	}
	return len(argv) >= 3 && path.Base(argv[0]) == "npm" && argv[1] == "run" && argv[2] == "test"
}

func (c Codec) inferNPMTestScript(ctx context.Context, spec ports.FrozenSpec, selected map[string]bool) error {
	data, err := c.readBaseFile(ctx, spec, "package.json")
	if err != nil {
		return ErrorDetail(invalidSpec, nil, "npm test inference requires a valid root package.json at base_ref.")
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &pkg) != nil || pkg.Scripts == nil {
		return ErrorDetail(invalidSpec, nil, "npm test inference requires a static root package.json scripts.test entry.")
	}
	if script, ok := pkg.Scripts["test"]; !ok || strings.TrimSpace(script) == "" {
		return ErrorDetail(invalidSpec, nil, "npm test inference requires a static scripts.test entry.")
	}
	files, err := c.baseCheckFiles(ctx, spec)
	if err != nil {
		return err
	}
	for _, name := range []string{"pretest", "test", "posttest"} {
		script, ok := pkg.Scripts[name]
		if !ok || strings.TrimSpace(script) == "" {
			continue
		}
		if err := c.inferTestCommand(ctx, spec, files, pkg.Scripts, name, script, selected, 0, map[string]bool{}); err != nil {
			return err
		}
	}
	return nil
}

type baseCheckFile struct {
	OID  string
	Mode string
}

func (c Codec) baseCheckFiles(ctx context.Context, spec ports.FrozenSpec) (map[string]baseCheckFile, error) {
	out, err := c.git(ctx, spec.Repo.Root, 1<<20, "ls-tree", "-r", "-z", "--full-tree", string(spec.Base))
	if err != nil {
		return nil, ErrorDetail(invalidSpec, nil, "Unable to inspect the frozen Git tree for check_files inference.")
	}
	files := make(map[string]baseCheckFile)
	for _, row := range strings.Split(string(out), "\x00") {
		meta, name, ok := strings.Cut(row, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" || !validCheckFile(name) {
			continue
		}
		files[name] = baseCheckFile{OID: fields[2], Mode: fields[0]}
	}
	return files, nil
}

func (c Codec) readBaseFile(ctx context.Context, spec ports.FrozenSpec, name string) ([]byte, error) {
	oid, err := c.git(ctx, spec.Repo.Root, 4096, "rev-parse", "--verify", "--end-of-options", string(spec.Base)+":"+name)
	if err != nil || !ValidOID(ports.GitOID(strings.TrimSpace(string(oid)))) {
		return nil, Error(invalidSpec, nil)
	}
	return c.git(ctx, spec.Repo.Root, MaxCheckFileBytes+1, "cat-file", "blob", strings.TrimSpace(string(oid)))
}

func (c Codec) inferTestCommand(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, scripts map[string]string, name, command string, selected map[string]bool, depth int, visiting map[string]bool) error {
	if depth > 8 || visiting[name] {
		return ErrorDetail(invalidSpec, nil, "npm test inference found recursive or overly deep scripts.")
	}
	visiting[name] = true
	defer delete(visiting, name)
	command = strings.TrimSpace(command)
	if command == "" || strings.ContainsAny(command, "\r\n;|&`$<>()") || strings.Contains(command, "NODE_OPTIONS") {
		return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely parse dynamic shell syntax.")
	}
	words := strings.Fields(command)
	if len(words) == 0 {
		return ErrorDetail(invalidSpec, nil, "npm test inference found an empty command.")
	}
	for i := range words {
		words[i] = strings.Trim(words[i], "'\"")
	}
	for len(words) > 0 && (strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "./") || words[0] == "cross-env") {
		words = words[1:]
	}
	if len(words) == 0 {
		return ErrorDetail(invalidSpec, nil, "npm test inference found no executable command.")
	}
	commandName := path.Base(words[0])
	if commandName == "npm" || commandName == "yarn" || commandName == "pnpm" {
		if len(words) != 3 || (words[1] != "run" && words[1] != "--silent") {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve this package-manager command.")
		}
		next := words[2]
		if words[1] == "--silent" {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve this package-manager command.")
		}
		script, ok := scripts[next]
		if !ok {
			return ErrorDetail(invalidSpec, nil, "npm test inference references a missing package script.")
		}
		return c.inferTestCommand(ctx, spec, files, scripts, next, script, selected, depth+1, visiting)
	}
	if commandName == "sh" || commandName == "bash" || commandName == "zsh" || commandName == "dash" {
		if len(words) != 2 || strings.HasPrefix(words[1], "-") {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely parse shell options.")
		}
		return c.inferShellFile(ctx, spec, files, scripts, words[1], selected, depth+1, visiting)
	}
	if strings.HasPrefix(words[0], "./") {
		name := strings.TrimPrefix(words[0], "./")
		if err := c.inferPath(ctx, spec, files, name, selected, true); err != nil {
			return err
		}
		if ext := strings.ToLower(path.Ext(name)); ext == ".js" || ext == ".mjs" || ext == ".cjs" {
			return c.inspectJavaScriptInputs(ctx, spec, files, name, selected)
		}
		return c.inferShellFile(ctx, spec, files, scripts, strings.TrimPrefix(words[0], "./"), selected, depth+1, visiting)
	}
	if commandName == "npx" {
		if len(words) < 2 {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot identify the npx runner.")
		}
		words = words[1:]
		commandName = path.Base(words[0])
	}
	if commandName == "true" || commandName == "false" || commandName == ":" {
		return nil
	}
	known := map[string]bool{"node": true, "nodejs": true, "jest": true, "mocha": true, "vitest": true, "ava": true, "tap": true, "karma": true, "c8": true, "nyc": true, "playwright": true, "cypress": true}
	if !known[commandName] {
		return ErrorDetail(invalidSpec, nil, "npm test inference encountered an unknown test runner. Declare check_files explicitly.")
	}
	if err := c.inferRunnerArguments(ctx, spec, files, commandName, words[1:], selected); err != nil {
		return err
	}
	return nil
}

func (c Codec) inferShellFile(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, scripts map[string]string, name string, selected map[string]bool, depth int, visiting map[string]bool) error {
	name = strings.TrimPrefix(name, "./")
	key := "shell:" + name
	if depth > 8 || visiting[key] {
		return ErrorDetail(invalidSpec, nil, "npm test inference found recursive or overly deep shell wrappers.")
	}
	visiting[key] = true
	defer delete(visiting, key)
	if err := c.inferPath(ctx, spec, files, name, selected, true); err != nil {
		return err
	}
	data, err := c.readBaseFile(ctx, spec, name)
	if err != nil || len(data) > MaxCheckFileBytes || strings.ContainsAny(string(data), "$`|&<>();") {
		return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely parse the referenced shell script.")
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "set ") || strings.HasPrefix(line, "export ") {
			if strings.Contains(line, "NODE_OPTIONS") {
				return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely parse dynamic shell syntax.")
			}
			continue
		}
		if strings.HasPrefix(line, ". ") || strings.HasPrefix(line, "source ") {
			words := strings.Fields(line)
			if len(words) != 2 {
				return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve a shell source path.")
			}
			if err := c.inferShellFile(ctx, spec, files, scripts, words[1], selected, depth+1, visiting); err != nil {
				return err
			}
			continue
		}
		if err := c.inferTestCommand(ctx, spec, files, scripts, name+":"+line, line, selected, depth+1, visiting); err != nil {
			return err
		}
	}
	return nil
}

func (c Codec) inferRunnerArguments(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, runner string, args []string, selected map[string]bool) error {
	hasTestSelector := false
	for i := 0; i < len(args); i++ {
		arg := strings.Trim(args[i], "'\"")
		if runner == "node" && (arg == "-e" || arg == "--eval") {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve an evaluated Node.js command.")
		}
		if arg == "--config" || arg == "--require" || arg == "--setupFiles" || arg == "--setupFilesAfterEnv" || arg == "--setup-file" || arg == "--file" {
			if i+1 >= len(args) {
				return ErrorDetail(invalidSpec, nil, "npm test inference found a flag without a static path.")
			}
			i++
			if err := c.inferPath(ctx, spec, files, args[i], selected, true); err != nil {
				return err
			}
			if err := c.inspectConfigInputs(ctx, spec, files, args[i], selected); err != nil {
				return err
			}
			if err := c.inspectJavaScriptInputs(ctx, spec, files, args[i], selected); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(arg, "--config=") {
			config := strings.TrimPrefix(arg, "--config=")
			if err := c.inferPath(ctx, spec, files, config, selected, true); err != nil {
				return err
			}
			if err := c.inspectConfigInputs(ctx, spec, files, config, selected); err != nil {
				return err
			}
			if err := c.inspectJavaScriptInputs(ctx, spec, files, config, selected); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if !isProtectedInputPath(arg) {
			continue
		}
		if err := c.inferPath(ctx, spec, files, arg, selected, false); err != nil {
			return err
		}
		if err := c.inspectJavaScriptInputs(ctx, spec, files, arg, selected); err != nil {
			return err
		}
		hasTestSelector = true
	}
	if !hasTestSelector {
		return c.inferDefaultTestFiles(ctx, spec, files, selected)
	}
	return nil
}

func (c Codec) inspectConfigInputs(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, pattern string, selected map[string]bool) error {
	pattern = strings.TrimPrefix(strings.Trim(strings.TrimSpace(pattern), "'\""), "./")
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if name != pattern && !gitGlobMatch(pattern, name) {
			continue
		}
		if !isConfigPath(name) {
			continue
		}
		data, err := c.readBaseFile(ctx, spec, name)
		if err != nil {
			return ErrorDetail(invalidSpec, nil, "npm test inference could not read a test configuration file.")
		}
		source := string(data)
		if strings.Contains(source, "${") || strings.Contains(source, "process.env") {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve dynamic test configuration.")
		}
		for _, quote := range []byte{'\'', '"', '`'} {
			for offset := 0; offset < len(source); {
				start := strings.IndexByte(source[offset:], quote)
				if start < 0 {
					break
				}
				start += offset + 1
				end := strings.IndexByte(source[start:], quote)
				if end < 0 {
					return ErrorDetail(invalidSpec, nil, "npm test inference found an unterminated test configuration string.")
				}
				value := source[start : start+end]
				value = strings.TrimPrefix(value, "<rootDir>/")
				if isProtectedInputPath(value) {
					if err := c.inferPath(ctx, spec, files, value, selected, false); err != nil {
						return err
					}
				}
				offset = start + end + 1
			}
		}
	}
	return nil
}

func isConfigPath(name string) bool {
	base := strings.ToLower(path.Base(name))
	return strings.HasPrefix(base, ".mocha") || strings.HasPrefix(base, "jest.config") ||
		strings.HasPrefix(base, "vitest.config") || strings.HasPrefix(base, "karma.conf") ||
		strings.HasPrefix(base, "playwright.config") || strings.HasPrefix(base, "cypress.config")
}

func (c Codec) inspectJavaScriptInputs(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, pattern string, selected map[string]bool) error {
	pattern = strings.TrimPrefix(strings.Trim(strings.TrimSpace(pattern), "'\""), "./")
	visiting := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if name != pattern && !gitGlobMatch(pattern, name) && !strings.HasPrefix(name, pattern+"/") {
			continue
		}
		ext := strings.ToLower(path.Ext(name))
		if ext != ".js" && ext != ".mjs" && ext != ".cjs" {
			continue
		}
		if err := c.inspectJavaScriptFile(ctx, spec, files, name, selected, visiting, 0); err != nil {
			return err
		}
	}
	return nil
}

func (c Codec) inspectJavaScriptFile(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, name string, selected map[string]bool, visiting map[string]bool, depth int) error {
	if depth > 16 || visiting[name] {
		return nil
	}
	visiting[name] = true
	defer delete(visiting, name)
	data, err := c.readBaseFile(ctx, spec, name)
	if err != nil {
		return ErrorDetail(invalidSpec, nil, "npm test inference could not read a JavaScript test input.")
	}
	source := string(data)
	if _, ok := findJavaScriptCall(source, 0, "import"); ok {
		return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve dynamic JavaScript imports.")
	}
	for offset := 0; ; {
		open, ok := findJavaScriptCall(source, offset, "require")
		if !ok {
			break
		}
		rest := source[open:]
		value, size, ok := staticJavaScriptString(rest)
		if !ok || !staticJavaScriptCallTail(rest, size) {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve dynamic JavaScript requires.")
		}
		if err := c.inferJavaScriptDependency(ctx, spec, files, name, value, selected, visiting, depth); err != nil {
			return err
		}
		offset = open + size
	}
	for offset := 0; ; {
		at := strings.Index(source[offset:], "from")
		if at < 0 {
			break
		}
		at += offset
		if !javaScriptIdentifierBoundary(source, at, len("from")) {
			offset = at + len("from")
			continue
		}
		valueStart, ok := skipJavaScriptTrivia(source, at+len("from"))
		if !ok {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve dynamic JavaScript imports.")
		}
		lineStart := strings.LastIndex(source[:at], "\n") + 1
		prefix := source[lineStart:at]
		value, size, ok := staticJavaScriptString(source[valueStart:])
		if !ok {
			if strings.Contains(prefix, "import") || strings.Contains(prefix, "export") {
				return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve dynamic JavaScript imports.")
			}
			offset = at + len("from")
			continue
		}
		if err := c.inferJavaScriptDependency(ctx, spec, files, name, value, selected, visiting, depth); err != nil {
			return err
		}
		offset = valueStart + size
	}
	for offset := 0; ; {
		at := strings.Index(source[offset:], "import")
		if at < 0 {
			break
		}
		at += offset
		if !javaScriptIdentifierBoundary(source, at, len("import")) {
			offset = at + len("import")
			continue
		}
		valueStart, ok := skipJavaScriptTrivia(source, at+len("import"))
		if !ok {
			return ErrorDetail(invalidSpec, nil, "npm test inference cannot safely resolve dynamic JavaScript imports.")
		}
		value, size, ok := staticJavaScriptString(source[valueStart:])
		if ok {
			if err := c.inferJavaScriptDependency(ctx, spec, files, name, value, selected, visiting, depth); err != nil {
				return err
			}
			offset = valueStart + size
			continue
		}
		offset = at + len("import")
	}
	return nil
}

func staticJavaScriptString(value string) (string, int, bool) {
	if len(value) < 2 || (value[0] != '\'' && value[0] != '"') {
		return "", 0, false
	}
	quote := value[0]
	for i := 1; i < len(value); i++ {
		if value[i] == '\\' {
			i++
			continue
		}
		if value[i] == quote {
			if i == 1 {
				return "", 0, false
			}
			return value[1:i], i + 1, true
		}
	}
	return "", 0, false
}

func staticJavaScriptCallTail(value string, size int) bool {
	if size <= 0 || size > len(value) {
		return false
	}
	tail, ok := skipJavaScriptTrivia(value, size)
	return ok && tail < len(value) && value[tail] == ')'
}

func javaScriptIdentifierByte(b byte) bool {
	return b == '_' || b == '$' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func javaScriptIdentifierBoundary(source string, at, size int) bool {
	return at >= 0 && at+size <= len(source) && (at == 0 || !javaScriptIdentifierByte(source[at-1])) &&
		(at+size == len(source) || !javaScriptIdentifierByte(source[at+size]))
}

func skipJavaScriptTrivia(source string, at int) (int, bool) {
	for at < len(source) {
		trimmed := strings.TrimLeftFunc(source[at:], unicode.IsSpace)
		at += len(source[at:]) - len(trimmed)
		if !strings.HasPrefix(source[at:], "/*") {
			if strings.HasPrefix(source[at:], "//") {
				if end := strings.IndexByte(source[at:], '\n'); end >= 0 {
					at += end + 1
					continue
				}
				return len(source), true
			}
			return at, true
		}
		end := strings.Index(source[at+2:], "*/")
		if end < 0 {
			return 0, false
		}
		at += end + 4
	}
	return at, true
}

func findJavaScriptCall(source string, offset int, keyword string) (int, bool) {
	for offset < len(source) {
		at := strings.Index(source[offset:], keyword)
		if at < 0 {
			return 0, false
		}
		at += offset
		if javaScriptIdentifierBoundary(source, at, len(keyword)) {
			next, ok := skipJavaScriptTrivia(source, at+len(keyword))
			if ok && next < len(source) && source[next] == '(' {
				return next + 1, true
			}
		}
		offset = at + len(keyword)
	}
	return 0, false
}

func (c Codec) inferJavaScriptDependency(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, parent, raw string, selected map[string]bool, visiting map[string]bool, depth int) error {
	if !strings.HasPrefix(raw, ".") {
		return nil
	}
	base := path.Join(path.Dir(parent), raw)
	base = strings.TrimPrefix(base, "./")
	if !validCheckFile(base) {
		return ErrorDetail(invalidSpec, nil, "npm test inference found an unsafe JavaScript dependency path.")
	}
	candidates := []string{base}
	if path.Ext(base) == "" {
		candidates = append(candidates, base+".js", base+".mjs", base+".cjs", base+".json", path.Join(base, "index.js"), path.Join(base, "index.mjs"), path.Join(base, "index.cjs"))
	}
	resolved := ""
	for _, candidate := range candidates {
		if _, ok := files[candidate]; ok {
			resolved = candidate
			break
		}
	}
	if resolved == "" {
		return ErrorDetail(invalidSpec, nil, "npm test inference referenced a JavaScript dependency absent from base_ref.")
	}
	if !isProtectedInputPath(resolved) {
		return nil
	}
	selected[resolved] = true
	ext := strings.ToLower(path.Ext(resolved))
	if ext == ".js" || ext == ".mjs" || ext == ".cjs" {
		return c.inspectJavaScriptFile(ctx, spec, files, resolved, selected, visiting, depth+1)
	}
	return nil
}

func (c Codec) inferDefaultTestFiles(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, selected map[string]bool) error {
	found := false
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if isProtectedInputPath(name) && !strings.HasPrefix(name, "scripts/") {
			selected[name], found = true, true
			ext := strings.ToLower(path.Ext(name))
			if ext == ".js" || ext == ".mjs" || ext == ".cjs" {
				if err := c.inspectJavaScriptFile(ctx, spec, files, name, selected, map[string]bool{}, 0); err != nil {
					return err
				}
			}
		}
	}
	if !found {
		return ErrorDetail(invalidSpec, nil, "npm test inference could not identify any static test inputs.")
	}
	return nil
}

func (c Codec) inferPath(ctx context.Context, spec ports.FrozenSpec, files map[string]baseCheckFile, raw string, selected map[string]bool, force bool) error {
	raw = strings.Trim(strings.TrimSpace(raw), "'\"")
	raw = strings.TrimPrefix(raw, "./")
	if !validCheckFile(raw) {
		return ErrorDetail(invalidSpec, nil, "npm test inference found an unsafe repository path.")
	}
	found := false
	for _, name := range slices.Sorted(maps.Keys(files)) {
		match := name == raw || strings.HasPrefix(name, raw+"/") || strings.ContainsAny(raw, "*?[") && gitGlobMatch(raw, name)
		if !match || !force && !isProtectedInputPath(name) {
			continue
		}
		selected[name], found = true, true
	}
	if !found {
		return ErrorDetail(invalidSpec, nil, "npm test inference referenced a file that is absent from base_ref.")
	}
	return nil
}

func gitGlobMatch(pattern, name string) bool {
	if len(pattern) > 4096 || len(name) > 4096 {
		return false
	}
	parts, names := strings.Split(pattern, "/"), strings.Split(name, "/")
	if len(parts) > 256 || len(names) > 256 {
		return false
	}
	match := make([][]bool, len(parts)+1)
	for i := range match {
		match[i] = make([]bool, len(names)+1)
	}
	match[len(parts)][len(names)] = true
	for i := len(parts) - 1; i >= 0; i-- {
		for j := len(names); j >= 0; j-- {
			if parts[i] == "**" {
				match[i][j] = match[i+1][j] || j < len(names) && match[i][j+1]
				continue
			}
			if j == len(names) {
				continue
			}
			ok, err := path.Match(parts[i], names[j])
			match[i][j] = err == nil && ok && match[i+1][j+1]
		}
	}
	return match[0][0]
}

func isProtectedInputPath(name string) bool {
	clean := strings.TrimPrefix(name, "./")
	lower := strings.ToLower(clean)
	base := path.Base(lower)
	return strings.HasPrefix(lower, "test/") || strings.HasPrefix(lower, "tests/") || strings.Contains(lower, "/test/") ||
		strings.Contains(lower, "/tests/") || strings.Contains(lower, "/__tests__/") || strings.Contains(lower, "/fixture/") ||
		strings.Contains(lower, "/fixtures/") || strings.HasPrefix(lower, "fixture/") || strings.HasPrefix(lower, "fixtures/") ||
		strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || isConfigPath(clean) || strings.HasPrefix(lower, "scripts/")
}

func directCheckFile(argv []string) string {
	if strings.HasPrefix(argv[0], "./") {
		return argv[0][2:]
	}
	if len(argv) < 2 {
		return ""
	}
	switch path.Base(argv[0]) {
	case "sh", "bash", "dash", "zsh", "python", "python3", "node", "ruby", "perl":
		if !strings.HasPrefix(argv[1], "-") && !strings.HasPrefix(argv[1], "/") {
			return strings.TrimPrefix(argv[1], "./")
		}
	case "npm":
		if len(argv) >= 2 && argv[1] == "test" || len(argv) >= 3 && argv[1] == "run" && argv[2] == "test" {
			return "package.json"
		}
	case "go":
		if goTestInvocation(argv) && !goTestChangesInputs(argv[2:]) {
			return "go.mod"
		}
	}
	return ""
}

func goTestInvocation(argv []string) bool {
	return len(argv) >= 2 && path.Base(argv[0]) == "go" && argv[1] == "test"
}

// goTestBoolFlags are known go test and go build flags that take no value.
var goTestBoolFlags = map[string]bool{
	"a": true, "artifacts": true, "asan": true, "benchmem": true, "buildvcs": true,
	"c": true, "cover": true, "failfast": true, "fullpath": true, "json": true,
	"linkshared": true, "modcacherw": true, "msan": true, "n": true, "race": true,
	"short": true, "trimpath": true, "v": true, "work": true, "x": true,
}

// goTestValueFlags are known go test and go build flags that consume the next
// argument when no "=" value is attached.
var goTestValueFlags = map[string]bool{
	"C": true, "asmflags": true, "bench": true, "benchtime": true,
	"blockprofile": true, "blockprofilerate": true, "buildmode": true,
	"compiler": true, "count": true, "covermode": true, "coverpkg": true,
	"coverprofile": true, "cpu": true, "cpuprofile": true,
	"debug-actiongraph": true, "debug-runtime-trace": true, "debug-trace": true,
	"exec": true, "fuzz": true, "fuzzminimizetime": true, "fuzztime": true,
	"gcflags": true, "gccgoflags": true, "installsuffix": true, "ldflags": true,
	"list": true, "memprofile": true, "memprofilerate": true, "mod": true,
	"modfile": true, "mutexprofile": true, "mutexprofilefraction": true, "o": true,
	"outputdir": true, "overlay": true, "p": true, "parallel": true, "pgo": true,
	"pkgdir": true, "run": true, "shuffle": true, "skip": true, "tags": true,
	"timeout": true, "toolexec": true, "trace": true, "vet": true,
}

func goTestFlagNamed(flags map[string]bool, name string) bool {
	if base, ok := strings.CutPrefix(name, "test."); ok {
		name = base
	}
	return flags[name]
}

// goTestFlagName accepts only one or two leading dashes, matching cmd/go's flag parser.
func goTestFlagName(arg string) (name string, hasValue, ok bool) {
	if strings.HasPrefix(arg, "--") {
		arg = arg[1:]
	}
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' || arg[1] == '=' {
		return "", false, false
	}
	name, _, hasValue = strings.Cut(arg[1:], "=")
	return name, hasValue, true
}

// goTestChangesInputs reports flags that move the module root or replace module
// inputs, so inferring the repository-root go.mod would freeze the wrong file.
// Parsing stops at "--" and at the -args/--args test-argument boundary.
func goTestChangesInputs(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-args" || arg == "--args" {
			return false
		}
		name, hasValue, ok := goTestFlagName(arg)
		if !ok {
			continue
		}
		if name == "C" || name == "modfile" || name == "overlay" {
			return true
		}
		if hasValue || goTestFlagNamed(goTestBoolFlags, name) {
			continue
		}
		if goTestFlagNamed(goTestValueFlags, name) && i+1 < len(args) {
			i++
		}
	}
	return false
}

// baseCheckFileAbsent reports whether name is genuinely absent from the frozen
// base tree. Present non-regular entries still go through checkFileBlob.
func (c Codec) baseCheckFileAbsent(ctx context.Context, spec ports.FrozenSpec, name string) (bool, error) {
	entry, err := c.git(ctx, spec.Repo.Root, 4096, "ls-tree", "-z", "--full-tree", string(spec.Base), "--", ":(literal)"+name)
	if err != nil {
		return false, err
	}
	return len(entry) == 0, nil
}

// baseCheckFileEntry resolves one regular blob in the frozen base tree.
func (c Codec) baseCheckFileEntry(ctx context.Context, spec ports.FrozenSpec, name string) (baseCheckFile, bool, error) {
	entry, err := c.git(ctx, spec.Repo.Root, 4096, "ls-tree", "-z", "--full-tree", string(spec.Base), "--", ":(literal)"+name)
	if err != nil {
		return baseCheckFile{}, false, err
	}
	meta, found, ok := strings.Cut(string(entry), "\t")
	fields := strings.Fields(meta)
	if !ok || found != name+"\x00" || len(fields) != 3 ||
		(fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" || !ValidOID(ports.GitOID(fields[2])) {
		return baseCheckFile{}, false, nil
	}
	return baseCheckFile{OID: fields[2], Mode: fields[0]}, true, nil
}

func (c Codec) checkFileBlob(ctx context.Context, spec ports.FrozenSpec, name string) (object, error) {
	bad := ErrorDetail(invalidSpec, nil, "Check file must be a regular Git file at the frozen base, at most 1 MiB: "+name)
	// Literal pathspec and exact pathname comparison exclude trees, symlinks
	// and submodule traversal. The full commit disables ref movement.
	file, found, err := c.baseCheckFileEntry(ctx, spec, name)
	if err != nil || !found {
		return nil, bad
	}
	data, err := c.git(ctx, spec.Repo.Root, MaxCheckFileBytes+1, "cat-file", "blob", file.OID)
	if err != nil || len(data) > MaxCheckFileBytes {
		return nil, bad
	}
	return object{"path": name, "sha256": string(SHA256(data)), "mode": file.Mode}, nil
}

func ReadCheckFileManifest(data ports.JSONDocument) (*ports.FrozenCheckFiles, error) {
	raw, err := parseObject(data, ports.ErrStateCorrupt)
	if err != nil {
		return nil, err
	}
	return readCheckFiles(raw)
}

func readCheckFiles(v any) (*ports.FrozenCheckFiles, error) {
	bad := Error(ports.ErrStateCorrupt, nil)
	doc, _ := v.(object)
	if !hasFields(doc, []string{"base_commit", "files"}, nil) {
		return nil, bad
	}
	base, _ := doc["base_commit"].(string)
	files, ok := doc["files"].([]any)
	if !ValidOID(ports.GitOID(base)) || !ok || len(files) == 0 || len(files) > maxCheckFiles {
		return nil, bad
	}
	out := &ports.FrozenCheckFiles{Base: ports.GitOID(base)}
	last := ""
	for _, row := range files {
		entry, _ := row.(object)
		name, _ := entry["path"].(string)
		mode, _ := entry["mode"].(string)
		hash, _ := entry["sha256"].(string)
		if !hasFields(entry, []string{"path", "mode", "sha256"}, nil) || !validCheckFile(name) ||
			name <= last || (mode != "100644" && mode != "100755") || !ValidSHA(ports.SHA256(hash)) {
			return nil, bad
		}
		out.Files = append(out.Files, ports.FrozenCheckFile{Path: name, Mode: mode, Digest: ports.SHA256(hash)})
		last = name
	}
	digest, err := Digest(doc)
	out.Digest = digest
	return out, err
}

func addCheckFilesPreview(doc object, spec ports.FrozenSpec) {
	if m := spec.CheckFiles; m != nil {
		doc["check_files"] = CheckFilesView(m)
	}
}

// CheckFilesView exposes selected coverage without publishing file contents.
func CheckFilesView(m *ports.FrozenCheckFiles) map[string]any {
	files := make([]object, 0, len(m.Files))
	for _, file := range m.Files {
		files = append(files, object{"path": file.Path, "mode": file.Mode, "sha256": file.Digest})
	}
	return object{"manifest_sha256": m.Digest, "base_commit": m.Base, "files": files, "coverage": "selected_files_only"}
}
