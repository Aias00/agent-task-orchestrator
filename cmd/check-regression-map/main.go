package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/regressionaudit"
)

func load(name string, value any) error {
	f, err := os.Open("testdata/compat/" + name + ".json")
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected extra data in %s", name)
	}
	return nil
}
func run(args []string) error {
	var native, pg []string
	both := false
	for len(args) > 0 {
		switch args[0] {
		case "--require-both-platforms":
			both = true
		case "--postgres-results":
			if len(args) < 2 {
				return fmt.Errorf("missing postgres evidence")
			}
			pg = append(pg, args[1])
			args = args[1:]
		default:
			native = append(native, args[0])
		}
		args = args[1:]
	}
	if len(native) == 0 {
		return fmt.Errorf("usage: check-regression-map [--require-both-platforms] PLATFORM=PATH [--postgres-results PLATFORM=PATH]")
	}
	var rows []regressionaudit.Row
	var decisions []regressionaudit.Decision
	if err := load("python-go-regressions", &rows); err != nil {
		return err
	}
	if err := load("python-go-decisions", &decisions); err != nil {
		return err
	}
	if err := regressionaudit.Validate(rows, decisions); err != nil {
		return err
	}
	mod, err := os.ReadFile("go.mod")
	if err != nil {
		return err
	}
	line, _, _ := strings.Cut(string(mod), "\n")
	runs, problems := regressionaudit.ReadResults(native, pg, both, strings.TrimPrefix(line, "module "))
	problems = append(problems, regressionaudit.Report(os.Stdout, rows, len(decisions), runs)...)
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "\n"))
	}
	return nil
}
func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
