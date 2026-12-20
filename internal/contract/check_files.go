package contract

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"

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
				selected[name] = true
			}
		}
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
		if len(argv) == 2 && argv[1] == "test" || len(argv) == 3 && argv[1] == "run" && argv[2] == "test" {
			return "package.json"
		}
	}
	return ""
}

func (c Codec) checkFileBlob(ctx context.Context, spec ports.FrozenSpec, name string) (object, error) {
	bad := ErrorDetail(invalidSpec, nil, "Check file must be a regular Git file at the frozen base, at most 1 MiB: "+name)
	// Literal pathspec and exact pathname comparison exclude trees, symlinks
	// and submodule traversal. The full commit disables ref movement.
	entry, err := c.git(ctx, spec.Repo.Root, 4096, "ls-tree", "-z", "--full-tree", string(spec.Base), "--", ":(literal)"+name)
	meta, found, ok := strings.Cut(string(entry), "\t")
	fields := strings.Fields(meta)
	if err != nil || !ok || found != name+"\x00" || len(fields) != 3 ||
		(fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" || !ValidOID(ports.GitOID(fields[2])) {
		return nil, bad
	}
	data, err := c.git(ctx, spec.Repo.Root, MaxCheckFileBytes+1, "cat-file", "blob", fields[2])
	if err != nil || len(data) > MaxCheckFileBytes {
		return nil, bad
	}
	return object{"path": name, "sha256": string(SHA256(data)), "mode": fields[0]}, nil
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
