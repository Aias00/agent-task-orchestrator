package http

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

type matchedRoute struct {
	route catalog.Route
	vars  map[string]string
}

func matchRoute(method, path string, routes []catalog.Route) (matchedRoute, bool) {
	for _, rt := range routes {
		if rt.Method != method {
			continue
		}
		if vars, ok := matchPath(rt.Path, path); ok {
			return matchedRoute{route: rt, vars: vars}, true
		}
	}
	return matchedRoute{}, false
}

func matchPath(pattern, path string) (map[string]string, bool) {
	pSegs := strings.Split(strings.Trim(pattern, "/"), "/")
	aSegs := strings.Split(strings.Trim(path, "/"), "/")
	if len(pSegs) != len(aSegs) {
		return nil, false
	}
	vars := map[string]string{}
	for i := range pSegs {
		p := pSegs[i]
		a := aSegs[i]
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			vars[p[1:len(p)-1]] = a
			continue
		}
		if p != a {
			return nil, false
		}
	}
	return vars, true
}
