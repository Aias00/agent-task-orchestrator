package contract

import (
	"cmp"
	"math/bits"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ParallelPlan describes the child DAG, excluding final acceptance. Width is
// the maximum antichain size and CriticalPath counts children on a longest chain.
type ParallelPlan struct {
	Width        int      `json:"width"`
	CriticalPath int      `json:"critical_path"`
	InitialReady []string `json:"initial_ready"`
	Priority     []string `json:"priority"`
	Recommended  int      `json:"recommended"`
}

// AnalyzeParallelPlan uses the supplied frozen order for initial readiness and
// priority ties. Recommended assumes unit-duration children and no resource
// constraints. It is the smallest slot count in 1..min(16, Width) attaining
// the shortest simulated schedule under Priority, a planning estimate only.
func AnalyzeParallelPlan(children []ports.ChildDefinition) (ParallelPlan, error) {
	nodes, err := parallelNodes(children)
	if err != nil {
		return ParallelPlan{}, err
	}
	plan := ParallelPlan{Width: antichainWidth(nodes)}
	for _, node := range nodes {
		plan.CriticalPath = max(plan.CriticalPath, node.remaining)
		if node.dependsOn == 0 {
			plan.InitialReady = append(plan.InitialReady, node.name)
		}
	}
	slices.SortStableFunc(nodes, func(a, b parallelNode) int {
		return cmp.Or(cmp.Compare(b.remaining, a.remaining),
			cmp.Compare(bits.OnesCount64(b.descendants), bits.OnesCount64(a.descendants)))
	})
	for _, node := range nodes {
		plan.Priority = append(plan.Priority, node.name)
	}
	best := len(nodes) + 1
	for slots := 1; slots <= min(16, plan.Width); slots++ {
		if rounds := parallelRounds(nodes, slots); rounds < best {
			best, plan.Recommended = rounds, slots
		}
	}
	return plan, nil
}

// Each bit identifies a child in the original order, even after priority sorting.
type parallelNode struct {
	name        string
	bit         uint64
	dependsOn   uint64
	descendants uint64
	remaining   int
}

func parallelNodes(children []ports.ChildDefinition) ([]parallelNode, error) {
	work := make([]ports.ChildDefinition, 0, len(children))
	for _, child := range children {
		if child.Name != FinalChild {
			work = append(work, child)
		}
	}
	// parentLimits permits up to 64 children, one bit per child.
	if len(work) == 0 || len(work) > 64 {
		return nil, Error(invalidSpec, nil)
	}
	ordered, err := orderChildren(work)
	if err != nil {
		return nil, err
	}
	nodes := make([]parallelNode, len(work))
	byName := make(map[string]*parallelNode, len(work))
	for i, child := range work {
		nodes[i] = parallelNode{name: child.Name, bit: 1 << i, remaining: 1}
		byName[child.Name] = &nodes[i]
	}
	// In reverse topological order each successor already knows its longest
	// suffix and full reachable set. Set union counts a shared descendant once.
	for i := len(ordered) - 1; i >= 0; i-- {
		child := ordered[i]
		node := byName[child.Name]
		for _, dep := range child.DependsOn {
			parent := byName[dep]
			if node.dependsOn&parent.bit != 0 {
				return nil, Error(invalidSpec, nil)
			}
			node.dependsOn |= parent.bit
			parent.descendants |= node.bit | node.descendants
			parent.remaining = max(parent.remaining, node.remaining+1)
		}
	}
	return nodes, nil
}

// By Dilworth's theorem the width is the minimum chain cover size. Matching
// two copies of the children along strict reachability joins one pair of
// chains per match, including pairs separated by intermediate dependencies.
func antichainWidth(nodes []parallelNode) int {
	matched := make([]*parallelNode, len(nodes))
	var seen uint64
	var augment func(*parallelNode) bool
	augment = func(left *parallelNode) bool {
		for i, right := range nodes {
			if left.descendants&right.bit == 0 || seen&right.bit != 0 {
				continue
			}
			seen |= right.bit
			if matched[i] == nil || augment(matched[i]) {
				matched[i] = left
				return true
			}
		}
		return false
	}
	width := len(nodes)
	for i := range nodes {
		seen = 0
		if augment(&nodes[i]) {
			width--
		}
	}
	return width
}

func parallelRounds(priority []parallelNode, slots int) int {
	var done uint64
	rounds := 0
	for bits.OnesCount64(done) < len(priority) {
		// All slots see the same completed set until this round ends.
		var running uint64
		for _, node := range priority {
			if done&node.bit != 0 || node.dependsOn&^done != 0 {
				continue
			}
			running |= node.bit
			if bits.OnesCount64(running) == slots {
				break
			}
		}
		done |= running
		rounds++
	}
	return rounds
}
