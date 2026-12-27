package contract

import (
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
		if blockedManagedHost(host) {
			return "", bad
		}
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
	if blockedManagedHost(host) {
		return "", bad
	}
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

func blockedManagedHost(host string) bool {
	canonicalHost := strings.TrimRight(host, ".")
	if ips := managedIPv4Candidates(canonicalHost); len(ips) > 0 {
		for _, ip := range ips {
			if blockedManagedIP(ip) {
				return true
			}
		}
		return false
	}
	ip := net.ParseIP(canonicalHost)
	if ip == nil {
		return strings.EqualFold(canonicalHost, "localhost")
	}
	return blockedManagedIP(ip)
}

func blockedManagedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsPrivate()
}

// managedIPv4Candidates recognizes the alternate numeric IPv4 forms accepted
// by common URL and socket parsers, including single-number, hexadecimal, and
// shortened dotted forms. Leading-zero components are checked as both decimal
// and octal because their interpretation differs across parsers.
func managedIPv4Candidates(host string) []net.IP {
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil
	}
	values := make([][]uint64, len(parts))
	for i, part := range parts {
		if part == "" {
			return nil
		}
		parsed := make([]uint64, 0, 2)
		if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
			value, err := strconv.ParseUint(part[2:], 16, 32)
			if err != nil || part[2:] == "" {
				return nil
			}
			parsed = append(parsed, value)
		} else {
			decimalValue, decimalErr := strconv.ParseUint(part, 10, 64)
			if decimalErr == nil && decimalValue <= 0xffffffff {
				parsed = append(parsed, decimalValue)
			}
			if len(part) > 1 && part[0] == '0' {
				if octal, octalErr := strconv.ParseUint(part[1:], 8, 32); octalErr == nil && (decimalErr != nil || octal != decimalValue) {
					parsed = append(parsed, octal)
				}
			}
			if len(parsed) == 0 {
				return nil
			}
		}
		values[i] = parsed
	}

	var candidates []net.IP
	var appendCandidates func(int, uint32)
	appendCandidates = func(index int, value uint32) {
		if index == len(values) {
			candidates = append(candidates, net.IPv4(byte(value>>24), byte(value>>16), byte(value>>8), byte(value)))
			return
		}
		for _, part := range values[index] {
			var next uint32
			switch len(values) {
			case 1:
				if part > 0xffffffff {
					continue
				}
				next = uint32(part)
			case 2:
				if (index == 0 && part > 0xff) || (index == 1 && part > 0xffffff) {
					continue
				}
				next = (value << 24) | uint32(part)
			case 3:
				if (index < 2 && part > 0xff) || (index == 2 && part > 0xffff) {
					continue
				}
				if index == 2 {
					next = (value << 16) | uint32(part)
				} else {
					next = (value << 8) | uint32(part)
				}
			case 4:
				if part > 0xff {
					continue
				}
				next = (value << 8) | uint32(part)
			}
			appendCandidates(index+1, next)
		}
	}
	appendCandidates(0, 0)
	return candidates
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
