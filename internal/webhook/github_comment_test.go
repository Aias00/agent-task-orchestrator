package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestGitHubCommentReceiptRestart(t *testing.T) {
	for _, tc := range []struct {
		name                string
		recovered, terminal bool
	}{
		{"truncated", true, false}, {"lost-during-save", true, true}, {"404-replacement", true, true},
		{"multiple-trusted", false, false}, {"wrong-author", false, false}, {"unreadable-page", false, false},
		{"changed-token", false, false}, {"wrong-request", false, false}, {"unknown-exhausted", false, false},
		{"route-removed", false, false}, {"missing-intent", false, false},
		{"missing-last-page", false, false}, {"empty-next-page", false, false}, {"unknown-author", false, false}, {"partial-identity", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "state")
			const endpoint = "http://127.0.0.1:8765/api/v1/tasks"
			gh := githubTestSettings(t)
			now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
			db := openFixtureStore(t, dir, endpoint)
			status := "running"
			ato := newSubmitter(endpoint, webhooktest.BearerToken)
			ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected task side effect: %s", req.Method)
				}
				rec := httptest.NewRecorder()
				writeJSON(rec, envelope.OK(map[string]any{"status": status}))
				return rec.Result(), nil
			})
			const issue = "/repos/acme/demo/issues/7"
			posts, labels, edits, reads := 0, 0, 0, 0
			var createBody string
			transport := staticTransport(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				path := req.URL.Path
				switch {
				case req.Method == http.MethodPost && path == issue+"/comments":
					posts++
					var comment struct{ Body string }
					if json.NewDecoder(req.Body).Decode(&comment) != nil || !strings.Contains(comment.Body, "<!-- ato-writeback:") {
						t.Fatalf("missing writeback marker: %q", comment.Body)
					}
					createBody = comment.Body
					var pending int
					if err := db.db.QueryRow("SELECT writeback FROM github_tasks").Scan(&pending); err != nil || pending != githubAwaitingReceipt {
						t.Fatalf("POST preceded durable intent: %d %v", pending, err)
					}
					rec.WriteHeader(http.StatusCreated)
					if tc.name == "lost-during-save" {
						writeJSON(rec, map[string]int{"id": 777})
					} else {
						_, _ = io.WriteString(rec, "{")
					}
				case req.Method == http.MethodGet && path == "/user":
					reads++
					if tc.name == "partial-identity" {
						rec.Header().Set("Content-Range", "bytes 0-8/16")
					}
					writeJSON(rec, map[string]int{"id": 33})
				case req.Method == http.MethodGet && path == issue+"/comments":
					reads++
					if req.URL.Host != "api.github.com" {
						t.Fatalf("followed external link %s", req.URL.Host)
					}
					item := func(id, user int, body string) map[string]any {
						return map[string]any{"id": id, "user": map[string]int{"id": user}, "body": body, "issue_url": githubDefaultAPI + issue}
					}
					switch req.URL.Query().Get("page") {
					case "1":
						rec.Header().Set("Link", `<https://untrusted.invalid/ignored?page=2>; rel="next"`)
						if tc.name == "missing-last-page" {
							rec.Header().Add("Link", `<https://api.github.com/repos/acme/demo/issues/7/comments?page=3>; rel="last"`)
						}
						items := []any{item(555, 22, createBody)}
						if tc.name == "unknown-author" {
							items = append(items, item(600, 0, createBody))
						}
						if tc.name == "multiple-trusted" || tc.name == "unreadable-page" || tc.name == "empty-next-page" {
							items = append(items, item(666, 33, createBody))
						}
						writeJSON(rec, items)
					case "2":
						switch tc.name {
						case "wrong-author":
							writeJSON(rec, []any{item(777, 22, createBody)})
						case "wrong-request":
							writeJSON(rec, []any{item(777, 33, createBody+" edited")})
						case "unreadable-page":
							rec.WriteHeader(http.StatusForbidden)
						case "unknown-exhausted", "empty-next-page":
							writeJSON(rec, []any{})
						default:
							writeJSON(rec, []any{item(777, 33, createBody)})
						}
					default:
						t.Fatal("unexpected page")
					}
				case req.Method == http.MethodPatch && path == "/repos/acme/demo/issues/comments/444":
					rec.WriteHeader(http.StatusNotFound)
				case req.Method == http.MethodPatch && path == "/repos/acme/demo/issues/comments/777":
					edits++
					raw, _ := io.ReadAll(req.Body)
					if !strings.Contains(string(raw), "**passed**") {
						t.Fatal("did not refresh recovered state")
					}
				case req.Method == http.MethodPost && path == issue+"/labels":
					labels++
					raw, _ := io.ReadAll(req.Body)
					if !strings.Contains(string(raw), "ato:"+githubStateForStatus(status)) {
						t.Fatalf("wrong label %s", raw)
					}
				default:
					t.Fatalf("unexpected GitHub request %s %s", req.Method, path)
				}
				return rec.Result(), nil
			})
			open := func() *githubWorker {
				recv, err := openGitHubReceiver(db, gh, ato, webhooktest.BearerToken, "", func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				recv.writer.client.Transport = transport
				return &githubWorker{recv: recv, now: func() time.Time { return now }}
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			w := open()
			if got := githubPost(t, w.recv, "issues", "receipt", githubIssueLabelBody, true); got.Code != http.StatusOK {
				t.Fatal(got.Code)
			}
			exec("UPDATE jobs SET task_id=?,state='submitted'", webhooktest.TaskID)
			if tc.name == "404-replacement" {
				exec("UPDATE github_tasks SET comment_id='444'")
			}
			if tc.name == "lost-during-save" {
				exec("CREATE TRIGGER interrupt BEFORE UPDATE OF comment_id ON github_tasks WHEN NEW.comment_id='777' BEGIN SELECT RAISE(ABORT,'crash'); END")
			}
			if tc.name == "missing-intent" {
				exec("CREATE TRIGGER interrupt BEFORE UPDATE OF comment_receipt ON github_tasks BEGIN SELECT RAISE(ABORT,'crash'); END")
			}
			if err := w.poll(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.name == "missing-intent" {
				if posts+labels+edits+reads != 0 {
					t.Fatal("wrote without durable intent")
				}
				return
			}
			if posts != 1 || labels+edits+reads != 0 {
				t.Fatalf("first poll %d %d %d %d", posts, labels, edits, reads)
			}
			exec("DROP TRIGGER IF EXISTS interrupt")
			if err := db.close(); err != nil {
				t.Fatal(err)
			}
			db = openFixtureStore(t, dir, endpoint)
			w = open()
			if tc.terminal {
				status = "completed"
			}
			if tc.name == "changed-token" {
				w.recv.writer.token = "another-credential"
			}
			if tc.name == "route-removed" {
				delete(gh.routes, "acme/demo")
			}
			for range githubAttemptLimit + 1 {
				now = now.Add(20 * time.Minute)
				if err := w.poll(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var id, state, diagnostic string
			var done bool
			var attempts int
			if err := db.db.QueryRow("SELECT comment_id,last_state,last_error,done,attempts FROM github_tasks").Scan(&id, &state, &diagnostic, &done, &attempts); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, githubAssociations, nil)
			req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
			res := httptest.NewRecorder()
			w.recv.ServeHTTP(res, req)
			if res.Code != 200 || strings.Contains(res.Body.String(), "binding") || strings.Contains(res.Body.String(), githubTestToken) || strings.Contains(res.Body.String(), `"comment_receipt_pending":true`) == tc.recovered {
				t.Fatalf("association %s", res.Body.String())
			}
			if posts != 1 {
				t.Fatalf("repeated POST %d", posts)
			}
			if tc.recovered {
				if id != "777" || state != githubStateForStatus(status) || done != tc.terminal || diagnostic != "" || labels != 1 || edits > 1 || (edits == 1) != tc.terminal || reads != 3 {
					t.Fatalf("recovery id=%q state=%q done=%v diagnostic=%q labels=%d edits=%d reads=%d", id, state, done, diagnostic, labels, edits, reads)
				}
			} else if id != "" || state != "" || done || attempts != githubAttemptLimit || diagnostic != errGitHubCommentUnknown.Error() || labels+edits != 0 {
				t.Fatalf("unconfirmed id=%q state=%q done=%v attempts=%d diagnostic=%q labels=%d edits=%d", id, state, done, attempts, diagnostic, labels, edits)
			}
			if (tc.name == "changed-token" || tc.name == "route-removed") && reads != 0 {
				t.Fatal("read after binding changed")
			}
		})
	}
}

func TestGitHubCommentMigrationLeavesOldDeliveryAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	const endpoint = "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	open := func() *githubReceiver {
		recv, err := openGitHubReceiver(db, githubTestSettings(t), newSubmitter(endpoint, webhooktest.BearerToken), webhooktest.BearerToken, "", time.Now)
		if err != nil {
			t.Fatal(err)
		}
		return recv
	}
	post := func(recv *githubReceiver, key string) {
		if got := githubPost(t, recv, "issues", key, githubIssueLabelBody, true); got.Code != http.StatusOK {
			t.Fatalf("%s: %d", key, got.Code)
		}
	}
	post(open(), "old")
	if _, err := db.db.Exec("ALTER TABLE github_tasks DROP COLUMN comment_receipt"); err != nil {
		t.Fatal(err)
	}
	recv := open()
	post(recv, "old")
	post(recv, "new")
	var old, new bool
	if err := db.db.QueryRow("SELECT (SELECT comment_receipt IS NULL FROM github_tasks WHERE delivery_id='old'), (SELECT comment_receipt='{}' FROM github_tasks WHERE delivery_id='new')").Scan(&old, &new); err != nil || !old || !new {
		t.Fatalf("legacy=%v new=%v err=%v", old, new, err)
	}
}

func TestGitHubCommentRefusesBrokenPagination(t *testing.T) {
	for _, header := range []string{
		`<https://api.github.com/?page=3>; rel="next"`,
		`<https://api.github.com/?page=3>; rel="last"`,
		`<https://api.github.com/?page=2&page=3>; rel="next"`,
		`<https://api.github.com/?page=2>; rel="next", <https://api.github.com/?page=2>; rel="next"`,
		`<broken>; rel=next`,
	} {
		var pages githubCommentPages
		if _, err := pages.next([]string{header}, 1, 30); err == nil {
			t.Fatalf("accepted %q", header)
		}
	}
}

func TestGitHubCommentPageContinuity(t *testing.T) {
	const second = `<https://api.github.com/?page=2>; rel="next"`
	const third = `<https://api.github.com/?page=3>; rel="next"`
	const end = `<https://api.github.com/?page=3>; rel="last"`
	const previous = `<https://api.github.com/?page=2>; rel="prev"`
	var pages githubCommentPages
	if more, err := pages.next([]string{second, end}, 1, 30); err != nil || !more {
		t.Fatalf("first page: %v %v", more, err)
	}
	changed := pages
	if _, err := changed.next([]string{third, `<https://api.github.com/?page=4>; rel="last"`}, 2, 30); err == nil {
		t.Fatal("accepted changing last page")
	}
	if more, err := pages.next([]string{third}, 2, 30); err != nil || !more {
		t.Fatalf("intermediate page: %v %v", more, err)
	}
	if more, err := pages.next([]string{previous}, 3, 30); err != nil || more {
		t.Fatalf("full final page: %v %v", more, err)
	}
	var unadvertised githubCommentPages
	if more, err := unadvertised.next(nil, 1, 30); err != nil || !more {
		t.Fatalf("missing pagination on full page: %v %v", more, err)
	}
	if more, err := unadvertised.next(nil, 2, 0); err != nil || more {
		t.Fatalf("empty probe: %v %v", more, err)
	}
}
