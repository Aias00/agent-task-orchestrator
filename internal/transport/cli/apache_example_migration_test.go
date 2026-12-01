package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
)

func TestColocatedApacheRoutesAndHostPolicy(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "cluster", "colocated-httpd.conf"))
	if err != nil {
		t.Fatal(err)
	}
	var routes [][]string
	var listeners, hostPolicy []string
	var directives []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		switch fields[0] {
		case "Listen":
			listeners = append(listeners, line)
		case "Require":
			hostPolicy = append(hostPolicy, line)
		case "ProxyPass", "ProxyPassMatch":
			routes = append(routes, fields)
		default:
			directives = append(directives, line)
		}
	}
	if !slices.Equal(listeners, []string{"Listen 127.0.0.1:8765"}) || !slices.Contains(hostPolicy, `Require expr "%{HTTP_HOST} == '127.0.0.1:8765'"`) ||
		!slices.Contains(directives, "ProxyPreserveHost On") || !slices.Contains(directives, "ProxyRequests Off") {
		t.Fatal("loopback listener, Host allowlist or proxy flags changed")
	}
	if len(routes) != 3 {
		t.Fatalf("route order: %v", routes)
	}
	for i, name := range []string{"node", "cluster", "standalone"} {
		fields := routes[i]
		if len(fields) != 3 || !strings.Contains(fields[2], "/"+name+"/http.sock|") {
			t.Fatalf("route %s: %q", name, fields)
		}
		if i < 2 && fields[0] != "ProxyPassMatch" {
			t.Fatalf("route %s lacks match: %q", name, fields)
		}
	}
	if routes[2][0] != "ProxyPass" || strings.Trim(routes[2][1], "\"") != "/" {
		t.Fatal("invalid catch-all route")
	}
	node, err := regexp.Compile(strings.Trim(routes[0][1], "\""))
	if err != nil {
		t.Fatal(err)
	}
	clusterRoute, err := regexp.Compile(strings.Trim(routes[1][1], "\""))
	if err != nil {
		t.Fatal(err)
	}
	for input, suffix := range map[string]string{"/cluster": "", "/cluster/": "", "/cluster/health": "health", "/cluster/mcp": "mcp", "/cluster/api/v1/tasks": "api/v1/tasks"} {
		match := clusterRoute.FindStringSubmatch(input)
		if len(match) != 2 || match[0] != input || match[1] != suffix {
			t.Fatalf("cluster %q: %+v", input, match)
		}
	}
	if clusterRoute.MatchString("/clustered/health") || !node.MatchString(cluster.NodeRPCPath) {
		t.Fatal("incorrect route match")
	}
	for _, path := range []string{"/node/v1/rpc", cluster.NodeRPCPath + "/", cluster.NodeRPCPath + "s", "/cluster" + cluster.NodeRPCPath} {
		if node.MatchString(path) {
			t.Fatalf("unexpected node path %q", path)
		}
	}
}
