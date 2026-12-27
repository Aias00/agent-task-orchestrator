package contract

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var (
	goFailedTest        = regexp.MustCompile(`^\s*--- FAIL:\s+([^\s(]+)`)
	goFailedPackage     = regexp.MustCompile(`^FAIL\s+([^\s\[]+)(?:\s|$)`)
	goBuildPackage      = regexp.MustCompile(`^# ([^\s]+)( \[[^\s]+\])?$`)
	goCompilerLocation  = regexp.MustCompile(`\.go:[0-9]+(?::[0-9]+)?:`)
	goPassedPackage     = regexp.MustCompile(`^(?:ok|\?)[ \t]+[^\s]+[ \t]+(?:[0-9]+(?:\.[0-9]+)?s|\(cached\)|\[no test files\])$`)
	failureName         = regexp.MustCompile(`^[\pL\pN_./~@%+,:= <>-]{1,256}$`)
	unstableFailureText = []struct {
		pattern     *regexp.Regexp
		replacement string
	}{
		{regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`), ""},
		{regexp.MustCompile(`(?:/private)?/(?:var/folders/[^/\s]+/[^/\s]+/T|tmp|var/tmp)(?:/[^\s:)'"]+)*`), "<tmp>"},
		{regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`), "<address>"},
		{regexp.MustCompile(`(?i)\b(pid|port)([\s:=]+)[0-9]+\b`), "${1}${2}<number>"},
		{regexp.MustCompile(`(?i)((?:localhost|127\.0\.0\.1|\[::1\]|0\.0\.0\.0):)[0-9]+\b`), "${1}<port>"},
		{regexp.MustCompile(`\b[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:[0-9]{2})\b`), "<timestamp>"},
		{regexp.MustCompile(`\b(?:[0-9]+(?:\.[0-9]+)?(?:ns|µs|μs|ms|s|m|h))+\b`), "<duration>"},
	}
)

type goCheckEvent struct {
	action, pkg, test, output string
}

func readGoCheckEvent(line string) (goCheckEvent, bool) {
	var fields map[string]json.RawMessage
	if !strings.HasPrefix(strings.TrimSpace(line), "{") || json.Unmarshal([]byte(line), &fields) != nil {
		return goCheckEvent{}, false
	}
	// Map keys remain case-sensitive, unlike JSON decoding into a struct.
	var event goCheckEvent
	if json.Unmarshal(fields["Action"], &event.action) != nil {
		return goCheckEvent{}, false
	}
	key := "Package"
	switch event.action {
	case "build-output", "build-fail":
		key = "ImportPath"
	case "start", "run", "pause", "cont", "pass", "bench", "fail", "output", "skip":
	default:
		return goCheckEvent{}, false
	}
	if json.Unmarshal(fields[key], &event.pkg) != nil {
		return goCheckEvent{}, false
	}
	if key == "ImportPath" {
		// Build events may identify a test variant as "pkg [pkg.test]".
		if match := goBuildPackage.FindStringSubmatch("# " + event.pkg); match != nil {
			event.pkg = match[1]
		}
	}
	if !failureName.MatchString(event.pkg) {
		return goCheckEvent{}, false
	}
	_ = json.Unmarshal(fields["Test"], &event.test)
	if event.action == "output" || event.action == "build-output" {
		if json.Unmarshal(fields["Output"], &event.output) != nil {
			return goCheckEvent{}, false
		}
	}
	return event, true
}

// IdentifyCheckFailure receives only redacted output from the failed invocation.
// Native Go events take precedence over text summaries of the same invocation.
func IdentifyCheckFailure(d *ports.CheckDiagnostic, output, cwd, temp string) {
	const maxFailureLines = 256
	names := make(map[string]struct{})
	add := func(kind, value string) {
		if failureName.MatchString(value) {
			names[kind+":"+value] = struct{}{}
		}
	}
	hasTest := false
	events := make(map[int]goCheckEvent)
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		event, ok := readGoCheckEvent(line)
		if !ok {
			continue
		}
		events[i] = event
		switch event.action {
		case "fail":
			add("package", event.pkg)
			if test := event.pkg + "/" + event.test; event.test != "" && failureName.MatchString(test) {
				add("test", test)
				hasTest = true
			}
		case "build-fail":
			add("package", event.pkg)
		}
	}
	if len(names) == 0 {
		var buildPackage string
		for _, line := range lines {
			if buildPackage != "" && goCompilerLocation.MatchString(line) {
				add("package", buildPackage)
			}
			buildPackage = ""
			switch {
			case strings.Contains(line, "--- FAIL:"):
				if m := goFailedTest.FindStringSubmatch(line); m != nil && failureName.MatchString(m[1]) {
					add("test", m[1])
					hasTest = true
				}
			case strings.HasPrefix(line, "FAIL"):
				if m := goFailedPackage.FindStringSubmatch(line); m != nil {
					add("package", m[1])
				}
			case strings.HasPrefix(line, "# "):
				if m := goBuildPackage.FindStringSubmatch(line); m != nil {
					if m[2] != "" || strings.Contains(m[1], "/") {
						add("package", m[1])
					} else {
						buildPackage = m[1]
					}
				}
			}
		}
	}
	d.FailureIDs, d.OutputSHA256 = nil, ""
	for name := range names {
		d.FailureIDs = append(d.FailureIDs, name)
	}
	slices.Sort(d.FailureIDs)
	d.FailureIDs = d.FailureIDs[:min(maxFailureLines, len(d.FailureIDs))]
	if hasTest {
		return
	}
	if len(d.FailureIDs) != 0 {
		// Keep compiler and setup diagnostics from the same invocation.
		// Source line shifts and passing package summaries are incidental.
		var diagnostics []string
		for i, line := range lines {
			if event, ok := events[i]; ok {
				if _, failed := names["package:"+event.pkg]; !failed {
					continue
				}
				switch event.action {
				case "fail", "build-fail":
					line = event.action + " " + event.pkg
				default:
					line = event.output
				}
			}
			for part := range strings.SplitSeq(line, "\n") {
				if goPassedPackage.MatchString(strings.TrimSpace(part)) {
					continue
				}
				part = goCompilerLocation.ReplaceAllString(part, ".go:")
				if normalized := normalizedFailureText(part, cwd, temp); normalized != "" {
					diagnostics = append(diagnostics, normalized)
				}
			}
		}
		if len(diagnostics) > 0 {
			slices.Sort(diagnostics)
			diagnostics = slices.Compact(diagnostics)
			d.OutputSHA256 = SHA256([]byte(strings.Join(diagnostics[:min(maxFailureLines, len(diagnostics))], " ")))
			return
		}
	}
	if normalized := normalizedFailureText(output, cwd, temp); normalized != "" {
		d.OutputSHA256 = SHA256([]byte(normalized))
	}
}

func normalizedFailureText(output, cwd, temp string) string {
	cwd, temp = filepath.Clean(cwd), filepath.Clean(temp)
	// Remove the more specific prefix first if one directory contains the other.
	if len(temp) > len(cwd) {
		cwd, temp = temp, cwd
	}
	for _, path := range []string{cwd, temp} {
		if filepath.IsAbs(path) && path != string(filepath.Separator) {
			output = strings.ReplaceAll(output, path+string(filepath.Separator), "")
		}
	}
	for _, rule := range unstableFailureText {
		output = rule.pattern.ReplaceAllString(output, rule.replacement)
	}
	return strings.Join(strings.Fields(output), " ")
}

func CheckVerificationIssue(c ports.CheckReceipt) (ports.VerificationIssue, error) {
	d := c.Diagnostic
	issue := ports.VerificationIssue{
		VerificationIssueKey: ports.VerificationIssueKey{Criterion: c.Criterion},
		Attribution:          ports.VerificationUnknown, Responsible: "controller",
		Basis: "exit_not_attributable", ExitClass: "unknown", Code: d.Code,
		CommandIndex: d.CommandIndex, ReceiptID: c.Proof.ReceiptID, CheckRowID: c.Proof.RowID, Probe: d.Probe,
	}
	var signature ports.SHA256
	switch {
	case ports.IsCheckEnvironmentCode(d.Code) && d.ExitCode == -1:
		issue.Attribution, issue.Responsible, issue.Basis, issue.ExitClass = ports.VerificationHostEnvironment, "execution_host", "structured_host_error", "host_launch"
	case CheckImplementationExit(d.Code, d.ExitCode):
		issue.Attribution, issue.Responsible, issue.Basis, issue.ExitClass = ports.VerificationImplementation, "worker", "nonzero_command_exit", "nonzero"
		issue.Identifiers = d.FailureIDs
		signature = d.OutputSHA256
	case d.Code == "PROCESS_ERROR" && d.ExitCode < -1:
		issue.ExitClass = "signal"
	}
	return finishVerificationIssue(issue, signature)
}

func CheckImplementationExit(code ports.ErrorCode, exit int) bool {
	// The ATO gate and shells also use 125–127 for launch failures.
	return code == "PROCESS_ERROR" && exit > 0 && (exit < 125 || exit > 127)
}

func GuardrailVerificationIssue(signature ports.SHA256) (ports.VerificationIssue, error) {
	return finishVerificationIssue(ports.VerificationIssue{
		VerificationIssueKey: ports.VerificationIssueKey{Criterion: "@guardrails"},
		Attribution:          ports.VerificationImplementation, Responsible: "worker",
		Code: ports.ErrGuardrailViolation, ExitClass: "guardrail", Basis: "frozen_guardrail_violation",
	}, signature)
}

func CheckBatchVerificationIssue(code ports.ErrorCode) (ports.VerificationIssue, error) {
	return finishVerificationIssue(ports.VerificationIssue{
		VerificationIssueKey: ports.VerificationIssueKey{Criterion: "@check_batch"},
		Attribution:          ports.VerificationUnknown, Responsible: "controller",
		Code: code, ExitClass: "invalidated", Basis: "product_changed_during_checks",
	}, "")
}

func finishVerificationIssue(issue ports.VerificationIssue, signature ports.SHA256) (ports.VerificationIssue, error) {
	digest, err := Digest([]any{"verification_fingerprint_v1", issue.Criterion, issue.ExitClass,
		issue.Code, issue.CommandIndex, issue.Identifiers, signature})
	issue.Fingerprint = digest
	return issue, err
}
