package credential

import (
	"regexp"
	"strings"
)

const (
	// ServerTokenEnvNamePattern matches a server principal's token variable name.
	ServerTokenEnvNamePattern = `ATO_SERVER_TOKEN_[A-Z0-9_]+`
	// ClusterSecretEnvNamePattern matches cluster token and DSN variable names.
	ClusterSecretEnvNamePattern = `ATO_CLUSTER_[A-Z0-9_]+`
	// GitHubTokenEnvName names the server-side GitHub token variable.
	GitHubTokenEnvName = "ATO_GITHUB_TOKEN"
	dshKeyEnvNamePattern        = `(?:DEEPSEEK_API_KEY|ATO_DSH_PROVIDER_[A-Z0-9_]*KEY)`
	FeishuEncryptKeyEnvName     = "ATO_FEISHU_ENCRYPT_KEY"
	bearerValuePattern          = `[a-z0-9._~+/=-]{16,}`
)

var dshKeyEnvName = regexp.MustCompile(`^` + dshKeyEnvNamePattern + `$`)
var token = regexp.MustCompile(`(?i)\b(?:sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|glpat-[a-z0-9_-]{20,}|bearer\s+` + bearerValuePattern + `|eyJ[a-z0-9_-]{8,}\.[a-z0-9_-]{8,}\.[a-z0-9_-]{8,})`)
var bareBearer = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]+`)

// Short bare values need an opaque token shape to distinguish them from
// prose such as "bearer token missing". Explicit headers are checked separately.
var opaqueBearer = regexp.MustCompile(`(?i)(\bbearer[ \t]+)(?:` + bearerValuePattern +
	`|[a-z0-9+/]+={1,2}|[a-z0-9]+[._~+/=-][a-z0-9][a-z0-9._~+/=-]*|[a-z0-9]*[0-9][a-z0-9._~+/=-]*)`)
var assignment = regexp.MustCompile(`(?i)(\b(?:proxy-)?authorization["'\x60]?\s*[:=]\s*["'\x60]?bearer\s+|(?:\b(?:` +
	ServerTokenEnvNamePattern + `|` + ClusterSecretEnvNamePattern + `|` + dshKeyEnvNamePattern + `|` + FeishuEncryptKeyEnvName + `|` + GitHubTokenEnvName + `)` +
	`|api[_-]?key|token|password|secret)["'\x60]?\s*[:=]\s*)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|\x60[^\x60]*\x60|[^\s,;"']+)`)
var credentialHeader = regexp.MustCompile(`(?i)\b(?:(?:proxy-)?authorization|(?:set-)?cookie)["'\x60]?\s*[:=]\s*["'\x60]?[^\s"'\x60,;]+`)

func IsDSHKeyEnvName(name string) bool {
	return dshKeyEnvName.MatchString(name)
}

func Contains(s string) bool {
	return token.MatchString(s) || opaqueBearer.MatchString(s) || assignment.MatchString(s) || credentialHeader.MatchString(s)
}

func RedactTokens(data []byte, replacement string) []byte {
	return token.ReplaceAllLiteral(data, []byte(replacement))
}

func RedactAssignments(s string) string {
	s = assignment.ReplaceAllString(s, "${1}[redacted]")
	// Public review evidence can contain short opaque values. Preserve common
	// diagnostic nouns, while explicit Authorization headers were handled above.
	return bareBearer.ReplaceAllStringFunc(s, func(match string) string {
		value := strings.Fields(match)[1]
		switch strings.TrimRight(strings.ToLower(value), ".") {
		case "token", "tokens", "credential", "credentials", "authentication", "authorization":
			return match
		}
		return strings.TrimSuffix(match, value) + "[redacted]"
	})
}
