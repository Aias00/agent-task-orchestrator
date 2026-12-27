package contract

import (
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var reviewerOptional = []string{"allowed_kinds", "session_mode", "max_review_rounds", "auto_rework_limit", "timeout_seconds", "checklist", "design_docs"}

func normalizeReviewer(value any, stored bool, blob func(string) (ports.SHA256, error)) (*ports.ReviewerConfig, object, error) {
	if value == nil {
		return nil, nil, nil
	}
	raw, _ := value.(object)
	var out *ports.ReviewerConfig
	var doc object
	var err error
	if _, panel := raw["members"]; panel {
		out, doc, err = normalizePanel(raw, stored, blob)
	} else {
		out, doc, err = normalizeSingleReviewer(raw, stored, blob)
	}
	if err != nil {
		return nil, nil, err
	}
	out.Document, err = Encode(doc)
	if err != nil {
		return nil, nil, err
	}
	out.Digest = SHA256(out.Document)
	return out, doc, nil
}

func normalizeSingleReviewer(raw object, stored bool, blob func(string) (ports.SHA256, error)) (*ports.ReviewerConfig, object, error) {
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, []string{"agent"}, reviewerOptional) {
		return nil, nil, bad
	}
	agent, agentDoc, err := normalizeAgent(raw["agent"], true)
	if err != nil {
		return nil, nil, err
	}
	mode, _ := fallback(raw, "session_mode", "fresh_only").(string)
	if !slices.Contains(sessionModes, mode) {
		return nil, nil, bad
	}
	if agent.Kind == ports.ProviderACPX && (mode != "fresh_only" || len(agentDoc) != 1) {
		return nil, nil, ErrorDetail(invalidSpec, nil, "codex_acpx requires fresh_only with the host launcher defaults.")
	}
	allowed, ok := textList(fallback(raw, "allowed_kinds", []any{string(agent.Kind)}), len(reviewerKinds), func(s string) bool {
		return slices.Contains(reviewerKinds, s)
	}, true)
	if !ok || !slices.Contains(allowed, string(agent.Kind)) {
		return nil, nil, bad
	}
	rounds, ok := inRange(fallback(raw, "max_review_rounds", 10), 1, 50)
	if !ok {
		return nil, nil, bad
	}
	autoLimit := 0
	if rawLimit, exists := raw["auto_rework_limit"]; exists && rawLimit != nil {
		parsed, ok := inRange(rawLimit, 1, 50)
		if !ok {
			return nil, nil, bad
		}
		autoLimit = int(parsed)
	}
	checklist, ok := textList(fallback(raw, "checklist", []any{}), 128, func(s string) bool {
		_, valid := boundedText(s, 4096)
		return valid
	}, false)
	if !ok {
		return nil, nil, bad
	}
	items, ok := fallback(raw, "design_docs", []any{}).([]any)
	if !ok || len(items) > 128 {
		return nil, nil, bad
	}
	docs := make([]object, 0, len(items))
	out := &ports.ReviewerConfig{Agent: agent, SessionMode: mode, MaxRounds: int(rounds), AutoReworkLimit: autoLimit, Checklist: checklist, DesignDocs: []ports.FrozenDesignDoc{}}
	for _, kind := range allowed {
		out.AllowedKinds = append(out.AllowedKinds, ports.ProviderKind(kind))
	}
	for _, item := range items {
		var digest ports.SHA256
		var path string
		if stored {
			entry, _ := item.(object)
			path, ok = relativePath(entry["path"])
			hash, _ := entry["sha256"].(string)
			digest = ports.SHA256(hash)
			if !ok || !ValidSHA(digest) || !hasFields(entry, []string{"path", "sha256"}, nil) {
				return nil, nil, bad
			}
		} else {
			path, ok = relativePath(item)
			if !ok || blob == nil {
				return nil, nil, bad
			}
			digest, err = blob(path)
			if err != nil {
				return nil, nil, err
			}
		}
		docs = append(docs, object{"path": path, "sha256": digest})
		out.DesignDocs = append(out.DesignDocs, ports.FrozenDesignDoc{Path: path, Digest: digest})
	}
	doc := object{"agent": agentDoc, "allowed_kinds": allowed, "session_mode": mode,
		"max_review_rounds": rounds, "checklist": checklist, "design_docs": docs}
	if autoLimit > 0 {
		doc["auto_rework_limit"] = autoLimit
	}
	if err := retainFrozenTimeout(raw, doc, stored); err != nil {
		return nil, nil, err
	}
	return out, doc, nil
}

func normalizePanel(raw object, stored bool, blob func(string) (ports.SHA256, error)) (*ports.ReviewerConfig, object, error) {
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, []string{"members"}, []string{"policy", "max_review_rounds", "auto_rework_limit", "checklist", "design_docs", "cross_review"}) ||
		fallback(raw, "policy", "all") != "all" {
		return nil, nil, bad
	}
	members, ok := raw["members"].([]any)
	if !ok || len(members) < 2 || len(members) > 8 {
		return nil, nil, bad
	}
	cross, ok := fallback(raw, "cross_review", false).(bool)
	if !ok {
		return nil, nil, ErrorDetail(invalidSpec, nil, "cross_review must be a boolean.")
	}
	common := object{"agent": object{"kind": "codex"}}
	for _, key := range []string{"max_review_rounds", "auto_rework_limit", "checklist", "design_docs"} {
		if v, exists := raw[key]; exists {
			common[key] = v
		}
	}
	config, commonDoc, err := normalizeSingleReviewer(common, stored, blob)
	if err != nil {
		return nil, nil, err
	}
	out := &ports.ReviewerConfig{MaxRounds: config.MaxRounds, AutoReworkLimit: config.AutoReworkLimit, Checklist: config.Checklist, DesignDocs: config.DesignDocs, CrossReview: cross}
	docs := make([]object, 0, len(members))
	seen := make(map[string]bool)
	kinds := make(map[ports.ProviderKind]bool)
	for _, member := range members {
		m, _ := member.(object)
		if !hasFields(m, []string{"id", "agent"}, []string{"allowed_kinds", "session_mode", "timeout_seconds", "checklist"}) {
			return nil, nil, bad
		}
		id, _ := m["id"].(string)
		if !ValidToken(id) || seen[id] {
			return nil, nil, bad
		}
		seen[id] = true
		single := maps.Clone(m)
		delete(single, "id")
		cfg, doc, err := normalizeSingleReviewer(single, stored, blob)
		if err != nil {
			return nil, nil, err
		}
		kinds[cfg.Agent.Kind] = true
		doc["id"] = id
		effective := maps.Clone(doc)
		effective["max_review_rounds"], effective["design_docs"] = commonDoc["max_review_rounds"], commonDoc["design_docs"]
		effective["checklist"] = slices.Concat(config.Checklist, cfg.Checklist)
		if effective["checklist"].([]string) == nil {
			effective["checklist"] = []string{}
		}
		digest, err := Digest(effective)
		if err != nil {
			return nil, nil, err
		}
		delete(doc, "design_docs")
		delete(doc, "max_review_rounds")
		docs = append(docs, doc)
		out.Members = append(out.Members, ports.ReviewMemberConfig{ID: id, Agent: cfg.Agent, AllowedKinds: cfg.AllowedKinds,
			SessionMode: cfg.SessionMode, Checklist: cfg.Checklist, ConfigSHA: digest})
	}
	if cross && (len(members) != 2 || !kinds[ports.ProviderAGY] || !kinds[ports.ProviderCodex]) {
		return nil, nil, ErrorDetail(invalidSpec, nil, "cross_review requires exactly one AGY and one Codex CLI member.")
	}
	doc := object{"policy": "all", "max_review_rounds": commonDoc["max_review_rounds"], "checklist": config.Checklist,
		"design_docs": commonDoc["design_docs"], "members": docs}
	if config.AutoReworkLimit > 0 {
		doc["auto_rework_limit"] = config.AutoReworkLimit
	}
	if cross {
		doc["cross_review"] = true
	}
	return out, doc, nil
}

// ReadFrozenReviewer loads a persisted effective configuration, including a
// task-level reviewer override, without reading design documents from disk.
func ReadFrozenReviewer(doc ports.JSONDocument, expected ports.SHA256) (*ports.ReviewerConfig, error) {
	value, err := parse(doc, ports.ErrStateCorrupt)
	if err != nil {
		return nil, err
	}
	out, _, err := normalizeReviewer(value, true, nil)
	raw, encodingErr := Encode(value)
	if err != nil || encodingErr != nil || out == nil || SHA256(raw) != out.Digest ||
		expected != "" && out.Digest != expected {
		return nil, Error(ports.ErrStateCorrupt, nil)
	}
	out.Document = append(ports.JSONDocument(nil), doc...)
	return out, nil
}

// NormalizeReviewerOverride validates a proposed config while retaining
// the frozen design document references.
func NormalizeReviewerOverride(doc ports.JSONDocument) (*ports.ReviewerConfig, error) {
	value, err := parse(doc, ports.ErrInvalidSpec)
	if err != nil {
		return nil, err
	}
	out, _, err := normalizeReviewer(value, true, nil)
	return out, err
}
