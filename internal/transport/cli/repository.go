package cli

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
	"golang.org/x/sys/unix"
)

// Registration is a host operation. Workbench can only refresh the caller's
// existing grants, never supply a path to the server or edit a principal.
func runRepository(ctx context.Context, opts Options, args []string) int {
	if len(args) == 0 || args[0] != "add" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Expected ato repository add --help.", nil))
	}
	fs := flag.NewFlagSet("ato repository add", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	path := fs.String("config", "", "absolute path to the standalone server configuration")
	alias := fs.String("alias", "", "new repository alias")
	root := fs.String("repo", "", "primary Git checkout root")
	confirm := fs.Bool("confirm", false, "save the verified mapping without granting access")
	if err := fs.Parse(args[1:]); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 || !filepath.IsAbs(*path) || *root == "" || !contract.ValidAlias(*alias) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Provide --config ABSOLUTE_PATH, --repo ROOT and --alias NAME (1-64 ASCII letters, digits, _ or -, starting with a letter or digit).", nil))
	}
	if err := addRepository(ctx, *path, *alias, *root, *confirm); err != nil {
		return emit(opts, envelope.Fail(err.Code, err.Message, nil))
	}
	next := "Run again with --confirm to save this mapping."
	if *confirm {
		next = "Grant access separately in principals, then restart ato serve."
	}
	return emitValue(opts, map[string]any{"alias": *alias, "saved": *confirm, "next_step": next}, nil)
}

func addRepository(ctx context.Context, path, alias, root string, confirm bool) *ports.APIError {
	bad := &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "Check the standalone configuration and the service account's credentials and file permissions."}
	file, err := openRegularNoFollow(path)
	if err != nil {
		return bad
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 || unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return bad
	}
	original, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil || int64(len(original)) != info.Size() {
		return bad
	}
	cfg, err := LoadServerConfig(ctx, path)
	if err != nil {
		return bad
	}
	if _, exists := cfg.Repositories[ports.RepoAlias(alias)]; exists {
		return &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "Repository alias already registered. Choose a different alias."}
	}
	codec := contract.Codec{Exec: platform.Executor{}}
	repo, err := codec.ResolveRepository(ctx, root)
	abs, absErr := filepath.Abs(root)
	real, realErr := filepath.EvalSymlinks(abs)
	if err != nil || absErr != nil || realErr != nil || real != repo.Root {
		return &ports.APIError{Code: ports.ErrInvalidRepo, Message: "Use a primary Git checkout root accessible to the ATO service account."}
	}
	for _, registered := range cfg.Repositories {
		if registered.Root == repo.Root {
			return &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "This checkout is already registered. Request access to its existing alias."}
		}
	}
	// Keep all other settings, including optional fields and path spellings.
	doc, err := validate.StrictObject(original)
	if err != nil {
		return bad
	}
	for key := range doc {
		if key != "repositories" && strings.EqualFold(key, "repositories") {
			return bad
		}
	}
	repos, _ := doc["repositories"].(map[string]any)
	if repos == nil {
		repos = make(map[string]any)
		doc["repositories"] = repos
	}
	repos[alias] = repo.Root
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil || len(raw)+1 > 65536 {
		return &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "Updated configuration must fit within 64 KiB."}
	}
	if !confirm {
		return nil
	}
	return saveRepositoryConfig(ctx, path, info, raw)
}

func saveRepositoryConfig(ctx context.Context, path string, info os.FileInfo, raw []byte) *ports.APIError {
	bad := &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "Cannot save the mapping. Use a writable, service-owned configuration file and directory."}
	stat := info.Sys().(*syscall.Stat_t)
	if int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 || info.Mode().Perm()&0200 == 0 {
		return bad
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ato-repository-*")
	if err != nil {
		return bad
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(raw, '\n'))
	if err != nil || tmp.Sync() != nil {
		tmp.Close()
		return bad
	}
	if tmp.Close() != nil {
		return bad
	}
	if _, err := LoadServerConfig(ctx, tmp.Name()); err != nil {
		return bad
	}

	// Cooperating writers hold the old inode locked until rename. Also reject
	// replacement or in-place edits by other tools during Git validation.
	if os.Chown(tmp.Name(), -1, int(stat.Gid)) != nil || os.Chmod(tmp.Name(), info.Mode().Perm()) != nil {
		return bad
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, current) || info.Mode() != current.Mode() ||
		!info.ModTime().Equal(current.ModTime()) || info.Size() != current.Size() {
		return &ports.APIError{Code: ports.ErrBindingChanged, Message: "Configuration changed. Review it and retry."}
	}
	if ctx.Err() != nil || os.Rename(tmp.Name(), path) != nil {
		return bad
	}
	return nil
}
