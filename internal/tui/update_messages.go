package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	"github.com/shonenm/live-pr/v2/internal/prfilter"
	"github.com/shonenm/live-pr/v2/internal/store"
	"github.com/shonenm/live-pr/v2/internal/terminaltext"
)

func appendUniquePRs(existing, added []gh.PR) []gh.PR {
	result := append([]gh.PR(nil), existing...)
	index := make(map[int]int, len(existing)+len(added))
	for i, pr := range result {
		index[pr.Number] = i
	}
	for _, pr := range added {
		if i, ok := index[pr.Number]; ok {
			// A list row is newer than the preview it replaces but lacks what
			// only a preview loads: keep that until the preview is refetched.
			// The checks and line counts are not kept, since the row's are newer.
			if old := result[i]; old.PreviewLoaded && !pr.PreviewLoaded {
				pr.Body, pr.Conversation, pr.CommentCount = old.Body, old.Conversation, old.CommentCount
				pr.CommitCount, pr.Commits, pr.ClosingIssues = old.CommitCount, old.Commits, old.ClosingIssues
			}
			result[i] = pr
		} else {
			index[pr.Number] = len(result)
			result = append(result, pr)
		}
	}
	return result
}

// offlineStatus renders a fetch failure for the status line: setup problems
// (gh missing, auth expired, broken custom query) name themselves instead of
// hiding behind "Offline".
func offlineStatus(err error, detail string, fetchedAt ...string) string {
	prefix := "Offline"
	if hint := gh.StatusHint(err); hint != "" {
		prefix = "GitHub: " + hint
	}
	parts := []string{prefix, detail}
	if len(fetchedAt) > 0 && fetchedAt[0] != "" {
		parts = append(parts, "cached "+relativeTS(time.Now(), fetchedAt[0]))
	}
	parts = append(parts, "r retry")
	return strings.Join(parts, " · ")
}

func (m Model) handlePRListRefreshed(msg prListRefreshed) (Model, tea.Cmd) {
	if msg.generation != m.prList.generation {
		if msg.key != m.prList.activePage {
			if page, ok := m.prList.pages[msg.key]; ok {
				page.loading = false
				m.prList.pages[msg.key] = page
			}
		}
		return m, nil
	}
	if msg.key != m.prList.activePage {
		if page, ok := m.prList.pages[msg.key]; ok {
			page.loading = false
			m.prList.pages[msg.key] = page
		}
		return m, nil
	}
	if m.prList.pages == nil {
		m.prList.pages = map[string]prPageState{}
	}
	page := m.prList.pages[msg.key]
	page.loading = false
	m.prList.refreshing = false
	if msg.err != nil {
		m.prList.pages[msg.key] = page
		detail := "showing cached PR list"
		if !msg.pausedUntil.IsZero() {
			m.pollPausedUntil = msg.pausedUntil
			detail = "auto refresh paused until " + msg.pausedUntil.Local().Format("15:04")
		}
		m.githubStatus = offlineStatus(msg.err, detail, m.navigator.FetchedAt)
		return m, m.sync()
	}
	if msg.fetchedAt == "" {
		m.pollPausedUntil = time.Time{}
	}
	selectedNumber := m.prList.selectedPRNumber()
	if msg.appendPage {
		page.prs = appendUniquePRs(page.prs, msg.page.PRs)
	} else {
		page.prs = append([]gh.PR(nil), msg.page.PRs...)
	}
	page.total = msg.page.TotalCount
	page.endCursor = msg.page.PageInfo.EndCursor
	page.hasNext = msg.page.PageInfo.HasNextPage
	page.loaded, page.fresh = true, true
	needStacks := msg.fetchedAt == "" && m.needsStackResolution(page.prs, page.hasNext)
	switch {
	case msg.fetchedAt != "":
		page.stackPRs = filterOutPRNumbers(msg.stackPRs, page.prs)
		page.stackParents = cloneIntMap(msg.stackParents)
	case !msg.appendPage && !needStacks:
		page.stackPRs = nil
		page.stackParents = nil
	default:
		// Keep previously resolved stack ancestors in place while the fresh
		// resolution runs so stacked rows do not vanish and jump the cursor.
		page.stackPRs = filterOutPRNumbers(page.stackPRs, page.prs)
	}
	m.prList.pages[msg.key] = page
	if !msg.appendPage {
		m.prList.previewLoading = map[int]bool{}
		m.prList.previewLoaded = map[int]bool{}
	}
	if msg.page.Repository != "" {
		m.repository = msg.page.Repository
		m.navigator.Repository = msg.page.Repository
	}
	if msg.page.ViewerLogin != "" {
		m.viewerLogin = msg.page.ViewerLogin
		m.navigator.ViewerLogin = msg.page.ViewerLogin
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if msg.fetchedAt != "" {
		now = msg.fetchedAt
	}
	cacheUpdated := strings.TrimSpace(m.prList.filterQuery) == "" && m.prList.state == m.standardPRListState(m.prList.view)
	if cacheUpdated {
		m.navigator.PRs = appendUniquePRs(m.navigator.PRs, msg.page.PRs)
		m.navigator.PRs = appendUniquePRs(m.navigator.PRs, page.stackPRs)
		name := m.viewName(m.prList.view)
		m.navigator.SetView(name, page.prs, page.total, now)
		m.navigator.SetViewStacks(name, page.stackPRs, page.stackParents)
		view := m.navigator.Views[name]
		view.EndCursor, view.HasNextPage = page.endCursor, page.hasNext
		m.navigator.Views[name] = view
		m.navigator.PrunePRs()
		m.navigator.FetchedAt = max(m.navigator.FetchedAt, now)
	}
	if m.screen == detailScreen && !m.remote && m.cache.PR == nil {
		if pr := currentBranchPR(msg.page.PRs, m.currentBranch); pr != nil {
			m.cache.PR = pr
			m.localAvailable = false
		}
	}
	if m.remote {
		m.checkoutCache = resolveCheckoutCache(m.checkoutCache, msg.page.PRs, m.currentBranch)
	} else if m.screen == prListScreen {
		m.cache = resolveCheckoutCache(m.cache, msg.page.PRs, m.currentBranch)
	}
	m.syncCachedPRState(msg.page.PRs)
	m.applyPRFilters(selectedNumber)
	cmds := []tea.Cmd{m.sync(), loadListAvatarColors(m.prList.generation, msg.page.PRs)}
	if needStacks {
		cmds = append(cmds, resolvePRStacks(m.stackResolver(), m.prList.generation, msg.key, page.prs, page.hasNext, m.searchingStacks()))
	}
	// A page taken from the shared cache is already in the file.
	if cacheUpdated && msg.fetchedAt == "" {
		cmds = append(cmds, m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator))
	}
	m.githubStatus = fmt.Sprintf("GitHub: %d of %d %s pull requests", len(page.prs), page.total, m.viewName(m.prList.view))
	_, localFilter := prfilter.Split(m.prList.filterQuery)
	if page.hasNext && (len(msg.page.PRs) == 0 || localFilter != "" && len(m.prList.open) == 0) {
		cmds = append(cmds, m.requestPRPage(false))
	}
	return m, tea.Batch(cmds...)

}

func (m Model) handlePRStacksResolved(msg prStacksResolved) (Model, tea.Cmd) {
	if msg.generation != m.prList.generation || msg.key != m.prList.activePage || m.prList.state == closedPRListState {
		return m, nil
	}
	page, ok := m.prList.pages[msg.key]
	if !ok || !page.loaded {
		return m, nil
	}
	selectedNumber := m.prList.selectedPRNumber()
	// Merge with any already-loaded previews on prior stackPRs before replacing.
	merged := filterOutPRNumbers(msg.stackPRs, page.prs)
	if len(page.stackPRs) > 0 && len(merged) > 0 {
		prev := make(map[int]gh.PR, len(page.stackPRs))
		for _, pr := range page.stackPRs {
			prev[pr.Number] = pr
		}
		for i, pr := range merged {
			if old, exists := prev[pr.Number]; exists && old.PreviewLoaded && !pr.PreviewLoaded {
				pr.Body, pr.Conversation, pr.CommentCount = old.Body, old.Conversation, old.CommentCount
				pr.CommitCount, pr.Commits, pr.ClosingIssues = old.CommitCount, old.Commits, old.ClosingIssues
				merged[i] = pr
			}
		}
	}
	page.stackPRs = merged
	page.stackParents = cloneIntMap(msg.stackParents)
	m.prList.pages[msg.key] = page
	cacheUpdated := strings.TrimSpace(m.prList.filterQuery) == "" && m.prList.state == m.standardPRListState(m.prList.view)
	if cacheUpdated {
		name := m.viewName(m.prList.view)
		m.navigator.PRs = appendUniquePRs(m.navigator.PRs, page.stackPRs)
		m.navigator.SetViewStacks(name, page.stackPRs, page.stackParents)
		m.navigator.PrunePRs()
	}
	m.applyPRFilters(selectedNumber)
	m.prList.seekMatch = false
	cmds := []tea.Cmd{m.sync()}
	if len(page.stackPRs) > 0 {
		cmds = append(cmds, loadListAvatarColors(m.prList.generation, page.stackPRs))
	}
	if cacheUpdated {
		cmds = append(cmds, m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator))
	}
	return m, tea.Batch(cmds...)
}

// syncCachedPRState keeps the checked-out branch's PR in step with what the
// list just learned. Its state otherwise only refreshes on the detail screen,
// so a PR closed on GitHub kept being injected into the open list as open.
// Only the state is taken: list rows lack the detail the cache carries.
func (m *Model) syncCachedPRState(prs []gh.PR) {
	if m.cache.PR == nil || m.cache.PR.Number == 0 {
		return
	}
	for _, pr := range prs {
		if pr.Number != m.cache.PR.Number || pr.State == "" {
			continue
		}
		if pr.State == m.cache.PR.State && pr.IsDraft == m.cache.PR.IsDraft {
			return
		}
		updated := *m.cache.PR
		updated.State, updated.IsDraft = pr.State, pr.IsDraft
		m.cache.PR = &updated
		return
	}
}

func (m Model) handleCurrentBranchPRLoaded(msg currentBranchPRLoaded) (Model, tea.Cmd) {
	if msg.err != nil {
		m.autoOpenCurrent = false
		if errors.Is(msg.err, gh.ErrPRNotFound) {
			m.localAvailable = m.currentBranch != "HEAD" && m.currentBranch != m.defaultBranch
			m.applyPRFilters(m.prList.selectedPRNumber())
			return m, m.sync()
		}
		m.githubStatus = offlineStatus(msg.err, "current branch PR unavailable", m.navigator.FetchedAt)
		return m, nil
	}
	if !isCurrentPR(msg.pr, m.currentBranch) {
		return m, nil
	}
	m.localAvailable = false
	if m.remote {
		m.checkoutCache = resolveCheckoutCache(m.checkoutCache, []gh.PR{msg.pr}, m.currentBranch)
	} else if m.screen == prListScreen {
		m.cache = resolveCheckoutCache(m.cache, []gh.PR{msg.pr}, m.currentBranch)
	}
	m.navigator.PRs = upsertPR(m.navigator.PRs, msg.pr)
	m.syncCachedPRState([]gh.PR{msg.pr})
	// Only the PR list screen may switch views, and a refresh-triggered
	// lookup never does: it must not yank the user to another tab.
	if closed, ok := m.closedView(); ok && !msg.stateOnly && m.screen == prListScreen && matchesListState(msg.pr, closedPRListState) {
		m.prList.view, m.prList.state, m.prList.refreshing = closed, closedPRListState, false
		m.prList.generation++
		m.prList.activePage = prPageKey(m.prList.view, m.prList.state, "")
	}
	selected := msg.pr.Number
	if msg.stateOnly {
		selected = m.prList.selectedPRNumber()
	}
	m.applyPRFilters(selected)
	saveCmd := m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator)
	if m.screen != prListScreen || !m.autoOpenCurrent {
		return m, tea.Batch(saveCmd, m.sync())
	}
	m.autoOpenCurrent = false
	st := store.ForBranch(m.root, m.currentBranch)
	cache, cacheErr := st.LoadGitHubCache()
	if cacheErr != nil {
		cache = gh.NewCache(st.Branch)
		if m.cache.Head == st.Branch && m.cache.PR != nil && m.cache.PR.Number == msg.pr.Number {
			cache = m.cache.Clone()
		}
		cache.Warning = "GitHub cache ignored: " + cacheErr.Error()
		m.status = cache.Warning
	}
	cache.PR = &msg.pr
	return m, tea.Batch(saveCmd, m.startLocalLoad(st, cache, &msg.pr), m.startSpinner())

}

// navigatorPRPosition returns number's position in navigator.PRs, keeping a
// lazy number→index cache. The cached position is verified before use and the
// cache rebuilt on any miss, so the upsert/prune sites that reshape
// navigator.PRs never have to invalidate it.
func (m *Model) navigatorPRPosition(number int) (int, bool) {
	if i, ok := m.navigatorPRIndex[number]; ok && i < len(m.navigator.PRs) && m.navigator.PRs[i].Number == number {
		return i, true
	}
	m.navigatorPRIndex = make(map[int]int, len(m.navigator.PRs))
	for i := range m.navigator.PRs {
		m.navigatorPRIndex[m.navigator.PRs[i].Number] = i
	}
	i, ok := m.navigatorPRIndex[number]
	return i, ok
}

func (m Model) handlePRPreviewLoaded(msg prPreviewLoaded) (Model, tea.Cmd) {
	// Clear the in-flight ticket even for stale results: an orphaned entry
	// kept the spinner alive and blocked ensureSelectedPRPreview forever.
	delete(m.prList.previewLoading, msg.number)
	if msg.generation != m.prList.generation {
		return m, nil
	}
	selectedNumber := m.prList.selectedPRNumber()
	if m.prList.previewLoading == nil {
		m.prList.previewLoading = map[int]bool{}
	}
	if m.prList.previewLoaded == nil {
		m.prList.previewLoaded = map[int]bool{}
	}
	m.prList.previewLoaded[msg.number] = true
	if msg.err != nil {
		m.status = fmt.Sprintf("PR #%d preview: %v", msg.number, msg.err)
		// The failure freed a fetch slot the selected row may be waiting for.
		return m, m.ensureSelectedPRPreview()
	}
	if i, ok := m.navigatorPRPosition(msg.number); ok {
		msg.pr.ViewerReviewRequested = m.navigator.PRs[i].ViewerReviewRequested
		if len(msg.pr.BaseRefParents) == 0 && msg.pr.BaseRefOID == m.navigator.PRs[i].BaseRefOID {
			msg.pr.BaseRefParents = m.navigator.PRs[i].BaseRefParents
		}
		m.navigator.PRs[i] = msg.pr
	}
	if row := m.prList.pagePR(msg.number); row != nil {
		c := msg.pr
		c.ViewerReviewRequested = row.ViewerReviewRequested
		if len(c.BaseRefParents) == 0 && c.BaseRefOID == row.BaseRefOID {
			c.BaseRefParents = row.BaseRefParents
		}
		*row = c
	}
	// The full recompute must stay: preview loads refresh fields the local
	// filters read (ci:, merge:, label:, draft:, state, title haystack) and
	// the refs stack building keys on, so filtered/open can genuinely change.
	m.applyPRFilters(selectedNumber)
	cmds := []tea.Cmd{m.sync(), loadListAvatarColors(m.prList.generation, []gh.PR{msg.pr})}
	// Only persist when the visible row's preview loads; background prefetches
	// stay in memory and ride the next page-load/refresh save.
	if m.prList.selectedPRNumber() == msg.number {
		m.status = ""
		cmds = append(cmds, m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator))
	}
	return m, tea.Batch(cmds...)

}

func (m Model) handleDiffRendered(msg diffRendered) (Model, tea.Cmd) {
	// A ticket belongs to the generation that dispatched it: a stale result
	// releases only its own ticket, never the one a newer dispatch holds.
	if pendingFor(m.detailView.diffPending, msg.key, msg.generation) {
		delete(m.detailView.diffPending, msg.key)
	}
	if msg.generation != m.targetGeneration {
		return m, m.sync()
	}
	if msg.err != nil {
		m.detailView.cacheDiff(msg.key, msg.raw)
	} else {
		m.detailView.cacheDiff(msg.key, msg.output)
	}
	if m.detailView.diffKey == msg.key {
		if msg.err != nil {
			m.status = msg.err.Error()
		} else if strings.HasPrefix(m.status, "diff display") {
			m.status = ""
		}
		m.detailView.shownKey = "rendered\x00" + msg.key
		m.detail.SetContent(terminaltext.SanitizeSGR(m.detailView.diffCache[msg.key]))
		m.detail.GotoTop()
	}
	return m, nil

}

func (m Model) handlePRActionDone(msg prActionDone) (Model, tea.Cmd) {
	if _, ok := m.overlay.(prActionOverlay); ok {
		m.overlay = nil
	}
	if msg.err != nil {
		m.status = fmt.Sprintf("PR #%d: %v", msg.number, msg.err)
		return m, nil
	}
	if msg.action == mergePR || msg.action == closePR {
		// Apply the outcome directly: refetching right away often still
		// returns the old state, which read as "merge did nothing".
		updated := msg.pr
		if msg.action == mergePR {
			m.notice = fmt.Sprintf("Merge submitted for PR #%d", msg.number)
			updated.State = "MERGED"
		} else {
			m.notice = fmt.Sprintf("Closed PR #%d", msg.number)
			updated.State = "CLOSED"
		}
		if m.cache.PR != nil && m.cache.PR.Number == msg.number {
			m.cache.PR.State = updated.State
		}
		if m.prList.pages == nil {
			m.prList.pages = map[string]prPageState{}
		}
		next, cmd := m.applyPRStateChange(updated)
		if next.screen == prListScreen {
			return next, tea.Batch(cmd, next.requestPRPage(true))
		}
		return next, cmd
	}
	m.status = fmt.Sprintf("PR #%d · reloading…", msg.number)
	m.refreshing = true
	return m, tea.Batch(rebuildAfterCheckout(m.version, m.options, m.targetGeneration, msg), m.startSpinner())

}

// rebuildAfterCheckout reconstructs the Model in a Cmd: New plus the local
// hydration spawn a dozen git subprocesses, which froze the UI when run
// inside the handler.
func rebuildAfterCheckout(version string, opts []Option, generation uint64, msg prActionDone) tea.Cmd {
	return func() tea.Msg {
		next, err := New(version, opts...)
		if err != nil {
			return checkoutReloaded{generation: generation, number: msg.number, err: fmt.Errorf("checkout reload: %w", err)}
		}
		if msg.pr.Number > 0 {
			cache := gh.NewCache(next.currentBranch)
			pr := msg.pr
			cache.PR, cache.ExplicitCheckout = &pr, true
			if err := next.loadLocal(store.ForBranch(next.root, next.currentBranch), cache, &pr); err != nil {
				return checkoutReloaded{generation: generation, number: msg.number, err: fmt.Errorf("checkout reload: %w", err)}
			}
		}
		return checkoutReloaded{generation: generation, number: msg.number, next: &next}
	}
}

func (m Model) handleCheckoutReloaded(msg checkoutReloaded) (Model, tea.Cmd) {
	// A stale reload must not replace the Model: the user may have navigated
	// elsewhere while the rebuild's git subprocesses were running.
	if msg.generation != m.targetGeneration {
		return m, nil
	}
	m.refreshing = false
	if msg.err != nil {
		// The old model stays live, terminal included: closing before a
		// fallible rebuild left a dead review pane on failure.
		m.status = msg.err.Error()
		return m, nil
	}
	m.close()
	next := *msg.next
	next.w, next.h = m.w, m.h
	next.advanceAsyncGenerations(m)
	next.notice = fmt.Sprintf("PR #%d loaded", msg.number)
	next.layout()
	return next, tea.Batch(next.Init(), next.sync(), next.saveCacheCmd(next.cachePath, next.cache))
}

func (m Model) handleBrowserDone(msg browserDone) (Model, tea.Cmd) {
	if msg.err != nil {
		m.status = "browser: " + msg.err.Error()
	} else if msg.copied {
		m.notice = "URL copied to clipboard"
	} else if strings.HasPrefix(m.status, "browser:") {
		m.status = ""
	}
	return m, nil

}

func (m Model) handlePublishDone(msg publishDone) (Model, tea.Cmd) {
	// A publish belongs to the branch it ran for, not to display freshness:
	// comments, reviews, and outbox flushes advance targetGeneration while it
	// runs, and dropping the result left publishing set and the published
	// cache unread.
	if msg.head != m.detailView.head || msg.cachePath != m.cachePath {
		return m, nil
	}
	m.publishing = false
	shown := m.screen == detailScreen
	if msg.err != nil {
		if shown {
			m.status = "publish: " + msg.err.Error()
		}
		return m, nil
	}
	selectedKey := m.selectedConversationKey()
	if cache, err := gh.LoadCache(m.cachePath, m.detailView.head); err == nil {
		m.cache = cache
		m.detailView.invalidateConversation()
	}
	if !shown {
		// The PR list keeps this cache for re-entering the branch.
		return m, nil
	}
	action := "updated"
	if msg.result.Created {
		action = "created"
	}
	m.status = ""
	m.githubStatus = "PR " + action + ": " + msg.result.PR.URL
	m.layout()
	m.restoreConversationSelection(selectedKey)
	if m.cache.PR == nil {
		return m, m.sync()
	}
	// The reloaded cache predates anything fetched while the publish ran, and
	// a newly created PR has no CI poll yet: refetch like a posted comment.
	m.targetGeneration++
	if m.remote {
		return m, tea.Batch(fetchRemotePR(m.client, *m.cache.PR, m.targetGeneration), m.sync(), m.startSpinner())
	}
	return m, tea.Batch(fetchGitHub(m.client, m.detailView.head, m.cache.PR.Number, m.targetGeneration), m.sync(), m.startSpinner())
}

func samePRBoundary(a, b *gh.PR) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Number == b.Number && a.HeadRefOID == b.HeadRefOID && a.BaseRefName == b.BaseRefName && a.BaseRefOID == b.BaseRefOID
}

func (m Model) handleLocalLoaded(msg localLoaded) (Model, tea.Cmd) {
	if msg.generation != m.targetGeneration {
		return m, nil
	}
	if msg.err != nil {
		m.refreshing, m.localReloading = false, false
		m.status = msg.err.Error()
		return m, tea.Batch(m.nextLocalPoll(), m.nextCIPoll())
	}
	reloading := m.localReloading || msg.refresh
	if reloading {
		if !msg.refresh && !samePRBoundary(msg.data.cache.PR, m.cache.PR) {
			// A list/metadata response discovered a newer publication boundary
			// while Git was being scanned. Recompute without rolling it back.
			return m, m.startLocalLoad(msg.st, m.cache, m.cache.PR)
		}
		// Local scans own Git data, not newer comments, status, or PR metadata.
		msg.data.cache = m.cache.Clone()
	}
	active, cursors, focus := m.detailView.active, m.detailView.cursors, m.detailView.focus
	fileCursor, reviewSHA := m.detailView.fileCursor, m.detailView.reviewSHA
	listOffset, explorerOffset, detailOffset := m.list.YOffset(), m.explorer.YOffset(), m.detail.YOffset()
	githubStatus := m.githubStatus
	sameTarget := !m.remote && m.timelinePath == msg.st.Timeline()
	m.applyLocal(msg.st, msg.data)
	if !sameTarget {
		m.resetListPosition()
	}
	m.localReloading = false
	if reloading {
		m.refreshing = false
		// No GitHub fetch follows a reload, so applyLocal's "checking…" would
		// never be replaced: keep what the refresh already reported.
		m.githubStatus = githubStatus
		m.detailView.active, m.detailView.cursors, m.detailView.focus = active, cursors, focus
		m.detailView.fileCursor = min(fileCursor, max(0, len(m.detailView.files)-1))
		m.detailView.reviewSHA = reviewSHA
		m.list.SetYOffset(listOffset)
		m.explorer.SetYOffset(explorerOffset)
		m.detail.SetYOffset(detailOffset)
		m.notice = "Local changes updated"
		cmds := []tea.Cmd{m.sync(), m.nextLocalPoll(), m.nextCIPoll()}
		if m.diffTerminal != nil {
			cmds = append(cmds, m.diffTerminal.Init())
		}
		return m, tea.Batch(cmds...)
	}
	if m.currentBranch == "HEAD" {
		m.refreshing = false
		m.githubStatus = "Local only · detached HEAD"
		cmds := []tea.Cmd{m.sync(), m.nextLocalPoll()}
		if m.diffTerminal != nil {
			cmds = append(cmds, m.diffTerminal.Init())
		}
		return m, tea.Batch(cmds...)
	}
	cmds := []tea.Cmd{fetchGitHub(m.client, m.currentBranch, m.currentPRNumber(), m.targetGeneration), m.sync(), m.nextLocalPoll()}
	if m.diffTerminal != nil {
		cmds = append(cmds, m.diffTerminal.Init())
	}
	return m, tea.Batch(cmds...)
}

func (m Model) handleLocalStatePolled(msg localStatePolled) (Model, tea.Cmd) {
	if msg.generation != m.localGeneration {
		return m, nil
	}
	if msg.err != nil {
		pollError := "local poll: " + msg.err.Error()
		if m.status == "" || m.status == m.localPollError {
			m.status = pollError
		}
		m.localPollError = pollError
		return m, m.nextLocalPoll()
	}
	if m.localPollError != "" {
		if m.status == m.localPollError {
			m.status = ""
		}
		m.localPollError = ""
		m.notice = "Local polling recovered"
	}
	if m.checkoutReloading {
		return m, m.nextLocalPoll()
	}
	if msg.state.Branch != m.currentBranch {
		m.checkoutReloading, m.refreshing = true, true
		m.targetGeneration++
		return m, tea.Batch(rebuildForLocalBranchChange(m.version, m.options, msg.generation), m.nextLocalPoll(), m.startSpinner())
	}
	// Checkout observation stays on a timer. File lists, diffs, and the
	// review pane wait for `r`: agent edits would otherwise restart them
	// every two seconds.
	return m, m.nextLocalPoll()
}

func rebuildForLocalBranchChange(version string, opts []Option, generation uint64) tea.Cmd {
	return func() tea.Msg {
		next, err := New(version, opts...)
		if err != nil {
			return localBranchReloaded{generation: generation, err: err}
		}
		return localBranchReloaded{generation: generation, next: &next}
	}
}

func (m Model) handleLocalBranchReloaded(msg localBranchReloaded) (Model, tea.Cmd) {
	if msg.generation != m.localGeneration {
		return m, nil
	}
	m.checkoutReloading = false
	if msg.err != nil {
		m.refreshing = false
		m.status = "branch reload: " + msg.err.Error()
		return m, m.nextLocalPoll()
	}
	m.close()
	next := *msg.next
	next.w, next.h = m.w, m.h
	next.advanceAsyncGenerations(m)
	next.prList.view, next.prList.state, next.prList.filterQuery = m.prList.view, m.prList.state, m.prList.filterQuery
	next.detailOrigin, next.detailOriginSet = m.detailOrigin, m.detailOriginSet
	next.autoOpenCurrent = false
	var targetCmd tea.Cmd
	if m.screen == prListScreen {
		if next.diffTerminal != nil {
			next.diffTerminal.Close()
			next.diffTerminal = nil
		}
		next.screen, next.refreshing = prListScreen, false
	} else if m.cache.PR != nil && !next.isCurrentTargetPR(*m.cache.PR) {
		// A checkout change must not silently replace the PR being reviewed.
		targetCmd = next.openRemote(*m.cache.PR)
	}
	next.prList.activePage = prPageKey(next.prList.view, next.prList.state, next.prList.filterQuery)
	next.applyPRFilters(m.prList.selectedPRNumber())
	next.notice = "Checked-out branch changed"
	next.layout()
	return next, tea.Batch(targetCmd, next.Init(), next.sync())
}

func (m Model) detailSectionTargets(generation uint64, number int) bool {
	return generation == m.targetGeneration && m.cache.PR != nil && m.cache.PR.Number == number
}

func (m *Model) finishRemoteSection() tea.Cmd {
	if m.remoteSectionsPending > 0 {
		m.remoteSectionsPending--
	}
	m.refreshing = m.remoteSectionsPending > 0
	return m.sync()
}

func (m Model) handleRemoteRefsLoaded(msg remoteRefsLoaded) (Model, tea.Cmd) {
	if !m.remote || !m.detailSectionTargets(msg.generation, msg.number) {
		return m, nil
	}
	if msg.err != nil {
		// openRemote only seeds unresolved placeholders, so the resolved
		// base must land even when the pull ref could not be fetched.
		m.detailView.base, m.detailView.diffBase = msg.base, msg.diffBase
		m.detailView.reviewRange = msg.diffBase + "..." + m.detailView.headRev
		m.refreshing = false
		m.status = msg.err.Error()
		m.githubStatus = "GitHub: review ref unavailable"
		return m, m.sync()
	}
	if m.remoteRefreshGeneration != msg.generation {
		m.remoteRefreshGeneration = msg.generation
		m.remoteRefreshMetadataOID, m.remoteRefreshReferenceOID = "", ""
	}
	if msg.cached {
		// The fetched refs already landed; the listed OIDs can only be older.
		if m.remoteRefreshReferenceOID != "" {
			return m, nil
		}
	} else {
		m.remoteRefreshReferenceOID = msg.headOID
		if err := remoteSnapshotError(m.remoteRefreshMetadataOID, m.remoteRefreshReferenceOID); err != nil {
			m.targetGeneration++
			m.refreshing = false
			m.status = err.Error()
			m.githubStatus = "GitHub: PR changed during refresh · retry required"
			return m, m.sync()
		}
	}
	// CodeDiff's default command diffs LIVE_PR_RANGE. After checkout that is
	// baseOID...headOID; keep the remote path on the same SHAs instead of the
	// namespaced pull ref, which codediff.nvim does not display.
	head := msg.headOID
	if head == "" {
		head = msg.headRef
	}
	m.detailView.headRev = head
	m.detailView.base, m.detailView.diffBase = msg.base, msg.diffBase
	m.detailView.reviewRange = msg.diffBase + "..." + head
	m.remoteSectionsPending = 3
	m.replaceReviewTerminal(m.detailView.reviewSHA, msg.prURL)
	m.layout()
	// The reviewer needs only the range, so it starts now instead of waiting
	// for the commit, file, and conflict scans below; Init is a no-op for a
	// reviewer the refs confirmed.
	return m, tea.Batch(m.diffTerminal.Init(), fetchRemoteCommits(msg.number, msg.generation, msg.diffBase, msg.headRef), fetchRemoteConflicts(msg.number, msg.generation, msg.base, msg.headRef), fetchRemoteFiles(msg.number, msg.generation, msg.diffBase, msg.headRef), m.sync())
}

func (m Model) handleRemoteCommitsLoaded(msg remoteCommitsLoaded) (Model, tea.Cmd) {
	if !m.detailSectionTargets(msg.generation, msg.number) {
		return m, nil
	}
	if msg.err == nil {
		m.detailView.commits, m.detailView.remoteCommits = msg.commits, nil
		m.detailView.commitsRenderValid = false
	}
	m.layout()
	return m, m.finishRemoteSection()
}

func (m Model) handleRemoteConflictsLoaded(msg remoteConflictsLoaded) (Model, tea.Cmd) {
	if !m.detailSectionTargets(msg.generation, msg.number) {
		return m, nil
	}
	if msg.err == nil {
		m.setGitMergeReadiness(msg.readiness, nil)
	} else {
		m.detailView.gitMergeReadinessErr = msg.err
		m.detailView.mergeReadinessErr = msg.err
	}
	m.layout()
	return m, m.finishRemoteSection()
}

func (m Model) handleRemoteFilesLoaded(msg remoteFilesLoaded) (Model, tea.Cmd) {
	if !m.detailSectionTargets(msg.generation, msg.number) {
		return m, nil
	}
	if msg.err == nil {
		m.detailView.files = msg.files
		if m.remote {
			m.remoteStats = msg.stats
		} else {
			m.localStats = msg.stats
		}
		m.detailView.fileCursor = min(m.detailView.fileCursor, max(0, len(msg.files)-1))
	}
	m.layout()
	return m, m.finishRemoteSection()
}

func (m Model) handleCIPolled(msg ciPolled) (Model, tea.Cmd) {
	// Errors carry no PR number, so the number check applies to successes only.
	if !m.ciPollTargetsCurrentPR(msg.generation) || (msg.err == nil && m.cache.PR.Number != msg.pr.Number) {
		return m, nil
	}
	if msg.err != nil {
		m.ciPollFailures++
		m.githubStatus = fmt.Sprintf("GitHub: update unavailable · retrying in %s", ciPollDelay(m.ciPollFailures))
		return m, m.nextCIPoll()
	}
	m.ciPollFailures = 0
	// updatedAt moves on comments, reviews, and pushes but not on checks, so
	// it decides whether the conversation needs a reload.
	var conversation tea.Cmd
	if msg.pr.UpdatedAt != "" && msg.pr.UpdatedAt != m.cache.PR.UpdatedAt {
		m.cache.PR.UpdatedAt = msg.pr.UpdatedAt
		m.cache.PR.ReviewDecision = msg.pr.ReviewDecision
		conversation = pollConversation(m.client, msg.pr.Number, msg.generation)
	}
	if msg.pr.HeadRefOID != m.cache.PR.HeadRefOID {
		// Record the new publication boundary, but keep the selected review
		// range untouched until r. LIVE still needs background status updates.
		m.cache.PR.HeadRefOID = msg.pr.HeadRefOID
		m.revisionRelation, m.revisionAhead, m.revisionBehind = git.RevisionUnknown, 0, 0
		m.githubStatus = "GitHub: PR head changed · refresh required"
		return m, tea.Batch(m.saveCacheCmd(m.cachePath, m.cache), m.sync(), m.nextCIPoll(), conversation)
	}
	rollup := checkRollupState(msg.pr.Checks)
	// A result identical to the cache skips the invalidation, row rebuild,
	// and re-layout below: a pending PR polls every 15 seconds, and
	// rebuilding every conversation card each time is pure waste. The
	// comparison covers everything the mutations below would change.
	unchanged := m.cache.PR.PreviewLoaded &&
		(msg.pr.State == "" || msg.pr.State == m.cache.PR.State) &&
		msg.pr.IsDraft == m.cache.PR.IsDraft &&
		rollup == m.cache.PR.CheckRollupState &&
		slices.Equal(msg.pr.Checks, m.cache.PR.Checks) &&
		!slices.ContainsFunc(m.cache.PR.Commits, func(c gh.PRCommit) bool {
			return c.OID == msg.pr.HeadRefOID && c.CheckRollupState != rollup
		})
	if unchanged {
		return m, tea.Batch(m.nextCIPoll(), conversation)
	}
	// The poll reads the pull request itself, so its state is authoritative:
	// without taking it, upserting the cached copy below would push a stale
	// open state back over a row the list already knows is merged.
	if msg.pr.State != "" {
		m.cache.PR.State = msg.pr.State
	}
	m.cache.PR.IsDraft = msg.pr.IsDraft
	m.cache.PR.Checks = msg.pr.Checks
	m.cache.PR.CheckRollupState = rollup
	// Clone before mutating: saveCacheCmd copies the PR struct but shares
	// slice backing arrays with an in-flight marshal, so commit elements must
	// be replaced wholesale, never written in place.
	commits := slices.Clone(m.cache.PR.Commits)
	for i := range commits {
		if commits[i].OID == msg.pr.HeadRefOID {
			commits[i].CheckRollupState = rollup
		}
	}
	m.cache.PR.Commits = commits
	m.cache.PR.PreviewLoaded = true
	m.detailView.invalidateConversation()
	m.navigator.PRs = upsertPR(m.navigator.PRs, *m.cache.PR)
	m.prList.rowCache = map[prRowCacheKey][]string{}
	m.githubStatus = "GitHub: CI updated now"
	m.layout()
	cmd := m.sync()
	return m, tea.Batch(cmd, m.nextCIPoll(), m.saveCacheCmd(m.cachePath, m.cache), conversation)
}

func (m Model) applyLocalGitMetadata(pr gh.PR) gh.PR {
	if m.localStatsErr == nil {
		pr.Additions, pr.Deletions, pr.ChangedFiles = m.localStats.Additions, m.localStats.Deletions, m.localStats.Files
	}
	pr.CommitCount = len(m.detailView.commits)
	localBySHA := make(map[string]git.Commit, len(m.detailView.commits))
	for _, commit := range m.detailView.commits {
		key := commit.SHA
		if len(key) > 7 {
			key = key[:7]
		}
		if _, exists := localBySHA[key]; !exists {
			localBySHA[key] = commit
		}
	}
	for i := range pr.Commits {
		key := pr.Commits[i].OID
		if len(key) > 7 {
			key = key[:7]
		}
		if local, ok := localBySHA[key]; ok {
			pr.Commits[i].CommittedDate = local.Date
			pr.Commits[i].MessageHeadline = local.Subject
		}
	}
	return pr
}

const noPRStatus = "Local only · no GitHub PR"

func (m Model) handleGitHubMetadataRefreshed(msg githubMetadataRefreshed) (Model, tea.Cmd) {
	if msg.generation != m.targetGeneration {
		return m, nil
	}
	if msg.err == nil && !m.remote && !m.isCurrentTargetPR(msg.pr) {
		// A same-named fork's PR is not this checkout's PR.
		msg.err = gh.ErrPRNotFound
	}
	if msg.err != nil {
		if m.remote {
			return m, nil
		}
		var saveCmd tea.Cmd
		if errors.Is(msg.err, gh.ErrPRNotFound) {
			// An unpublished branch is the ordinary local state, not a fetch
			// failure.
			selectedKey := m.selectedConversationKey()
			m.localAvailable = m.currentBranch != "HEAD" && m.currentBranch != m.defaultBranch
			m.cache.PR = nil
			m.cache.Comments, m.cache.Activities, m.cache.Reviews, m.cache.ReviewComments = nil, nil, nil, nil
			m.cache.FetchedAt = time.Now().UTC().Format(time.RFC3339)
			m.githubStatus = noPRStatus
			m.refreshMergeReadiness()
			m.refreshReviewDraft()
			m.refreshOutbox()
			m.applyPRFilters(0)
			m.detailView.invalidateConversation()
			m.layout()
			m.restoreConversationSelection(selectedKey)
			saveCmd = m.saveCacheCmd(m.cachePath, m.cache)
		}
		// Local changes must still reload when GitHub is unavailable.
		return m, tea.Batch(m.resolveBase(m.detailView.base, m.cache.PR, m.prURL()), saveCmd, m.sync())
	}
	m.ciPollFailures = 0
	if m.remote {
		if m.cache.PR == nil || m.cache.PR.Number != msg.pr.Number {
			return m, nil
		}
		if m.remoteRefreshGeneration != msg.generation {
			m.remoteRefreshGeneration = msg.generation
			m.remoteRefreshMetadataOID, m.remoteRefreshReferenceOID = "", ""
		}
		m.remoteRefreshMetadataOID = msg.pr.HeadRefOID
		if err := remoteSnapshotError(m.remoteRefreshMetadataOID, m.remoteRefreshReferenceOID); err != nil {
			m.targetGeneration++
			m.refreshing = false
			m.status = err.Error()
			m.githubStatus = "GitHub: PR changed during refresh · retry required"
			return m, m.sync()
		}
	} else {
		msg.pr = m.applyLocalGitMetadata(msg.pr)
	}
	m.cache.PR = &msg.pr
	m.refreshMergeReadiness()
	if strings.TrimSpace(msg.pr.Title) != "" {
		m.detailView.title = msg.pr.Title
	}
	m.navigator.PRs = upsertPR(m.navigator.PRs, msg.pr)
	m.applyPRFilters(msg.pr.Number)
	m.githubStatus = "GitHub: PR updated · conversation loading…"
	// conversationItems caches the previous *PR; replacing the pointer without
	// invalidating keeps the list-preview description until a later reload.
	m.detailView.invalidateConversation()
	m.layout()
	var diffCmd tea.Cmd
	if !m.remote {
		diffCmd = m.resolveBase(msg.pr.BaseRefName, &msg.pr, msg.pr.URL)
	}
	return m, tea.Batch(diffCmd, m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator), m.saveCacheCmd(m.cachePath, m.cache), m.sync())
}

func (m Model) handleGitHubConversationRefreshed(msg githubConversationRefreshed) (Model, tea.Cmd) {
	if msg.generation != m.targetGeneration {
		return m, nil
	}
	if !msg.background && m.remoteSectionsPending == 0 {
		m.refreshing = false
	}
	if errors.Is(msg.err, gh.ErrPRNotFound) {
		// The metadata result owns the cache; this side only must not report
		// a branch without a PR as offline.
		if m.cache.PR == nil {
			m.githubStatus = noPRStatus
		}
		return m, m.sync()
	}
	if msg.err != nil {
		if !msg.background {
			m.githubStatus = offlineStatus(msg.err, "showing cached conversation", m.cache.FetchedAt)
		}
		return m, m.sync()
	}
	if m.cache.PR == nil || m.cache.PR.Number != msg.number {
		return m, nil
	}
	selectedKey := m.selectedConversationKey()
	stale := []string{}
	if msg.commentsErr == nil {
		m.cache.Comments = msg.comments
	} else {
		stale = append(stale, "comments")
	}
	if msg.activitiesErr == nil {
		m.cache.Activities = msg.activities
	} else {
		stale = append(stale, "activity")
	}
	if msg.reviewsErr == nil {
		m.cache.Reviews = msg.reviews
	}
	if msg.reviewCommentsErr == nil {
		m.cache.ReviewComments = msg.reviewComments
	}
	if msg.reviewsErr != nil || msg.reviewCommentsErr != nil {
		stale = append(stale, "reviews")
	}
	m.cache.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	if !msg.background {
		m.githubStatus = "GitHub: conversation updated"
		if len(stale) > 0 {
			m.githubStatus += " · " + strings.Join(stale, "/") + " stale"
		}
	}
	m.refreshReviewDraft()
	m.refreshOutbox()
	m.reloadLocalConversation()
	m.detailView.invalidateConversation()
	m.layout()
	m.restoreConversationSelection(selectedKey)
	return m, tea.Batch(m.saveCacheCmd(m.cachePath, m.cache), m.sync(), m.nextCIPoll(), m.dispatchRichContent(), m.startOutboxFlush())
}

// ciPollTargetsCurrentPR reports whether a CI poll message still belongs to
// the PR shown on the detail screen.
func (m Model) ciPollTargetsCurrentPR(generation uint64) bool {
	return generation == m.targetGeneration && m.screen == detailScreen && m.cache.PR != nil
}
