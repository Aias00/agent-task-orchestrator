package provider

import (
	"regexp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var appHTTP502 = regexp.MustCompile(`\bunexpected status 502\b`)
var appHTTP404 = regexp.MustCompile(`\bunexpected status 404\b`)
var appModelMissing = regexp.MustCompile(`\bmodel_not_found\b|\bmodel\b[^\r\n]{0,200}\b(?:does not exist|not found)\b`)
var appSelectionID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)

func appFailureCause(failure object, recognized string, details object) ports.FailureCause {
	if recognized == "modelNotFound" {
		return ports.FailureModelNotFound
	}
	status := field[int](field[object](details, recognized), "httpStatusCode")
	switch status {
	case 502:
		return ports.FailureUpstream502
	case 0, 404:
	default:
		return ""
	}
	// Some app-server versions leave these diagnostics in the turn error's
	// message. Match specific signatures and retain only their fixed codes.
	for _, key := range []string{"message", "additionalDetails"} {
		msg := field[string](failure, key)
		if len(msg) > 16*1024 {
			continue
		}
		msg = strings.ToLower(msg)
		if (status == 404 || appHTTP404.MatchString(msg)) && appModelMissing.MatchString(msg) {
			return ports.FailureModelNotFound
		}
		if status == 0 && appHTTP502.MatchString(msg) {
			return ports.FailureUpstream502
		}
		if status == 0 && (strings.Contains(msg, "tls") || strings.Contains(msg, "ssl_connect")) &&
			(strings.Contains(msg, "connection reset") || strings.Contains(msg, "eof during handshake")) {
			return ports.FailureTLSReset
		}
	}
	return ""
}
