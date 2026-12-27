package gitops

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var (
	deliverySCP     = regexp.MustCompile(`^(?:[A-Za-z0-9_][A-Za-z0-9_.-]*@)?[A-Za-z0-9][A-Za-z0-9.-]*:[A-Za-z0-9_./][A-Za-z0-9_./-]*$`)
	deliveryHost    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	deliverySSHPath = regexp.MustCompile(`^/[A-Za-z0-9_./~-]+$`)
	deliverySSHUser = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// RemoteDeliveryOrigin reads only the primary repository's common Git config.
// Passing the literal URL to Git in an isolated repository bypasses URL rewrites,
// remote-specific commands, worktree config and inherited Git configuration.
func RemoteDeliveryOrigin(ctx context.Context, repo ports.Repository) (ports.SHA256, ports.RemoteDeliveryProbe, error) {
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		return "", nil, err
	}
	dir := string(repo.Key)
	fingerprint := landingOrigin(repo, address, protocol)
	return fingerprint, func(ctx context.Context, source ports.GitOID, ref string) ports.RemoteDeliveryObservation {
		if !contract.ValidRemoteDeliveryRef(ref) {
			return ports.RemoteDeliveryObservation{State: "proof_unavailable", At: time.Now().UTC()}
		}
		return observeRemoteDelivery(ctx, filepath.Join(dir, "objects"), address, protocol, source, ref)
	}, nil
}

func remoteDeliveryEndpoint(ctx context.Context, repo ports.Repository) (string, string, error) {
	bad := contract.Error(ports.ErrInvalidRepo, nil)
	dir := string(repo.Key)
	if !filepath.IsAbs(dir) || !filepath.IsAbs(repo.Root) {
		return "", "", bad
	}
	raw, _, err := gitLimit(ctx, repo.Root, nil, nil, 8192, "config", "--file", filepath.Join(dir, "config"),
		"--no-includes", "--null", "--get-all", "remote.origin.url")
	if err != nil || strings.Count(string(raw), "\x00") != 1 {
		return "", "", bad
	}
	address, protocol := deliveryAddress(repo.Root, strings.TrimSuffix(string(raw), "\x00"))
	if protocol == "" {
		return "", "", bad
	}
	return address, protocol, nil
}

func deliveryAddress(root, address string) (string, string) {
	if address == "" || strings.HasPrefix(address, "-") || strings.Contains(address, "::") ||
		strings.ContainsAny(address, "\\") || strings.ContainsFunc(address, unicode.IsControl) {
		return "", ""
	}
	if !strings.Contains(address, "://") && deliverySCP.MatchString(address) {
		return address, "ssh"
	}
	if !strings.Contains(address, "://") {
		if strings.Contains(address, ":") {
			return "", ""
		}
		if !filepath.IsAbs(address) {
			address = filepath.Join(root, address)
		}
		return filepath.Clean(address), "file"
	}
	u, err := url.Parse(address)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsFunc(u.Path, unicode.IsControl) {
		return "", ""
	}
	switch u.Scheme {
	case "file":
		if u.Host == "" && u.User == nil && filepath.IsAbs(u.Path) {
			return filepath.Clean(u.Path), "file"
		}
	case "https":
		if u.User == nil && deliveryHost.MatchString(u.Hostname()) && u.Path != "" {
			return u.String(), "https"
		}
	case "ssh":
		if deliveryHost.MatchString(u.Hostname()) && u.RawPath == "" && deliverySSHPath.MatchString(u.Path) &&
			(u.User == nil || deliverySSHUser.MatchString(u.User.String())) {
			return u.String(), "ssh"
		}
	}
	return "", ""
}

func observeRemoteDelivery(ctx context.Context, objects, address, protocol string, source ports.GitOID, ref string) ports.RemoteDeliveryObservation {
	result, _ := diagnoseRemoteDelivery(ctx, objects, address, protocol, source, ref)
	return result
}

// diagnoseRemoteDelivery also returns a redacted transport reason for a
// remote_unavailable observation when Git's output identifies one.
func diagnoseRemoteDelivery(ctx context.Context, objects, address, protocol string, source ports.GitOID, ref string) (ports.RemoteDeliveryObservation, string) {
	result := ports.RemoteDeliveryObservation{State: "remote_unavailable", At: time.Now().UTC()}
	if !contract.ValidOID(source) || !contract.ValidLandingBranchRef(ref) {
		result.State = "proof_unavailable"
		return result, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	root, err := os.MkdirTemp("", "ato-remote-delivery-")
	if err != nil {
		return result, ""
	}
	defer os.RemoveAll(root)
	format := "sha1"
	if len(source) == 64 {
		format = "sha256"
	}
	if _, err := git(ctx, root, nil, nil, "init", "--bare", "--template=", "--object-format="+format, "."); err != nil {
		return result, ""
	}
	env := deliveryEnvironment(protocol)
	settings := append([]string{"-c", "http.followRedirects=false", "-c", "fetch.writeCommitGraph=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false"},
		hostDeliverySettings(address, protocol)...)
	var stderr diagnosticBuffer
	seen, code, err := gitLimitStderr(ctx, root, env, nil, 8192, &stderr, append(settings, "ls-remote", "--exit-code", "--refs", "--", address, ref)...)
	result.At = time.Now().UTC()
	if code == 2 {
		result.State = "target_absent"
		return result, ""
	}
	if err != nil {
		return result, diagnoseDelivery(stderr.buf.Bytes())
	}
	// ls-remote treats its pattern as a ref suffix. Select the full ref.
	var head string
	for line := range strings.SplitSeq(string(seen), "\n") {
		if oid, name, _ := strings.Cut(line, "\t"); name == ref {
			if head != "" || !contract.ValidOID(ports.GitOID(oid)) {
				result.State = "proof_unavailable"
				return result, ""
			}
			head = oid
		}
	}
	if head == "" {
		result.State = "target_absent"
		return result, ""
	}
	if len(head) != len(source) {
		result.State = "proof_unavailable"
		return result, ""
	}
	result.Head = ports.GitOID(head)
	// The remote supplies the ref tip. If the primary already has its objects,
	// prove positive ancestry without copying a potentially large repository.
	// Read objects through the temporary repo to avoid local refs and grafts.
	localObjects := append(slices.Clone(gitEnvironment), "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(objects))
	if kind, err := gitText(ctx, root, localObjects, "cat-file", "-t", head); err == nil && kind == "commit" {
		if _, err := git(ctx, root, localObjects, nil, "merge-base", "--is-ancestor", string(source), head); err == nil {
			result.State = "verified"
			return result, ""
		}
	}
	stderr = diagnosticBuffer{}
	_, _, err = gitLimitStderr(ctx, root, env, nil, 64*1024*1024, &stderr, append(settings, "fetch", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance",
		"--", address, ref)...)
	if err != nil {
		return result, diagnoseDelivery(stderr.buf.Bytes())
	}
	fetched, err := gitText(ctx, root, nil, "rev-parse", "--verify", "FETCH_HEAD")
	if err != nil || fetched != head {
		result.State = "proof_unavailable"
		return result, ""
	}
	shallow, err := gitText(ctx, root, nil, "rev-parse", "--is-shallow-repository")
	if err != nil || shallow != "false" {
		result.State = "proof_unavailable"
		return result, ""
	}
	if kind, err := gitText(ctx, root, nil, "cat-file", "-t", head); err != nil || kind != "commit" {
		result.State = "proof_unavailable"
		return result, ""
	}
	// A complete, connected fetch of the branch contains every ancestor.
	// The source need not be present locally after a remote rewrite.
	kind, err := git(ctx, root, nil, []byte(string(source)+"\n"), "cat-file", "--batch-check=%(objecttype)")
	if err == nil && strings.TrimSpace(string(kind)) == string(source)+" missing" {
		result.State = "not_contained"
		return result, ""
	}
	if err != nil || strings.TrimSpace(string(kind)) != "commit" {
		result.State = "proof_unavailable"
		return result, ""
	}
	_, code, err = gitLimit(ctx, root, nil, nil, 1024, "merge-base", "--is-ancestor", string(source), head)
	switch {
	case err == nil:
		result.State = "verified"
	case code == 1:
		result.State = "not_contained"
	default:
		result.State = "proof_unavailable"
	}
	return result, ""
}

func deliveryEnvironment(protocol string) []string {
	env := append(slices.Clone(gitEnvironment), "GIT_ALLOW_PROTOCOL="+protocol)
	if protocol == "ssh" {
		env = append(env, "GIT_SSH_COMMAND=/usr/bin/ssh -F /dev/null -oBatchMode=yes -oStrictHostKeyChecking=yes", "GIT_SSH_VARIANT=ssh")
		if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
			env = append(env, "SSH_AUTH_SOCK="+socket)
		}
	}
	return env
}
