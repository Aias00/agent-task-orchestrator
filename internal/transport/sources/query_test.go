package sources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const listView = "1111111111111111111111111111111111111111111111111111111111111111"
const parentID = "task-11111111111111111111111111111111"
const memberID = "task-22222222222222222222222222222222"

func TestMemberReadRejectsUnrelatedEvidence(t *testing.T) {
	target := document{"task_id": parentID, "child_task_id": memberID}
	for _, row := range []document{
		{"task_id": parentID},
		{"task_id": memberID, "parent_task_id": memberID},
	} {
		if err := bindTarget(row, "team", ports.OpStatus, target); err == nil {
			t.Fatalf("accepted unrelated member status: %+v", row)
		}
	}
	for _, row := range []document{
		{"task_id": parentID},
		{"task_id": memberID, "request_id": "a", "occurrence": document{"task_id": parentID, "question_id": "a"}},
		{"task_id": memberID, "request_id": "a", "occurrence": document{"task_id": memberID, "question_id": "b"}},
	} {
		inbox := document{"task_id": parentID, "requests": []any{row}}
		if err := bindTarget(inbox, "team", ports.OpInbox, target); err == nil {
			t.Fatalf("accepted unrelated member decision: %+v", row)
		}
	}
}

func TestSourceSelectionBeforeOpen(t *testing.T) {
	for _, tt := range []struct {
		name           string
		op             ports.Operation
		args           document
		local, cluster bool
	}{
		{"qualified task", ports.OpStatus, document{"task_id": "team:" + parentID}, false, true},
		{"qualified member", ports.OpInbox, document{"task_id": parentID, "child_task_id": "desk:" + memberID}, true, false},
		{"qualified parent", ports.OpList, document{"parent_task_id": "team:" + parentID}, false, true},
		{"local path", ports.OpList, document{"local_repo_path": "."}, true, false},
		{"local questions", ports.OpInbox, document{}, true, false},
		{"node filter", ports.OpActionItems, document{"node": "east"}, false, true},
		{"bare task", ports.OpStatus, document{"task_id": parentID}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q, err := Select(tt.op, tt.args, "")
			if err != nil || q.Includes("desk", ports.LocalAuthority) != tt.local || q.Includes("team", ports.ClusterAuthority) != tt.cluster {
				t.Fatalf("unexpected selection %+v, err %v", q, err)
			}
		})
	}
	if _, err := Select(ports.OpInbox, document{"task_id": "team:" + parentID, "child_task_id": "desk:" + memberID}, ""); err == nil {
		t.Fatal("accepted selectors for different authorities")
	}
}

func TestListCursorCannotMoveBetweenBackends(t *testing.T) {
	calls := 0
	reader := ReadFunc(func(_ context.Context, _ ports.Operation, args document) envelope.Result {
		calls++
		return envelope.OK(document{"view_digest": listView, "tasks": []document{{"task_id": parentID}}, "has_more": true, "next_cursor": parentID})
	})
	set := Set{{ID: "desk", Authority: ports.LocalAuthority, Reader: reader}}
	q, err := Select(ports.OpList, document{"limit": int64(1)}, "")
	if err != nil {
		t.Fatal(err)
	}
	first := set.Query(t.Context(), q)
	var page sourcePage
	if !first.OK || json.Unmarshal(first.Data, &page) != nil || page.Next == "" {
		t.Fatalf("missing continuation %+v", first)
	}
	set[0].Authority = ports.ClusterAuthority
	next, err := Select(ports.OpList, document{"limit": int64(1), "cursor": page.Next}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result := set.Query(t.Context(), next); result.OK || code(result) != ports.ErrStaleRequest || calls != 1 {
		t.Fatalf("cursor reused against changed authority: %+v, reads %d", result, calls)
	}
}

func TestListRequiresProofOnlyForContinuation(t *testing.T) {
	reader := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
		return envelope.OK(document{"tasks": []document{{"task_id": parentID}, {"task_id": memberID}}})
	})
	set := Set{{ID: "team", Authority: ports.ClusterAuthority, Reader: reader}}
	q, err := Select(ports.OpList, document{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result := set.Query(t.Context(), q); !result.OK {
		t.Fatalf("legacy single page failed: %+v", result)
	}
	// Even an empty old controller response must be bound if another
	// source still has rows to consume.
	empty := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
		return envelope.OK(document{"tasks": []document{}})
	})
	set[0].Reader = empty
	desk := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
		return envelope.OK(document{"view_digest": listView, "tasks": []document{{"task_id": parentID}}, "has_more": true, "next_cursor": parentID})
	})
	set = append(set, Source{ID: "desk", Authority: ports.LocalAuthority, Reader: desk})
	if result := set.Query(t.Context(), q); result.OK || code(result) != ports.ErrUnsupportedCapability {
		t.Fatalf("issued continuation without a controller grant binding: %+v", result)
	}
}

func TestPartialListPreservesSourceFailureWithoutViewDigest(t *testing.T) {
	legacy := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
		return envelope.OK(document{"tasks": []document{{"task_id": parentID}}, "has_more": true, "next_cursor": parentID})
	})
	offline := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
		return failure(ports.ErrNodeUnavailable)
	})
	set := Set{{"team", ports.ClusterAuthority, legacy}, {"offline", ports.ClusterAuthority, offline}}
	q, err := Select(ports.OpList, document{"limit": 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	result := set.Query(t.Context(), q)
	var page struct {
		sourcePage
		Partial bool      `json:"partial"`
		Errors  []problem `json:"source_errors"`
	}
	if !result.OK || json.Unmarshal(result.Data, &page) != nil || !page.Partial ||
		len(page.Tasks) != 1 || page.Tasks[0]["task_ref"] != "team:"+parentID ||
		!page.More || page.Next != "" || len(page.Errors) != 1 ||
		page.Errors[0] != (problem{"offline", ports.ErrNodeUnavailable}) {
		t.Fatalf("partial page = %s, error = %+v", result.Data, result.Error)
	}
}

func TestFilteredListContinuationTracksVisibleSources(t *testing.T) {
	for _, visible := range []bool{false, true} {
		teamVisible := visible
		desk := ReadFunc(func(_ context.Context, _ ports.Operation, args document) envelope.Result {
			if args["cursor"] == nil {
				return envelope.OK(document{"view_digest": listView, "tasks": []document{{"task_id": parentID}}, "has_more": true, "next_cursor": parentID})
			}
			return envelope.OK(document{"view_digest": listView, "tasks": []document{{"task_id": memberID}}})
		})
		team := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
			if !teamVisible {
				return failure(ports.ErrNotFound)
			}
			return envelope.OK(document{"view_digest": listView, "tasks": []document{{"task_id": memberID}}})
		})
		set := Set{{"desk", ports.LocalAuthority, desk}, {"team", ports.ClusterAuthority, team}}
		args := document{"repo": "demo", "limit": int64(1)}
		q, err := Select(ports.OpList, args, "")
		if err != nil {
			t.Fatal(err)
		}
		first := set.Query(t.Context(), q)
		var page sourcePage
		if !first.OK || json.Unmarshal(first.Data, &page) != nil || page.Next == "" {
			t.Fatalf("missing first page %+v", first)
		}
		args["cursor"] = page.Next
		next, err := Select(ports.OpList, args, "")
		if err != nil {
			t.Fatal(err)
		}
		if result := set.Query(t.Context(), next); !result.OK {
			t.Fatalf("unchanged visibility rejected: %+v", result)
		}
		teamVisible = !visible
		if result := set.Query(t.Context(), next); result.OK || code(result) != ports.ErrStaleRequest {
			t.Fatalf("continued across a namespace visibility change: %+v", result)
		}
	}
}

func TestMemberSelectorCannotDisambiguateBareParent(t *testing.T) {
	one := ReadFunc(func(context.Context, ports.Operation, document) envelope.Result {
		return envelope.OK(document{"task_id": memberID, "parent_task_id": parentID})
	})
	two := ReadFunc(func(_ context.Context, _ ports.Operation, args document) envelope.Result {
		if args["child_task_id"] != nil {
			return failure(ports.ErrNotFound)
		}
		return envelope.OK(document{"task_id": parentID})
	})
	set := Set{{"desk", ports.LocalAuthority, one}, {"team", ports.ClusterAuthority, two}}
	q, err := Select(ports.OpStatus, document{"task_id": parentID, "child_task_id": memberID}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result := set.Query(t.Context(), q); result.OK || code(result) != ports.ErrTaskIDCollision {
		t.Fatalf("implicitly picked a parent using its child: %+v", result)
	}
}

func TestPersonalBoardRequiresAccessAcknowledgment(t *testing.T) {
	ctx := auth.WithBoardAccess(context.Background(), auth.BoardAccess{Answer: true})
	ctx = auth.WithBoardAccess(ctx, auth.BoardAccess{Control: true})
	// A second context may narrow the first grant, never replace it.
	ceiling := auth.BoardAccess{}.Wire()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(auth.BoardAccessHeader) != ceiling {
			t.Error("missing read-only access ceiling")
		}
		w.Header().Set("ATO-Task-Principal", "fixture")
		switch r.URL.Path {
		case "/wider":
			w.Header().Set(auth.BoardAccessHeader, auth.BoardAccess{Answer: true}.Wire())
		case "/duplicate":
			w.Header().Add(auth.BoardAccessHeader, ceiling)
			w.Header().Add(auth.BoardAccessHeader, ceiling)
		}
		_ = json.NewEncoder(w).Encode(envelope.OK(map[string]string{"pending": "private"}))
	}))
	defer peer.Close()
	c := ClusterReader{Principal: "fixture", Origin: peer.URL, Client: peer.Client(), Board: true}
	for _, path := range []string{"/legacy", "/wider", "/duplicate"} {
		for _, op := range []ports.Operation{ports.OpStatus, ports.OpActionItems, ports.OpExecutionBoard} {
			if r := c.get(ctx, path, op); r.OK || code(r) != ports.ErrUnsupportedCapability {
				t.Errorf("%s %s accepted unconfirmed access: %+v", path, op, r)
			}
		}
	}
}
