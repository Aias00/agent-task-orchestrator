// Package regressionaudit checks the frozen regression inventory against fresh Go test events.
package regressionaudit

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Row struct {
	ID        string   `json:"python_id"`
	Status    string   `json:"status"`
	Targets   []string `json:"targets"`
	Reason    string   `json:"reason"`
	Platforms []string `json:"platforms,omitempty"`
	Layer     string   `json:"layer,omitempty"`
}

// Omitted constraints apply to both platforms and the native evidence layer.
// An explicit empty or null constraint must never widen the evidence accepted.
func (r *Row) UnmarshalJSON(data []byte) error {
	type fields Row
	row := fields{Platforms: []string{"darwin", "linux"}}
	layer := "native"
	input := struct {
		*fields
		Layer *string `json:"layer"`
	}{&row, &layer}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return err
	}
	if len(row.Platforms) == 0 || input.Layer == nil || *input.Layer == "" {
		return fmt.Errorf("%s: expected nonempty platforms and layer", row.ID)
	}
	row.Layer = *input.Layer
	*r = Row(row)
	return nil
}

type Decision struct {
	ID       string `json:"python_id"`
	Python   string `json:"python_behavior"`
	Go       string `json:"go_behavior"`
	Evidence string `json:"evidence"`
	Decision string `json:"decision"`
}

func Validate(rows []Row, decisions []Decision) error {
	target := regexp.MustCompile(`^[\w-]+(/[\w-]+)*::Test\w+(/\S+)*$`)
	var ids []string
	for i, r := range rows {
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Reason) == "" || (r.Status != "added-go" && r.Status != "existing-go") || len(r.Targets) == 0 || (i > 0 && rows[i-1].ID >= r.ID) {
			return fmt.Errorf("invalid regression row %d", i+1)
		}
		if r.Layer != "" && r.Layer != "native" && r.Layer != "postgres" {
			return fmt.Errorf("%s: invalid layer", r.ID)
		}
		seen := map[string]bool{}
		if r.Platforms != nil && len(r.Platforms) == 0 {
			return fmt.Errorf("%s: empty platforms", r.ID)
		}
		for _, p := range r.Platforms {
			if seen[p] || (p != "darwin" && p != "linux") {
				return fmt.Errorf("%s: invalid platforms", r.ID)
			}
			seen[p] = true
		}
		for _, t := range r.Targets {
			if !target.MatchString(t) || seen[t] {
				return fmt.Errorf("%s: invalid target %q", r.ID, t)
			}
			seen[t] = true
		}
		ids = append(ids, r.ID)
	}
	for i, d := range decisions {
		for _, v := range []string{d.ID, d.Go, d.Python, d.Evidence, d.Decision} {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("incomplete decision %d", i+1)
			}
		}
		if i > 0 && decisions[i-1].ID >= d.ID {
			return fmt.Errorf("unsorted decisions")
		}
		ids = append(ids, d.ID)
	}
	slices.Sort(ids)
	if len(ids) != 415 || fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(ids, "\n")))) != "1c67d4b76ba8dca05c478e2e841882d0426770cfeb66e7954c0a351259ab60d5" {
		return fmt.Errorf("IDs differ from the frozen baseline")
	}
	return nil
}

type TestSet map[string]bool
type testID struct{ pkg, name string }

func PassedTests(input io.Reader, module string) (TestSet, error) {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), 64<<20)
	packages := map[string]string{}
	tests := map[testID]string{}
	for line := 1; scanner.Scan(); line++ {
		var e struct {
			Action, Package, ImportPath string
			Test                        json.RawMessage
			Output                      *string
			Time                        time.Time
		}
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		pkg := e.Package
		name := ""
		if e.Test != nil {
			if err := json.Unmarshal(e.Test, &name); err != nil || name == "" {
				return nil, fmt.Errorf("invalid empty test name")
			}
		}
		if e.Action == "fail" || e.Action == "build-fail" {
			subject := name
			if subject == "" {
				subject = pkg
			}
			if subject == "" {
				subject = e.ImportPath
			}
			return nil, fmt.Errorf("%s for %s", e.Action, subject)
		}
		if e.Action == "build-output" && e.ImportPath != "" && e.Output != nil {
			continue
		}
		if e.Time.IsZero() || (pkg != module && !strings.HasPrefix(pkg, module+"/")) {
			return nil, fmt.Errorf("line %d: invalid package or timestamp", line)
		}
		key := testID{pkg, name}
		if e.Action == "start" && name == "" && packages[pkg] == "" {
			packages[pkg] = "start"
			continue
		}
		if packages[pkg] != "start" {
			return nil, fmt.Errorf("line %d: event outside running package %s", line, pkg)
		}
		top, _, sub := strings.Cut(name, "/")
		parent := tests[testID{pkg, top}]
		liveParent := !sub || parent == "run" || parent == "pause"
		switch {
		case e.Action == "output" && e.Output != nil:
			if name == "" && strings.HasPrefix(*e.Output, "ok  \t"+pkg+"\t") && strings.HasSuffix(strings.TrimSpace(*e.Output), "\t(cached)") {
				return nil, fmt.Errorf("cached Go result for %s", pkg)
			}
		case e.Action == "run" && name != "" && tests[key] == "":
			if !liveParent {
				return nil, fmt.Errorf("%s ran outside its parent test", name)
			}
			tests[key] = "run"
		case e.Action == "pause" && tests[key] == "run":
			tests[key] = "pause"
		case e.Action == "cont" && tests[key] == "pause":
			tests[key] = "run"
		case e.Action == "pass" || e.Action == "skip":
			if name == "" {
				packages[pkg] = e.Action
				continue
			}
			if tests[key] != "run" {
				return nil, fmt.Errorf("unexpected '%s' event for %s", e.Action, name)
			}
			if !liveParent {
				return nil, fmt.Errorf("%s finished outside its parent test", name)
			}
			tests[key] = e.Action
		default:
			return nil, fmt.Errorf("line %d: unexpected %q event", line, e.Action)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	excluded := map[testID]bool{}
	for k, v := range tests {
		if (v != "skip" && v != "pass") || packages[k.pkg] != "pass" {
			return nil, fmt.Errorf("incomplete Go test result for %s", k.name)
		}
		if v == "skip" {
			for {
				excluded[k] = true
				i := strings.LastIndex(k.name, "/")
				if i < 0 {
					break
				}
				k.name = k.name[:i]
			}
		}
	}
	for _, v := range packages {
		if v == "start" {
			return nil, fmt.Errorf("incomplete Go package results")
		}
	}
	passed := TestSet{}
	for k, v := range tests {
		if excluded[k] || v != "pass" {
			continue
		}
		ancestor := k
		for {
			i := strings.LastIndex(ancestor.name, "/")
			if i < 0 {
				break
			}
			ancestor.name = ancestor.name[:i]
			if tests[ancestor] == "skip" {
				break
			}
		}
		if tests[ancestor] != "skip" {
			passed[strings.TrimPrefix(k.pkg, module+"/")+"::"+k.name] = true
		}
	}
	if len(passed) == 0 {
		return nil, fmt.Errorf("expected a passing Go test from a completed package")
	}
	return passed, nil
}

type Runs map[string]TestSet

func ReadResults(native, pg []string, both bool, module string) (Runs, []string) {
	runs := Runs{}
	var sources []os.FileInfo
	var problems []string
	for _, group := range []struct {
		layer string
		files []string
	}{{"native", native}, {"postgres", pg}} {
		for _, spec := range group.files {
			platform, path, ok := strings.Cut(spec, "=")
			if !ok || path == "" || (platform != "linux" && platform != "darwin") {
				problems = append(problems, "invalid evidence: "+spec)
				continue
			}
			key := platform + "/" + group.layer
			if _, dup := runs[key]; dup {
				problems = append(problems, "duplicate evidence: "+key)
				continue
			}
			runs[key] = nil
			f, err := os.Open(path)
			if err == nil {
				var info os.FileInfo
				info, err = f.Stat()
				if err == nil {
					if slices.ContainsFunc(sources, func(prev os.FileInfo) bool { return os.SameFile(prev, info) }) {
						err = fmt.Errorf("same event file supplied more than once")
					} else {
						sources = append(sources, info)
						runs[key], err = PassedTests(f, module)
					}
				}
				f.Close()
			}
			if err != nil {
				problems = append(problems, key+": "+err.Error())
			}
		}
	}
	if both {
		for _, p := range []string{"darwin", "linux"} {
			if _, ok := runs[p+"/native"]; !ok {
				problems = append(problems, "missing "+p+" native evidence")
			}
		}
	}
	return runs, problems
}
func Report(w io.Writer, rows []Row, decisions int, runs Runs) []string {
	verified := TestSet{}
	var problems []string
	counts := map[string]int{}
	for _, r := range rows {
		counts[r.Status]++
	}
	fmt.Fprintf(w, "%d baseline IDs: existing-go=%d, added-go=%d, decisions=%d\n", len(rows)+decisions, counts["existing-go"], counts["added-go"], decisions)
	for _, p := range []string{"darwin", "linux"} {
		for _, layer := range []string{"native", "postgres"} {
			passed, ok := runs[p+"/"+layer]
			state := "run pending"
			if ok {
				state = "run invalid"
			}
			if passed != nil {
				state = "passed events supplied"
			}
			total, covered := 0, 0
			for _, r := range rows {
				rowLayer := r.Layer
				if rowLayer == "" {
					rowLayer = "native"
				}
				if rowLayer != layer || (r.Platforms != nil && !slices.Contains(r.Platforms, p)) {
					continue
				}
				total++
				if passed == nil {
					continue
				}
				var missing []string
				for _, t := range r.Targets {
					if !passed[t] {
						missing = append(missing, t)
					}
				}
				if len(missing) > 0 {
					slices.Sort(missing)
					problems = append(problems, fmt.Sprintf("%s %s %s: missing passing events for %s", p, layer, r.ID, strings.Join(missing, ", ")))
					continue
				}
				covered++
				verified[r.ID] = true
			}
			fmt.Fprintf(w, "%s %s: %s, verified=%d, pending=%d\n", p, layer, state, covered, total-covered)
		}
	}
	fmt.Fprintf(w, "Go evidence on at least one applicable platform: verified=%d, pending=%d\n", len(verified), len(rows)-len(verified))
	for _, status := range []string{"existing-go", "added-go"} {
		covered := 0
		for _, r := range rows {
			if r.Status == status && verified[r.ID] {
				covered++
			}
		}
		fmt.Fprintf(w, "%s: verified=%d, pending=%d\n", status, covered, counts[status]-covered)
	}
	return problems
}
