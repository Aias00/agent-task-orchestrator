package record

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func MigrationDigest(v any) (ports.SHA256, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return contract.SHA256(raw), nil
}

// MigrationLedger describes a consistent, read-only view of one database.
type MigrationLedger struct {
	Schema   int                          `json:"schema"`
	Digest   ports.SHA256                 `json:"sha256"`
	Tables   map[string]MigrationTable    `json:"tables"`
	Tasks    []MigrationTask              `json:"tasks,omitempty"`
	Binding  ports.NodeBinding            `json:"binding"`
	Nodes    []ports.NodeBinding          `json:"nodes,omitempty"`
	Blockers []MigrationBlocker           `json:"blockers,omitempty"`
	Links    MigrationLinks               `json:"links,omitempty"`
	Runs     map[ports.RunID]ports.TaskID `json:"runs,omitempty"`
}

func (l *MigrationLedger) BindRun(run ports.RunID, task ports.TaskID) error {
	if old := l.Runs[run]; !contract.ValidID(string(run), "run") || !contract.ValidID(string(task), "task") || old != "" && old != task {
		return Error(ports.ErrBindingChanged)
	}
	if l.Runs == nil {
		l.Runs = make(map[ports.RunID]ports.TaskID)
	}
	l.Runs[run] = task
	return nil
}

type MigrationLinks map[string]map[ports.TaskID]ports.TaskID

type MigrationRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func ReadMigrationLinks(sources MigrationRows, entries func() (MigrationRows, error)) (MigrationLinks, error) {
	links := make(MigrationLinks)
	for sources.Next() {
		var source string
		if err := sources.Scan(&source); err != nil {
			return nil, err
		}
		if !contract.ValidAlias(source) {
			return nil, Error(ports.ErrStateCorrupt)
		}
		links[source] = make(map[ports.TaskID]ports.TaskID)
	}
	if err := sources.Err(); err != nil {
		return nil, err
	}
	rows, err := entries()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var source string
		var old, task ports.TaskID
		if err := rows.Scan(&source, &old, &task); err != nil {
			return nil, err
		}
		if links[source] == nil || !contract.ValidID(string(old), "task") || !contract.ValidID(string(task), "task") {
			return nil, Error(ports.ErrStateCorrupt)
		}
		links[source][old] = task
	}
	return links, rows.Err()
}

type MigrationTable struct {
	Rows   int          `json:"rows"`
	Digest ports.SHA256 `json:"sha256"`
}

type MigrationTask struct {
	ID         ports.TaskID                   `json:"id"`
	Local      ports.TaskID                   `json:"local_id,omitempty"`
	Parent     ports.TaskID                   `json:"parent_id,omitempty"`
	Member     string                         `json:"member,omitempty"`
	Owner      ports.PrincipalID              `json:"owner,omitempty"`
	Node       ports.NodeBinding              `json:"node"`
	Kind       ports.TaskKind                 `json:"kind"`
	Spec       ports.SHA256                   `json:"spec_sha256,omitempty"`
	Base       ports.GitOID                   `json:"base,omitempty"`
	Run        ports.RunID                    `json:"run_id,omitempty"`
	Mirror     bool                           `json:"mirror,omitempty"`
	Origin     string                         `json:"origin,omitempty"`
	Repo       ports.SHA256                   `json:"repository_sha256,omitempty"`
	Graph      ports.SHA256                   `json:"graph_sha256,omitempty"`
	Sites      map[ports.NodeID]MigrationSite `json:"sites,omitempty"`
	Generation *ports.Generation              `json:"generation,omitempty"`
	Manifest   ports.SHA256                   `json:"manifest_sha256,omitempty"`
	Migrated   bool                           `json:"migrated,omitempty"`
}

type MigrationSite struct {
	Repo     ports.SHA256     `json:"repository_sha256"`
	Instance ports.InstanceID `json:"instance"`
}

func MigrationRepository(root string, key ports.RepoKey) ports.SHA256 {
	digest, _ := MigrationDigest([]any{root, key})
	return digest
}

// AddParent inventories workflow members and their run bindings. The frozen
// definition can be compared across mirrors, whose top-level repository
// witness is rewritten to the mirror's own placement.
func (l *MigrationLedger) AddParent(p Parent) error {
	definition, err := Decode[Object](string(p.SpecDoc))
	if err != nil {
		return err
	}
	delete(definition, "repo_root")
	delete(definition, "repo_key")
	graphDoc, err := json.Marshal([]any{definition, p.Graph})
	if err != nil {
		return err
	}
	graphDoc, err = contract.CanonicalJSON(graphDoc)
	if err != nil {
		return err
	}
	graph := contract.SHA256(graphDoc)
	root := MigrationTask{ID: p.Task.ID, Owner: p.Task.Owner, Kind: ports.ParentTask,
		Spec: p.SpecDigest, Base: p.Definition.Spec.Base, Mirror: p.Mirror, Graph: graph,
		Repo: MigrationRepository(p.Task.Repository.Root, p.Task.Repository.Key), Sites: make(map[ports.NodeID]MigrationSite)}
	if p.Mirror {
		root.Node = ports.NodeBinding{Cluster: p.Cluster, Node: Get[ports.NodeID](p.State, "mirror_node_id"),
			Instance: Get[ports.InstanceID](p.State, "mirror_instance_id")}
	}
	for node, repo := range p.Definition.NodeRepositories {
		root.Sites[node] = MigrationSite{Repo: MigrationRepository(repo.Root, repo.Key), Instance: p.Instances[node]}
	}
	l.Tasks = append(l.Tasks, root)
	for _, c := range append(p.Children, p.Final) {
		alias := p.Definition.Placement(c.Task.ChildName, false)
		repo := p.Definition.NotificationRepository(c.Task.ChildName)
		frozen := p.Definition.Spec
		if c.Task.Kind != ports.FinalTask {
			for _, child := range p.Definition.Children {
				if child.Name == c.Task.ChildName {
					frozen = child.Spec
					break
				}
			}
			if c.Manifest != nil && c.Manifest.Base != "" {
				var tree ports.GitOID
				if c.Manifest.InputTree != nil {
					tree = *c.Manifest.InputTree
				}
				frozen, err = contract.RebaseTask(frozen, c.Manifest.Base, tree)
				if err != nil {
					return err
				}
			}
		}
		t := MigrationTask{ID: c.Task.ID, Parent: p.Task.ID, Member: c.Task.ChildName, Owner: p.Task.Owner,
			Kind: c.Task.Kind, Node: ports.NodeBinding{Cluster: p.Cluster, Node: alias, Instance: p.Instances[alias]},
			Mirror: p.Mirror, Repo: MigrationRepository(repo.Root, repo.Key), Generation: &c.Generation, Spec: frozen.Digest, Base: frozen.Base}
		if c.RunID != nil {
			t.Run = *c.RunID
			if err := l.BindRun(t.Run, t.ID); err != nil {
				return err
			}
		}
		// Rebuilds clear the current run field and preserve the previous
		// execution only in the member's checkpoint history.
		var history []struct {
			Run *ports.RunID `json:"run_id"`
		}
		if raw := p.Nodes[t.Member]["history"]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &history); err != nil {
				return Error(ports.ErrStateCorrupt)
			}
		}
		for _, previous := range history {
			if previous.Run != nil {
				if err := l.BindRun(*previous.Run, t.ID); err != nil {
					return err
				}
			}
		}
		if c.Manifest != nil {
			t.Manifest = c.Manifest.Digest
		}
		l.Tasks = append(l.Tasks, t)
	}
	return nil
}

type MigrationBlocker struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
