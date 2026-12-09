package prfilter

import (
	"fmt"
	"sort"
	"strings"

	gh "github.com/shonenm/live-pr/v2/internal/github"
)

// StackEntry is one PR inside a stack, at its depth in the base/head chain.
type StackEntry struct {
	PR    gh.PR
	Depth int
}

// Stack groups the PRs that chain onto one root via base/head branches.
type Stack struct {
	ID      string
	Title   string
	order   int
	Entries []StackEntry
}

// StackOptions supplies optional context that extends stack parent resolution
// beyond exact base/head branch-name matching (such as synthetic merge base
// branches).
type StackOptions struct {
	// DefaultBranch is the repository's default branch (e.g. "main").
	// Non-branch fallbacks only inspect PRs targeting another branch.
	DefaultBranch string
	// ParentByNumber maps a child PR number to a parent PR number resolved
	// out of band (for example, via local git commit reachability).
	ParentByNumber map[int]int
}

// SingleStacks wraps each PR in its own stack, for lists (like closed PRs)
// where base/head grouping is meaningless.
func SingleStacks(prs []gh.PR) []Stack {
	stacks := make([]Stack, len(prs))
	for i, pr := range prs {
		stacks[i] = Stack{ID: fmt.Sprintf("pr:%d", pr.Number), order: i, Entries: []StackEntry{{PR: pr}}}
	}
	return stacks
}

// BuildStacks groups PRs whose base branch is another PR's head branch (or
// synthetic merge base containing another PR's head commit) into stacks.
func BuildStacks(prs []gh.PR) []Stack {
	return BuildStacksWithOptions(prs, StackOptions{})
}

// BuildStacksWithOptions groups PRs into stacks using exact base/head branch
// matching first, then optional out-of-band parent links and base commit parent
// OIDs for synthetic merge base branches.
func BuildStacksWithOptions(prs []gh.PR, opts StackOptions) []Stack {
	if len(prs) == 0 {
		return nil
	}
	parents, _ := resolveStackParents(prs, opts)
	children := make([][]int, len(prs))
	for i, parent := range parents {
		if parent >= 0 {
			children[parent] = append(children[parent], i)
		}
	}
	visited := make([]bool, len(prs))
	stacks := make([]Stack, 0, len(prs))
	addStack := func(root int) {
		if visited[root] {
			return
		}
		stack := Stack{order: root}
		var walk func(int, int)
		walk = func(index, depth int) {
			if visited[index] {
				return
			}
			visited[index] = true
			if index < stack.order {
				stack.order = index
			}
			stack.Entries = append(stack.Entries, StackEntry{PR: prs[index], Depth: depth})
			for _, child := range children[index] {
				walk(child, depth+1)
			}
		}
		walk(root, 0)
		rootPR := stack.Entries[0].PR
		stack.ID = fmt.Sprintf("pr:%d", rootPR.Number)
		if rootPR.Number == 0 {
			stack.ID = "branch:" + rootPR.HeadRefName
		}
		if rootPR.Number > 0 {
			stack.Title = fmt.Sprintf("#%d", rootPR.Number)
		} else {
			stack.Title = "Local PR"
		}
		stacks = append(stacks, stack)
	}
	for i, parent := range parents {
		if parent == -1 {
			addStack(i)
		}
	}
	for i := range prs {
		addStack(i) // cycle/duplicate safety
	}
	sort.SliceStable(stacks, func(i, j int) bool { return stacks[i].order < stacks[j].order })
	return stacks
}

// ResolveStackParents returns the resolved parent index in prs for each PR, or
// -1 when the PR has no parent in prs.
func ResolveStackParents(prs []gh.PR, opts StackOptions) []int {
	parents, _ := resolveStackParents(prs, opts)
	return parents
}

// UnresolvedStackBases returns the indices of PRs targeting a non-default
// branch whose parent was not found inside prs (excluding ambiguous duplicate
// head branch names).
func UnresolvedStackBases(prs []gh.PR, opts StackOptions) []int {
	parents, head := resolveStackParents(prs, opts)
	var unresolved []int
	for i, pr := range prs {
		if parents[i] >= 0 || IsDefaultBranch(pr.BaseRefName, opts.DefaultBranch) {
			continue
		}
		if head[pr.BaseRefName] == -1 {
			continue
		}
		unresolved = append(unresolved, i)
	}
	return unresolved
}

// IsDefaultBranch reports whether base names the repository's default branch.
func IsDefaultBranch(base, defaultBranch string) bool {
	if base == "" {
		return true
	}
	defaultBranch = strings.TrimPrefix(strings.TrimSpace(defaultBranch), "origin/")
	if defaultBranch != "" {
		return base == defaultBranch
	}
	return base == "main" || base == "master"
}

func resolveStackParents(prs []gh.PR, opts StackOptions) ([]int, map[string]int) {
	head := make(map[string]int, len(prs))
	byNumber := make(map[int]int, len(prs))
	defaultBaseOIDs := map[string]bool{}
	for i, pr := range prs {
		if pr.Number > 0 {
			byNumber[pr.Number] = i
		}
		if pr.BaseRefOID != "" && IsDefaultBranch(pr.BaseRefName, opts.DefaultBranch) {
			defaultBaseOIDs[pr.BaseRefOID] = true
		}
		if pr.HeadRefName == "" {
			continue
		}
		if _, exists := head[pr.HeadRefName]; exists {
			head[pr.HeadRefName] = -1 // ambiguous branch names must not invent a parent
		} else {
			head[pr.HeadRefName] = i
		}
	}
	parents := make([]int, len(prs))
	for i := range parents {
		parents[i] = -1
		if parent, ok := head[prs[i].BaseRefName]; ok && parent >= 0 && parent != i {
			parents[i] = parent
		}
	}
	// Out-of-band parent links (e.g. local git reachability) apply next.
	if len(opts.ParentByNumber) > 0 {
		for i, pr := range prs {
			if parents[i] >= 0 || pr.Number <= 0 || IsDefaultBranch(pr.BaseRefName, opts.DefaultBranch) || head[pr.BaseRefName] == -1 {
				continue
			}
			if parentNum, ok := opts.ParentByNumber[pr.Number]; ok {
				if parentIdx, exists := byNumber[parentNum]; exists && parentIdx != i && !wouldCycle(parents, i, parentIdx) {
					parents[i] = parentIdx
				}
			}
		}
	}
	// Commit-OID fallback for synthetic merge base branches whose tip or
	// recorded parent commits include another open PR's head commit.
	headOID := make(map[string]int, len(prs))
	for i, pr := range prs {
		if pr.HeadRefOID == "" || pr.HeadRefOID == pr.BaseRefOID || defaultBaseOIDs[pr.HeadRefOID] {
			continue
		}
		if _, exists := headOID[pr.HeadRefOID]; exists {
			headOID[pr.HeadRefOID] = -1 // ambiguous head commit must not invent a parent
		} else {
			headOID[pr.HeadRefOID] = i
		}
	}
	for i, pr := range prs {
		if parents[i] >= 0 || IsDefaultBranch(pr.BaseRefName, opts.DefaultBranch) || head[pr.BaseRefName] == -1 {
			continue
		}
		var candidates []int
		seen := map[int]bool{}
		addOID := func(oid string) {
			if oid == "" {
				return
			}
			if parentIdx, ok := headOID[oid]; ok && parentIdx >= 0 && parentIdx != i && !seen[parentIdx] && !wouldCycle(parents, i, parentIdx) {
				seen[parentIdx] = true
				candidates = append(candidates, parentIdx)
			}
		}
		addOID(pr.BaseRefOID)
		for _, oid := range pr.BaseRefParents {
			addOID(oid)
		}
		if len(candidates) == 0 {
			continue
		}
		// Drop any candidate that is already an ancestor of another candidate
		// (e.g. #1984 when #1989 is stacked on #1984 and both are reachable).
		best := -1
		for _, c := range candidates {
			dominated := false
			for _, other := range candidates {
				if other != c && isStackAncestor(parents, c, other) {
					dominated = true
					break
				}
			}
			if !dominated {
				best = c
				break
			}
		}
		if best >= 0 {
			parents[i] = best
		}
	}
	return parents, head
}

func wouldCycle(parents []int, child, parent int) bool {
	for cur := parent; cur >= 0; cur = parents[cur] {
		if cur == child {
			return true
		}
	}
	return false
}

func isStackAncestor(parents []int, ancestor, descendant int) bool {
	visited := map[int]bool{}
	for cur := parents[descendant]; cur >= 0 && !visited[cur]; cur = parents[cur] {
		if cur == ancestor {
			return true
		}
		visited[cur] = true
	}
	return false
}
