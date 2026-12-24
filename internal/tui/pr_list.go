package tui

import (
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/shonenm/live-pr/v2/internal/config"
	"github.com/shonenm/live-pr/v2/internal/filelock"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	md "github.com/shonenm/live-pr/v2/internal/markdown"
	"github.com/shonenm/live-pr/v2/internal/prfilter"
	"github.com/shonenm/live-pr/v2/internal/theme"
)

// prListModel groups the PR-list screen's state: the paged PR collections,
// tab/filter selection, stack grouping, the row render cache, and preview
// bookkeeping. It is a field group, not an encapsulation boundary: Model's
// methods across the package read and write it directly, detail-screen
// handlers included (a metadata refresh re-filters the list). Shared state
// (views config, navigator, viewports, spinners) stays on Model.
type prListModel struct {
	// previewShown puts the preview in place of the list in a narrow window.
	previewShown              bool
	all                       []gh.PR
	filtered                  []gh.PR
	open                      []gh.PR
	previewLoading            map[int]bool
	previewLoaded             map[int]bool
	previewDue                int
	previewedPR               int
	view                      prView
	state                     prListState
	pages                     map[string]prPageState
	activePage                string
	viewCounts                []int
	viewCountKnown            []bool
	viewCountsValid           bool
	filterQuery               string
	filterBeforeEdit          string
	filterSelectionBeforeEdit int
	filterEditing             bool
	stacks                    []prfilter.Stack
	pageIndex                 map[int]prPageRef
	rowCache                  map[prRowCacheKey][]string
	folds                     stackFolds
	foldsBeforeSearch         *stackFolds  // set while a search is applied
	searchMatches             map[int]bool // PRs the search itself found; nil without a search
	seekMatch                 bool         // keep selecting the first match until the stacks load or the user acts
	cursor                    int
	refreshing                bool
	generation                uint64
}

// prPageRef locates one PR inside prListModel.pages by page key and position.
type prPageRef struct {
	key   string
	idx   int
	stack bool
}

// pagePR returns a pointer to the pages entry holding number, keeping a lazy
// number→position index so per-PR updates avoid rescanning every page. The
// cached ref is verified before use and the index rebuilt on any miss, so the
// many sites that replace or reset pages never have to invalidate it. The
// pointer aliases the page's backing array: writes through it are visible
// without reassigning pages[key].
func (l *prListModel) pagePR(number int) *gh.PR {
	if ref, ok := l.pageIndex[number]; ok {
		if page, exists := l.pages[ref.key]; exists {
			if ref.stack {
				if ref.idx < len(page.stackPRs) && page.stackPRs[ref.idx].Number == number {
					return &page.stackPRs[ref.idx]
				}
			} else if ref.idx < len(page.prs) && page.prs[ref.idx].Number == number {
				return &page.prs[ref.idx]
			}
		}
	}
	l.pageIndex = map[int]prPageRef{}
	for key, page := range l.pages {
		for i := range page.stackPRs {
			l.pageIndex[page.stackPRs[i].Number] = prPageRef{key: key, idx: i, stack: true}
		}
		for i := range page.prs {
			l.pageIndex[page.prs[i].Number] = prPageRef{key: key, idx: i}
		}
	}
	if ref, ok := l.pageIndex[number]; ok {
		if ref.stack {
			return &l.pages[ref.key].stackPRs[ref.idx]
		}
		return &l.pages[ref.key].prs[ref.idx]
	}
	return nil
}

func (s prListState) String() string {
	if s == closedPRListState {
		return "CLOSED"
	}
	return "OPEN"
}

func (s prListState) Label() string {
	if s == closedPRListState {
		return "Closed"
	}
	return "Open"
}

func filterPRListState(query string) (prListState, bool) {
	for _, token := range strings.Fields(strings.ToLower(query)) {
		key, value, ok := strings.Cut(token, ":")
		if !ok || (key != "is" && key != "state") {
			continue
		}
		switch value {
		case "closed":
			return closedPRListState, true
		case "open":
			return openPRListState, true
		}
	}
	return openPRListState, false
}

func (m Model) desiredPRListState() prListState {
	if state, ok := filterPRListState(m.prList.filterQuery); ok {
		return state
	}
	return m.standardPRListState(m.prList.view)
}

// viewDef returns the definition behind a tab index. Out-of-range indexes
// can survive a config edit that shortened the list, so they fall back to a
// harmless empty view rather than panicking.
func (m Model) viewDef(view prView) config.View {
	if view < 0 || int(view) >= len(m.views) {
		return config.View{}
	}
	return m.views[view]
}

func (m Model) standardPRListState(view prView) prListState {
	if m.viewDef(view).Closed() {
		return closedPRListState
	}
	return openPRListState
}

// restoredPRRange is how many cached rows per view a new session starts from.
const restoredPRRange = 2 * gh.PRPageSize

func (m *Model) seedPRPages() {
	if m.prList.pages == nil {
		m.prList.pages = map[string]prPageState{}
	}
	byNumber := make(map[int]gh.PR, len(m.navigator.PRs))
	for _, pr := range m.navigator.PRs {
		byNumber[pr.Number] = pr
	}
	for view := prView(0); int(view) < len(m.views); view++ {
		state := m.standardPRListState(view)
		key := prPageKey(view, state, "")
		if _, exists := m.prList.pages[key]; exists {
			continue
		}
		if cached, ok := m.navigator.Views[m.viewName(view)]; ok {
			// A range the user paged through is not carried into the next
			// session: every refresh refetches the restored range page by
			// page, so an unbounded one made startup cost a gh call per page.
			numbers := cached.Numbers[:min(len(cached.Numbers), restoredPRRange)]
			prs := make([]gh.PR, 0, len(numbers))
			for _, number := range numbers {
				if pr, exists := byNumber[number]; exists {
					prs = append(prs, pr)
				}
			}
			stackPRs := filterOutPRNumbers(m.navigator.ViewStackPRs(m.viewName(view)), prs)
			m.prList.pages[key] = prPageState{
				prs:          prs,
				stackPRs:     stackPRs,
				stackParents: cloneIntMap(cached.StackParents),
				total:        cached.TotalCount,
				loaded:       true,
			}
			continue
		}
		var prs []gh.PR
		for _, pr := range m.navigator.PRs {
			if matchesListState(pr, state) && m.matchesView(pr, view) {
				prs = append(prs, pr)
			}
		}
		if len(prs) > 0 {
			m.prList.pages[key] = prPageState{prs: prs, total: len(prs), loaded: true}
			m.navigator.SetView(m.viewName(view), prs, len(prs), m.navigator.FetchedAt)
		}
	}
}

func prPageKey(view prView, state prListState, filter string) string {
	return fmt.Sprintf("%d:%d:%s", view, state, strings.Join(strings.Fields(strings.ToLower(filter)), " "))
}

// prViewSearch builds the GitHub search for a tab: the requested state, the
// view's own query (minus its state tokens, which state already carries), and
// the server-side part of the user's filter.
func (m Model) prViewSearch(view prView, state prListState, filter string) string {
	terms := []string{"is:" + strings.ToLower(state.String())}
	if query, _ := prfilter.Split(m.viewDef(view).Query); query != "" {
		terms = append(terms, query)
	}
	server, _ := prfilter.Split(filter)
	if server != "" {
		terms = append(terms, server)
	}
	return strings.Join(terms, " ")
}

func (m *Model) requestPRPage(reset bool) tea.Cmd {
	if m.prList.pages == nil {
		m.prList.pages = map[string]prPageState{}
	}
	key := m.prList.activePage
	page := m.prList.pages[key]
	if page.loading || (!reset && (!page.loaded || !page.hasNext)) {
		return nil
	}
	cursor, appendPage := page.endCursor, true
	if reset {
		cursor, appendPage = "", false
	}
	page.loading = true
	m.prList.pages[key] = page
	m.prList.refreshing = true
	m.githubStatus = "GitHub: fetching " + m.viewName(m.prList.view) + " pull requests…"
	return tea.Batch(fetchPRList(m.client, m.prList.generation, key, m.prViewSearch(m.prList.view, m.prList.state, m.prList.filterQuery), cursor, appendPage, len(page.prs)), m.startSpinner())
}

// watchNavigator reports the shared navigator cache when its file changed
// since seen. Every live-pr process of the repository writes that file, so
// this is how a fetch by another process reaches this one's screen.
func watchNavigator(path string, seen time.Time) tea.Cmd {
	if path == "" {
		return nil
	}
	return func() tea.Msg {
		info, err := os.Stat(path)
		if err != nil || info.ModTime().Equal(seen) {
			return nil
		}
		cache, err := gh.LoadNavigatorCache(path)
		if err != nil {
			return nil
		}
		return navigatorChanged{modTime: info.ModTime(), cache: cache}
	}
}

// handleNavigatorChanged takes over every view the file holds a newer fetch
// of. A fetch that loaded fewer rows than this process holds is left alone
// rather than shrinking the list.
func (m Model) handleNavigatorChanged(msg navigatorChanged) (Model, tea.Cmd) {
	m.navigatorModTime = msg.modTime
	var cmds []tea.Cmd
	for view := prView(0); int(view) < len(m.views); view++ {
		name := m.viewName(view)
		prs, cached, ok := msg.cache.View(name)
		key := prPageKey(view, m.standardPRListState(view), "")
		prev := m.navigator.Views[name]
		stackUpdated := cached.FetchedAt == prev.FetchedAt && cached.FetchedAt != "" && (!slices.Equal(cached.StackNumbers, prev.StackNumbers) || !maps.Equal(cached.StackParents, prev.StackParents))
		if !ok || (cached.FetchedAt <= prev.FetchedAt && !stackUpdated) || len(prs) < len(m.prList.pages[key].prs) {
			continue
		}
		taken := gh.PRPage{Repository: msg.cache.Repository, ViewerLogin: msg.cache.ViewerLogin, PRs: prs, TotalCount: cached.TotalCount, PageInfo: gh.PageInfo{HasNextPage: cached.HasNextPage, EndCursor: cached.EndCursor}}
		var cmd tea.Cmd
		m, cmd = m.takeView(view, taken, msg.cache.ViewStackPRs(name), cached.StackParents, cached.FetchedAt)
		cmds = append(cmds, cmd)
	}
	return m, tea.Batch(cmds...)
}

// takeView puts a fetch of a view's unfiltered page into the navigator and
// the list without touching the file. The view on screen goes through the
// same path as a response to its own request; any other tab only has its
// page replaced.
func (m Model) takeView(view prView, page gh.PRPage, stackPRs []gh.PR, stackParents map[int]int, fetchedAt string) (Model, tea.Cmd) {
	key := prPageKey(view, m.standardPRListState(view), "")
	if key == m.prList.activePage {
		return m.handlePRListRefreshed(prListRefreshed{generation: m.prList.generation, key: key, page: page, stackPRs: stackPRs, stackParents: stackParents, fetchedAt: fetchedAt})
	}
	if m.prList.pages == nil {
		m.prList.pages = map[string]prPageState{}
	}
	name := m.viewName(view)
	stackPRs = filterOutPRNumbers(stackPRs, page.PRs)
	m.navigator.PRs = appendUniquePRs(m.navigator.PRs, page.PRs)
	m.navigator.PRs = appendUniquePRs(m.navigator.PRs, stackPRs)
	m.navigator.SetView(name, page.PRs, page.TotalCount, fetchedAt)
	m.navigator.SetViewStacks(name, stackPRs, stackParents)
	cached := m.navigator.Views[name]
	cached.EndCursor, cached.HasNextPage = page.PageInfo.EndCursor, page.PageInfo.HasNextPage
	m.navigator.Views[name] = cached
	m.navigator.PrunePRs()
	m.prList.pages[key] = prPageState{prs: page.PRs, stackPRs: stackPRs, stackParents: cloneIntMap(stackParents), total: page.TotalCount, endCursor: cached.EndCursor, hasNext: cached.HasNextPage, loaded: true, fresh: true}
	return m, m.sync()
}

// pollLock is this process's claim on being the one live-pr process that
// polls GitHub for the repository. The claim lasts until the process ends,
// and whichever process asks next takes it over.
type pollLock struct{ release func() error }

func (p *pollLock) hold(navigatorPath string) bool {
	if p == nil || navigatorPath == "" || p.release != nil {
		return true
	}
	dir := filepath.Dir(navigatorPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return true
	}
	// A lock that cannot be used at all leaves every process polling for
	// itself, which is what they did before there was one.
	release, held, err := filelock.TryAcquire(filepath.Join(dir, "poll"))
	if err != nil {
		return true
	}
	if held {
		p.release = release
	}
	return held
}

func (p *pollLock) close() {
	if p != nil && p.release != nil {
		_ = p.release()
		p.release = nil
	}
}

// watchMarker is the file a process keeps touching while it shows a view, so
// the poll-lock holder fetches only the views some process has on screen.
func watchMarker(navigatorPath, name string) string {
	return filepath.Join(filepath.Dir(navigatorPath), "watching", hex.EncodeToString([]byte(name)))
}

// markWatching touches the view's marker. A process that stops showing the
// view, or dies, simply stops touching it.
// ponytail: touched on the minute tick, so a tab opened just now is polled
// by the holder from its second minute; opening it fetches it once anyway.
func markWatching(navigatorPath, name string) tea.Cmd {
	return func() tea.Msg {
		path := watchMarker(navigatorPath, name)
		if os.MkdirAll(filepath.Dir(path), 0o700) == nil && os.WriteFile(path, nil, 0o600) == nil {
			now := time.Now()
			_ = os.Chtimes(path, now, now)
		}
		return nil
	}
}

func watched(navigatorPath, name string) bool {
	info, err := os.Stat(watchMarker(navigatorPath, name))
	return err == nil && time.Since(info.ModTime()) < 2*prListPollInterval
}

// pollPRLists is the minute tick. The process holding the poll lock fetches
// the views that other processes show, on any screen, because they show what
// it writes (see watchNavigator); with no list on screen anywhere it fetches
// nothing. The others ask GitHub only for what is theirs alone: the state of
// their own branch's PR, a filtered list, and a view whose shared fetch is
// overdue. Nobody asks while the rate limit is used up.
func (m *Model) pollPRLists() tea.Cmd {
	onList := m.screen == prListScreen && !m.prList.refreshing
	shared := strings.TrimSpace(m.prList.filterQuery) == "" && m.prList.state == m.standardPRListState(m.prList.view)
	paused := time.Now().Before(m.pollPausedUntil)
	if !m.poller.hold(m.navigatorPath) {
		var mark tea.Cmd
		if m.screen == prListScreen && shared {
			mark = markWatching(m.navigatorPath, m.viewName(m.prList.view))
		}
		if !onList || paused {
			return mark
		}
		fetched, err := time.Parse(time.RFC3339, m.navigator.Views[m.viewName(m.prList.view)].FetchedAt)
		if shared && err == nil && time.Since(fetched) < 2*prListPollInterval {
			return tea.Batch(mark, fetchCurrentBranchPRState(m.client, m.currentBranch))
		}
		return tea.Batch(mark, m.refreshPRList())
	}
	if paused {
		return nil
	}
	var cmds []tea.Cmd
	if onList {
		cmds = append(cmds, m.refreshPRList())
	}
	for view := prView(0); int(view) < len(m.views); view++ {
		if (m.screen == prListScreen && shared && view == m.prList.view) || !watched(m.navigatorPath, m.viewName(view)) {
			continue
		}
		state := m.standardPRListState(view)
		cmds = append(cmds, pollView(m.stackResolver(), view, state, m.viewName(view), m.prViewSearch(view, state, ""), len(m.prList.pages[prPageKey(view, state, "")].prs)))
	}
	return tea.Batch(cmds...)
}

// pollView fetches a view for the shared cache, apart from any request the
// list screen has in flight.
func pollView(resolver stackResolver, view prView, state prListState, name, query string, minCount int) tea.Cmd {
	fetch := fetchPRList(resolver.client, 0, "", query, "", false, minCount)
	return func() tea.Msg {
		fetched := fetch().(prListRefreshed)
		var stackPRs []gh.PR
		var stackParents map[int]int
		if fetched.err == nil && state != closedPRListState {
			stackPRs, stackParents = resolver.ancestors(fetched.page.PRs, fetched.page.PageInfo.HasNextPage)
		}
		return viewPolled{view: view, name: name, page: fetched.page, stackPRs: stackPRs, stackParents: stackParents, err: fetched.err, pausedUntil: fetched.pausedUntil}
	}
}

func (m Model) handleViewPolled(msg viewPolled) (Model, tea.Cmd) {
	if !msg.pausedUntil.IsZero() {
		m.pollPausedUntil = msg.pausedUntil
	}
	// The views may have been edited while the fetch was in flight.
	if msg.err != nil || int(msg.view) >= len(m.views) || m.viewName(msg.view) != msg.name {
		return m, nil
	}
	m, cmd := m.takeView(msg.view, msg.page, msg.stackPRs, msg.stackParents, time.Now().UTC().Format(time.RFC3339))
	return m, tea.Batch(cmd, m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator))
}

// refreshPRList refetches the active page, as many rows as are loaded.
func (m *Model) refreshPRList() tea.Cmd {
	m.prList.generation++
	if m.prList.pages == nil {
		m.prList.pages = map[string]prPageState{}
	}
	page := m.prList.pages[m.prList.activePage]
	page.fresh, page.loading = false, false
	m.prList.pages[m.prList.activePage] = page
	// Re-check the branch's own PR too: once it leaves the open view,
	// nothing else would ever tell the list that it closed.
	return tea.Batch(m.requestPRPage(true), fetchCurrentBranchPRState(m.client, m.currentBranch))
}

func (m *Model) applyPRViewState(selectedNumber int) tea.Cmd {
	m.seedPRPages()
	desired := m.desiredPRListState()
	key := prPageKey(m.prList.view, desired, m.prList.filterQuery)
	if key != m.prList.activePage {
		m.prList.generation++
		m.prList.activePage = key
		m.prList.previewLoading = map[int]bool{}
		m.prList.previewLoaded = map[int]bool{}
		// A fetch still in flight for this page predates the new generation,
		// so its response will be dropped: stop waiting for it and let the
		// page be requested again below.
		if page := m.prList.pages[key]; page.loading {
			page.loading = false
			m.prList.pages[key] = page
		}
	}
	m.prList.state = desired
	m.applyPRFilters(selectedNumber)
	if page := m.prList.pages[key]; page.loading {
		m.prList.refreshing = true
		m.githubStatus = "GitHub: fetching " + m.viewName(m.prList.view) + " pull requests…"
		return m.sync()
	} else if page.fresh {
		m.prList.refreshing = false
		m.githubStatus = "GitHub: cached " + m.viewName(m.prList.view) + " page"
		return m.sync()
	}
	return tea.Batch(m.sync(), m.requestPRPage(true))
}

// viewName is the tab label, and the key its page cache is stored under.
func (m Model) viewName(view prView) string {
	if name := m.viewDef(view).Name; name != "" {
		return name
	}
	return "All"
}

func matchesListState(pr gh.PR, state prListState) bool {
	if pr.Number == 0 || pr.State == "" {
		// Local and older sparse cache entries belong to the open navigator.
		return state == openPRListState
	}
	if state == closedPRListState {
		return strings.EqualFold(pr.State, "CLOSED") || strings.EqualFold(pr.State, "MERGED")
	}
	return strings.EqualFold(pr.State, state.String())
}

func upsertPR(prs []gh.PR, updated gh.PR) []gh.PR {
	result := append([]gh.PR(nil), prs...)
	for i := range result {
		if result[i].Number == updated.Number {
			result[i] = updated
			return result
		}
	}
	return append([]gh.PR{updated}, result...)
}

// matchesView evaluates a tab's own query locally, for counts and for the
// cached rows shown before a page arrives. State tokens are dropped: the
// caller pairs this with matchesListState.
func (m Model) matchesView(pr gh.PR, view prView) bool {
	if pr.Number == 0 {
		// The synthetic local PR belongs to every open tab.
		return !m.viewDef(view).Closed()
	}
	// Evaluate the whole query, not just the server half: local-only terms
	// (ci:, merge:, and groups containing them) must also be decided here.
	query := strings.TrimSpace(m.viewDef(view).Query)
	if query == "" {
		return true
	}
	return prfilter.Matches(pr, query, m.viewerLogin)
}

// maxPRRowCacheEntries bounds the render cache; rows key on their full render
// inputs, so stale entries are merely unused, never wrong.
const maxPRRowCacheEntries = 512

func (m *Model) applyPRFilters(selectedNumber int) {
	if m.prList.rowCache == nil {
		m.prList.rowCache = map[prRowCacheKey][]string{}
	} else if len(m.prList.rowCache) > maxPRRowCacheEntries {
		// ponytail: full reset over LRU — refilling a screenful is cheap.
		clear(m.prList.rowCache)
	}
	page, paged := m.prList.pages[m.prList.activePage]
	var source []gh.PR
	var sourceNumbers map[int]bool
	if page.loaded {
		source = append([]gh.PR(nil), page.prs...)
		sourceNumbers = make(map[int]bool, len(page.prs))
		for _, pr := range page.prs {
			sourceNumbers[pr.Number] = true
		}
		if m.prList.state != closedPRListState && len(page.stackPRs) > 0 {
			// Supplemented stack ancestors are evaluated against the view and
			// filter locally, so they are intentionally omitted from sourceNumbers.
			source = appendUniquePRs(source, page.stackPRs)
		}
	} else {
		// Legacy/cache fallback before the first page arrives.
		source = append([]gh.PR(nil), m.navigator.PRs...)
		sourceNumbers = make(map[int]bool, len(source))
		for _, pr := range source {
			sourceNumbers[pr.Number] = true
		}
	}
	slices.SortFunc(source, func(a, b gh.PR) int { return b.Number - a.Number })
	m.prList.all = m.withLocalPR(source)
	m.recomputeViewCounts(page, paged)
	m.prList.filtered = make([]gh.PR, 0, len(m.prList.all))
	_, localFilter := prfilter.Split(m.prList.filterQuery)
	// Trust server rows for GitHub qualifiers; local-only terms and groups
	// containing them are still ours to apply.
	_, viewLocal := prfilter.Split(m.viewDef(m.prList.view).Query)
	for _, pr := range m.prList.all {
		if page.loaded && pr.Number > 0 && sourceNumbers[pr.Number] {
			if viewLocal != "" && !prfilter.Matches(pr, viewLocal, m.viewerLogin) {
				continue
			}
			if localFilter == "" || prfilter.Matches(pr, localFilter, m.viewerLogin) {
				m.prList.filtered = append(m.prList.filtered, pr)
			}
			continue
		}
		if matchesListState(pr, m.prList.state) && m.matchesView(pr, m.prList.view) && prfilter.Matches(pr, m.prList.filterQuery, m.viewerLogin) {
			m.prList.filtered = append(m.prList.filtered, pr)
		}
	}
	m.prList.searchMatches = nil
	if m.searchingStacks() {
		m.prList.searchMatches = make(map[int]bool, len(m.prList.filtered))
		for _, pr := range m.prList.filtered {
			m.prList.searchMatches[pr.Number] = true
		}
		// A match in the middle of a stack brings in the whole stack, so the
		// filter picks stacks here rather than single rows.
		m.prList.filtered = m.prList.filtered[:0]
		for _, pr := range m.prList.all {
			if m.prList.searchMatches[pr.Number] || matchesListState(pr, m.prList.state) {
				m.prList.filtered = append(m.prList.filtered, pr)
			}
		}
	}
	slices.SortFunc(m.prList.filtered, func(a, b gh.PR) int { return b.Number - a.Number })
	if m.prList.state == closedPRListState {
		m.prList.stacks = prfilter.SingleStacks(m.prList.filtered)
	} else {
		m.prList.stacks = prfilter.BuildStacksWithOptions(m.prList.filtered, prfilter.StackOptions{
			DefaultBranch:  m.defaultBranch,
			ParentByNumber: page.stackParents,
		})
	}
	if m.prList.searchMatches != nil {
		m.prList.stacks = slices.DeleteFunc(m.prList.stacks, func(stack prfilter.Stack) bool {
			return !slices.ContainsFunc(stack.Entries, func(entry prfilter.StackEntry) bool {
				return m.prList.searchMatches[entry.PR.Number]
			})
		})
		m.prList.filtered = m.prList.filtered[:0]
		for _, stack := range m.prList.stacks {
			for _, entry := range stack.Entries {
				m.prList.filtered = append(m.prList.filtered, entry.PR)
			}
		}
	}
	m.prList.open = make([]gh.PR, 0, len(m.prList.filtered))
	for _, stack := range m.prList.stacks {
		entries := stack.Entries
		if len(entries) > 1 && m.prList.folds.collapsed(stack.ID) {
			entries = entries[:1]
		}
		for _, entry := range entries {
			m.prList.open = append(m.prList.open, entry.PR)
		}
	}
	m.prList.restorePRSelection(selectedNumber)
}

// recomputeViewCounts refreshes the per-view PR counts shown in the tab bar,
// preferring a loaded page's total, then the navigator, then the local set.
func (m *Model) recomputeViewCounts(page prPageState, paged bool) {
	m.prList.viewCounts = make([]int, len(m.views))
	m.prList.viewCountKnown = make([]bool, len(m.views))
	for view := prView(0); int(view) < len(m.views); view++ {
		state := m.standardPRListState(view)
		_, localOnly := prfilter.Split(m.viewDef(view).Query)
		cached, ok := m.prList.pages[prPageKey(view, state, "")]
		switch {
		case ok && cached.loaded && localOnly == "":
			m.prList.viewCounts[view], m.prList.viewCountKnown[view] = cached.total, true
		case ok && cached.loaded:
			// The server could not evaluate part of this view, so its total
			// counts rows the tab filters out. Count what was loaded.
			for _, pr := range cached.prs {
				if matchesListState(pr, state) && m.matchesView(pr, view) {
					m.prList.viewCounts[view]++
				}
			}
			m.prList.viewCountKnown[view] = true
		case page.loaded:
			for _, pr := range m.navigator.PRs {
				if matchesListState(pr, state) && m.matchesView(pr, view) {
					m.prList.viewCounts[view]++
				}
			}
		}
	}
	if !paged || !page.loaded {
		for view := prView(0); int(view) < len(m.views); view++ {
			// A cached page already produced this view's exact total; adding
			// the prList.all fallback on top would double-count it.
			if m.prList.viewCountKnown[view] {
				continue
			}
			state := m.standardPRListState(view)
			for _, pr := range m.prList.all {
				if matchesListState(pr, state) && m.matchesView(pr, view) {
					m.prList.viewCounts[view]++
				}
			}
			m.prList.viewCountKnown[view] = true
		}
	}
	if m.localAvailable && page.loaded {
		local := gh.PR{State: "LOCAL", Author: gh.PRUser{Login: m.viewerLogin}}
		for view := prView(0); int(view) < len(m.views); view++ {
			if m.matchesView(local, view) {
				m.prList.viewCounts[view]++
			}
		}
	}
	m.prList.viewCountsValid = true
}

func (l prListModel) stackForPR(number int) (prfilter.Stack, bool) {
	for _, stack := range l.stacks {
		if len(stack.Entries) < 2 {
			continue
		}
		for _, entry := range stack.Entries {
			if entry.PR.Number == number {
				return stack, true
			}
		}
	}
	return prfilter.Stack{}, false
}

func (m Model) withLocalPR(prs []gh.PR) []gh.PR {
	items := append([]gh.PR(nil), prs...)
	cache := m.cache
	if m.remote {
		cache = m.checkoutCache
	}
	if cache.PR != nil && m.isCurrentTargetPR(*cache.PR) {
		for _, pr := range items {
			if pr.Number == cache.PR.Number {
				return items
			}
		}
		return append([]gh.PR{*cache.PR}, items...)
	}
	if !m.localAvailable {
		return items
	}
	for _, pr := range items {
		if m.isCurrentTargetPR(pr) {
			return items
		}
	}
	title := m.localTitle
	if title == "" {
		title = m.currentBranch
	}
	local := gh.PR{Title: title, State: "LOCAL", BaseRefName: m.defaultBranch, HeadRefName: m.currentBranch, ChangedFiles: m.localStats.Files, Additions: m.localStats.Additions, Deletions: m.localStats.Deletions, CommitCount: m.localCommitCount}
	return append([]gh.PR{local}, items...)
}

func (l prListModel) selectedPR() *gh.PR {
	if l.cursor < 0 || l.cursor >= len(l.open) {
		return nil
	}
	return &l.open[l.cursor]
}

func (l prListModel) selectedPRNumber() int {
	if pr := l.selectedPR(); pr != nil {
		return pr.Number
	}
	return 0
}

func (l *prListModel) restorePRSelection(number int) {
	if l.seekMatch {
		number, l.cursor = 0, 0
	}
	if number != 0 {
		for i := range l.open {
			if l.open[i].Number == number {
				l.cursor = i
				return
			}
		}
	}
	if len(l.open) == 0 {
		l.cursor = 0
	} else if l.cursor >= len(l.open) {
		l.cursor = len(l.open) - 1
	}
	// With nothing to restore, a search starts on a PR it found, not on the
	// root of the stack around it.
	if l.searchMatches != nil && l.cursor < len(l.open) && !l.searchMatches[l.open[l.cursor].Number] {
		l.cursor = max(0, slices.IndexFunc(l.open, func(pr gh.PR) bool { return l.searchMatches[pr.Number] }))
	}
}

const (
	// previewDebounce is how long the selection must rest on a row before its
	// preview is fetched; rows the cursor only passes over cost nothing.
	previewDebounce = 120 * time.Millisecond
	// maxPreviewFetches bounds the gh processes preview loading keeps running.
	maxPreviewFetches = 3
)

// previewWanted reports the selected PR's number when its preview still has
// to be fetched and a fetch slot is free.
func (m Model) previewWanted() (int, bool) {
	pr := m.prList.selectedPR()
	if pr == nil || pr.Number <= 0 || pr.PreviewLoaded {
		return 0, false
	}
	if m.prList.previewLoading[pr.Number] || m.prList.previewLoaded[pr.Number] || len(m.prList.previewLoading) >= maxPreviewFetches {
		return 0, false
	}
	return pr.Number, true
}

// ensureSelectedPRPreview arms the debounce timer for the selected row. Every
// sync lands here, so a row whose timer is already running is left alone.
func (m *Model) ensureSelectedPRPreview() tea.Cmd {
	number, ok := m.previewWanted()
	if !ok || m.prList.previewDue == number {
		return nil
	}
	m.prList.previewDue = number
	return tea.Tick(previewDebounce, func(time.Time) tea.Msg { return prPreviewDue{number: number} })
}

// handlePRPreviewDue fetches the preview if the selection is still resting on
// the row the timer was armed for.
func (m Model) handlePRPreviewDue(msg prPreviewDue) (Model, tea.Cmd) {
	if m.prList.previewDue == msg.number {
		m.prList.previewDue = 0
	}
	number, ok := m.previewWanted()
	if !ok || number != msg.number || m.screen != prListScreen {
		return m, nil
	}
	if m.prList.previewLoading == nil {
		m.prList.previewLoading = map[int]bool{}
	}
	m.prList.previewLoading[number] = true
	m.status = fmt.Sprintf("loading PR #%d preview…", number)
	return m, tea.Batch(fetchPRPreview(m.client, number, m.prList.generation), m.startSpinner())
}

// filterPrompt is the styled filter-input prefix; the cursor math measures
// the same rendered string the header draws.
func filterPrompt() string { return stAccent.Render(" ") }

// prListTabRows lays the heading and view tabs out into header rows, wrapping
// tabs that no longer fit. The filter line renders directly below these rows,
// so filterCursor shares the same layout.
func (m Model) prListTabRows() []string {
	rows, _ := m.prListTabLayout()
	return rows
}

// tabZone is the clickable span of one view tab inside the header rows. x0
// and x1 are cells relative to the header text block, which withLogo offsets
// by the wordmark when it is shown.
type tabZone struct {
	view   prView
	row    int
	x0, x1 int
}

// prListTabLayout builds the header tab rows and, from the same placement,
// the clickable zone of every tab, so mouse hit-testing shares the layout.
func (m Model) prListTabLayout() ([]string, []tabZone) {
	tabs := make([]string, 0, len(m.views))
	activeBg := lipgloss.Color(cSelectedBg)
	for view := prView(0); int(view) < len(m.views); view++ {
		name, count := m.viewName(view), "?"
		if !m.prList.viewCountsValid || (int(view) < len(m.prList.viewCountKnown) && m.prList.viewCountKnown[view]) {
			count = strconv.Itoa(m.viewCount(view))
		}
		border, content := stMuted, stMuted
		if view == m.prList.view {
			border = stAccent
			content = lipgloss.NewStyle().Background(activeBg).Foreground(lipgloss.Color(cAccent)).Bold(true)
		}
		tabs = append(tabs, border.Render("[")+content.Render(fmt.Sprintf(" %s %s ", name, count))+border.Render("]"))
	}
	available := m.headerTextWidth()
	heading := "Pull requests"
	if m.repository != "" {
		heading = m.repository + " · " + heading
	}
	tabRows := []string{stBold.Render(heading)}
	if available > 0 && available < 60 {
		tabRows[0] = stBold.Render(m.repository)
	}
	zones := make([]tabZone, 0, len(tabs))
	for i, tab := range tabs {
		separator := " "
		if tabRows[len(tabRows)-1] == "" {
			separator = ""
		}
		candidate := tabRows[len(tabRows)-1] + separator + tab
		if available > 0 && lipgloss.Width(candidate) > available && tabRows[len(tabRows)-1] != "" {
			tabRows = append(tabRows, tab)
			zones = append(zones, tabZone{view: prView(i), row: len(tabRows) - 1, x0: 0, x1: lipgloss.Width(tab)})
		} else {
			x1 := lipgloss.Width(candidate)
			tabRows[len(tabRows)-1] = candidate
			zones = append(zones, tabZone{view: prView(i), row: len(tabRows) - 1, x0: x1 - lipgloss.Width(tab), x1: x1})
		}
	}
	return tabRows, zones
}

// filterCursor puts the real terminal cursor at the end of the filter query
// while it is being edited, so IME preedit text composes in place. The header
// draws the filter line right below the tab rows, offset by the wordmark when
// it is shown.
func (m Model) filterCursor() *tea.Cursor {
	if !m.ready || m.screen != prListScreen || !m.prList.filterEditing {
		return nil
	}
	x := lipgloss.Width(filterPrompt()) + lipgloss.Width(stFg.Render(m.prList.filterQuery))
	if m.headerTextWidth() != m.w {
		x += logoWidth
	}
	if m.w > 0 && x >= m.w {
		x = m.w - 1
	}
	return tea.NewCursor(x, len(m.prListTabRows()))
}

func (m Model) renderPRListHeader() string {
	tabRows := m.prListTabRows()
	filter := stMuted.Render("/ filter (is:closed) · [/] views · space stacks")
	if m.prList.filterEditing {
		// No inline cursor glyph: the real terminal cursor sits at the end
		// of the query (filterCursor), which is what lets IME composition
		// happen in place.
		filter = filterPrompt() + stFg.Render(m.prList.filterQuery) + stMuted.Render(" · Enter search · Esc cancel")
	} else if m.prList.filterQuery != "" {
		filter = filterPrompt() + stFg.Render(m.prList.filterQuery) + stMuted.Render(" · Esc clear")
	}
	metrics := []string{}
	if page, ok := m.prList.pages[m.prList.activePage]; ok && page.loaded {
		metrics = append(metrics, fmt.Sprintf("%d/%d loaded", len(page.prs), page.total))
	}
	metrics = append(metrics, fmt.Sprintf("%d listed", len(m.prList.filtered)), "⎇ "+m.currentBranch)
	line2 := filter + stMuted.Render("   · "+strings.Join(metrics, " · "))
	return m.withLogo(lipgloss.JoinVertical(lipgloss.Left, append(tabRows, line2)...))
}

func (m Model) viewCount(view prView) int {
	if m.prList.viewCountsValid && view >= 0 && int(view) < len(m.prList.viewCounts) {
		return m.prList.viewCounts[view]
	}
	state := m.standardPRListState(view)
	count := 0
	for _, pr := range m.prList.all {
		if matchesListState(pr, state) && m.matchesView(pr, view) {
			count++
		}
	}
	return count
}

func (m Model) buildPRPreview() string {
	pr := m.prList.selectedPR()
	if pr == nil {
		return stMuted.Render("Select a pull request to preview it.")
	}
	width := max(20, m.detail.Width()-2)
	identifier := "Local PR"
	if pr.Number > 0 {
		identifier = fmt.Sprintf("#%d", pr.Number)
	}
	var statusParts []string
	if pr.Number == 0 {
		statusParts = append(statusParts, stMuted.Render("● local"))
	} else if pr.State != "" {
		state := strings.ToLower(pr.State)
		glyph, style := stateGlyph(state)
		statusParts = append(statusParts, style.Render(glyph+" "+state))
	}
	if _, mergeText, mergeStyle := mergeState(*pr); mergeText != "" {
		statusParts = append(statusParts, mergeStyle.Render(mergeText))
	}
	statusParts = append(statusParts, prCheckSummary(*pr))
	statusLine := "  " + strings.Join(statusParts, "   ")
	title, base, head := safeText(pr.Title), safeText(pr.BaseRefName), safeText(pr.HeadRefName)
	lines := []string{
		stMuted.Render(identifier) + "  " + stBold.Render(title),
		stMuted.Render("⎇ ") + m.baseBranchStyle(base).Render(base) + stMuted.Render(" ← "+head),
		"",
		stBold.Render("Status"),
		statusLine,
	}
	// Comments belong with the conversation state, not the diff size stats.
	conversation := []string{}
	if pr.ReviewDecision != "" {
		conversation = append(conversation, reviewSummary(pr.ReviewDecision))
	}
	conversation = append(conversation, stFg.Render(fmt.Sprintf("%d comments", pr.CommentCount)))
	lines = append(lines, "  "+strings.Join(conversation, "   "))
	if !pr.PreviewLoaded && pr.Number > 0 {
		lines = append(lines, "  "+stMuted.Render("loading preview details…"))
	}
	lines = append(lines,
		"",
		stBold.Render("Size"),
		stFg.Render(fmt.Sprintf("  %d files   ", pr.ChangedFiles))+stGreenF.Render(fmt.Sprintf("+%d", pr.Additions))+stFg.Render("   ")+stRedF.Render(fmt.Sprintf("-%d", pr.Deletions))+stFg.Render(fmt.Sprintf("   %d commits", pr.CommitCount)),
		"",
		stBold.Render("Metadata"),
		"  "+m.previewPeople(*pr),
	)
	if len(pr.Labels) > 0 {
		pills := make([]string, 0, len(pr.Labels))
		for _, label := range pr.Labels {
			pills = append(pills, labelPill(label))
		}
		lines = append(lines, "  "+strings.Join(pills, " "))
	}
	if pr.UpdatedAt != "" {
		lines = append(lines, "  "+stMuted.Render("updated "+relativeTS(time.Now(), pr.UpdatedAt)))
	}
	lines = append(lines, "")
	if pr.Number == 0 {
		lines = append(lines, "  "+stMuted.Render("(local PR has no GitHub conversation yet)"))
	} else {
		body := pr.Body
		if strings.TrimSpace(body) == "" {
			body = "(no description provided)"
		}
		login := safeText(pr.Author.Login)
		header := m.userIcon(login) + stMuted.Render(" @"+login+" · description · "+relativeTS(time.Now(), pr.CreatedAt))
		lines = append(lines, cardLines(header, previewMarkdown(body, width-8, 10), false, width, cCloudBorder)...)
		if len(pr.Conversation) > 0 {
			comment := pr.Conversation[0]
			login = safeText(comment.Author.Login)
			header = m.userIcon(login) + stMuted.Render(" @"+login+" · comment · "+relativeTS(time.Now(), comment.CreatedAt))
			lines = append(lines, "")
			lines = append(lines, cardLines(header, previewMarkdown(comment.Body, width-8, 5), false, width, cCloudBorder)...)
		}
	}
	return strings.Join(lines, "\n")
}

// previewPeople names the author; assignees stay off the preview, which the
// detail header still lists.
func (m Model) previewPeople(pr gh.PR) string {
	if pr.Author.Login == "" {
		return ""
	}
	return stMuted.Render("author ") + m.userLabel(pr.Author)
}

func reviewSummary(decision string) string {
	if strings.TrimSpace(decision) == "" {
		return stMuted.Render("review pending")
	}
	label := "review " + strings.ToLower(strings.ReplaceAll(decision, "_", " "))
	switch strings.ToUpper(decision) {
	case "APPROVED":
		return stGreenF.Render(label)
	case "CHANGES_REQUESTED":
		return stRedF.Render(label)
	case "REVIEW_REQUIRED":
		return stAttention.Render(label)
	default:
		return stMuted.Render(label)
	}
}

// reviewBadge is the compact list-row form of reviewSummary. Unknown or
// missing decisions (older cached rows) render nothing.
func reviewBadge(decision string) (string, lipgloss.Style) {
	switch strings.ToUpper(strings.TrimSpace(decision)) {
	case "APPROVED":
		return "✓ approved", stGreenF
	case "CHANGES_REQUESTED":
		return "± changes", stRedF
	case "REVIEW_REQUIRED":
		return "◌ review", stAttention
	default:
		return "", stMuted
	}
}

// mergeState supplies a compact glyph for rows/headers and a descriptive label
// for the preview and merge confirmation, using the same state classification.
func mergeState(pr gh.PR) (glyph, label string, style lipgloss.Style) {
	if pr.Number == 0 {
		return "", "local", stMuted
	}
	if strings.EqualFold(pr.State, "MERGED") || strings.EqualFold(pr.State, "CLOSED") {
		return "", "", stMuted // merge readiness is meaningless once the PR is done
	}
	state := strings.ToLower(strings.ReplaceAll(pr.MergeStateStatus, "_", " "))
	if pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "DIRTY" {
		return "⚠", "⚠ conflicts", stRedF
	}
	if state == "" {
		state = strings.ToLower(pr.Mergeable)
	}
	if state == "" {
		state = "merge unknown"
	}
	if pr.Mergeable == "MERGEABLE" && (pr.MergeStateStatus == "CLEAN" || pr.MergeStateStatus == "UNSTABLE") {
		return "⇄", "⇄ mergeable", stGreenF
	}
	switch pr.MergeStateStatus {
	case "BLOCKED", "BEHIND", "HAS_HOOKS", "DRAFT":
		return "⊘", state, stAttention
	default:
		return "?", state, stMuted
	}
}

func checkRollupState(checks []gh.PRCheck) string {
	health, _ := prfilter.CheckHealth(checks)
	switch health {
	case "passed":
		return "SUCCESS"
	case "failed":
		return "FAILURE"
	case "pending":
		return "PENDING"
	default:
		return ""
	}
}

func prCheckSummary(pr gh.PR) string {
	text, style := prCheckState(pr)
	return style.Render(text)
}

func prCheckCountSegments(pr gh.PR) []rowSegment {
	pending, failed, passed := prfilter.PRCheckCounts(pr)
	segments := []rowSegment{{text: "CI", style: stMuted}}
	for _, bucket := range []struct {
		count int
		style lipgloss.Style
	}{{pending, stAttention}, {failed, stRedF}, {passed, stGreenF}} {
		if bucket.count == 0 {
			continue
		}
		separator := "/"
		if len(segments) == 1 {
			separator = " "
		}
		segments = append(segments,
			rowSegment{text: separator, style: stMuted},
			rowSegment{text: strconv.Itoa(bucket.count), style: bucket.style})
	}
	return segments
}

func prCheckState(pr gh.PR) (string, lipgloss.Style) {
	if !pr.PreviewLoaded && len(pr.Checks) == 0 {
		switch prfilter.CIHealth(pr) {
		case "passed":
			return "✓ CI passed", stGreenF
		case "failed":
			return "✗ CI failed", stRedF
		case "pending":
			return "◐ CI pending", stAttention
		default:
			return "CI loading", stMuted
		}
	}
	return checkState(pr.Checks)
}

func checkState(checks []gh.PRCheck) (string, lipgloss.Style) {
	health, count := prfilter.CheckHealth(checks)
	switch health {
	case "failed":
		return fmt.Sprintf("✗ CI %d failed", count), stRedF
	case "pending":
		return fmt.Sprintf("◐ CI %d pending", count), stAttention
	case "passed":
		return fmt.Sprintf("✓ CI %d passed", count), stGreenF
	default:
		return "CI no checks", stMuted
	}
}

func previewMarkdown(text string, width, maxLines int) string {
	// Pre-truncate before the glamour render: its cost scales with the whole
	// body, and everything past a few times the visible lines is cut anyway.
	if raw := strings.Split(text, "\n"); len(raw) > maxLines*3 {
		text = strings.Join(raw[:maxLines*3], "\n")
	}
	lines := strings.Split(md.Render(text, width), "\n")
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], stMuted.Render("…"))
	}
	return strings.Join(lines, "\n")
}

// placedPRRow locates one laid-out PR-list row: a stack group header
// (entry == -1, one line) or a PR row (three lines: row, meta, separator)
// with its index into prList.open.
type placedPRRow struct {
	line, stack, entry int // entry == -1 marks a group header
	openIndex          int // index into prList.open; -1 for group headers
	selected           bool
}

// prListRowLayout places group headers and PR rows without rendering them.
// buildPRListRows renders from this placement and prIndexAtListLine maps
// mouse clicks through it, so the click math can never drift from the render.
func (m *Model) prListRowLayout() (placed []placedPRRow, totalLines, selectedLine int) {
	stacks := m.prList.stacks
	placed = make([]placedPRRow, 0, len(m.prList.open)+len(stacks))
	line, openIndex := 0, 0
	for si := range stacks {
		entries := stacks[si].Entries
		if len(entries) > 1 {
			placed = append(placed, placedPRRow{line: line, stack: si, entry: -1, openIndex: -1})
			line++
			if m.prList.folds.collapsed(stacks[si].ID) {
				entries = entries[:1]
			}
		}
		for ei := range entries {
			selected := openIndex == m.prList.cursor
			if selected {
				selectedLine = line
			}
			placed = append(placed, placedPRRow{line: line, stack: si, entry: ei, openIndex: openIndex, selected: selected})
			line += 3
			openIndex++
		}
	}
	return placed, line, selectedLine
}

// prIndexAtListLine maps a PR-list content line to the index of the PR row
// rendered there, or -1 when the line is a stack header, a row's blank
// separator line, or padding past the last row.
func (m *Model) prIndexAtListLine(line int) int {
	placed, _, _ := m.prListRowLayout()
	for _, row := range placed {
		if row.entry < 0 {
			continue
		}
		// Only the two visible lines count; the third is the separator.
		if line >= row.line && line < row.line+2 {
			return row.openIndex
		}
	}
	return -1
}

// prStackPrefixes derives sibling boundaries from the stack's preorder walk.
// A descendant is not a sibling, even when it is the final entry in a stack.
func prStackPrefixes(entries []prfilter.StackEntry) []string {
	hasSibling := make([]bool, len(entries))
	var seenDepth []bool
	for i := len(entries) - 1; i >= 0; i-- {
		depth := entries[i].Depth
		for len(seenDepth) <= depth {
			seenDepth = append(seenDepth, false)
		}
		hasSibling[i] = seenDepth[depth]
		seenDepth = seenDepth[:depth+1]
		seenDepth[depth] = true
	}
	prefixes := make([]string, len(entries))
	ancestors := []string{""}
	for i, entry := range entries {
		if entry.Depth == 0 {
			continue // The root has no incoming edge.
		}
		indent := ancestors[entry.Depth-1]
		marker, continuation := "└ ", "  "
		if hasSibling[i] {
			marker, continuation = "├ ", "│ "
		}
		prefixes[i] = indent + marker
		ancestors = append(ancestors[:entry.Depth], indent+continuation)
	}
	return prefixes
}

func (m *Model) buildPRListRows() (string, int) {
	if len(m.prList.open) == 0 {
		message := stMuted.Render("(no pull requests in this view)")
		if m.prList.refreshing {
			message = stMuted.Render("fetching " + strings.ToLower(m.prList.state.Label()) + " pull requests…")
		}
		return lipgloss.Place(max(1, m.list.Width()), max(1, m.list.Height()), lipgloss.Center, lipgloss.Center, message), 0
	}
	// open is derived from stacks in applyPRFilters, so a non-empty
	// list always has stacks.
	stacks := m.prList.stacks
	placed, line, selectedLine := m.prListRowLayout()
	// Render pass: only the rows within one viewport height of the visible
	// region and of the selected row become text; the rest stay empty lines.
	// The line count — and so the scroll geometry — matches a full render,
	// and syncPRListScreen fixes the offset right after SetContent, where it
	// either stays put, is clamped to the last page by SetContent, or is
	// pulled to the selected line by keepLineVisible: always inside the
	// window rendered here.
	lo, hi := 0, line
	if m.list.Height() > 0 { // an unsized viewport renders everything
		lo = min(m.list.YOffset(), selectedLine) - m.list.Height()
		hi = max(m.list.YOffset()+m.list.Height()-1, selectedLine) + m.list.Height() + 1
	}
	lines := make([]string, line)
	prefixes := make([][]string, len(stacks))
	for _, row := range placed {
		stack := stacks[row.stack]
		if row.entry < 0 {
			if row.line < lo || row.line >= hi {
				continue
			}
			arrow := "▾"
			if m.prList.folds.collapsed(stack.ID) {
				arrow = "▸"
			}
			header := stMuted.Render(arrow+" ") + stBold.Render(stack.Title) + stMuted.Render(fmt.Sprintf(" · %d PRs", len(stack.Entries)))
			lines[row.line] = ansi.Truncate(header, max(10, m.list.Width()), "…")
			continue
		}
		if row.line+3 <= lo || row.line >= hi {
			continue
		}
		entries := stack.Entries
		grouped := len(entries) > 1
		if grouped && m.prList.folds.collapsed(stack.ID) {
			entries = entries[:1]
		}
		entry := entries[row.entry]
		prefix := ""
		if grouped {
			if prefixes[row.stack] == nil {
				prefixes[row.stack] = prStackPrefixes(entries)
			}
			prefix = prefixes[row.stack][row.entry]
		}
		var rendered []string
		if row.selected {
			rendered = m.renderPRRow(entry.PR, true, prefix)
		} else {
			rendered = m.cachedPRRow(entry.PR, prefix)
		}
		copy(lines[row.line:], rendered)
	}
	return strings.Join(lines, "\n"), selectedLine
}

func (m *Model) cachedPRRow(pr gh.PR, prefix string) []string {
	if m.prList.rowCache == nil {
		m.prList.rowCache = map[prRowCacheKey][]string{}
	}
	pending, failed, passed := prfilter.PRCheckCounts(pr)
	key := prRowCacheKey{
		number: pr.Number, width: max(10, m.list.Width()), additions: pr.Additions, deletions: pr.Deletions,
		pendingChecks: pending, failedChecks: failed, passedChecks: passed,
		prefix: prefix, state: pr.State, title: pr.Title, author: pr.Author.Login, base: pr.BaseRefName, head: pr.HeadRefName,
		mergeable: pr.Mergeable, mergeState: pr.MergeStateStatus,
		review: pr.ReviewDecision, draft: pr.IsDraft, previewLoaded: pr.PreviewLoaded, current: m.isCurrentTargetPR(pr),
	}
	if rows, ok := m.prList.rowCache[key]; ok {
		return rows
	}
	rows := m.renderPRRow(pr, false, prefix)
	m.prList.rowCache[key] = rows
	return rows
}

// rowSegment is one styled span of a PR row; login segments render the user
// icon, which weaves the selection background into its own colors.
type rowSegment struct {
	text  string
	style lipgloss.Style
	login string
}

func (m Model) renderSegments(segments []rowSegment, background string) string {
	var b strings.Builder
	for _, segment := range segments {
		if segment.login != "" {
			b.WriteString(m.userIconOn(segment.login, background))
			continue
		}
		style := segment.style
		if background != "" {
			style = style.Background(lipgloss.Color(background))
		}
		b.WriteString(style.Render(segment.text))
	}
	return b.String()
}

// prRowSegments assembles the two content lines of a PR row once; selection
// only changes the background and padding, never the content.
func (m Model) prRowSegments(pr gh.PR, prefix string) (line, meta []rowSegment) {
	pr.Title, pr.Author.Login = safeText(pr.Title), safeText(pr.Author.Login)
	pr.BaseRefName, pr.HeadRefName = safeText(pr.BaseRefName), safeText(pr.HeadRefName)
	state := strings.ToLower(pr.State)
	if state == "" {
		state = "open"
	}
	identifier := fmt.Sprintf("#%d", pr.Number)
	if pr.IsDraft && state == "open" {
		state = "draft"
	}
	if pr.Number == 0 {
		state, identifier = "local", "Local PR"
	}
	indent := strings.Repeat(" ", lipgloss.Width(prefix))
	glyph, glyphStyle := stateGlyph(state)
	// The number carries the glyph's state color so the row reads as open,
	// merged, or closed without decoding a single dot; the stack prefix stays
	// muted because it draws the graph, not the state.
	line = []rowSegment{
		{text: glyph, style: glyphStyle},
		{text: " " + prefix, style: stMuted},
		{text: identifier, style: glyphStyle},
		{text: " ", style: stMuted},
		{text: safeText(pr.Title), style: stBold},
	}
	// The state word would repeat what the colored glyph above already says,
	// so the author leads the meta line instead; the synthetic local row has
	// no author and keeps its state word.
	meta = []rowSegment{{text: "   " + indent, style: stMuted}}
	if pr.Number > 0 && pr.Author.Login != "" {
		meta = append(meta,
			rowSegment{login: pr.Author.Login},
			rowSegment{text: " @" + pr.Author.Login, style: stMuted})
	} else {
		meta = append(meta, rowSegment{text: state, style: glyphStyle})
	}
	if pr.Number > 0 {
		if mergeGlyph, _, mergeStyle := mergeState(pr); mergeGlyph != "" {
			meta = append(meta, rowSegment{text: " · ", style: stMuted}, rowSegment{text: mergeGlyph, style: mergeStyle})
		}
		meta = append(meta, rowSegment{text: " · ", style: stMuted})
		meta = append(meta, prCheckCountSegments(pr)...)
		if reviewText, reviewStyle := reviewBadge(pr.ReviewDecision); reviewText != "" {
			meta = append(meta, rowSegment{text: " · ", style: stMuted}, rowSegment{text: reviewText, style: reviewStyle})
		}
	}
	if pr.Additions != 0 || pr.Deletions != 0 {
		meta = append(meta,
			rowSegment{text: " · ", style: stMuted},
			rowSegment{text: fmt.Sprintf("+%d", pr.Additions), style: stGreenF},
			rowSegment{text: " ", style: stMuted},
			rowSegment{text: fmt.Sprintf("-%d", pr.Deletions), style: stRedF})
	}
	meta = append(meta, rowSegment{text: fmt.Sprintf(" · %s ← %s", pr.BaseRefName, pr.HeadRefName), style: stMuted})
	// Label pills close the meta line; cap at three so heavily-labelled PRs
	// don't dominate the row, with the overflow collapsed into "+N".
	const maxRowLabelPills = 3
	if pr.Number > 0 && len(pr.Labels) > 0 {
		meta = append(meta, rowSegment{text: " · ", style: stMuted})
		shown := min(len(pr.Labels), maxRowLabelPills)
		for i, label := range pr.Labels[:shown] {
			if i > 0 {
				meta = append(meta, rowSegment{text: " ", style: stMuted})
			}
			meta = append(meta, rowSegment{text: labelPill(label)})
		}
		if rest := len(pr.Labels) - shown; rest > 0 {
			meta = append(meta, rowSegment{text: fmt.Sprintf(" +%d", rest), style: stMuted})
		}
	}
	return line, meta
}

func (m Model) renderPRRow(pr gh.PR, selected bool, prefix string) []string {
	width := max(10, m.list.Width())
	current := m.isCurrentTargetPR(pr)
	lineSegments, metaSegments := m.prRowSegments(pr, prefix)
	if !selected {
		currentBar := " "
		if current {
			currentBar = stAttention.Render("▌")
		}
		line := "  " + currentBar + " " + m.renderSegments(lineSegments, "")
		meta := " " + m.renderSegments(metaSegments, "")
		return []string{ansi.Truncate(line, width, "…"), ansi.Truncate(meta, width, "…"), ""}
	}
	// Selected rows collapse to one highlight style, lazygit-style; the state
	// glyph keeps its color on the selection background, which paints the
	// whole row instead of an accent bar.
	bg := lipgloss.Color(cSelectedBg)
	rowSt := lipgloss.NewStyle().Foreground(lipgloss.Color(cFg)).Background(bg)
	mutedSt := lipgloss.NewStyle().Foreground(lipgloss.Color(cMuted)).Background(bg)
	bar := rowSt.Render(" ")
	checkoutBar := rowSt.Render(" ")
	if current {
		checkoutBar = lipgloss.NewStyle().Foreground(lipgloss.Color(cAttention)).Background(bg).Render("▌")
	}
	line := bar + checkoutBar + rowSt.Render(" ") + m.renderSegments(lineSegments, cSelectedBg)
	meta := bar + m.renderSegments(metaSegments, cSelectedBg)
	return []string{padRow(line, width, rowSt), padRow(meta, width, mutedSt), ""}
}
func (m Model) renderPRMeta(pr gh.PR) string {
	assignees := stMuted.Render("unassigned")
	if len(pr.Assignees) > 0 {
		users := make([]string, 0, len(pr.Assignees))
		for _, user := range pr.Assignees {
			users = append(users, m.userLabel(user))
		}
		assignees = stMuted.Render("assigned ") + strings.Join(users, " ")
	}
	reviewers := ""
	if len(pr.ReviewRequests) > 0 {
		users := make([]string, 0, len(pr.ReviewRequests))
		for _, user := range pr.ReviewRequests {
			users = append(users, m.userLabel(user))
		}
		reviewers = "   " + stMuted.Render("review requested ") + strings.Join(users, " ")
	}
	labels := stMuted.Render("🏷 no labels")
	if len(pr.Labels) > 0 {
		pills := make([]string, 0, len(pr.Labels))
		for _, label := range pr.Labels {
			pills = append(pills, labelPill(label))
		}
		labels = stMuted.Render("🏷 ") + strings.Join(pills, " ")
	}
	merge := ""
	if glyph, _, style := mergeState(pr); glyph != "" {
		merge = style.Render(glyph) + "   "
	}
	line := "  " + merge + m.renderSegments(prCheckCountSegments(pr), "") + "   " + reviewSummary(pr.ReviewDecision) + "   " + assignees + reviewers + "   " + labels
	if m.w > 0 {
		return ansi.Truncate(line, m.w, "…")
	}
	return line
}

func prStateBadgeColor(state string) string {
	switch strings.ToUpper(state) {
	case "OPEN":
		return cOpen
	case "MERGED":
		return cDoneEmphasis
	case "CLOSED":
		return cDangerEmphasis
	default:
		return cClosed
	}
}

func labelPill(label gh.PRLabel) string {
	label.Name = safeText(label.Name)
	background, foreground := cBorder, cFg
	color := strings.TrimPrefix(label.Color, "#")
	if rgb, err := strconv.ParseUint(color, 16, 24); err == nil && len(color) == 6 {
		background = "#" + color
		foreground = theme.ContrastingLabelForeground(rgb)
	}
	return lipgloss.NewStyle().Background(lipgloss.Color(background)).Foreground(lipgloss.Color(foreground)).Padding(0, 1).Render(safeText(label.Name))
}

// stepView cycles the selected tab, tolerating an index left out of range by
// a shortened view list.
func (m Model) stepView(delta int) prView {
	count := len(m.views)
	if count == 0 {
		return 0
	}
	next := (int(m.prList.view)%count + count + delta%count) % count
	return prView(next)
}

// closedView finds a tab that lists closed pull requests, so the list can
// follow a branch whose PR just closed. A config without such a tab simply
// stays put.
func (m Model) closedView() (prView, bool) {
	for i, view := range m.views {
		if view.Closed() {
			return prView(i), true
		}
	}
	return 0, false
}
