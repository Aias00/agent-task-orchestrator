package contract

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

const (
	blockerTextMax              = 256
	blockerPathMax              = 240
	blockerLabelMax             = 64
	WorkerBlockerEventMaxBytes  = 32 << 10
	WorkerBlockerDetailMaxBytes = 24 << 10
	WorkerBlockerMaxItems       = 16
	blockerPathPattern          = `[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*`
	blockerLabelPattern         = `[A-Za-z0-9_@.-]+`
)

var blockerCategories = []string{"missing_interface", "missing_evidence", "dependency", "permission", "other"}
var blockerPath = fullPattern(blockerPathPattern)
var blockerLabel = fullPattern(blockerLabelPattern)
var errWorkerBlockerDetailTooLarge = errors.New("worker blocker details exceed byte budget")

var privateHomePath = regexp.MustCompile(`(?i)(^|[^a-z0-9_./-])((?:-(?:[ilfb]|isystem|iquote|idirafter|include|isysroot|iframework)(?:=|\s+)?["']?|))?(?:file://)?(?:[a-z]:[/\\](?:Users|Documents and Settings)[/\\]|/(?:Users|home|root|(?:private/)?var/root)/|~[a-z0-9_.-]*/)[^\s"'\x60<>,;]*`)
var credentialURL = regexp.MustCompile(`(?i)(?:-----BEGIN (?:[A-Z ]+ )?PRIVATE KEY-----|https?://[^/\s@]+@|[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@)`)

// DecodeWorkerBlocker also guards reads of older, absent or malformed event
// receipts. It accepts the same detail shape as the provider result parser.
func DecodeWorkerBlocker(data ports.JSONDocument) (*ports.WorkerBlockerDetails, error) {
	if len(data) > WorkerBlockerEventMaxBytes {
		return nil, errWorkerBlockerDetailTooLarge
	}
	raw, err := parseObject(data, ports.ErrInvalidEvidence)
	if err != nil {
		return nil, err
	}
	if containsSensitiveWorkerText(raw) {
		return nil, Error(ports.ErrInvalidEvidence, nil)
	}
	if v, ok := integer(raw["version"]); ok && v == 2 {
		return decodeGaps(raw)
	}
	return workerBlockerDetails(raw)
}

func workerBlockerDetails(value any) (*ports.WorkerBlockerDetails, error) {
	bad := Error(ports.ErrInvalidEvidence, nil)
	raw, _ := value.(object)
	if !hasFields(raw, []string{"version", "category"}, []string{"missing", "evidence", "affected", "suggested_owner", "next_step"}) ||
		!versionOne(raw["version"]) {
		return nil, bad
	}
	category, _ := raw["category"].(string)
	if !slices.Contains(blockerCategories, category) {
		return nil, bad
	}
	out := &ports.WorkerBlockerDetails{Version: 1, Category: category}
	for _, field := range []struct {
		name string
		dest *string
		ok   func(string) bool
	}{
		{"suggested_owner", &out.SuggestedOwner, blockerLabelOK},
		{"next_step", &out.NextStep, blockerTextOK},
	} {
		if value, present := raw[field.name]; present {
			s, ok := value.(string)
			if !ok || s != "" && !field.ok(s) {
				return nil, bad
			}
			if field.name == "next_step" {
				s = redactWorkerHomePath(s)
			}
			*field.dest = s
		}
	}
	for _, field := range []struct {
		name string
		dest *[]string
		ok   func(string) bool
	}{
		{"missing", &out.Missing, blockerTextOK},
		{"affected", &out.Affected, blockerLabelOK},
	} {
		if value, present := raw[field.name]; present {
			items, ok := value.([]any)
			if !ok || len(items) > WorkerBlockerMaxItems {
				return nil, bad
			}
			for _, value := range items {
				s, ok := value.(string)
				if !ok || !field.ok(s) {
					return nil, bad
				}
				if field.name == "missing" {
					s = redactWorkerHomePath(s)
				}
				*field.dest = append(*field.dest, s)
			}
		}
	}
	if value, present := raw["evidence"]; present {
		items, ok := value.([]any)
		if !ok || len(items) > WorkerBlockerMaxItems {
			return nil, bad
		}
		for _, item := range items {
			ref, _ := item.(object)
			path, _ := ref["path"].(string)
			observation, _ := ref["observation"].(string)
			if !hasFields(ref, []string{"path", "observation"}, []string{"lines"}) ||
				len(path) > blockerPathMax || !blockerPath.MatchString(path) ||
				!ValidRelativePath(path, true, PublicEvidencePathComponent) || !blockerTextOK(observation) {
				return nil, bad
			}
			lines := ""
			if value, present := ref["lines"]; present {
				lines, ok = value.(string)
				if !ok || lines != "" && (len(lines) > 32 || !lineRE.MatchString(lines)) {
					return nil, bad
				}
			}
			out.Evidence = append(out.Evidence, ports.WorkerBlockerEvidence{Path: path, Lines: lines, Observation: redactWorkerHomePath(observation)})
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil || len(encoded) > WorkerBlockerDetailMaxBytes {
		if err == nil {
			return nil, errWorkerBlockerDetailTooLarge
		}
		return nil, bad
	}
	return out, nil
}

func blockerTextOK(s string) bool {
	return validChars(s, 1, blockerTextMax) && strings.TrimSpace(s) != "" &&
		!strings.ContainsFunc(s, unicode.IsControl)
}

func blockerLabelOK(s string) bool {
	return len(s) <= blockerLabelMax && blockerLabel.MatchString(s)
}

// Inspect decoded strings before validating the optional structure so a
// malformed field cannot hide credentials.
func containsSensitiveWorkerText(value any) bool {
	return workerTextMatches(value, sensitiveWorkerCredential)
}

func redactWorkerHomePath(s string) string {
	return privateHomePath.ReplaceAllString(s, "${1}${2}[redacted]")
}

func sensitiveWorkerCredential(s string) bool {
	return credential.Contains(s) || credentialURL.MatchString(s)
}

func workerTextMatches(value any, matches func(string) bool) bool {
	switch value := value.(type) {
	case string:
		return matches(value)
	case object:
		for key, field := range value {
			if matches(key) || workerTextMatches(field, matches) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(value, func(field any) bool { return workerTextMatches(field, matches) })
	}
	return false
}

// PublicEvidencePathComponent excludes directories and files that can carry credentials.
func PublicEvidencePathComponent(part string) bool {
	part = strings.ToLower(part)
	switch part {
	case ".git", ".codex", ".cursor", ".ato", ".pi", ".aws", ".ssh", ".claude", ".gemini",
		".mcp.json", ".env", ".envrc", "credentials":
		return false
	}
	return !strings.HasPrefix(part, ".env.") && !strings.HasSuffix(part, ".pem") && !strings.HasSuffix(part, ".key")
}
