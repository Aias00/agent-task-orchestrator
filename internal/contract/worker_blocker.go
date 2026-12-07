package contract

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	blockerListMax      = 4
	blockerTextMax      = 256
	blockerPathMax      = 240
	blockerLabelMax     = 64
	blockerPathPattern  = `[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*`
	blockerLabelPattern = `[A-Za-z0-9_@.-]+`
)

var blockerCategories = []string{"missing_interface", "missing_evidence", "dependency", "permission", "other"}
var blockerPath = fullPattern(blockerPathPattern)
var blockerLabel = fullPattern(blockerLabelPattern)

// Require a path or URL with identifying content. A slash route label or
// a bare scheme separator can occur in an ordinary diagnostic.
var privateLocator = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./-])(?:[a-z]:/[^\s]+|~[a-z0-9_.-]*/[^\s]+|//?[^/\s]+/[^\s]+|/(?:Users|home|private|tmp|var|Volumes|opt|etc|run|mnt|bin|sbin|usr|dev|proc|sys|root)(?:$|[\s,;"'\x60)])|[a-z][a-z0-9+.-]*://[^/\s?#"'\x60]+|file:///[^\s]+)|(?:^|[/ ])\.\.(?:/|$)`)

// The worker protocol rejects explicit credentials and absolute compiler arguments.
var privateCompilerPath = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./-])-(?:[ILFB]|isystem|iquote|idirafter|iframework|include(?:-pch)?|imacros|isysroot|iprefix|iwithprefix(?:before)?)[ \t]*["'\x60]?(?:[a-z]:[/\\]|[/~]|\\\\)`)

// DecodeWorkerBlocker also guards reads of older, absent or malformed event
// receipts. It accepts the same detail shape as the provider result parser.
func DecodeWorkerBlocker(data ports.JSONDocument) (*ports.WorkerBlockerDetails, error) {
	raw, err := parseObject(data, ports.ErrInvalidEvidence)
	if err != nil {
		return nil, err
	}
	if containsSensitiveWorkerText(raw) {
		return nil, Error(ports.ErrInvalidEvidence, nil)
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
			if !ok || len(items) > blockerListMax {
				return nil, bad
			}
			for _, value := range items {
				s, ok := value.(string)
				if !ok || !field.ok(s) {
					return nil, bad
				}
				*field.dest = append(*field.dest, s)
			}
		}
	}
	if value, present := raw["evidence"]; present {
		items, ok := value.([]any)
		if !ok || len(items) > blockerListMax {
			return nil, bad
		}
		for _, item := range items {
			ref, _ := item.(object)
			path, _ := ref["path"].(string)
			observation, _ := ref["observation"].(string)
			if !hasFields(ref, []string{"path", "observation"}, []string{"lines"}) ||
				len(path) > blockerPathMax || !blockerPath.MatchString(path) || !cleanReviewPath(path) ||
				privateBlockerPath(path) || !blockerTextOK(observation) {
				return nil, bad
			}
			lines := ""
			if value, present := ref["lines"]; present {
				lines, ok = value.(string)
				if !ok || lines != "" && (len(lines) > 32 || !lineRE.MatchString(lines)) {
					return nil, bad
				}
			}
			out.Evidence = append(out.Evidence, ports.WorkerBlockerEvidence{Path: path, Lines: lines, Observation: observation})
		}
	}
	return out, nil
}

func blockerTextOK(s string) bool {
	return validChars(s, 1, blockerTextMax) && strings.TrimSpace(s) != "" &&
		!strings.ContainsFunc(s, unicode.IsControl) && !strings.ContainsRune(s, '\\') &&
		!privateLocator.MatchString(s)
}

func blockerLabelOK(s string) bool {
	return len(s) <= blockerLabelMax && blockerLabel.MatchString(s)
}

// Inspect decoded strings before validating the optional structure so a
// malformed field cannot hide a credential or absolute compiler argument.
func containsSensitiveWorkerText(value any) bool {
	return workerTextMatches(value, func(s string) bool {
		return credential.Contains(s) || privateCompilerPath.MatchString(s)
	})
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

func privateBlockerPath(path string) bool {
	return slices.ContainsFunc(strings.Split(strings.ToLower(path), "/"), func(part string) bool {
		return part == ".git" || part == ".ssh" || part == ".aws" || part == ".codex" ||
			part == ".env" || strings.HasPrefix(part, ".env.") || part == "credentials" ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key")
	})
}
