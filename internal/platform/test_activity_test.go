package platform

import "testing"

func TestFullRaceActivityRecognizesTopLevelCommands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"/usr/local/go/bin/go", "test", "-race", "./..."}, true},
		{[]string{"go", "test", "./...", "-race=true", "-count=1"}, true},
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
