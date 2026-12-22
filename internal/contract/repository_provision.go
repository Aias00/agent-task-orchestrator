package contract

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var managedHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)
var managedPath = regexp.MustCompile(`^/[a-zA-Z0-9_.-]+(/[a-zA-Z0-9_.-]+)*$`)
var managedSSHUser = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
var managedSCP = regexp.MustCompile(`^(?:([A-Za-z0-9_][A-Za-z0-9_.-]*)@)?([A-Za-z0-9][A-Za-z0-9.-]*):(/?[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*)$`)
var managedAlias = regexp.MustCompile(`^managed-[0-9a-f]{48}$`)

// ManagedRemote accepts literal HTTPS and SSH Git URLs and SCP-style SSH
// remotes. Authentication is supplied by the host.
func ManagedRemote(raw string) (string, error) {
	bad := Error(ports.ErrInvalidRepo, nil)
	if len(raw) > 2048 {
		return "", bad
	}
	if !strings.Contains(raw, "://") {
		parts := managedSCP.FindStringSubmatch(raw)
		if parts == nil || !managedRemotePath(parts[3]) || strings.HasPrefix(parts[3], "-") {
			return "", bad
		}
		host := strings.ToLower(parts[2])
		if parts[1] != "" {
			host = parts[1] + "@" + host
		}
		return host + ":" + parts[3], nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.RawPath != "" || u.RawQuery != "" ||
		u.ForceQuery || strings.Contains(raw, "#") || !managedHost.MatchString(u.Hostname()) ||
		!managedPath.MatchString(u.Path) || !managedRemotePath(u.Path) || strings.Contains(raw, "%") {
		return "", bad
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return "", bad
		}
	case "ssh":
		if u.User != nil && !managedSSHUser.MatchString(u.User.String()) {
			return "", bad
		}
	default:
		return "", bad
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", bad
		}
		if !(u.Scheme == "https" && n == 443 || u.Scheme == "ssh" && n == 22) {
			host += ":" + strconv.Itoa(n)
		}
	}
	u.Host = host
	return u.String(), nil
}

func managedRemotePath(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func ManagedRepoAlias(owner ports.PrincipalID, remote string) ports.RepoAlias {
	return ports.RepoAlias("managed-" + string(SHA256([]byte(string(owner) + "\x00" + remote)))[:48])
}

func IsManagedRepoAlias(alias ports.RepoAlias) bool {
	return managedAlias.MatchString(string(alias))
}
