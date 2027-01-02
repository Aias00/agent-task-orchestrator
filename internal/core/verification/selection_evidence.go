package verification

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// This hint describes evidence for one frozen invocation. Only names from
// the literal selector, never package paths or log text, enter the hint.
func goSelectionHint(argv []string, stdout []byte, command int) string {
	args, runner := goCheckArgs(argv)
	if args == nil {
		script := goCheckScript(argv)
		if script == "" || strings.Trim(argv[1][1:], "ceux") != "" {
			return ""
		}
		args, runner = wrappedSelectionArgs(script)
	}
	names, asJSON, count := selectedGoTests(args, runner)
	if len(names) == 0 {
		return ""
	}
	results := goTestResults(stdout, asJSON, count)
	if len(results) == 0 {
		return ""
	}
	var missing, skipped []string
	passed := 0
	for _, name := range names {
		switch results[name].outcome {
		case "pass":
			passed++
		case "skip":
			skipped = append(skipped, name)
		default:
			missing = append(missing, name)
		}
	}
	// Unexpected top-level names contradict an exact filter.
	if passed+len(skipped) != len(results) || passed == len(names) {
		return ""
	}
	hint := fmt.Sprintf("[ATO] Go test selection for command %d: %d of %d expected top-level tests passed.", command, passed, len(names))
	if len(missing) != 0 {
		hint += " Missing: " + strings.Join(missing, ", ") + "."
	}
	if len(skipped) != 0 {
		hint += " Skipped: " + strings.Join(skipped, ", ") + "."
	}
	return hint
}

// Match from the start of the script, never inside quoted examples or other
// commands. Allow literal integration switches before the invocation.
var (
	goShellStart = regexp.MustCompile(`^(?:export[ \t]+ATO_INTEGRATION_[A-Z_]+=[01][ \t]*[;\n][ \t\n]*)*` +
		`(?:([a-zA-Z_]\w*)=\$\([ \t]*)?(` + shellGoTest + `)[ \t]+`)
	goShellWord  = regexp.MustCompile(`^((?:-run=)?(?:'[^'\n]*'|"[^"\n\x60\\$]*\$?"|[-a-zA-Z0-9_./=]+))([ \t)]|$)`)
	goShellPrint = regexp.MustCompile(`^\)[ \t]*[;\n][ \t\n]*printf[ \t]+(?:'%s\\n'|"%s\\n")[ \t]+"\$([a-zA-Z_]\w*)"[ \t]*(?:[;\n]|$)`)
)

func wrappedSelectionArgs(script string) ([]string, bool) {
	script = strings.Trim(script, " \t\n")
	start := goShellStart.FindStringSubmatch(script)
	if start == nil {
		return nil, false
	}
	variable := start[1]
	runner := strings.HasSuffix(start[2], "run_go_tests.sh")
	var args []string
	for rest := script[len(start[0]):]; ; {
		rest = strings.TrimLeft(rest, " \t")
		if variable == "" && rest == "" {
			return args, runner
		}
		// A package summary survives tail and grep. For captured reports require
		// an immediate, standalone print of the same variable before assertions.
		if variable != "" && strings.HasPrefix(rest, ")") {
			printed := goShellPrint.FindStringSubmatch(rest)
			if printed == nil || printed[1] != variable || wrappedGoTest.MatchString(rest[len(printed[0]):]) {
				return nil, false
			}
			return args, runner
		}
		if next, continued := strings.CutPrefix(rest, "\\\n"); continued {
			rest = next
			continue
		}
		word := goShellWord.FindStringSubmatch(rest)
		if word == nil {
			return nil, false
		}
		arg, assigned := strings.CutPrefix(word[1], "-run=")
		if strings.HasPrefix(arg, "'") || strings.HasPrefix(arg, "\"") {
			arg = arg[1 : len(arg)-1]
		}
		if assigned {
			arg = "-run=" + arg
		}
		args = append(args, arg)
		rest = rest[len(word[1]):]
	}
}

// The project runner defaults to ./... without its package delimiter.
// Ambiguous arguments and additional selection flags cannot establish a list.
func selectedGoTests(args []string, runner bool) ([]string, bool, int) {
	var pattern, pkg string
	var verbose, asJSON bool
	count := 1
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		flag, value, assigned := strings.Cut(arg, "=")
		switch flag {
		case "-run", "-count", "-timeout", "-p", "-parallel", "-tags", "-shuffle", "-vet":
			if !assigned {
				if len(args) == 0 {
					return nil, false, 0
				}
				value, args = args[0], args[1:]
			}
			switch flag {
			case "-run":
				if pattern != "" || value == "" {
					return nil, false, 0
				}
				pattern = value
			case "-count":
				n, err := strconv.Atoi(value)
				if err != nil || n < 1 {
					return nil, false, 0
				}
				count = n
			}
		case "-v":
			verbose = !assigned || value == "true"
		case "-json":
			asJSON = !assigned || value == "true"
		case "-race", "-short", "-cover", "-trimpath":
		case "--":
			if !runner || len(args) != 1 || pkg != "" {
				return nil, false, 0
			}
			pkg, args = args[0], nil
		default:
			if strings.HasPrefix(arg, "-") || pkg != "" || runner {
				return nil, false, 0
			}
			pkg = arg
		}
	}
	if !verbose && !asJSON || runner && pkg == "" {
		return nil, false, 0
	}
	if strings.Contains(pkg, "...") || strings.ContainsAny(pkg, "$\x60\\") ||
		pkg == "all" || pkg == "std" || pkg == "cmd" || strings.HasPrefix(pkg, "-") {
		return nil, false, 0
	}
	return literalTestNames(pattern), asJSON, count
}

var topLevelTestName = regexp.MustCompile(`^Test[A-Z0-9_][A-Za-z0-9_]*$`)

// Accept only anchored literals, individually anchored alternatives, or a
// literal prefix followed by one group of literal alternatives.
func literalTestNames(pattern string) []string {
	body, anchored := strings.CutPrefix(pattern, "^")
	body, end := strings.CutSuffix(body, "$")
	if !anchored || !end {
		return nil
	}
	prefix, delimiter := "", "$|^"
	if before, group, grouped := strings.Cut(body, "("); grouped {
		var closed bool
		body, closed = strings.CutSuffix(group, ")")
		if !closed {
			return nil
		}
		prefix, delimiter = before, "|"
	}
	var names []string
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(body, delimiter) {
		name := prefix + part
		if part == "" || !topLevelTestName.MatchString(name) {
			return nil
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return names
}

var verboseGoTestResult = regexp.MustCompile(`^--- (PASS|SKIP): (\S+) \([0-9]+\.[0-9]+s\)$`)

type goTestResult struct {
	running bool
	runs    int
	outcome string
}

// A package success terminates the evidence. A start without a result, a
// second package or an incomplete stream cannot establish an absence.
func goTestResults(stdout []byte, asJSON bool, count int) map[string]goTestResult {
	tests := make(map[string]goTestResult)
	var pkg string
	complete := false
	for raw := range bytes.SplitSeq(stdout, []byte{'\n'}) {
		if len(raw) == 0 {
			continue
		}
		var name, action string
		if asJSON {
			var event struct{ Action, Package, Test string }
			if complete || json.Unmarshal(raw, &event) != nil || event.Package == "" {
				return nil
			}
			if pkg == "" && event.Action == "start" && event.Test == "" {
				pkg = event.Package
				continue
			}
			if pkg != event.Package {
				return nil
			}
			name, action = event.Test, event.Action
			if name == "" {
				switch action {
				case "pass":
					complete = true
				case "output":
					continue
				default:
					return nil
				}
				continue
			}
		} else {
			line := string(raw)
			switch {
			case strings.HasPrefix(line, "ok\t"), strings.HasPrefix(line, "ok  \t"):
				if complete || len(strings.Fields(line)) < 3 {
					return nil
				}
				complete = true
				continue
			case strings.HasPrefix(line, "?\t"), strings.HasPrefix(line, "?   \t"), strings.HasPrefix(line, "FAIL"):
				return nil
			case strings.HasPrefix(line, "=== RUN   "):
				name, action = strings.TrimPrefix(line, "=== RUN   "), "run"
			case strings.HasPrefix(line, "--- "):
				match := verboseGoTestResult.FindStringSubmatch(line)
				if match == nil {
					return nil
				}
				name, action = match[2], strings.ToLower(match[1])
			default:
				continue
			}
		}
		if complete {
			return nil
		}
		if strings.Contains(name, "/") {
			continue
		}
		// Ordinary test logs can look exactly like a verbose result. Require
		// a matching run for each outcome, including every -count iteration.
		test := tests[name]
		switch action {
		case "run":
			if test.running || test.runs == count {
				return nil
			}
			test.running = true
		case "pass", "skip":
			if !test.running || test.outcome != "" && test.outcome != action {
				return nil
			}
			test.running = false
			test.runs++
			test.outcome = action
		case "pause", "cont", "output", "attr":
			if !test.running {
				return nil
			}
			continue
		default:
			return nil
		}
		tests[name] = test
	}
	if !complete {
		return nil
	}
	for _, test := range tests {
		if test.running || test.runs != count {
			return nil
		}
	}
	return tests
}
