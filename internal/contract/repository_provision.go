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
var managedAlias = regexp.MustCompile(`^managed-[0-9a-f]{48}$`)

// ManagedRemote accepts literal Git URLs. SSH uses Git's standard service
// account with host-managed authentication. No URL rewriting is involved.
func ManagedRemote(raw string) (string, error) {
	bad := Error(ports.ErrInvalidRepo, nil)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Opaque != "" || u.RawPath != "" || u.RawQuery != "" ||
		u.ForceQuery || strings.Contains(raw, "#") || !managedHost.MatchString(u.Hostname()) ||
		!managedPath.MatchString(u.Path) || strings.Contains(raw, "%") {
		return "", bad
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", bad
		}
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return "", bad
		}
	case "ssh":
		if u.User != nil && u.User.String() != "git" {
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

func ManagedRepoAlias(owner ports.PrincipalID, remote string) ports.RepoAlias {
	return ports.RepoAlias("managed-" + string(SHA256([]byte(string(owner) + "\x00" + remote)))[:48])
}

func IsManagedRepoAlias(alias ports.RepoAlias) bool {
	return managedAlias.MatchString(string(alias))
}
