package contract

import "testing"

func FuzzGitGlobMatch(f *testing.F) {
	f.Add("**/*.test.js", "test/unit/example.test.js")
	f.Add("test/*/**", "test/a/b")
	f.Add("[", "test/a")
	f.Fuzz(func(t *testing.T, pattern, name string) {
		_ = gitGlobMatch(pattern, name)
	})
}

func FuzzJavaScriptInferenceTokens(f *testing.F) {
	f.Add("require('./fixture')")
	f.Add("import\n('./fixture')")
	f.Add("import value from './fixture'")
	f.Fuzz(func(t *testing.T, source string) {
		_, _ = findJavaScriptCall(source, 0, "import")
		_, _ = findJavaScriptCall(source, 0, "require")
		_, _, _ = staticJavaScriptString(source)
	})
}
