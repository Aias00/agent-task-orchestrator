package vcs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type fixtureTransport http.HandlerFunc

func (h fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	http.HandlerFunc(h).ServeHTTP(w, r)
	return w.Result(), nil
}

func TestTriggerVCSProviderContracts(t *testing.T) {
	for _, provider := range []string{"github", "gitlab", "gitea", "forgejo"} {
		t.Run(provider, func(t *testing.T) {
			ctx := t.Context()
			sha := ports.GitOID(strings.Repeat("a", 40))
			mergedSHA := ports.GitOID(strings.Repeat("b", 40))
			repo, root := "org/demo", ""
			headers, read, write := "Authorization", "Bearer reader", "Bearer writer"
			if provider == "gitlab" {
				repo, root, headers, read, write = "org/group/demo", "/api/v4", "PRIVATE-TOKEN", "reader", "writer"
			} else if provider != "github" {
				root, read, write = "/api/v1", "token reader", "token writer"
			}
			c, err := NewClient(Remote{Provider: provider, APIURL: "https://provider.fixture.invalid" + root, Repository: repo, Alias: "demo",
				Writers: []ports.PrincipalID{"fixture"}, AllowedBases: []string{"main"}}, "reader", "writer")
			if err != nil {
				t.Fatal(err)
			}
			s := ports.VCSSubject{Head: "ato/work", Base: "main", Commit: sha}
			const markup = "<!-- ato-vcs:fixture -->"
			prPath := root + "/repos/" + repo + "/pulls"
			branchPath := root + "/repos/" + repo + "/branches/ato%2Fwork"
			ciPath := root + "/repos/" + repo + "/statuses/" + string(sha)
			if provider == "github" {
				ciPath = root + "/repos/" + repo + "/commits/" + string(sha) + "/statuses"
			}
			if provider == "gitlab" {
				prPath = root + "/projects/org%2Fgroup%2Fdemo/merge_requests"
				branchPath = root + "/projects/org%2Fgroup%2Fdemo/repository/branches/ato%2Fwork"
				ciPath = root + "/projects/org%2Fgroup%2Fdemo/repository/commits/" + string(sha) + "/statuses"
			}
			created, wrongCommit, denyCI := false, false, false
			repoDoc := map[string]string{"full_name": repo}
			c.HTTP.Transport = fixtureTransport(func(w http.ResponseWriter, r *http.Request) {
				token := read
				if r.Method == http.MethodPost {
					token = write
				}
				if r.Header.Get(headers) != token {
					t.Errorf("incorrect token for %s", r.URL)
					w.WriteHeader(401)
					return
				}
				writeJSON := func(v any) { _ = json.NewEncoder(w).Encode(v) }
				headSHA := sha
				if wrongCommit {
					headSHA = mergedSHA
				}
				state := "open"
				if provider == "gitlab" {
					state = "opened"
				}
				pull := map[string]any{"number": 8, "iid": 8, "state": state, "body": markup, "description": markup,
					"html_url": "https://provider.fixture.invalid/org/demo/pulls/8", "web_url": "https://provider.fixture.invalid/org/demo/merge_requests/8",
					"head": map[string]any{"ref": s.Head, "sha": headSHA, "repo": repoDoc}, "base": map[string]any{"ref": s.Base, "repo": repoDoc},
					"source_branch": s.Head, "target_branch": s.Base, "sha": headSHA, "source_project_id": 100, "target_project_id": 100}
				switch path := r.URL.EscapedPath(); {
				case path == branchPath:
					writeJSON(map[string]any{"commit": map[string]any{"sha": headSHA, "id": headSHA}})
				case path == prPath && r.Method == http.MethodPost:
					var q map[string]string
					_ = json.NewDecoder(r.Body).Decode(&q)
					head, base, body := q["head"], q["base"], q["body"]
					if provider == "gitlab" {
						head, base, body = q["source_branch"], q["target_branch"], q["description"]
					}
					if head != s.Head || base != s.Base || !containsMarker(body, markup) {
						t.Errorf("wrong create request: %+v", q)
					}
					created = true
					writeJSON(pull)
				case path == prPath:
					if !created || r.URL.Query().Get("page") != "1" {
						writeJSON([]any{})
					} else {
						writeJSON([]any{pull})
					}
				case path == prPath+"/8":
					pull["state"], pull["merged_at"], pull["merge_commit_sha"] = "merged", "2026-11-30T13:00:00Z", mergedSHA
					writeJSON(pull)
				case path == ciPath:
					if denyCI {
						w.WriteHeader(403)
						return
					}
					if r.URL.Query().Get("page") == "1" {
						writeJSON([]any{map[string]string{"name": "CI", "context": "CI", "status": "success", "state": "success"}})
					} else {
						writeJSON([]any{})
					}
				case provider == "github" && strings.HasSuffix(path, "/check-runs"):
					writeJSON(map[string]int{"total_count": 0})
				default:
					t.Errorf("wrong platform route: %s", path)
					w.WriteHeader(404)
				}
			})
			if err := c.VerifyHead(ctx, s); err != nil {
				t.Fatal(err)
			}
			written, err := c.Create(ctx, s, "Work", "Changes", markup)
			if err != nil || written.Number != 8 || written.State != "open" || !created {
				t.Fatalf("created = %+v err=%v", written, err)
			}
			f, err := c.Find(ctx, s, markup)
			if err != nil || f == nil || len(f.CI) != 1 || f.CIState != "observed" {
				t.Fatalf("lookup = %+v err=%v", f, err)
			}
			denyCI = true
			latest, err := c.Inspect(ctx, s, 8)
			if err != nil || latest.State != "merged" || latest.CIState != "unknown" || latest.MergeCommit != mergedSHA || latest.MergedAt == nil {
				t.Fatalf("merge and unavailable CI = %+v err=%v", latest, err)
			}
			wrongCommit = true
			if _, err := c.Inspect(ctx, s, 8); err == nil {
				t.Fatal("different head commit was accepted")
			}
		})
	}
}

func TestCreateValidationOnlyClassifiesDefiniteRejection(t *testing.T) {
	const noCommits = `{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"No commits between main and ato/work"}]}`
	for _, tc := range []struct {
		name, provider, reply string
		definite              bool
	}{
		{"no commits", "github", noCommits, true},
		{"different provider", "gitea", noCommits, false},
		{"duplicate", "github", `{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"A pull request already exists"}]}`, false},
		{"truncated", "github", noCommits[:len(noCommits)-1], false},
		{"exceeds limit", "github", noCommits + strings.Repeat(" ", 32<<10), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(Remote{Provider: tc.provider, APIURL: "https://provider.fixture.invalid",
				Repository: "org/demo", Alias: "demo"}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			c.HTTP.Transport = fixtureTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/repos/org/demo/pulls" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(tc.reply))
			})
			_, err = c.Create(t.Context(), ports.VCSSubject{Head: "ato/work", Base: "main"}, "Work", "", "fixture")
			if !Rejected(err) || WriteDenied(err) != tc.definite {
				t.Fatalf("create classification = %v, definite = %t", err, WriteDenied(err))
			}
		})
	}
}

func TestCollaborationDeliveryGitHubCIPaginatesCheckRuns(t *testing.T) {
	c, err := NewClient(Remote{Provider: "github", APIURL: "https://provider.fixture.invalid",
		Repository: "fixture/demo", Alias: "demo"}, "reader", "")
	if err != nil {
		t.Fatal(err)
	}
	var unavailable bool
	c.HTTP.Transport = fixtureTransport(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if r.URL.Query().Get("per_page") != "100" {
			t.Fatal("missing page size")
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs") && page == "1":
			runs := make([]map[string]string, 100)
			for i := range runs {
				runs[i] = map[string]string{"name": "first page", "status": "completed", "conclusion": "success"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "check_runs": runs})
		case strings.HasSuffix(r.URL.Path, "/check-runs") && page == "2":
			if unavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "check_runs": []map[string]string{
				{"name": "page two", "status": "completed", "conclusion": "failure"},
			}})
		case strings.HasSuffix(r.URL.Path, "/statuses") && page == "1":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"context": "classic", "state": "success"}})
		default:
			t.Fatalf("unexpected CI request: %s", r.URL)
		}
	})
	sha := ports.GitOID(strings.Repeat("a", 40))
	f := ports.VCSFact{Commit: sha, CIState: "unknown"}
	c.observeCI(t.Context(), &f)
	if f.CIState != "observed" || len(f.CI) != 102 || f.CI[100].Conclusion != "failure" || f.CI[101].Name != "classic" {
		t.Fatalf("missing paged CI facts: %s, %d checks", f.CIState, len(f.CI))
	}
	unavailable = true
	f = ports.VCSFact{Commit: sha, CIState: "unknown"}
	c.observeCI(t.Context(), &f)
	if f.CIState != "unknown" || len(f.CI) != 0 {
		t.Fatalf("an incomplete collection was published: %+v", f)
	}
}
