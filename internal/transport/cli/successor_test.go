package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSuccessorRequestStrict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request.json")
	for _, body := range []string{
		`{"task_id":"a","task_id":"b"}`, `{"reviewer":null}`, `{"Agent":{}}`,
		`{"expected":{"extra":"no"}}`, `{"budget_group_id":"no"}`, `{"handoff_refs":[{"text":"no"}]}`,
		`{"request_id":"a","budget":1}`, `{"policy":{}}`, `{"task_id":"a"}{}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readSuccessorRequest(path); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}
