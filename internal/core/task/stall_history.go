package task

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/text/cases"
)

// ReviewBlockerKey is the retry tracker's equality relation. Preserve file and
// category exactly, including case. A title alone is not an issue identity.
func ReviewBlockerKey(b StallBlocker) StallBlocker {
	b.Title = strings.Join(strings.Fields(cases.Fold().String(b.Title)), " ")
	return b
}

func (d *StallDiagnosis) gap(scope, reason string, critical bool, ref *StallEvidenceRef) {
	d.Missing = append(d.Missing, StallGap{Scope: scope, Reason: reason, Critical: critical, Ref: ref})
}

func (b StallBinding) sameTarget(ref StallEvidenceRef) bool {
	return ref.Task == b.Task && ref.Child == b.Child && ports.Equal(ref.Generation, b.Generation) && ref.Run != ""
}

func sameProducer(a, b StallEvidenceRef) bool {
	return a.Run == b.Run && a.Product == b.Product && a.Dispatch == b.Dispatch && a.Attempt == b.Attempt
}

// The continuation describes the feedback present before this run's first
// dispatch. After dispatch the current attempt is authoritative again.
func (d *StallDiagnosis) producerMatches(ref StallEvidenceRef) bool {
	b := d.Binding
	if !b.sameTarget(ref) || ref.Dispatch < 1 || ref.Attempt < 1 {
		return false
	}
	if b.Run == ref.Run {
		return b.Attempt == ref.Attempt && b.Dispatch == ref.Dispatch && (b.Product == "" || b.Product == ref.Product)
	}
	if b.Product != "" && b.Product != ref.Product {
		return false
	}
	if d.VerificationOnly && b.Product != "" {
		return len(d.AttemptDeltas) == 0 || sameProducer(d.AttemptDeltas[len(d.AttemptDeltas)-1].Ref, ref)
	}
	c := d.Continuation
	return b.Dispatch == 0 && c != nil && c.RunID == ref.Run && c.ProductID == ref.Product && ref.Product != ""
}

func (d *StallDiagnosis) linkedReview(ref StallEvidenceRef) bool {
	if !d.Binding.sameTarget(ref) || ref.Round < 1 || ref.Product == "" {
		return false
	}
	if ref.Run == d.Binding.Run && ref.Product == d.Binding.Product {
		return true
	}
	if d.VerificationOnly && slices.ContainsFunc(d.ReviewHistory, func(v StallReview) bool {
		return v.Ref.Run == ref.Run && v.Ref.Product == ref.Product && v.Ref.Round == ref.Round && v.Ref.Group == ref.Group
	}) {
		return true
	}
	return slices.ContainsFunc(d.AttemptDeltas, func(a StallDelta) bool {
		return a.Ref.Run == ref.Run && a.Ref.Product == ref.Product
	})
}

// Keep each verified participation even when an identity is missing elsewhere.
func (d *StallDiagnosis) participants(reviewers []StallParticipant) {
	if d.Author == nil || strings.TrimSpace(d.Author.ID) == "" || !d.producerMatches(d.Author.Ref) {
		var source *StallEvidenceRef
		if d.Author != nil && d.producerMatches(d.Author.Ref) {
			source = &d.Author.Ref
		}
		d.gap("identity", "author_unconfirmed", false, source)
		d.Author = nil
	}
	d.ReviewersToRecuse = []StallParticipant{}
	for _, reviewer := range reviewers {
		if strings.TrimSpace(reviewer.ID) == "" || !d.linkedReview(reviewer.Ref) {
			d.gap("identity", "reviewer_unconfirmed", false, &reviewer.Ref)
			continue
		}
		d.ReviewersToRecuse = append(d.ReviewersToRecuse, reviewer)
	}
	for _, verdict := range d.ReviewHistory {
		ref := verdict.Ref
		if !slices.ContainsFunc(d.ReviewersToRecuse, func(p StallParticipant) bool {
			return p.Ref.Run == ref.Run && p.Ref.Product == ref.Product && p.Ref.Round == ref.Round &&
				(ref.Group == 0 || p.Ref.Group == ref.Group)
		}) {
			d.gap("identity", "review_participants_missing", false, &ref)
		}
	}
	if len(d.ReviewersToRecuse) != 0 {
		d.SummaryReasons = append(d.SummaryReasons, "independent_review_required_if_reviewer_takes_over")
	} else if d.Stage == "review" || d.Reason == "REVIEW_CHANGES_REQUESTED" {
		d.gap("identity", "review_participants_missing", false, nil)
	}
}

// compareBlockers only runs on adjacent, complete aggregate verdicts. New
// findings can coexist with persistence of every blocker from the last round.
func compareBlockers(prev, now []StallBlocker, delta *StallDelta) {
	old := make(map[StallBlocker]bool, len(prev))
	current := make(map[StallBlocker]bool, len(now))
	for _, b := range prev {
		old[ReviewBlockerKey(b)] = true
	}
	for _, b := range now {
		key := ReviewBlockerKey(b)
		if !old[key] && !current[key] {
			delta.Added = append(delta.Added, b)
		}
		current[key] = true
	}
	touched := false
	for _, b := range prev {
		key := ReviewBlockerKey(b)
		if !current[key] {
			delta.Resolved = append(delta.Resolved, b)
		}
		if b.File != "" && slices.Contains(delta.Files, b.File) {
			touched = true
			delta.Touched = append(delta.Touched, key)
		}
	}
	if delta.SameTree != nil && len(old) > 0 {
		delta.TouchesBlocker = &touched
	}
}

// Reject unrelated producers before collecting their blockers and identities.
// A verification-only snapshot follows the pinned product, never a newer
// working tree. A continuation follows its explicit predecessor instead.
func (d *StallDiagnosis) linkedAttempts(rounds []StallRound) []StallRound {
	b := d.Binding
	var linked []StallRound
	for _, r := range rounds {
		ref := r.Ref
		// An open dispatch has no product to compare yet. Retain its
		// provenance without treating the preceding review as its verdict.
		if ref.ProductStatus == "not_applicable" && ref.Dispatch == b.Dispatch && b.sameTarget(ref) && ref.Run == b.Run {
			continue
		}
		if !b.sameTarget(ref) || ref.Attempt < 1 || ref.Dispatch < 1 || ref.Product == "" {
			d.gap("attempts", "unbound_attempt", false, &ref)
			continue
		}
		if d.VerificationOnly && ref.Run != b.Run && ref.Product != b.Product {
			continue
		}
		linked = append(linked, r)
	}
	if len(linked) == 0 {
		return nil
	}
	tail := linked[len(linked)-1].Ref
	if tail.Run == b.Run && tail.Dispatch < b.Dispatch && tail.Attempt < b.Attempt {
		if b.ProductStatus != "not_applicable" {
			d.gap("attempts", "latest_product_unconfirmed", false, nil)
		}
	} else if !d.producerMatches(tail) {
		d.gap("attempts", "unbound_tail", false, nil)
		return nil
	}
	// A cross-run edge requires the explicit repair link, even if the
	// previous run happens to have ended immediately before the current one.
	for i := len(linked) - 1; i > 0; i-- {
		next, prior := linked[i], linked[i-1].Ref
		if prior.Run == next.Ref.Run {
			continue
		}
		if prior.Dispatch != next.PreviousDispatch || d.Continuation != nil && next.Ref.Run == b.Run &&
			(d.Continuation.RunID != prior.Run || d.Continuation.ProductID != prior.Product) {
			d.gap("attempts", "unlinked_predecessor", false, &next.Ref)
			return linked[i:]
		}
	}
	return linked
}

func (d *StallDiagnosis) recordVerdict(v StallReview) {
	d.ReviewHistory = append(d.ReviewHistory, v)
	if !v.Complete {
		d.gap("review", "incomplete_verdict", false, &v.Ref)
	}
}

// A changed product can be reviewed without ever having been dispatched to
// a worker. Its verdict belongs to the recheck, with no attempt delta.
func (d *StallDiagnosis) dispatchlessReviews(reviews []StallReview) {
	b := d.Binding
	lastRound := 0
	for _, v := range reviews {
		if v.Producer != (StallEvidenceRef{}) {
			continue
		}
		ref := v.Ref
		if !b.sameTarget(ref) || ref.Run != b.Run || ref.Product != b.Product || ref.Round <= lastRound ||
			ref.Dispatch != 0 || ref.Attempt != b.Attempt {
			d.gap("review", "unbound_verdict", false, &ref)
			continue
		}
		d.recordVerdict(v)
		lastRound = ref.Round
		if v.Complete {
			d.OpenBlockers = v.Blockers
		}
	}
}

// An explicit verdict supersedes the inline producer verdict. Incomplete
// observations retain the last known findings, without marking them resolved.
func (d *StallDiagnosis) verdicts(r StallRound, reviews []StallReview, current bool) ([]StallBlocker, bool, *StallEvidenceRef) {
	var ref *StallEvidenceRef
	var open []StallBlocker
	complete := false
	record := func(v StallReview) {
		d.recordVerdict(v)
		ref = &v.Ref
		complete = v.Complete
		if complete {
			open = v.Blockers
		}
	}
	if r.ReviewComplete || len(r.Blockers) > 0 {
		record(StallReview{Ref: r.Ref, Producer: r.Ref, Complete: r.ReviewComplete, Blockers: r.Blockers})
	}
	for _, v := range reviews {
		if !sameProducer(v.Producer, r.Ref) {
			continue
		}
		if !d.Binding.sameTarget(v.Producer) || !d.Binding.sameTarget(v.Ref) || v.Ref.Round < 1 || v.Ref.Product != r.Ref.Product ||
			v.Ref.Run != r.Ref.Run && (!current || !d.VerificationOnly || v.Ref.Run != d.Binding.Run && (v.Ref.Event == 0 || v.Ref.InputDigest == "" || v.Ref.InputDigest != r.Ref.InputDigest || !ports.Equal(v.Ref.InputRevision, r.Ref.InputRevision))) ||
			ref != nil && (ref.Run == d.Binding.Run && v.Ref.Run != ref.Run || ref.Run == v.Ref.Run && v.Ref.Round <= ref.Round) {
			d.gap("review", "unbound_verdict", false, &v.Ref)
			continue
		}
		record(v)
	}
	expected := d.Stage == "review" || d.Retry.RepeatedKind == "review_blocker" || d.Reason == "REVIEW_CHANGES_REQUESTED"
	if expected && ref == nil {
		d.gap("review", "incomplete_verdict", false, &r.Ref)
	}
	if current && d.VerificationOnly && r.Ref.Run != d.Binding.Run && (ref == nil || ref.Run != d.Binding.Run) {
		if expected {
			d.gap("review", "recheck_verdict_missing", false, &r.Ref)
		}
		return open, false, ref
	}
	return open, complete, ref
}

func (d *StallDiagnosis) history(rounds []StallRound, reviews []StallReview) {
	d.AttemptDeltas = []StallDelta{}
	d.ReviewHistory = []StallReview{}
	d.OpenBlockers = []StallBlocker{}
	linked := d.linkedAttempts(rounds)
	for i, r := range linked {
		delta := StallDelta{Ref: r.Ref}
		delta.Open, delta.ReviewComplete, delta.ReviewRef = d.verdicts(r, reviews, i == len(linked)-1)
		if delta.ReviewComplete || len(delta.Open) > 0 {
			d.OpenBlockers = delta.Open
		}
		if i > 0 {
			prev := linked[i-1]
			last := d.AttemptDeltas[i-1]
			adjacent := r.PreviousDispatch == prev.Ref.Dispatch && r.Ref.Dispatch > prev.Ref.Dispatch &&
				(r.Ref.Run != prev.Ref.Run || r.Ref.Attempt == prev.Ref.Attempt+1)
			if !adjacent {
				d.gap("attempts", "unproven_adjacency", false, &r.Ref)
			} else {
				if r.DiffComplete && r.Before != "" && r.After != "" && r.Before == prev.After &&
					(r.Before == r.After) == (len(r.Files) == 0) {
					same := r.Before == r.After
					delta.SameTree, delta.Files = &same, r.Files
				} else {
					d.gap("diff", "incomplete_comparison", false, &r.Ref)
				}
				if last.ReviewComplete && delta.ReviewComplete {
					compareBlockers(last.Open, delta.Open, &delta)
				}
			}
		}
		d.AttemptDeltas = append(d.AttemptDeltas, delta)
	}
	if len(linked) == 0 && d.VerificationOnly && d.Binding.Dispatch == 0 && d.Binding.Product != "" {
		d.dispatchlessReviews(reviews)
	}
	if len(d.ReviewHistory) == 0 && len(linked) == 0 && (d.Stage == "review" || d.Reason == "REVIEW_CHANGES_REQUESTED") {
		d.gap("review", "verdict_unavailable", false, nil)
	}
}

// Only an explicitly scoped, older round in this chain can be excluded.
// A truncated page without a provable boundary still covers the entire chain.
func (d *StallDiagnosis) affectsRecent(g StallGap, needed int) bool {
	if g.Ref == nil || !d.Binding.sameTarget(*g.Ref) {
		return true
	}
	n := len(d.AttemptDeltas)
	for i, a := range d.AttemptDeltas {
		if a.Ref.Run == g.Ref.Run && (g.Ref.Dispatch > 0 && a.Ref.Dispatch == g.Ref.Dispatch ||
			g.Ref.Dispatch == 0 && g.Ref.Attempt > 0 && a.Ref.Attempt == g.Ref.Attempt) {
			return i >= n-needed
		}
	}
	// A bound earlier dispatch may precede the visible history.
	return d.Binding.Dispatch == 0 || g.Ref.Dispatch < 1 || g.Ref.Dispatch >= d.Binding.Dispatch || needed > 1
}

func (d *StallDiagnosis) repairAdvice(review, eligible bool) string {
	if d.Author == nil || slices.ContainsFunc(d.Missing, func(g StallGap) bool {
		switch g.Scope {
		case "identity":
			if g.Reason == "review_participants_missing" {
				return review && (len(d.ReviewersToRecuse) == 0 || g.Ref != nil && g.Ref.Round > 0 && d.affectsRecent(g, 3))
			}
			return d.affectsRecent(g, 1)
		case "diff":
			return d.affectsRecent(g, 2)
		case "attempts", "history":
			return d.affectsRecent(g, 3)
		case "review":
			return review && d.affectsRecent(g, 3)
		}
		return false
	}) {
		return stallInspect
	}
	n := len(d.AttemptDeltas)
	if n < 3 {
		d.gap("attempts", "two_repairs_required", false, nil)
		return stallInspect
	}
	a, b := d.AttemptDeltas[n-2], d.AttemptDeltas[n-1]
	if a.SameTree == nil || b.SameTree == nil {
		return stallInspect
	}
	if review && (a.TouchesBlocker == nil || b.TouchesBlocker == nil || len(d.OpenBlockers) == 0 ||
		len(a.Resolved) != 0 || len(b.Resolved) != 0) {
		d.gap("review", "persistent_blockers_unconfirmed", false, nil)
		return stallInspect
	}
	if *a.SameTree && *b.SameTree {
		return stallTakeover
	}
	if !review {
		if eligible && !*b.SameTree {
			return stallSession
		}
		return stallInspect
	}
	for _, key := range a.Touched {
		if slices.Contains(b.Touched, key) {
			return stallSession
		}
	}
	return stallInspect
}
