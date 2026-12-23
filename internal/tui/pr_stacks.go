package tui

import (
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	"github.com/shonenm/live-pr/v2/internal/prfilter"
)

const (
	maxStackBaseCommits     = 200
	maxStackHeadCommits     = 50
	maxStaleStackCandidates = 100
	maxSupplementedStackPRs = 50
)

// stackFolds records which stacks are collapsed: all is the state of every
// stack, including ones loaded later, and byID holds the exceptions.
type stackFolds struct {
	all  bool
	byID map[string]bool
}

func (f stackFolds) collapsed(id string) bool {
	if collapsed, ok := f.byID[id]; ok {
		return collapsed
	}
	return f.all
}

func (f *stackFolds) set(id string, collapsed bool) {
	if f.byID == nil {
		f.byID = map[string]bool{}
	}
	f.byID[id] = collapsed
}

// foldForSearch opens every stack while a search is applied, so no match is
// hidden in a collapsed one, and puts the folds back once it is cleared.
func (l *prListModel) foldForSearch() {
	searching := strings.TrimSpace(l.filterQuery) != ""
	switch {
	case searching:
		if l.foldsBeforeSearch == nil {
			before := l.folds
			l.foldsBeforeSearch = &before
		}
		l.folds = stackFolds{}
	case l.foldsBeforeSearch != nil:
		l.folds, l.foldsBeforeSearch = *l.foldsBeforeSearch, nil
	}
}

func (l prListModel) hasStacks() bool {
	return slices.ContainsFunc(l.stacks, func(stack prfilter.Stack) bool { return len(stack.Entries) > 1 })
}

// toggleAllStacks collapses every stack, or expands them all when none is open.
func (m *Model) toggleAllStacks() {
	collapse := slices.ContainsFunc(m.prList.stacks, func(stack prfilter.Stack) bool {
		return len(stack.Entries) > 1 && !m.prList.folds.collapsed(stack.ID)
	})
	selected := m.prList.selectedPRNumber()
	if stack, ok := m.prList.stackForPR(selected); ok && collapse {
		selected = stack.Entries[0].PR.Number
	}
	m.prList.folds = stackFolds{all: collapse}
	m.applyPRFilters(selected)
	// The local PR has number 0, which restorePRSelection reads as no selection.
	if i := slices.IndexFunc(m.prList.open, func(pr gh.PR) bool { return pr.Number == selected }); i >= 0 {
		m.prList.cursor = i
	}
}

// searchingStacks reports whether the list shows the whole stack around each
// search match, rather than only the rows the view asks for.
func (m Model) searchingStacks() bool {
	return m.prList.state != closedPRListState && strings.TrimSpace(m.prList.filterQuery) != ""
}

type stackGitResolver func(prs []gh.PR, unresolved []int, defaultBranch string) map[int]int

// needsStackResolution reports whether loadedPRs contain at least one PR
// targeting a non-default branch whose parent could still be discovered via
// unloaded GitHub pages or local git commit reachability.
func (m Model) needsStackResolution(loadedPRs []gh.PR, hasNext bool) bool {
	if m.prList.state == closedPRListState {
		return false
	}
	if m.searchingStacks() {
		// Even a match on the default branch may have children it did not find.
		return len(loadedPRs) > 0
	}
	return needsStackResolution(loadedPRs, m.defaultBranch, hasNext, m.resolveStackGit != nil)
}

func needsStackResolution(loadedPRs []gh.PR, defaultBranch string, hasNext, hasGit bool) bool {
	unresolved := prfilter.UnresolvedStackBases(loadedPRs, prfilter.StackOptions{DefaultBranch: defaultBranch})
	if len(unresolved) == 0 {
		return false
	}
	if hasNext {
		return true
	}
	if !hasGit {
		return false
	}
	for _, idx := range unresolved {
		if loadedPRs[idx].BaseRefOID != "" {
			return true
		}
	}
	return false
}

// resolvePRStacks resolves missing stack members from unloaded pages and
// synthetic merge base commits off the Update goroutine: the whole stacks for
// a search, only the ancestors otherwise.
func resolvePRStacks(client githubClient, resolveGit stackGitResolver, generation uint64, key string, loadedPRs []gh.PR, defaultBranch string, hasNext, whole bool) tea.Cmd {
	snapshot := append([]gh.PR(nil), loadedPRs...)
	return func() tea.Msg {
		var stackPRs []gh.PR
		var stackParents map[int]int
		if whole {
			stackPRs, stackParents = resolveStackMembers(client, resolveGit, snapshot, defaultBranch, true, true)
		} else {
			stackPRs, stackParents = resolveStackAncestors(client, resolveGit, snapshot, defaultBranch, hasNext)
		}
		return prStacksResolved{
			generation:   generation,
			key:          key,
			stackPRs:     stackPRs,
			stackParents: stackParents,
		}
	}
}

func resolveStackAncestors(client githubClient, resolveGit stackGitResolver, loadedPRs []gh.PR, defaultBranch string, hasNext bool) ([]gh.PR, map[int]int) {
	if !needsStackResolution(loadedPRs, defaultBranch, hasNext, resolveGit != nil) {
		return nil, nil
	}
	return resolveStackMembers(client, resolveGit, loadedPRs, defaultBranch, hasNext, false)
}

// resolveStackMembers finds the PRs stacked with loadedPRs that are not loaded
// yet. unloaded says whether any can exist; whole adds the siblings and
// descendants to the ancestors.
func resolveStackMembers(client githubClient, resolveGit stackGitResolver, loadedPRs []gh.PR, defaultBranch string, unloaded, whole bool) ([]gh.PR, map[int]int) {
	pool := make([]gh.PR, 0, len(loadedPRs))
	loadedNumbers := make(map[int]bool, len(loadedPRs))
	for _, pr := range loadedPRs {
		pool = append(pool, pr)
		if pr.Number > 0 {
			loadedNumbers[pr.Number] = true
		}
	}
	if unloaded && client != nil {
		if refs, err := client.ListOpenPRRefs(); err == nil {
			for _, ref := range refs {
				if ref.Number > 0 && !loadedNumbers[ref.Number] {
					pool = append(pool, ref)
				}
			}
		}
	}
	opts := prfilter.StackOptions{DefaultBranch: defaultBranch}
	if resolveGit != nil {
		if unresolved := prfilter.UnresolvedStackBases(pool, opts); len(unresolved) > 0 {
			opts.ParentByNumber = resolveGit(pool, unresolved, defaultBranch)
		}
	}
	parents := prfilter.ResolveStackParents(pool, opts)

	// Walk upward from every loaded PR so multi-hop stacks (#1984 -> #1989 -> #1898)
	// pull in all missing ancestors and keep only parent links relevant to this view.
	missingSet := map[int]bool{}
	var missingNumbers []int
	relevantSet := make(map[int]bool, len(loadedNumbers))
	for n := range loadedNumbers {
		relevantSet[n] = true
	}
	need := func(num int) {
		if num <= 0 {
			return
		}
		relevantSet[num] = true
		if !loadedNumbers[num] && !missingSet[num] && len(missingNumbers) < maxSupplementedStackPRs {
			missingSet[num] = true
			missingNumbers = append(missingNumbers, num)
		}
	}
	for i := range loadedPRs {
		visited := map[int]bool{i: true}
		for cur := parents[i]; cur >= 0 && !visited[cur]; cur = parents[cur] {
			visited[cur] = true
			need(pool[cur].Number)
		}
	}
	if whole {
		// The roots are in relevantSet by now, so any other member of a stack
		// reaches it by walking up.
		for i := range pool {
			visited := map[int]bool{}
			for cur := i; cur >= 0 && !visited[cur]; cur = parents[cur] {
				visited[cur] = true
				if relevantSet[pool[cur].Number] {
					need(pool[i].Number)
					break
				}
			}
		}
	}

	var stackPRs []gh.PR
	if len(missingNumbers) > 0 && client != nil {
		if fetched, err := client.FindPRListRows(missingNumbers); err == nil {
			stackPRs = fetched
		}
	}
	fetchedNumbers := make(map[int]bool, len(stackPRs))
	for _, pr := range stackPRs {
		fetchedNumbers[pr.Number] = true
	}
	var stackParents map[int]int
	for child, parent := range opts.ParentByNumber {
		if !relevantSet[child] {
			continue
		}
		if !loadedNumbers[parent] && !fetchedNumbers[parent] {
			continue
		}
		if stackParents == nil {
			stackParents = map[int]int{}
		}
		stackParents[child] = parent
	}
	return stackPRs, stackParents
}

// resolveStackParentsGit resolves stack parents for PRs targeting synthetic
// merge base branches by inspecting local git commit reachability.
func resolveStackParentsGit(prs []gh.PR, unresolved []int, defaultBranch string) map[int]int {
	if len(unresolved) == 0 {
		return nil
	}
	oids := make([]string, 0, len(prs)*2+len(unresolved))
	for _, idx := range unresolved {
		if oid := prs[idx].BaseRefOID; oid != "" {
			oids = append(oids, oid)
		}
	}
	for _, pr := range prs {
		if pr.HeadRefOID != "" {
			oids = append(oids, pr.HeadRefOID)
		}
		if pr.BaseRefOID != "" {
			oids = append(oids, pr.BaseRefOID)
		}
	}
	existing, err := git.ExistingCommits(oids)
	if err != nil || len(existing) == 0 {
		return nil
	}
	defaultOID := ""
	if resolvedDefault, revErr := git.Revision(git.ResolveBase(defaultBranch)); revErr == nil {
		defaultOID = resolvedDefault
	}
	var baseExcludes []string
	if defaultOID != "" {
		baseExcludes = []string{defaultOID}
	}

	defaultBaseOIDs := map[string]bool{}
	for _, pr := range prs {
		if pr.BaseRefOID != "" && prfilter.IsDefaultBranch(pr.BaseRefName, defaultBranch) {
			defaultBaseOIDs[pr.BaseRefOID] = true
		}
	}
	headOID := make(map[string]int, len(prs))
	for i, pr := range prs {
		if pr.Number <= 0 || pr.HeadRefOID == "" || pr.HeadRefOID == pr.BaseRefOID || defaultBaseOIDs[pr.HeadRefOID] {
			continue
		}
		if _, exists := headOID[pr.HeadRefOID]; exists {
			headOID[pr.HeadRefOID] = -1
		} else {
			headOID[pr.HeadRefOID] = i
		}
	}

	var resolved map[int]int
	candidateCommits := map[int][]string{}
	candidateCommitsLoaded := map[int]bool{}
	for _, idx := range unresolved {
		child := prs[idx]
		if child.Number <= 0 || child.BaseRefOID == "" || !existing[child.BaseRefOID] {
			continue
		}
		baseAncestors, ancErr := git.CommitAncestors(child.BaseRefOID, baseExcludes, maxStackBaseCommits)
		if ancErr != nil || len(baseAncestors) == 0 {
			continue
		}
		// Pass 1: reverse topological order puts closer descendants ahead of
		// deeper ancestors, so the first matching open PR head is maximal.
		bestPos := len(baseAncestors)
		bestIdx := -1
		for i, oid := range baseAncestors {
			if pIdx, ok := headOID[oid]; ok && pIdx >= 0 && pIdx != idx {
				bestPos = i
				bestIdx = pIdx
				break
			}
		}
		if bestIdx >= 0 && bestPos <= 1 {
			if resolved == nil {
				resolved = map[int]int{}
			}
			resolved[child.Number] = prs[bestIdx].Number
			continue
		}
		// Pass 2: check for a stale synthetic merge base whose parent PR
		// received newer commits after the merge branch was created (and so
		// has a commit closer to BaseRefOID than any exact head match in Pass 1).
		pos := make(map[string]int, len(baseAncestors))
		for i, oid := range baseAncestors {
			pos[oid] = i
		}
		ambiguous := false
		scanned := 0
		for pIdx, p := range prs {
			if pIdx == idx || pIdx == bestIdx || p.Number <= 0 || p.HeadRefOID == "" || p.HeadRefOID == p.BaseRefOID || !existing[p.HeadRefOID] || headOID[p.HeadRefOID] == -1 {
				continue
			}
			commits, ok := candidateCommits[pIdx]
			if !candidateCommitsLoaded[pIdx] {
				if scanned >= maxStaleStackCandidates {
					break
				}
				scanned++
				candidateCommitsLoaded[pIdx] = true
				var pExcludes []string
				if defaultOID != "" {
					pExcludes = append(pExcludes, defaultOID)
				}
				if p.BaseRefOID != "" && existing[p.BaseRefOID] {
					pExcludes = append(pExcludes, p.BaseRefOID)
				}
				if loaded, cErr := git.CommitAncestors(p.HeadRefOID, pExcludes, maxStackHeadCommits); cErr == nil {
					commits = loaded
					candidateCommits[pIdx] = loaded
				}
			} else if !ok {
				continue
			}
			for _, oid := range commits {
				if d, hit := pos[oid]; hit {
					if d < bestPos {
						bestPos = d
						bestIdx = pIdx
						ambiguous = false
					} else if d == bestPos && bestIdx != pIdx {
						ambiguous = true
					}
					break
				}
			}
		}
		if bestIdx >= 0 && !ambiguous {
			if resolved == nil {
				resolved = map[int]int{}
			}
			resolved[child.Number] = prs[bestIdx].Number
		}
	}
	return resolved
}

func filterOutPRNumbers(prs, exclude []gh.PR) []gh.PR {
	if len(prs) == 0 {
		return nil
	}
	if len(exclude) == 0 {
		return append([]gh.PR(nil), prs...)
	}
	skip := make(map[int]bool, len(exclude))
	for _, pr := range exclude {
		if pr.Number > 0 {
			skip[pr.Number] = true
		}
	}
	out := make([]gh.PR, 0, len(prs))
	for _, pr := range prs {
		if !skip[pr.Number] {
			out = append(out, pr)
		}
	}
	return out
}

func cloneIntMap(m map[int]int) map[int]int {
	if len(m) == 0 {
		return nil
	}
	out := make(map[int]int, len(m))
	maps.Copy(out, m)
	return out
}
