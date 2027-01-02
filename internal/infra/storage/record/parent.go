package record

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const Final = "__final__"

type Object map[string]json.RawMessage

func Get[T any](o Object, k string) (out T) {
	if b := o[k]; len(b) > 0 {
		_ = json.Unmarshal(b, &out)
	}
	return
}

func (o Object) Set(k string, v any) error {
	doc, err := JSON(v)
	if err == nil {
		o[k] = Document(doc)
	}
	return err
}

func StableTaskID(parent ports.TaskID, name string) ports.TaskID {
	namespace := [16]byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	h := sha1.New()
	h.Write(namespace[:])
	h.Write([]byte(string(parent) + "/" + name))
	b := h.Sum(nil)[:16]
	b[6] = (b[6] & 0x0f) | 0x50
	b[8] = (b[8] & 0x3f) | 0x80
	return ports.TaskID("task-" + hex.EncodeToString(b))
}

type Parent struct {
	ports.ParentSnapshot
	State         Object
	SpecDoc       json.RawMessage
	SpecDigest    ports.SHA256
	Backend       string
	Cluster       ports.ClusterID
	Instances     map[ports.NodeID]ports.InstanceID
	Nodes         map[string]Object
	Notifications map[ports.NoticeID]ParentNotification
	FollowThrough map[string]ports.NoticeFollowThrough
	// The execution authority can reject a stale local member while the
	// scheduler checkpoint catches up. This overlay never changes the ledger.
	FollowThroughExcluded map[ports.TaskID]bool
	FollowThroughFacts    map[ports.TaskID]FollowThroughFacts
	BoardPhases           map[ports.TaskID]BoardPhase
}

func DecodeParent(id ports.TaskID, owner ports.PrincipalID, spec string, digest ports.SHA256, state string, stop bool, epoch ports.Epoch, at float64) (Parent, error) {
	p := Parent{SpecDoc: Document(spec), SpecDigest: digest}
	if !strings.HasPrefix(string(id), "task-") {
		return p, Error(ports.ErrLegacyTaskState)
	}
	if err := json.Unmarshal([]byte(state), &p.State); err != nil || p.State == nil {
		return p, Error(ports.ErrStateCorrupt)
	}
	if Get[int](p.State, "format_version") != 1 {
		return p, Error(ports.ErrUnsupportedVersion)
	}
	// The frozen Python parent projection already treats receipt_outbox
	// as private. Keep the new delivery state within that boundary.
	outbox := Get[Object](p.State, "receipt_outbox")
	if raw, ok := outbox[ParentNoticeField]; ok {
		if err := json.Unmarshal(raw, &p.Notifications); err != nil || p.Notifications == nil {
			return p, Error(ports.ErrStateCorrupt)
		}
	}
	if raw, ok := outbox[parentFollowThroughField]; ok {
		if err := json.Unmarshal(raw, &p.FollowThrough); err != nil || p.FollowThrough == nil {
			return p, Error(ports.ErrStateCorrupt)
		}
	}
	if raw, ok := outbox[BoardPhaseField]; ok {
		if err := json.Unmarshal(raw, &p.BoardPhases); err != nil || p.BoardPhases == nil {
			return p, Error(ports.ErrStateCorrupt)
		}
	}
	if raw, ok := outbox[dagTaskTimesField]; ok {
		if err := json.Unmarshal(raw, &p.TaskTimes); err != nil || p.TaskTimes == nil {
			return p, Error(ports.ErrStateCorrupt)
		}
	}
	if p.Notifications != nil || p.BoardPhases != nil || p.TaskTimes != nil || p.FollowThrough != nil {
		delete(outbox, ParentNoticeField)
		delete(outbox, parentFollowThroughField)
		delete(outbox, BoardPhaseField)
		delete(outbox, dagTaskTimesField)
		if len(outbox) == 0 {
			delete(p.State, "receipt_outbox")
		} else if err := p.State.Set("receipt_outbox", outbox); err != nil {
			return p, err
		}
		public, err := JSON(p.State)
		if err != nil {
			return p, err
		}
		state = public
	}
	p.Backend = Get[string](p.State, "backend")
	p.Mirror = Get[bool](p.State, "cluster_mirror")
	p.Cluster = Get[ports.ClusterID](p.State, "cluster_id")
	p.Nodes = Get[map[string]Object](p.State, "nodes")
	p.Task = ports.TaskBinding{ID: id, Owner: owner, Kind: ports.ParentTask, ControlEpoch: &epoch}
	p.Stop, p.Epoch, p.Updated, p.Status, p.Document = stop, epoch, Time(at), Get[ports.TaskState](p.State, "status"), Document(state)
	if stopAt := Get[float64](p.State, "stop_requested_at"); stop && stopAt > 0 {
		when := Time(stopAt).UTC()
		p.StopAt = &when
	}
	if p.Status == "" || p.Nodes == nil || p.Nodes[Final] == nil {
		return p, Error(ports.ErrStateCorrupt)
	}
	p.Definition = ports.ParentDefinition{Document: p.SpecDoc, Digest: p.SpecDigest}
	var specWire struct {
		Alias    ports.RepoAlias `json:"repo_alias"`
		Root     string          `json:"repo_root"`
		Key      ports.RepoKey   `json:"repo_key"`
		Base     ports.GitOID    `json:"base_commit"`
		Bindings map[ports.NodeID]struct {
			Root string        `json:"root"`
			Key  ports.RepoKey `json:"key"`
		} `json:"bindings"`
		Parent json.RawMessage `json:"parent"`
		Nodes  []struct {
			ID           string                         `json:"id"`
			NodeID       *ports.NodeID                  `json:"node_id"`
			Depends      []string                       `json:"depends_on"`
			Spec         json.RawMessage                `json:"spec"`
			Deliverables []string                       `json:"deliverables"`
			Consumes     []ports.DeliverableConsumption `json:"consumes"`
		} `json:"nodes"`
		Capabilities map[ports.NodeID]struct {
			Instance ports.InstanceID `json:"instance_id"`
		} `json:"capabilities"`
		Order       []string      `json:"order"`
		Integration *ports.NodeID `json:"integration_node_id"`
		Final       *ports.NodeID `json:"final_node_id"`
	}
	limit, auto, err := ports.FrozenParentParallelism(p.SpecDoc)
	if err != nil {
		return p, Error(ports.ErrStateCorrupt)
	}
	if err := json.Unmarshal(p.SpecDoc, &specWire); err != nil {
		return p, Error(ports.ErrStateCorrupt)
	}
	p.Definition.MaxParallel, p.Definition.AutoParallel = limit, auto
	p.Task.Repository = ports.Repository{Alias: specWire.Alias, Root: specWire.Root, Key: specWire.Key}
	if p.Task.Repository.Root == "" {
		var embedded struct {
			Root string        `json:"repo"`
			Key  ports.RepoKey `json:"repo_key"`
		}
		if err := json.Unmarshal(specWire.Parent, &embedded); err != nil {
			return p, Error(ports.ErrStateCorrupt)
		}
		p.Task.Repository.Root, p.Task.Repository.Key = embedded.Root, embedded.Key
	}
	if len(specWire.Bindings) > 0 {
		p.Instances = make(map[ports.NodeID]ports.InstanceID, len(specWire.Bindings))
		p.Definition.NodeRepositories = make(map[ports.NodeID]ports.Repository, len(specWire.Bindings))
		for id, b := range specWire.Bindings {
			p.Instances[id] = specWire.Capabilities[id].Instance
			p.Definition.NodeRepositories[id] = ports.Repository{Alias: specWire.Alias, Root: b.Root, Key: b.Key}
		}
	}
	// The workflow row carries a public alias. Embedded check manifests
	// belong to the checkout of the member that will execute them.
	finalRepo := p.Task.Repository
	if specWire.Final != nil && len(specWire.Bindings) > 0 {
		var ok bool
		finalRepo, ok = p.Definition.NodeRepositories[*specWire.Final]
		if !ok {
			return p, Error(ports.ErrBindingChanged)
		}
	}
	var e error
	p.Definition.Spec, e = Frozen(nil, finalRepo, specWire.Base, "", specWire.Parent)
	if e != nil {
		return p, e
	}
	p.Definition.Integration, p.Definition.FinalExecution = specWire.Integration, specWire.Final
	for _, n := range specWire.Nodes {
		repo := p.Task.Repository
		if n.NodeID != nil {
			if named, ok := p.Definition.NodeRepositories[*n.NodeID]; ok {
				repo = named
			}
		}
		sp, e := Frozen(nil, repo, "", "", n.Spec)
		if e != nil {
			return p, e
		}
		p.Definition.Children = append(p.Definition.Children, ports.ChildDefinition{Name: n.ID, DependsOn: n.Depends,
			Execution: n.NodeID, Spec: sp, Deliverables: n.Deliverables, Consumes: n.Consumes})
	}
	if err := p.readGraph(); err != nil {
		return p, err
	}
	names := append([]string(nil), specWire.Order...)
	if len(p.Graph) > 0 {
		names = make([]string, 0, len(p.Definition.Children))
		for _, child := range p.Definition.Children {
			names = append(names, child.Name)
		}
	}
	if len(names) == 0 {
		for name := range p.Nodes {
			if name != Final {
				names = append(names, name)
			}
		}
		slices.Sort(names)
	}
	for _, name := range names {
		if name == Final {
			continue
		}
		n, err := p.Child(name)
		if err != nil {
			return p, err
		}
		p.Children = append(p.Children, n)
	}
	f, err := p.Child(Final)
	p.Final = f
	return p, err
}

func (p Parent) Child(name string) (ports.ChildSnapshot, error) {
	n, ok := p.Nodes[name]
	if !ok {
		return ports.ChildSnapshot{}, Error(ports.ErrNotFound)
	}
	id, gen := Get[ports.TaskID](n, "task_id"), Get[ports.Generation](n, "generation")
	if id == "" {
		return ports.ChildSnapshot{}, Error(ports.ErrStateCorrupt)
	}
	kind := ports.ChildTask
	if name == Final {
		kind = ports.FinalTask
	}
	doc, err := JSON(n)
	if err != nil {
		return ports.ChildSnapshot{}, err
	}
	child := ports.ChildSnapshot{Task: ports.TaskBinding{ID: id, Kind: kind, ParentID: &p.Task.ID, ChildName: name, Repository: p.Task.Repository,
		Owner: p.Task.Owner, Generation: &gen, ControlEpoch: &p.Epoch}, Generation: gen, State: Get[string](n, "state"), RunID: Get[*ports.RunID](n, "run_id"), Document: Document(doc)}
	if manifest := n["manifest"]; len(manifest) > 0 && string(manifest) != "null" {
		m, e := Decode[Object](string(manifest))
		if e != nil {
			return child, e
		}
		child.Manifest = &ports.IntegrationManifest{Document: manifest, Base: Get[ports.GitOID](m, "base_commit"),
			InputTree: Get[*ports.GitOID](m, "input_tree"), Resolution: Get[*ports.GitOID](Get[Object](m, "resolution"), "commit")}
		for _, d := range Get[[]Object](m, "dependencies") {
			name := Get[string](d, "node")
			var generation ports.Generation
			if known := p.Nodes[name]; known != nil {
				generation = Get[ports.Generation](known, "generation")
			}
			child.Manifest.Dependencies = append(child.Manifest.Dependencies, dependency(d, name, generation))
		}
		child.Manifest.Integrated = bundle(Get[Object](m, "integrated_bundle"))
	}
	child.ConflictRepair = PublicConflictRepair(p.Task.ID, child, n)
	if a := Get[Object](n, "artifact"); a != nil {
		v := dependency(a, name, gen)
		child.Artifact = &v
	}
	if a := Get[Object](n, "acceptance"); a != nil {
		child.Approval = &ports.AcceptanceBinding{ProductID: Get[ports.ProductID](a, "product_id"), RunID: Get[ports.RunID](a, "run_id"),
			Generation: Get[ports.Generation](a, "generation"), InputSHA256: Get[ports.SHA256](a, "input_sha256")}
	}
	if inputs := Get[[]json.RawMessage](n, "task_inputs"); len(inputs) > 0 {
		child.Input.Stored = ports.Revision(len(inputs))
	}
	child.Input.Covered = Get[*ports.Revision](n, "input_revision")
	covered := ports.Revision(0)
	if child.Input.Covered != nil {
		covered = *child.Input.Covered
	}
	child.Input.Pending = child.Input.Stored > covered
	return child, nil
}

func dependency(d Object, name string, generation ports.Generation) ports.DependencyProduct {
	if pinned := Get[*ports.Generation](d, "generation"); pinned != nil {
		generation = *pinned
	}
	return ports.DependencyProduct{ChildName: name, TaskID: Get[ports.TaskID](d, "task_id"), RunID: Get[ports.RunID](d, "run_id"), Generation: generation,
		ProductID: Get[ports.ProductID](d, "product_id"), Commit: Get[ports.GitOID](d, "commit"), Tree: Get[ports.GitOID](d, "tree"), Bundle: bundle(Get[Object](d, "bundle"))}
}

func bundle(w Object) *ports.BundleManifest {
	if w == nil {
		return nil
	}
	raw := w["manifest"]
	m := Get[Object](w, "manifest")
	if m == nil {
		return nil
	}
	b := Get[Object](m, "binding")
	return &ports.BundleManifest{ID: Get[ports.SHA256](w, "bundle_id"), Commit: Get[ports.GitOID](m, "commit"), Tree: Get[ports.GitOID](m, "tree"),
		Base: Get[ports.GitOID](m, "base"), Ref: Get[string](m, "ref"), Bytes: Get[int64](m, "bytes"), Digest: Get[ports.SHA256](m, "sha256"), Document: raw,
		Binding: ports.BundleBinding{ParentID: Get[ports.TaskID](b, "parent_id"), ChildName: Get[string](b, "child_name"),
			TaskID: Get[ports.TaskID](b, "task_id"), Generation: Get[ports.Generation](b, "generation"), RunID: Get[*ports.RunID](b, "run_id"),
			InputSHA: Get[ports.SHA256](b, "input_sha256"), ProductID: Get[*ports.ProductID](b, "product_id")}}
}

func ParentForCreate(codec ports.ContractCodec, a ports.ParentAdmission, id ports.TaskID, backend string, cluster ports.ClusterID) (Parent, error) {
	if codec == nil || a.Request.Caller.Principal == "" || a.Request.Key == "" || a.Request.Digest == "" || !json.Valid(a.Definition.Document) {
		return Parent{}, Error(ports.ErrUsage)
	}
	c := a.Request.Caller
	if a.Origin.Kind == "dsh" && (a.Origin.SessionID == nil || c.Origin != ports.OriginMCP ||
		!c.DSHSession.Valid() || *a.Origin.SessionID != string(c.DSHSession)) {
		return Parent{}, Error(ports.ErrForbidden)
	}
	d, e := codec.CanonicalJSON(a.Definition.Document)
	if e != nil {
		return Parent{}, e
	}
	digest := Digest(d)
	if a.Definition.Digest != "" && digest != a.Definition.Digest {
		return Parent{}, Error(ports.ErrBindingChanged)
	}
	var spec struct {
		Order []string `json:"order"`
	}
	if e = json.Unmarshal(d, &spec); e != nil || len(spec.Order) == 0 {
		return Parent{}, Error(ports.ErrInvalidSpec)
	}
	nodes := make(map[string]map[string]any, len(spec.Order)+1)
	for _, name := range append(append([]string(nil), spec.Order...), Final) {
		if _, ok := nodes[name]; ok || name == "" {
			return Parent{}, Error(ports.ErrInvalidSpec)
		}
		nodes[name] = map[string]any{"task_id": StableTaskID(id, name), "state": "pending", "run_id": nil, "manifest": nil, "artifact": nil, "error": nil, "generation": 0, "history": []any{}}
	}
	origin := []any{a.Origin.Kind, a.Origin.SessionID}
	state := map[string]any{"status": "queued", "reason": nil, "nodes": nodes, "origin": origin, "notification": nil, "backend": backend, "format_version": 1}
	if cluster != "" {
		state["cluster_id"] = cluster
	}
	data, e := JSON(state)
	if e != nil {
		return Parent{}, e
	}
	// Validate the frozen document before projecting version-specific fields
	// such as max_parallel. The repository is derived from this document.
	if _, e = contract.ReadFrozenParent(d, digest, ports.Repository{}); e != nil {
		return Parent{}, e
	}
	p, e := DecodeParent(id, a.Request.Caller.Principal, string(d), digest, data, false, 0, Now())
	if e != nil {
		return p, e
	}
	p.CreatedAt = &p.Updated
	if e = p.TrackTaskTimes(codec, nil, p.Updated); e != nil {
		return p, e
	}
	e = p.Prepare(codec)
	return p, e
}

// Prepare checks the stored digest and populates derived reader fields.
func (p *Parent) Prepare(codec ports.ContractCodec) error {
	if codec == nil {
		return Error(ports.ErrInvalidJSON)
	}
	if Digest(p.SpecDoc) != p.SpecDigest {
		canonical, err := codec.CanonicalJSON(p.SpecDoc)
		if err != nil {
			return err
		}
		if Digest(canonical) != p.SpecDigest {
			return Error(ports.ErrStateCorrupt)
		}
	}
	prepare := func(f *ports.FrozenSpec) error {
		document, err := codec.CanonicalJSON(f.Document)
		if err != nil {
			return err
		}
		f.Digest = Digest(document)
		if f.Reviewer != nil {
			err = bindReviewer(codec, f.Reviewer)
		}
		return err
	}
	var e error
	if e = prepare(&p.Definition.Spec); e != nil {
		return e
	}
	for i := range p.Definition.Children {
		if e = prepare(&p.Definition.Children[i].Spec); e != nil {
			return e
		}
	}
	digestManifest := func(c *ports.ChildSnapshot) error {
		if c.Manifest == nil {
			return nil
		}
		v, e := codec.CanonicalJSON(c.Manifest.Document)
		if e == nil {
			c.Manifest.Digest = Digest(v)
		}
		return e
	}
	for i := range p.Children {
		if e = digestManifest(&p.Children[i]); e != nil {
			return e
		}
	}
	return digestManifest(&p.Final)
}

// DecodeTransition validates the backend-independent checkpoint and returns
// the newly introduced graph members for the owning transaction to register.
func (p Parent) DecodeTransition(change ports.ParentTransition) (Parent, []ports.ChildSnapshot, error) {
	return p.DecodeGraphTransition(change, "")
}

func (p Parent) DecodeGraphTransition(change ports.ParentTransition, intent ports.SHA256) (Parent, []ports.ChildSnapshot, error) {
	state, err := DecodeParent(p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, string(change.After.Document), p.Stop, p.Epoch, Now())
	if err != nil {
		return state, nil, err
	}
	if state.Mirror != p.Mirror || state.Backend != p.Backend || state.Cluster != p.Cluster || !SameParentOrigin(p, state) ||
		Get[int](state.State, LegacyLocalGraphRevisions) != Get[int](p.State, LegacyLocalGraphRevisions) {
		return state, nil, Error(ports.ErrBindingChanged)
	}
	if intent != "" && (p.Mirror || p.Stop != change.After.Stop || p.Epoch != change.After.Epoch || p.Stop && (p.Status != "stopped" || state.Status != "stopped" || !Get[bool](state.State, "successor_suspended"))) {
		return state, nil, Error(ports.ErrBindingChanged)
	}
	additions, err := graphAdditions(p, state, intent)
	if err != nil {
		return state, nil, err
	}
	if (len(p.Graph) != len(state.Graph)) != change.GraphChange {
		return state, nil, Error(ports.ErrBindingChanged)
	}
	return state, additions, nil
}

type ParentNoticeUpdate func(*Parent, bool, time.Time) (bool, error)

func (p *Parent) UpdateNotice(allowed bool, now time.Time, update ParentNoticeUpdate, save func() error) error {
	dirty, err := update(p, allowed, now.UTC())
	if err != nil || !dirty {
		return err
	}
	return save()
}

func WriteParentTrace(entries []ports.LifecycleEntry, save func(ports.LifecycleEntry, string) error) error {
	for _, entry := range entries {
		facts, err := JSON(entry.Facts)
		if err != nil {
			return err
		}
		if err := save(entry, facts); err != nil {
			return err
		}
	}
	return nil
}

func (p Parent) SameState(codec ports.ContractCodec, previous json.RawMessage) (bool, error) {
	before, e := codec.CanonicalJSON(previous)
	if e != nil {
		return false, e
	}
	current, e := codec.CanonicalJSON(p.Document)
	return string(before) == string(current), e
}

func (p Parent) Target(b ports.TaskBinding) (Object, error) {
	if b.ID == p.Task.ID && b.ParentID == nil {
		return p.State, nil
	}
	if b.ParentID == nil || *b.ParentID != p.Task.ID || b.ChildName == "" {
		return nil, Error(ports.ErrBindingChanged)
	}
	n := p.Nodes[b.ChildName]
	if n == nil || Get[ports.TaskID](n, "task_id") != b.ID {
		return nil, Error(ports.ErrBindingChanged)
	}
	if b.Generation != nil && *b.Generation != Get[ports.Generation](n, "generation") {
		return nil, Error(ports.ErrBindingChanged)
	}
	return n, nil
}

func ParentInputs(o Object) ([]ports.InputRecord, error) {
	out := []ports.InputRecord{}
	for _, doc := range Get[[]json.RawMessage](o, "task_inputs") {
		r, e := DecodeInput(string(doc))
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, nil
}

func (p *Parent) Append(codec ports.ContractCodec, b ports.TaskBinding, i ports.RequestIntent, req ports.InputAddRequest) (ports.InputRecord, bool, error) {
	n, e := p.Target(b)
	if e != nil {
		return ports.InputRecord{}, false, e
	}
	rows, e := ParentInputs(n)
	if e != nil {
		return ports.InputRecord{}, false, e
	}
	r, created, e := AppendInput(codec, rows, b.ID, i.Caller.Principal, i.Caller.Origin, req, func() error {
		if req.HostCheckRevision != nil && p.Stop {
			return Error(ports.ErrStopped)
		}
		if p.Status == "completed" || p.Status == "notifying" {
			return Error(ports.ErrInputTaskCompleted)
		}
		if b.ParentID == nil {
			return nil
		}
		// Once dispatched, the authority cannot atomically exclude a node
		// offer from its checkpoint. Use a new, ordered replacement instead.
		if req.Withdraws != "" && (Get[string](n, "state") != "pending" ||
			Get[*ports.RunID](n, "run_id") != nil || Get[ports.Generation](n, "generation") != 0 ||
			Get[int](n, "launch_attempts") != 0 || len(Get[[]json.RawMessage](n, "history")) != 0) {
			return Error(ports.ErrInputRebuildRequired)
		}
		switch Get[string](n, "state") {
		case "passed", "awaiting_acceptance", "invalidating", "invalidated":
			return Error(ports.ErrInputRebuildRequired)
		}
		if a := n["artifact"]; len(a) > 0 && string(a) != "null" {
			return Error(ports.ErrInputRebuildRequired)
		}
		if b.ChildName == Final && p.Definition.Spec.Reviewer == nil {
			for _, c := range p.Definition.Spec.Contract.Acceptance {
				if c.Kind == ports.ManualCriterion {
					return nil
				}
			}
			return Error(ports.ErrTaskControlUnsupported)
		}
		return nil
	})
	if e != nil || !created {
		return r, created, e
	}
	doc, e := EncodeInput(r)
	if e != nil {
		return r, false, e
	}
	materials := append(Get[[]json.RawMessage](n, "task_inputs"), Document(doc))
	if e = n.Set("task_inputs", materials); e != nil {
		return r, false, e
	}
	if b.ParentID != nil {
		p.MarkTaskUpdated(b.ID, r.At)
	}
	p.MarkTaskUpdated(p.Task.ID, r.At)
	return r, true, p.State.Set("nodes", p.Nodes)
}

type ReceiptEvent struct {
	Parent     ports.TaskID     `json:"parent_id"`
	Child      *ports.TaskID    `json:"child_id"`
	Name       string           `json:"child_key"`
	Cursor     int64            `json:"cursor"`
	ID         string           `json:"receipt_id"`
	Kind       string           `json:"type"`
	At         float64          `json:"created_at"`
	Generation ports.Generation `json:"generation"`
	Run        *ports.RunID     `json:"run_id"`
}

type ReceiptConsumer struct {
	Cursor int64   `json:"cursor"`
	At     float64 `json:"acknowledged_at"`
}

type receipts struct {
	Events    []json.RawMessage          `json:"events"`
	Keys      map[string]int64           `json:"keys"`
	Consumers map[string]ReceiptConsumer `json:"consumers"`
}

func (p Parent) outbox() (receipts, error) {
	result := receipts{Events: []json.RawMessage{}, Keys: map[string]int64{}, Consumers: map[string]ReceiptConsumer{}}
	if raw := p.State["receipt_outbox"]; len(raw) > 0 {
		if e := json.Unmarshal(raw, &result); e != nil || result.Keys == nil || result.Consumers == nil {
			return result, Error(ports.ErrStateCorrupt)
		}
	}
	return result, nil
}

func consumerKey(codec ports.ContractCodec, actor ports.PrincipalID, consumer string) (string, error) {
	if actor == "" || consumer == "" || codec == nil {
		return "", Error(ports.ErrUsage)
	}
	raw, e := JSON([]any{actor, consumer})
	if e != nil {
		return "", e
	}
	b, e := codec.CanonicalJSON(Document(raw))
	return string(Digest(b)), e
}

func (p Parent) ReadReceipts(codec ports.ContractCodec, actor ports.PrincipalID, req ports.ReceiptsRequest) (out ports.ReceiptsView, err error) {
	out.ParentID, out.Consumer = p.Task.ID, req.Consumer
	key, e := consumerKey(codec, actor, req.Consumer)
	if e != nil {
		return out, e
	}
	o, e := p.outbox()
	if e != nil {
		return out, e
	}
	out.AcknowledgedCursor = o.Consumers[key].Cursor
	if req.ReceiptID != "" {
		if req.Page.Cursor != nil || req.Page.Limit != nil {
			return out, Error(ports.ErrUsage)
		}
		out.Detail, err = p.receiptDetail(o, req.ReceiptID, out.AcknowledgedCursor)
		return out, err
	}
	cursor, limit := out.AcknowledgedCursor, 20
	if req.Page.Cursor != nil {
		cursor = *req.Page.Cursor
	}
	if req.Page.Limit != nil {
		limit = *req.Page.Limit
	}
	if limit < 1 || limit > 100 || cursor < 0 {
		return out, Error(ports.ErrUsage)
	}
	if cursor > int64(len(o.Events)) {
		return out, Error(ports.ErrStaleRequest)
	}
	out.NextCursor = cursor
	for _, doc := range o.Events[cursor:min(cursor+int64(limit), int64(len(o.Events)))] {
		ev, e := Decode[ReceiptEvent](string(doc))
		if e != nil {
			return out, e
		}
		current, e := p.Child(ev.Name)
		if e != nil {
			return out, e
		}
		bound := current.Generation == ev.Generation
		out.Receipts = append(out.Receipts, ports.ParentReceipt{ParentID: ev.Parent, ChildID: ev.Child, Cursor: ev.Cursor, ID: ev.ID, Kind: ev.Kind, At: Time(ev.At),
			Generation: ev.Generation, RunID: ev.Run, CurrentGeneration: bound, CurrentRun: bound && ev.Run != nil && Equal(ev.Run, current.RunID),
			Acknowledged: ev.Cursor <= out.AcknowledgedCursor, Detail: doc})
		out.NextCursor = ev.Cursor
	}
	out.HasMore = out.NextCursor < int64(len(o.Events))
	return out, nil
}

func (p *Parent) Acknowledge(codec ports.ContractCodec, actor ports.PrincipalID, req ports.ReceiptAckRequest) (out ports.ConsumerPosition, updated bool, err error) {
	key, e := consumerKey(codec, actor, req.Consumer)
	if e != nil {
		return out, false, e
	}
	o, e := p.outbox()
	if e != nil {
		return out, false, e
	}
	if req.Cursor < 1 || req.Cursor > int64(len(o.Events)) {
		return out, false, Error(ports.ErrStaleRequest)
	}
	event, e := Decode[ReceiptEvent](string(o.Events[req.Cursor-1]))
	if e != nil {
		return out, false, e
	}
	if event.ID != req.ReceiptID {
		return out, false, Error(ports.ErrStaleRequest)
	}
	out = ports.ConsumerPosition{ParentID: p.Task.ID, Principal: actor, Consumer: req.Consumer, Cursor: req.Cursor, ReceiptID: &req.ReceiptID}
	prior, exists := o.Consumers[key]
	if prior.Cursor >= req.Cursor {
		return out, false, nil
	}
	if !exists && len(o.Consumers) >= 128 {
		return out, false, Error(ports.ErrInputLimit)
	}
	o.Consumers[key] = ReceiptConsumer{Cursor: req.Cursor, At: Now()}
	return out, true, p.State.Set("receipt_outbox", o)
}

func (p *Parent) Capture(codec ports.ContractCodec) error {
	o, e := p.outbox()
	if e != nil {
		return e
	}
	kinds := map[string]string{"passed": "passed", "blocked": "blocked", "waiting_input": "human_input_required", "awaiting_acceptance": "manual_acceptance_required",
		"unknown": "execution_unknown", "stopped": "stopped", "invalidating": "product_invalidating", "invalidated": "product_invalidated", "integration_conflict": "integration_conflict"}
	names := make([]string, 0, len(p.Nodes))
	for _, child := range p.Children {
		names = append(names, child.Task.ChildName)
	}
	names = append(names, Final)
	for _, name := range names {
		n := p.Nodes[name]
		kind := kinds[Get[string](n, "state")]
		if kind == "" {
			continue
		}
		if kind == "blocked" && Get[string](n, "run_outcome") == "failed" {
			kind = "failed"
		}
		role := "child"
		if name == Final {
			role = "final_acceptance"
			if kind == "passed" {
				kind = "final_acceptance_passed"
			}
		}
		reason := Get[*string](n, "error")
		if reason == nil {
			code := map[string]string{"human_input_required": "NEEDS_INPUT", "manual_acceptance_required": "MANUAL_REQUIRED", "execution_unknown": "EXECUTION_UNKNOWN"}[kind]
			if code != "" {
				reason = &code
			}
		}
		product := Get[*string](Get[Object](n, "artifact"), "product_id")
		if product == nil {
			product = Get[*string](n, "observed_product_id")
		}
		var input *ports.SHA256
		if m := n["manifest"]; len(m) > 0 && string(m) != "null" {
			b, e := codec.CanonicalJSON(m)
			if e != nil {
				return e
			}
			d := Digest(b)
			input = &d
		}
		body := map[string]any{"parent_id": p.Task.ID, "child_id": Get[ports.TaskID](n, "task_id"), "child_key": name, "role": role, "generation": Get[ports.Generation](n, "generation"),
			"run_id": Get[*ports.RunID](n, "run_id"), "run_outcome": Get[*string](n, "run_outcome"), "run_error": Get[*string](n, "run_error"), "product_id": product,
			"input_revision": Get[*ports.Revision](n, "input_revision"), "input_material_sha256": Get[*ports.SHA256](n, "input_material_sha256"),
			"input_sha256": input, "type": kind, "reason": reason}
		doc, e := JSON(body)
		if e != nil {
			return e
		}
		b, e := codec.CanonicalJSON(Document(doc))
		if e != nil {
			return e
		}
		id := "receipt-" + string(Digest(b))
		if _, exists := o.Keys[id]; exists {
			continue
		}
		cursor := int64(len(o.Events) + 1)
		o.Keys[id] = cursor
		body["receipt_id"], body["cursor"], body["created_at"] = id, cursor, Now()
		body["evidence"] = map[string]any{"task_id": body["child_id"], "run_id": body["run_id"], "generation": body["generation"],
			"operation": ports.OpEvidence, "section": ports.EvidenceExecution, "historical_section": ports.EvidenceHistory}
		doc, e = JSON(body)
		if e != nil {
			return e
		}
		o.Events = append(o.Events, Document(doc))
	}
	if len(o.Events) == 0 {
		return nil
	}
	return p.State.Set("receipt_outbox", o)
}
