package platform

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const activityFixtureEnv = "ATO_TEST_GO_ACTIVITY_FIXTURE"

func TestMain(m *testing.M) {
	if os.Getenv(activityFixtureEnv) == "1" {
		// Keep the copy of this test executable alive with its synthetic argv.
		if _, err := os.Stdout.WriteString("ready\n"); err != nil {
			os.Exit(1)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	os.Exit(m.Run())
}

func TestFullRaceActivityRecognizesTopLevelCommands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"/usr/local/go/bin/go", "test", "-race", "./..."}, true},
		{[]string{"go", "test", "./...", "-race=true", "-count=1"}, true},
		{[]string{"go", "-C", "subdir", "test", "-race", "./..."}, false},
		{[]string{"go", "test", "-C", "subdir", "-race", "./..."}, false},
		{[]string{"go", "--C=subdir", "test", "-race", "./..."}, false},
		{[]string{"go", "test", "-C=..", "-race", "./..."}, false},
		{[]string{"go", "test", "-C=./", "-race", "./..."}, true},
		{[]string{"go", "test", "-race", "./internal/task"}, false},
		{[]string{"go", "test", "-race", "-race=false", "./..."}, false},
		{[]string{"go", "test", "./...", "-args", "-race"}, false},
		{[]string{"go", "test", "-race", "-run", "TestOne", "./..."}, false},
		{[]string{"go", "test", "-race", "-exec", "./..."}, false},
		{[]string{"compile", "-race", "./...", "-test"}, false},
		{[]string{"sh", "scripts/run_go_tests.sh", "-race", "./..."}, false},
	} {
		if got := isFullRace(tc.args); got != tc.want {
			t.Errorf("isFullRace(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestFullRaceCommandsRejectsExecutableNamedGo(t *testing.T) {
	requireActivityProcessReader(t)
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(testExe)
	if err != nil {
		t.Fatal(err)
	}
	fakeGo := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(fakeGo, data, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(fakeGo, "test", "-vet", "off", "-race", "./...")
	cmd.Env = []string{activityFixtureEnv + "=1"}
	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	startActivityFixture(t, cmd)
	message, err := bufio.NewReader(ready).ReadString('\n')
	if err != nil || message != "ready\n" {
		t.Fatalf("fixture startup: got %q, err = %v", message, err)
	}

	argv, err := processArguments(cmd.Process.Pid)
	if err != nil || !isFullRace(argv) {
		t.Fatalf("fixture argv = %q, err = %v, want full-race arguments", argv, err)
	}
	if argv, _, err := activityGoCommand(cmd.Process.Pid); len(argv) != 0 || err != nil {
		t.Fatalf("activityGoCommand = (%q, %v), want no Go command", argv, err)
	}
	p := Inspector{}
	leader, err := p.Identify(t.Context(), cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if count := p.FullRaceCommands(t.Context(), leader); count == nil || *count != 0 {
		t.Fatalf("FullRaceCommands = %v, want a verified count of zero", count)
	}
}
