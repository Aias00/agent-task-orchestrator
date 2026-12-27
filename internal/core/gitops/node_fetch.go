package gitops

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// FetchNodeBase downloads objects from a host-configured remote without writing
// refs, FETCH_HEAD, or the worktree. The caller bounds the fetch and resolves
// the returned object to a commit before freezing the task.
// missing is true only for a successful lookup that rules out an explicitly
// selected remote branch. A failed probe still permits offline resolution.
func FetchNodeBase(ctx context.Context, repo ports.Repository, remote, ref string, executor ports.Exec) (commit ports.GitOID, missing bool) {
	return fetchNodeBase(remote, ref, func(stdin []byte, args ...string) ([]byte, bool) {
		return runFetchGit(ctx, repo, remote, executor, stdin, args...)
	})
}

func FetchManagedNodeBase(ctx context.Context, repo ports.Repository, ref string, executor ports.Exec) (commit ports.GitOID, missing bool) {
	address, protocol, err := managedRepositoryEndpoint(ctx, repo)
	if err != nil {
		return "", false
	}
	format, err := gitText(ctx, repo.Root, nil, "rev-parse", "--show-object-format")
	if err != nil || format != "sha1" && format != "sha256" {
		return "", false
	}
	dir, err := initDeliveryRepository(ctx, format)
	if err != nil {
		return "", false
	}
	defer os.RemoveAll(dir)
	env := append(deliveryEnvironment(protocol), "GIT_OBJECT_DIRECTORY="+filepath.Join(string(repo.Key), "objects"))
	options := []string{"/usr/bin/git", "-C", dir, "-c", "http.followRedirects=false", "-c", "remote.origin.url=" + address,
		"-c", "remote.origin.followRemoteHEAD=never", "-c", "core.hooksPath=/dev/null", "-c", "credential.interactive=false"}
	return fetchNodeBase("origin", ref, func(stdin []byte, args ...string) ([]byte, bool) {
		return executeFetch(ctx, executor, env, stdin, append(options, args...))
	})
}

type fetchGit func(stdin []byte, args ...string) ([]byte, bool)

func fetchNodeBase(remote, ref string, run fetchGit) (commit ports.GitOID, missing bool) {
	oid := ports.GitOID(ref)
	if !contract.ValidOID(oid) {
		name, tracking := remoteBaseName(remote, ref)
		if name == "" {
			return "", false
		}
		lines, ok := run(nil, "ls-remote", "--", remote, name)
		if !ok {
			return "", false
		}
		oid = ""
		for line := range strings.Lines(string(lines)) {
			hash, advertised, _ := strings.Cut(strings.TrimSpace(line), "\t")
			if advertised == name && contract.ValidOID(ports.GitOID(hash)) {
				oid = ports.GitOID(hash)
				break
			}
		}
		if oid == "" {
			return "", tracking
		}
	}
	if fetchBase(remote, oid, run) {
		return oid, false
	}
	return "", false
}

func remoteBaseName(remote, ref string) (name string, tracking bool) {
	if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/") {
		return ref, false
	}
	for _, namespace := range []string{"refs/remotes/", "remotes/", ""} {
		if namespace == "" && strings.HasPrefix(ref, "refs/") {
			break
		}
		if branch, ok := strings.CutPrefix(ref, namespace+remote+"/"); ok {
			if branch == "HEAD" {
				return branch, true
			}
			return "refs/heads/" + branch, true
		}
	}
	switch {
	case strings.HasPrefix(ref, "refs/"):
		return "", false
	case ref == "HEAD":
		return ref, false
	default:
		return "refs/heads/" + ref, false
	}
}

func runFetchGit(ctx context.Context, repo ports.Repository, remote string, executor ports.Exec, stdin []byte, args ...string) ([]byte, bool) {
	options := []string{"/usr/bin/git", "-C", repo.Root, "--git-dir=" + string(repo.Key), "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "remote." + remote + ".followRemoteHEAD=never", "-c", "credential.interactive=false"}
	env := []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/usr/bin/false", "GIT_SSH_COMMAND=ssh -o BatchMode=yes", "GIT_NO_LAZY_FETCH=1",
		"GIT_ALLOW_PROTOCOL=file:http:https:ssh:git"}
	return executeFetch(ctx, executor, env, stdin, append(options, args...))
}

func executeFetch(ctx context.Context, executor ports.Exec, env []string, stdin []byte, argv []string) ([]byte, bool) {
	out, err := executor.Run(ctx, ports.ExecRequest{Role: ports.ProcessProbe, Argv: argv,
		Directory: "/", Stdin: stdin, NewSession: true, MaxOutputBytes: 1 << 20, Env: env}, ports.ExecHooks{})
	return out.Stdout, err == nil && !out.Truncated && out.ExitCode != nil && *out.ExitCode == 0
}

func fetchBase(remote string, oid ports.GitOID, run fetchGit) bool {
	// Empty refmap and source-only refspecs bypass the remote's configured
	// destinations, including mirror mappings. Do not write FETCH_HEAD.
	fetch := []string{"fetch", "--quiet", "--no-tags", "--no-prune", "--no-recurse-submodules", "--no-auto-maintenance",
		"--no-write-commit-graph", "--no-write-fetch-head", "--refmap="}
	if _, ok := run(nil, append(fetch, "--", remote, string(oid))...); ok {
		return true
	}
	// Some servers only allow fetching advertised branch tips. Fetch those
	// by name so an ancestor needed for validation is also brought in.
	refs, ok := run(nil, "ls-remote", "--heads", "--", remote)
	if !ok {
		return false
	}
	var sources bytes.Buffer
	for line := range strings.Lines(string(refs)) {
		hash, ref, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok || !contract.ValidOID(ports.GitOID(hash)) || !strings.HasPrefix(ref, "refs/heads/") || strings.ContainsAny(ref, ":*\r\n\x00") {
			return false
		}
		sources.WriteString(ref + "\n")
	}
	if sources.Len() == 0 {
		return false
	}
	_, ok = run(sources.Bytes(), append(fetch, "--stdin", "--", remote)...)
	return ok
}
