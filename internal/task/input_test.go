package task

import "testing"

func TestMaterialPathUsesRepositoryFilenames(t *testing.T) {
	for _, path := range []string{"设计/阶段 (1) [draft]+@.md", "a b/c.json"} {
		if !validMaterialPath(path) {
			t.Errorf("rejected repository file %q", path)
		}
	}
	for _, path := range []string{"/tmp/report", "D:/report", "../report", "a/.git/config", "a/.env.local", "a/private.key", "a/\x00", "a/\n", "a/\xff"} {
		if validMaterialPath(path) {
			t.Errorf("accepted material path %q", path)
		}
	}
}
