// Package tui renders Conversation beside a branch- or commit-scoped review.
package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	bspinner "charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	"github.com/shonenm/live-pr/v2/internal/config"
	"github.com/shonenm/live-pr/v2/internal/debugtime"
	"github.com/shonenm/live-pr/v2/internal/embeddedterm"
	"github.com/shonenm/live-pr/v2/internal/event"
	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	"github.com/shonenm/live-pr/v2/internal/prbody"
	"github.com/shonenm/live-pr/v2/internal/store"
	"github.com/shonenm/live-pr/v2/internal/theme"
)

type tab int

type screen int

// prView indexes Model.views, the config-defined PR list tabs.
type prView int

type prListState uint8

type detailMode uint8

const (
	modeLocal detailMode = iota
	modeLive
	modeRemote
)

const (
	openPRListState prListState = iota
	closedPRListState
)

const (
	conversationTab tab = iota
	commitsTab
	conflictsTab
	checksTab
	tabCount
)

const (
	detailScreen screen = iota
	prListScreen
)

type keyMap struct {
	Up, Down, PreviewUp, PreviewDown, Top, Bottom, PrevView, NextView, Filter, ToggleStack, ToggleStacks, Focus, FocusRight, FocusLeft, Commits, Conflicts, Checks, RunCI, Select, Back, PRList, Browse, Refresh, Publish, Merge, Checkout, Close, Status, AddComment, InlineReview, EditLocal, DeleteLocal, Review, ManageViews, CopyURL, Help, Quit key.Binding
}

// helpGroups is the single source of help ordering; ShortHelp flattens it and
// FullHelp shows it as-is, so a binding can no longer drop out of one of the
// three hand-maintained lists. FocusLeft is deliberately absent: q quits even
// while the review is focused (Quit wins in the key handler), so the binding
// only exists for reservedReviewKey and its help text would lie.
func (k keyMap) helpGroups() [][]key.Binding {
	return [][]key.Binding{
		{k.Up, k.Down, k.PreviewUp, k.PreviewDown, k.Top, k.Bottom, k.PrevView, k.NextView, k.Filter, k.ToggleStack, k.ToggleStacks, k.Focus, k.FocusRight, k.Commits, k.Conflicts, k.Checks, k.Select, k.Back, k.PRList},
		{k.AddComment, k.InlineReview, k.EditLocal, k.DeleteLocal, k.Review, k.Status, k.RunCI, k.Browse, k.CopyURL, k.Refresh, k.Publish, k.Merge, k.Checkout, k.Close, k.ManageViews, k.Help, k.Quit},
	}
}

func (k keyMap) ShortHelp() []key.Binding {
	var all []key.Binding
	for _, group := range k.helpGroups() {
		all = append(all, group...)
	}
	return all
}

func (k keyMap) FullHelp() [][]key.Binding { return k.helpGroups() }

// contextualKeys reports the bindings that work right now, for the footer and
// the help modal. The per-screen tables in syncPRListScreen and
// syncDetailScreen are the single source of that answer: they enable exactly
// the bindings the key handlers match. Only the states that replace the
// screen's keys altogether are spelled out here.
func (m Model) contextualKeys() keyMap {
	modal := keyMap{Help: m.keys.Help, Quit: m.keys.Quit}
	switch {
	case m.pendingPRAction() != noPRAction:
		modal.Select = key.NewBinding(key.WithKeys("y"), key.WithHelp(m.prActionPopup().confirmKeys(), "confirm"))
		modal.Back = key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel"))
		return modal
	case m.overlay != nil:
		modal.Select = key.NewBinding(key.WithKeys("enter"), key.WithHelp("↵", "confirm"))
		modal.Back = key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel"))
		return modal
	case m.screen == prListScreen && m.prList.filterEditing:
		modal.Select = key.NewBinding(key.WithKeys("enter"), key.WithHelp("↵", "apply filter"))
		modal.Back = key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel filter"))
		return modal
	}
	current := m.keys
	if m.screen == detailScreen {
		// Detail keeps c for the commits tab, so checkout answers to C only.
		current.Checkout.SetHelp("C", current.Checkout.Help().Desc)
	}
	return current
}

func (m Model) keyHelp() string {
	return m.help.View(m.contextualKeys())
}

var keys = keyMap{
	Up:           key.NewBinding(key.WithKeys("k", "up"), key.WithHelp("k/↑", "up")),
	Down:         key.NewBinding(key.WithKeys("j", "down"), key.WithHelp("j/↓", "down")),
	PreviewUp:    key.NewBinding(key.WithKeys("ctrl+u"), key.WithHelp("ctrl+u", "page up")),
	PreviewDown:  key.NewBinding(key.WithKeys("ctrl+d"), key.WithHelp("ctrl+d", "page down")),
	Top:          key.NewBinding(key.WithKeys("gg"), key.WithHelp("gg", "top")),
	Bottom:       key.NewBinding(key.WithKeys("G"), key.WithHelp("G", "bottom")),
	PrevView:     key.NewBinding(key.WithKeys("[", "h"), key.WithHelp("h/[", "previous view")),
	NextView:     key.NewBinding(key.WithKeys("]", "l"), key.WithHelp("l/]", "next view")),
	Filter:       key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	ToggleStack:  key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "collapse stack")),
	ToggleStacks: key.NewBinding(key.WithKeys("shift+space"), key.WithHelp("shift+space", "collapse all stacks")),
	Focus:        key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "move focus")),
	FocusRight:   key.NewBinding(key.WithKeys("l"), key.WithHelp("l", "focus review")),
	FocusLeft:    key.NewBinding(key.WithKeys("q"), key.WithHelp("q", "focus left")),
	Commits:      key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "commits")),
	Conflicts:    key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "conflicts")),
	Checks:       key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "CI checks")),
	RunCI:        key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "run local CI")),
	Select:       key.NewBinding(key.WithKeys("enter"), key.WithHelp("↵", "review commit")),
	Back:         key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "conversation")),
	PRList:       key.NewBinding(key.WithKeys("b"), key.WithHelp("b", "PR list")),
	Browse:       key.NewBinding(key.WithKeys("o"), key.WithHelp("o", "open on GitHub")),
	Refresh:      key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
	Publish:      key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "publish PR")),
	Merge:        key.NewBinding(key.WithKeys("m"), key.WithHelp("m", "merge PR")),
	Checkout:     key.NewBinding(key.WithKeys("c", "C"), key.WithHelp("c/C", "checkout PR")),
	Close:        key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "close PR")),
	Status:       key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "PR status")),
	AddComment:   key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "comment")),
	InlineReview: key.NewBinding(key.WithKeys("A"), key.WithHelp("A", "inline review comment")),
	EditLocal:    key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit local")),
	DeleteLocal:  key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "delete comment")),
	Review:       key.NewBinding(key.WithKeys("v"), key.WithHelp("v", "review (verdict+body)")),
	CopyURL:      key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "copy URL")),
	ManageViews:  key.NewBinding(key.WithKeys("V"), key.WithHelp("V", "manage views")),
	Help:         key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "help")),
	Quit:         key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
}

type prAction uint8

type localEditMode uint8

const (
	noLocalEdit localEditMode = iota
	addLocalComment
	editLocalComment
	editLocalSummary
	editReviewBody
	addInlineReviewComment
	addRemoteComment
	editRemoteComment
)

const (
	noPRAction prAction = iota
	mergePR
	checkoutPR
	closePR
)

type detailContent struct {
	key        string
	raw        string
	renderable bool
}

type prPageState struct {
	prs                             []gh.PR
	stackPRs                        []gh.PR     // ancestor PRs pulled from unloaded pages to complete stacks
	stackParents                    map[int]int // child PR number -> parent PR number resolved via git reachability
	total                           int
	endCursor                       string
	hasNext, loaded, fresh, loading bool
}

type prRowCacheKey struct {
	number, width, additions, deletions       int
	pendingChecks, failedChecks, passedChecks int
	prefix, state, title, author, base, head  string
	mergeable, mergeState, review             string
	draft, previewLoaded, current             bool
}

// listAnchor records which selected line the left pane was last scrolled to,
// so a background refresh can tell "the selection moved" from "the reader
// scrolled away from it".
type listAnchor struct {
	tab    tab
	line   int
	pinned bool
}

type conversationItem struct {
	key           string
	ts            string
	summary       *string
	pr            *gh.PR
	event         *event.Event
	comment       *gh.Comment
	activity      *gh.Activity
	prCommit      *gh.PRCommit
	review        *gh.Review
	reviewComment *gh.ReviewThreadComment
	outbox        *store.OutboxEntry
}

type conversationItemKind uint8

const (
	itemUnknown conversationItemKind = iota
	itemSummary
	itemPRDescription
	itemComment
	itemReview
	itemReviewComment
	itemActivity
	itemPRCommit
	itemEvent
	itemOutbox
)

// kind classifies which pointer of the hand-rolled sum type is populated, so
// consumers switch once instead of chaining nil checks — and itemEvent is
// only reported when event is actually set, closing the nil-deref tail the
// old else-branches carried.
func (it conversationItem) kind() conversationItemKind {
	switch {
	case it.summary != nil:
		return itemSummary
	case it.pr != nil:
		return itemPRDescription
	case it.comment != nil:
		return itemComment
	case it.review != nil:
		return itemReview
	case it.reviewComment != nil:
		return itemReviewComment
	case it.activity != nil:
		return itemActivity
	case it.prCommit != nil:
		return itemPRCommit
	case it.outbox != nil:
		return itemOutbox
	case it.event != nil:
		return itemEvent
	default:
		return itemUnknown
	}
}

// compactActivity items render as one-liners and pack together without blank
// separators.
func (it conversationItem) compactActivity() bool {
	kind := it.kind()
	return kind == itemActivity || kind == itemPRCommit
}

// githubClient is the slice of gh.Client the TUI commands use, injectable in
// tests.
type githubClient interface {
	SearchPRs(query, cursor string) (gh.PRPage, error)
	ListOpenPRRefs() ([]gh.PR, error)
	RateLimitReset() time.Time
	FindPRListRows(numbers []int) ([]gh.PR, error)
	FindForHead(head string) (gh.PR, error)
	FindPreview(number int) (gh.PR, error)
	FindChecks(number int) (gh.PR, error)
	LoadConversation(number int) gh.ConversationDetail
	Merge(number int, headOID string, method gh.MergeMethod, admin bool) error
	Checkout(number int) error
	Close(number int) error
	SetStatus(pr gh.PR, target string) error
	PostIssueComment(number int, body string) error
	EditIssueComment(id int64, body string) error
	DeleteIssueComment(id int64) error
	UpdateBody(number int, bodyFile string) error
	SubmitReview(draft gh.ReviewDraft, event gh.ReviewEvent) error
}

// Model holds the living-PR view state.
//
// Receiver convention: Update/handle* methods use a value receiver and return
// the next Model; pure queries and renderers use a value receiver and no side
// effects; sync/layout/cache management uses a pointer receiver and mutates in
// place (safe because value-receiver handlers call them on their local copy
// and return it). Methods that only build a tea.Cmd must not touch Model
// state — a method that both mutates and dispatches keeps an action name
// (startLocalLoad, dispatchRichContent), never a plain *Cmd suffix.
type Model struct {
	cacheWrites               *cacheWrites
	client                    githubClient
	checkoutHead              func(branch string) error
	resolveStackGit           stackGitResolver
	openPRRefs                *openPRRefs
	screen                    screen
	root                      string
	repository                string
	currentBranch             string
	defaultBranch             string
	avatarColors              map[string]string
	status                    string
	notice                    string
	githubStatus              string
	loadSpinner               bspinner.Model
	spinnerRunning            bool
	timelinePath              string
	cachePath                 string
	cache                     gh.Cache
	checkoutCache             gh.Cache // preserves the local target while browsing remote PRs
	navigator                 gh.NavigatorCache
	navigatorModTime          time.Time // the navigator file as last seen by watchNavigator
	navigatorPRIndex          map[int]int
	navigatorPath             string
	viewerLogin               string
	prList                    prListModel
	detailView                detailModel
	detailOrigin              prView
	detailOriginSet           bool
	views                     []config.View
	localAvailable            bool
	localTitle                string
	localStats                git.ChangeStats
	localStatsErr             error
	localRevisionErr          error
	remoteStats               git.ChangeStats
	localCommitCount          int
	localHeadOID              string
	localFingerprint          string
	reviewRestart             bool // `r` restarts the reviewer even when nothing changed
	localReloading            bool
	checkoutReloading         bool
	localGeneration           uint64 // checkout observation is independent of detail requests
	localPollError            string
	pollTimers                *pollTimers
	poller                    *pollLock
	prListPollSeq             int
	pollPausedUntil           time.Time // GitHub's rate limit is used up until then
	navigatorWatchSeq         int
	revisionRelation          git.RevisionRelation
	revisionAhead             int
	revisionBehind            int
	publishedCommits          int
	localDiverged             bool
	workingTreeDirty          bool
	worktreeSummary           git.WorktreeSummary
	autoOpenCurrent           bool
	refreshing                bool
	ciPollFailures            int
	ciCommand                 string
	ciProvider                string
	ciServer                  string
	ciCLICommand              []string
	ciTokenCommand            []string
	ciCommandOutput           string
	ciCommandSteps            []woodpeckerStep
	ciCommandError            string
	ciCommandLoading          bool
	ciSigningKey              string
	localCIConfig             config.LocalCIConfig
	localCI                   localCIState
	publishing                bool
	overlay                   overlay // open modal popup; nil when none
	localEditor               textarea.Model
	remoteCommentBusy         bool
	outbox                    []store.OutboxEntry
	outboxPath                string
	outboxFlushing            bool
	reviewDraft               gh.ReviewDraft
	reviewDraftPath           string
	reviewSubmitting          bool
	mergeMethods              []gh.MergeMethod
	pendingG                  bool
	remote                    bool
	remoteRefreshGeneration   uint64
	remoteRefreshMetadataOID  string
	remoteRefreshReferenceOID string
	remoteSectionsPending     int
	targetGeneration          uint64

	diffDisplay       string
	diffCommand       string
	diffCommitCommand string
	diffSplitRatio    int
	diffMinPaneWidth  int
	minSplitWidth     int
	listSplitRatio    int
	diffTerminal      *embeddedterm.Terminal

	list       viewport.Model
	explorer   viewport.Model
	detail     viewport.Model
	help       help.Model
	keys       keyMap
	w, h       int
	ready      bool
	version    string
	options    []Option
	monochrome bool
	ascii      bool
}

// New builds a navigator-aware model without creating branch state unless the
// current checkout is routed to local detail.
func New(version string, opts ...Option) (Model, error) {
	if done := debugtime.Start("tui startup"); done != nil {
		defer done()
	}
	root, err := git.RepoRoot()
	if err != nil {
		return Model{}, err
	}
	branch, err := git.CurrentBranch()
	if err != nil {
		return Model{}, err
	}
	cfg, err := config.Load(root)
	if err != nil {
		return Model{}, err
	}
	applyTheme(theme.ByName(cfg.Theme))
	navigatorPath := store.NavigatorCache(root)
	navigator, navErr := gh.LoadNavigatorCache(navigatorPath)
	status := ""
	if navErr != nil {
		navigator = gh.NewNavigatorCache()
		status = "PR list cache ignored: " + navErr.Error()
	}
	st := store.ForBranch(root, branch)
	cache, cacheErr := st.LoadGitHubCache()
	if cacheErr != nil {
		cache = gh.NewCache(branch)
		status = "GitHub cache ignored: " + cacheErr.Error()
	}
	defaultRef := git.DefaultBase()
	base := git.ResolveBase(cache.Base(defaultRef))
	hasChanges, changesErr := git.HasChanges(base, "HEAD")
	worktree, worktreeErr := git.WorktreeStatus()
	hasChanges = hasChanges || worktree.Total() > 0
	if worktreeErr != nil {
		status = "worktree unavailable: " + worktreeErr.Error()
	}
	if changesErr != nil && status == "" {
		status = "base comparison unavailable: " + changesErr.Error()
	}
	cache = resolveCheckoutCache(cache, navigator.PRs, branch)
	currentPR := cache.PR
	defaultBranch := strings.TrimPrefix(defaultRef, "origin/")
	localEligible := branch != defaultBranch
	localDetail := shouldOpenLocal(branch, defaultBranch, currentPR != nil, st.HasData(), hasChanges)
	views := config.NormalizeViews(cfg.Views)
	initialView, initialState := prView(0), openPRListState
	if currentPR != nil && matchesListState(*currentPR, closedPRListState) {
		// Open on a tab that can actually show the branch's closed PR.
		for i, view := range views {
			if view.Closed() {
				initialView, initialState = prView(i), closedPRListState
				break
			}
		}
	}

	m := Model{
		cacheWrites:     &cacheWrites{},
		client:          gh.New(),
		pollTimers:      &pollTimers{},
		poller:          &pollLock{},
		checkoutHead:    git.CheckoutPullHead,
		resolveStackGit: resolveStackParentsGit,
		openPRRefs:      &openPRRefs{},
		screen:          prListScreen,
		version:         version,
		options:         opts,
		root:            root,
		monochrome:      cfg.Accessibility.Monochrome,
		ascii:           cfg.Accessibility.ASCII,
		repository:      navigator.Repository,
		currentBranch:   branch,
		cache:           cache,
		checkoutCache:   cache,
		defaultBranch:   defaultBranch,
		status:          status,
		loadSpinner:     newLoadSpinner(),
		spinnerRunning:  true,
		navigator:       navigator,
		navigatorPath:   navigatorPath,
		viewerLogin:     navigator.ViewerLogin,
		views:           views,
		localAvailable:  localEligible && currentPR == nil,
		localTitle:      branch,
		autoOpenCurrent: localEligible,
		detailView: detailModel{
			base:              base,
			head:              branch,
			headRev:           "HEAD",
			conversationDirty: true,
			rawCache:          map[string]string{},
			diffCache:         map[string]string{},
			richBodies:        map[string]string{},
			diffPending:       map[string]uint64{},
		},
		prList: prListModel{
			open:           navigator.PRs,
			view:           initialView,
			state:          initialState,
			refreshing:     true,
			generation:     1,
			previewLoading: map[int]bool{},
			previewLoaded:  map[int]bool{},
			pages:          map[string]prPageState{},
			rowCache:       map[prRowCacheKey][]string{},
		},
		diffDisplay:       cfg.Diff.Display,
		diffCommand:       cfg.Diff.Command,
		diffCommitCommand: cfg.CommitReviewCommand(),
		diffSplitRatio:    cfg.Diff.SplitRatio,
		diffMinPaneWidth:  cfg.Diff.MinPaneWidth,
		minSplitWidth:     cfg.Layout.MinSplitWidth,
		listSplitRatio:    cfg.List.SplitRatio,
		mergeMethods:      configuredMergeMethods(cfg.Merge.Methods),
		ciCommand:         cfg.CI.Command,
		ciProvider:        cfg.CI.Provider,
		ciServer:          cfg.CI.Server,
		ciCLICommand:      append([]string(nil), cfg.CI.CLICommand...),
		ciTokenCommand:    append([]string(nil), cfg.CI.TokenCommand...),
		ciSigningKey:      cfg.CI.SigningKey,
		localCIConfig:     cfg.CI.Local,
		avatarColors:      map[string]string{},
		help:              newHelp(),
		keys:              keys,
	}
	for _, opt := range opts {
		opt(&m)
	}
	if localDetail {
		if err := m.loadLocal(st, cache, currentPR); err != nil {
			return Model{}, err
		}
	}
	m.seedPRPages()
	m.prList.activePage = prPageKey(m.prList.view, m.prList.state, m.prList.filterQuery)
	page := m.prList.pages[m.prList.activePage]
	page.loading = true
	m.prList.pages[m.prList.activePage] = page
	m.applyPRFilters(0)
	return m, nil
}

func isCurrentPR(pr gh.PR, branch string) bool {
	return !pr.IsCrossRepository && (pr.HeadRefName == "" || pr.HeadRefName == branch)
}

func currentBranchPR(prs []gh.PR, branch string) *gh.PR {
	for _, state := range []prListState{openPRListState, closedPRListState} {
		var newest *gh.PR
		for i := range prs {
			if prs[i].Number > 0 && matchesListState(prs[i], state) && isCurrentPR(prs[i], branch) && (newest == nil || prs[i].Number > newest.Number) {
				newest = &prs[i]
			}
		}
		if newest != nil {
			return newest
		}
	}
	return nil
}

// isCurrentTargetPR matches the checkout, not the PR being browsed. Matching
// by branch alone is insufficient when multiple PRs share the same head, so
// we also require the checkout's PR number to match if one is known.
func (m Model) isCurrentTargetPR(pr gh.PR) bool {
	cache := m.cache
	if m.remote {
		cache = m.checkoutCache
	}
	if cache.ExplicitCheckout && cache.PR != nil && cache.PR.Number == pr.Number {
		return true
	}
	if !isCurrentPR(pr, m.currentBranch) {
		return false
	}
	if cache.PR != nil && pr.Number > 0 && cache.PR.Number != pr.Number {
		return false
	}
	return true
}

func (m Model) detailMode() detailMode {
	if m.remote {
		return modeRemote
	}
	// Mode identifies the review target. Worktree changes and revision
	// distance are independent annotations, not a change of PR identity.
	if m.cache.PR != nil && m.cache.PR.Number > 0 {
		return modeLive
	}
	return modeLocal
}

func (m Model) currentPRNumber() int {
	if m.cache.PR != nil {
		return m.cache.PR.Number
	}
	return 0
}

func (m Model) canMergeCurrentPR() bool {
	if m.cache.PR == nil || m.cache.PR.Number <= 0 || m.cache.PR.HeadRefOID == "" {
		return false
	}
	return strings.EqualFold(m.cache.PR.State, "OPEN")
}

func shouldOpenLocal(branch, defaultBranch string, hasPR, hasData, hasChanges bool) bool {
	return branch != defaultBranch && (hasPR || hasData || hasChanges)
}

func localReviewBase(base string, pr *gh.PR) string {
	if pr != nil && pr.BaseRefOID != "" {
		if mergeBase, err := git.MergeBase(pr.BaseRefOID, "HEAD"); err == nil {
			return mergeBase
		}
	}
	if mergeBase, err := git.MergeBase(base, "HEAD"); err == nil {
		return mergeBase
	}
	return base
}

func remoteReviewBase(pr gh.PR) string {
	if pr.BaseRefOID != "" {
		return pr.BaseRefOID
	}
	return git.ResolveBase(pr.BaseRefName)
}

func publishedReviewHead(pr *gh.PR) string {
	if pr == nil || pr.Number <= 0 {
		return ""
	}
	if pr.HeadRefOID != "" {
		return pr.HeadRefOID
	}
	return fmt.Sprintf("refs/live-pr/pulls/%d/head", pr.Number)
}

func localReviewRange(base string, pr *gh.PR, currentHead string, remote bool) (diffBase, headRev, reviewRange string) {
	diffBase = localReviewBase(base, pr)
	if head := publishedReviewHead(pr); head != "" {
		base = remoteReviewBase(*pr)
		return base, head, base + "..." + head
	}
	if remote {
		return diffBase, currentHead, diffBase + "..." + currentHead
	}
	return diffBase, "HEAD", diffBase
}

func (m *Model) applyLocal(st *store.Store, data localData) {
	// Keep partial results only within the same branch and publication boundary.
	if !m.remote && m.timelinePath == st.Timeline() && samePRBoundary(m.cache.PR, data.cache.PR) {
		if data.commitsErr != nil {
			data.commits, data.remoteCommits = m.detailView.commits, m.detailView.remoteCommits
			data.publishedCommits, data.localDiverged = m.publishedCommits, m.localDiverged
		}
		if data.filesErr != nil {
			data.files = m.detailView.files
		}
		if data.statsErr != nil {
			data.stats = m.localStats
		}
		if data.headErr != nil {
			data.localHeadOID = m.localHeadOID
		}
		if data.snapshotErr != nil {
			data.localFingerprint, data.dirty, data.worktree = m.localFingerprint, m.workingTreeDirty, m.worktreeSummary
		}
		if data.conclusionErr != nil {
			data.conclusion = m.detailView.summary
		}
	}
	m.localStatsErr, m.localRevisionErr = data.statsErr, data.revisionErr
	// A reload that found the same review (the metadata refresh right after
	// startup, typically) keeps the diff caches and the running reviewer;
	// only `r` restarts it regardless.
	sameReview := !m.reviewRestart && !m.remote && m.timelinePath == st.Timeline() &&
		data.headErr == nil && data.snapshotErr == nil && data.filesErr == nil &&
		data.localHeadOID == m.localHeadOID && data.localFingerprint == m.localFingerprint &&
		data.reviewRange == m.detailView.reviewRange && data.diffBase == m.detailView.diffBase &&
		slices.Equal(data.files, m.detailView.files)
	m.reviewRestart = false
	if !sameReview {
		m.detailView.resetCaches()
	}
	if m.remote {
		// Coming from a remote PR is a target switch; a local reload of the
		// same branch keeps the rendered mermaid.
		m.detailView.pruneRichContent()
	}
	if data.incomplete {
		m.status = "local data is incomplete: " + data.warning
	}
	cache := data.cache
	prURL := ""
	if cache.PR != nil {
		prURL = cache.PR.URL
	}
	m.screen = detailScreen
	m.remote = false
	m.detailView.summary = data.conclusion
	m.detailView.title = prbody.Title(m.detailView.summary, st.Branch)
	if cache.PR != nil && strings.TrimSpace(cache.PR.Title) != "" {
		m.detailView.title = cache.PR.Title
	}
	m.localAvailable, m.localTitle = cache.PR == nil, m.detailView.title
	m.localStats, m.remoteStats, m.localCommitCount, m.workingTreeDirty = data.stats, git.ChangeStats{}, len(data.commits), data.dirty
	m.worktreeSummary = data.worktree
	m.localHeadOID, m.localFingerprint = data.localHeadOID, data.localFingerprint
	m.revisionRelation = data.revisionRelation
	m.revisionAhead, m.revisionBehind = data.revisionAhead, data.revisionBehind
	m.publishedCommits, m.localDiverged = data.publishedCommits, data.localDiverged
	m.detailView.gitMergeReadiness, m.detailView.gitMergeReadinessErr = data.mergeReadiness, data.mergeReadinessErr
	m.detailView.mergeReadiness, m.detailView.mergeReadinessErr = data.mergeReadiness, data.mergeReadinessErr
	m.detailView.base, m.detailView.diffBase, m.detailView.head, m.detailView.headRev, m.detailView.reviewRange = data.base, data.diffBase, st.Branch, data.headRev, data.reviewRange
	m.detailView.events, m.detailView.files, m.detailView.commits, m.detailView.remoteCommits = data.events, data.files, data.commits, data.remoteCommits
	m.timelinePath, m.cachePath, m.cache = st.Timeline(), st.GitHubCache(), cache
	m.loadReviewedMarks(m.currentPRNumber(), st.Branch)
	m.refreshReviewDraft()
	m.refreshOutbox()
	m.detailView.invalidateConversation()
	m.githubStatus = "Local only · checking for PR…"
	if cache.PR != nil {
		m.githubStatus = "GitHub: cached · refreshing…"
	}
	m.refreshing, m.publishing = true, false
	env := embeddedterm.Environment(m.detailView.reviewRange, data.diffBase, st.Branch, "HEAD", prURL, "", m.detailView.reviewedMarksPath)
	if !sameReview || !m.diffTerminal.Available() || !m.diffTerminal.Matches(m.diffCommand, env) {
		if m.diffTerminal != nil {
			m.diffTerminal.Close()
		}
		m.diffTerminal = embeddedterm.New(m.diffCommand, m.root, env)
	}
	m.detailView.focus, m.detailView.fileCursor, m.detailView.active, m.detailView.reviewSHA = focusConversation, 0, conversationTab, ""
	m.layout()
}

// Option configures the TUI before launch.
type Option func(*Model)

// WithDiff overrides the diff viewer by preset name or command.
func WithDiff(name string) Option {
	return func(m *Model) {
		if name == "" {
			return
		}
		cfg := config.Config{Diff: config.DiffConfig{
			Command:       m.diffCommand,
			CommitCommand: m.diffCommitCommand,
			Display:       m.diffDisplay,
		}}
		cfg.ApplyDiffPreset(name)
		m.diffCommand = cfg.Diff.Command
		m.diffCommitCommand = cfg.Diff.CommitCommand
		m.diffDisplay = cfg.Diff.Display
	}
}

// Run launches the TUI.
func Run(version string, opts ...Option) error {
	m, err := New(version, opts...)
	if err != nil {
		return err
	}
	final, runErr := tea.NewProgram(m).Run()
	if model, ok := final.(Model); ok {
		model.close()
	} else {
		m.close()
	}
	return runErr
}

func (m Model) Init() tea.Cmd {
	// loadSpinner and spinnerRunning are initialized in New(); the value
	// receiver here would discard any mutation anyway.
	cmds := []tea.Cmd{fetchPRList(m.client, m.prList.generation, m.prList.activePage, m.prViewSearch(m.prList.view, m.prList.state, m.prList.filterQuery), "", false, len(m.prList.pages[m.prList.activePage].prs)), m.loadSpinner.Tick}
	if m.screen == prListScreen && m.currentBranch != "HEAD" && m.localAvailable && m.autoOpenCurrent {
		cmds = append(cmds, fetchCurrentBranchPR(m.client, m.currentBranch))
	}
	if m.screen == detailScreen && m.currentBranch != "HEAD" && !m.remote && m.cachePath != "" {
		cmds = append(cmds, fetchGitHub(m.client, m.detailView.head, m.currentPRNumber(), m.targetGeneration))
	}
	cmds = append(cmds, m.nextLocalPoll(), schedulePRListPoll(m.prListPollSeq), scheduleNavigatorWatch(m.navigatorWatchSeq))
	if m.screen == detailScreen {
		cmds = append(cmds, m.dispatchRichContent(), m.nextCIPoll())
	}
	if m.diffTerminal != nil {
		cmds = append(cmds, m.diffTerminal.Init())
	}
	return tea.Batch(cmds...)
}

func (m Model) isLoading() bool {
	return m.refreshing || m.prList.refreshing || m.publishing || m.reviewSubmitting || m.prStatusRunning() || m.remoteCommentBusy || m.prActionRunning() != noPRAction || len(m.prList.previewLoading) > 0 || len(m.detailView.diffPending) > 0
}

func (m *Model) startSpinner() tea.Cmd {
	if !m.isLoading() {
		return nil
	}
	if len(m.loadSpinner.Spinner.Frames) == 0 {
		m.loadSpinner = newLoadSpinner()
	}
	if m.spinnerRunning {
		return nil
	}
	m.spinnerRunning = true
	return m.loadSpinner.Tick
}

func (m *Model) cancelCIPoll() {
	if m.pollTimers != nil && m.pollTimers.ci != nil {
		m.pollTimers.ci()
		m.pollTimers.ci = nil
	}
}

func (m *Model) cancelPollTimers() {
	if m.pollTimers == nil {
		return
	}
	if m.pollTimers.local != nil {
		m.pollTimers.local()
	}
	if m.pollTimers.ci != nil {
		m.pollTimers.ci()
	}
	m.pollTimers.local, m.pollTimers.ci = nil, nil
}

func (m *Model) close() {
	m.cancelPollTimers()
	m.poller.close()
	if m.diffTerminal != nil {
		m.diffTerminal.Close()
	}
}

func (m *Model) advanceAsyncGenerations(previous Model) {
	m.cacheWrites = previous.cacheWrites
	m.poller = previous.poller
	// The caller runs Init on this Model, which starts the session timers
	// again: a new number retires the ones previous started.
	m.prListPollSeq = previous.prListPollSeq + 1
	m.navigatorWatchSeq = previous.navigatorWatchSeq + 1
	if previous.pollTimers != nil {
		if previous.pollTimers.local != nil {
			previous.pollTimers.local()
		}
		if previous.pollTimers.ci != nil {
			previous.pollTimers.ci()
		}
	}
	m.targetGeneration = previous.targetGeneration + 1
	m.localGeneration = previous.localGeneration + 1
	m.prList.generation = previous.prList.generation + 1
	m.detailView.resetCaches()
}

func (d *detailModel) invalidateConversation() {
	d.conversationDirty = true
	// The render caches must drop too: conversationItems() consumes the dirty
	// flag, and callers like restoreConversationSelection do that before
	// buildConversation runs — the stale render would otherwise survive a
	// refresh whenever cursor, width, and item count all stayed the same.
	d.conversationRenderValid = false
	d.convItemCache = map[string][]string{}
}

func (m *Model) openRemote(pr gh.PR) tea.Cmd {
	if !m.remote {
		m.checkoutCache = m.cache
	}
	m.cancelCIPoll()
	m.targetGeneration++
	m.detailView.resetCaches()
	if !m.remote || m.cache.PR == nil || m.cache.PR.Number != pr.Number {
		// Reopening the same PR keeps its rendered mermaid; a different
		// target's bodies would never be looked up again.
		m.detailView.pruneRichContent()
		m.resetListPosition()
	}
	if m.diffTerminal != nil {
		m.diffTerminal.Close()
	}
	m.screen, m.remote = detailScreen, true
	m.remoteStats = git.ChangeStats{}
	m.detailView.title = pr.Title
	// Placeholders only: resolving the base runs git, which must stay off
	// the Update goroutine. remoteRefsLoaded delivers the resolved values.
	m.detailView.base, m.detailView.diffBase = pr.BaseRefName, pr.BaseRefOID
	if m.detailView.diffBase == "" {
		m.detailView.diffBase = pr.BaseRefName
	}
	m.detailView.head = pr.HeadRefName
	m.detailView.headRev = fmt.Sprintf("refs/live-pr/pulls/%d/head", pr.Number)
	m.detailView.reviewRange = m.detailView.diffBase + "..." + m.detailView.headRev
	m.detailView.events, m.detailView.commits, m.detailView.files = nil, nil, nil
	m.detailView.gitMergeReadiness, m.detailView.gitMergeReadinessErr = git.MergeReadiness{}, nil
	m.detailView.mergeReadiness, m.detailView.mergeReadinessErr = git.MergeReadiness{}, nil
	m.timelinePath, m.cachePath = "", ""
	m.cache = gh.NewCache(pr.HeadRefName)
	m.cache.PR = &pr
	m.loadReviewedMarks(pr.Number, pr.HeadRefName)
	m.refreshReviewDraft()
	m.refreshOutbox()
	if snapshot, ok := m.navigator.Snapshot(pr.Number); ok {
		m.cache.Comments = snapshot.Comments
		m.cache.Activities = snapshot.Activities
		m.cache.FetchedAt = snapshot.FetchedAt
	}
	m.detailView.invalidateConversation()
	m.detailView.reviewSHA, m.detailView.active, m.detailView.focus, m.detailView.fileCursor = "", conversationTab, focusConversation, 0
	m.diffTerminal = nil
	m.refreshing, m.publishing = true, false
	m.status = "loading PR refs…"
	m.githubStatus = "GitHub: cached · refreshing selected PR…"
	m.layout()
	return tea.Batch(fetchRemotePR(m.client, pr, m.targetGeneration), m.sync(), m.startSpinner())
}

func (m *Model) handleVimNavigation(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	if msg.String() == "g" {
		if m.pendingG {
			m.pendingG = false
			return true, m.moveCursorTo(0)
		}
		m.pendingG = true
		return true, nil
	}
	m.pendingG = false
	if key.Matches(msg, m.keys.Bottom) {
		return true, m.moveCursorTo(m.navigationLength() - 1)
	}
	// PreviewUp/PreviewDown are handled by the screen-specific key handler.
	return false, nil
}

func (m *Model) navigationLength() int {
	if m.screen == prListScreen {
		return len(m.prList.open)
	}
	if m.detailView.focus == focusExplorer {
		return len(m.detailView.files)
	}
	return m.activeLen()
}

func scrollQuarter(v *viewport.Model, down bool) {
	lines := max(1, v.Height()/4)
	if down {
		v.ScrollDown(lines)
	} else {
		v.ScrollUp(lines)
	}
}

func (m *Model) moveCursorBy(delta int) tea.Cmd {
	return m.moveCursorTo(m.navigationCursor() + delta)
}

func (m *Model) moveCursorTo(index int) tea.Cmd {
	length := m.navigationLength()
	if length == 0 {
		return nil
	}
	if index < 0 {
		index = 0
	}
	if index >= length {
		index = length - 1
	}
	if m.screen == prListScreen {
		m.prList.cursor, m.prList.seekMatch = index, false
		cmd := m.sync()
		if index == length-1 {
			return tea.Batch(cmd, m.requestPRPage(false))
		}
		return cmd
	} else if m.detailView.focus == focusExplorer {
		m.detailView.fileCursor = index
	} else {
		m.detailView.cursors[m.detailView.active] = index
	}
	return m.sync()
}

func (m Model) navigationCursor() int {
	if m.screen == prListScreen {
		return m.prList.cursor
	}
	if m.detailView.focus == focusExplorer {
		return m.detailView.fileCursor
	}
	return m.detailView.cursors[m.detailView.active]
}

// isDefaultBranch reports whether ref names the repository's default branch.
// Local revisions carry the origin/ prefix that GitHub's ref names lack.
func (m Model) isDefaultBranch(ref string) bool {
	if m.defaultBranch == "" || ref == "" {
		return false
	}
	return strings.EqualFold(strings.TrimPrefix(ref, "origin/"), m.defaultBranch)
}

// listViewForReturn picks the tab to land on when leaving the detail screen.
// Entering from a tab returns there; a detail opened at startup has no origin,
// so the first tab that actually contains the PR wins, falling back to the
// first tab.
func (m Model) listViewForReturn(number int) prView {
	if m.detailOriginSet && int(m.detailOrigin) < len(m.views) {
		return m.detailOrigin
	}
	pr := m.cache.PR
	if pr == nil {
		return 0
	}
	for view := prView(0); int(view) < len(m.views); view++ {
		if matchesListState(*pr, m.standardPRListState(view)) && m.matchesView(*pr, view) {
			return view
		}
	}
	return 0
}

func (m Model) selectedBrowseURL() string {
	if m.screen == prListScreen {
		if pr := m.prList.selectedPR(); pr != nil && pr.URL != "" {
			return pr.URL
		}
		return ""
	}
	// The commits and conflicts tabs have nothing per-row to link to, so
	// they fall back to the pull request itself — as does a conversation
	// row without its own URL, or a check without a log page.
	prURL := ""
	if m.cache.PR != nil {
		prURL = m.cache.PR.URL
	}
	if m.detailView.active == checksTab {
		if i := m.detailView.cursors[checksTab]; m.cache.PR != nil && i >= 0 && i < len(m.cache.PR.Checks) {
			if url := m.cache.PR.Checks[i].URL(); url != "" {
				return url
			}
		}
		return prURL
	}
	if m.detailView.active != conversationTab {
		return prURL
	}
	item := m.selectedConversationItem()
	if item == nil {
		return prURL
	}
	if item.pr != nil && item.pr.URL != "" {
		return item.pr.URL
	}
	if item.comment != nil && item.comment.HTMLURL != "" {
		return item.comment.HTMLURL
	}
	return prURL
}

func (d detailModel) selectedCommitSHA() string {
	i := d.cursors[commitsTab]
	if d.active != commitsTab || i < 0 {
		return ""
	}
	if i < len(d.commits) {
		return d.commits[i].SHA
	}
	i -= len(d.commits)
	if i < len(d.remoteCommits) {
		return d.remoteCommits[i].SHA
	}
	return ""
}

// sync rebuilds both panes for the current tab and selection.
func (m *Model) sync() tea.Cmd {
	if done := debugtime.Start("tui sync"); done != nil {
		defer done()
	}
	if !m.ready {
		return nil
	}
	start := m.startSpinner()
	if m.screen == prListScreen {
		return m.syncPRListScreen(start)
	}
	return m.syncDetailScreen(start)
}

// applyKeyStates flips every listed binding at once, so each screen declares
// its keys as a predicate table instead of forty ordered SetEnabled calls.
func applyKeyStates(states map[*key.Binding]bool) {
	for binding, enabled := range states {
		binding.SetEnabled(enabled)
	}
}

func (m *Model) syncPRListScreen(start tea.Cmd) tea.Cmd {
	pr := m.prList.selectedPR()
	_, stacked := m.prList.stackForPR(m.prList.selectedPRNumber())
	applyKeyStates(map[*key.Binding]bool{
		&m.keys.Select:       pr != nil,
		&m.keys.PreviewUp:    true,
		&m.keys.PreviewDown:  true,
		&m.keys.PrevView:     true,
		&m.keys.NextView:     true,
		&m.keys.Filter:       true,
		&m.keys.ToggleStack:  stacked,
		&m.keys.ToggleStacks: m.prList.hasStacks(),
		&m.keys.Focus:        m.narrow(),
		&m.keys.FocusRight:   false,
		&m.keys.Commits:      false,
		&m.keys.Conflicts:    false,
		&m.keys.Checks:       false,
		&m.keys.RunCI:        false,
		&m.keys.Back:         false,
		&m.keys.PRList:       false,
		&m.keys.Browse:       m.selectedBrowseURL() != "",
		&m.keys.CopyURL:      m.selectedBrowseURL() != "",
		&m.keys.Publish:      false,
		&m.keys.Merge:        m.prList.state == openPRListState && pr != nil && pr.Number > 0 && pr.HeadRefOID != "",
		&m.keys.Checkout:     pr != nil && pr.Number > 0 && !m.isCurrentTargetPR(*pr),
		&m.keys.Close:        m.prList.state == openPRListState && pr != nil && pr.Number > 0,
		&m.keys.Status:       pr != nil && pr.Number > 0,
		&m.keys.ManageViews:  true,
		&m.keys.AddComment:   false,
		&m.keys.InlineReview: false,
		&m.keys.EditLocal:    false,
		&m.keys.DeleteLocal:  false,
		&m.keys.Review:       false,
	})
	content, selectedLine := m.buildPRListRows()
	m.list.SetContent(content)
	m.detail.SetContent(m.buildPRPreview())
	// The preview shares the detail viewport, so the detail screen's
	// shown-content marker no longer describes what is displayed.
	m.detailView.shownKey = ""
	// Background arrivals (previews, avatars) re-sync constantly; only a
	// selection change may reset the preview scroll position.
	if selected := m.prList.selectedPRNumber(); selected != m.prList.previewedPR {
		m.prList.previewedPR = selected
		m.detail.GotoTop()
	}
	// PR rows have two content lines; keeping only the title visible can
	// leave the metadata clipped at the bottom of the viewport.
	keepLineVisible(&m.list, selectedLine+1)
	keepLineVisible(&m.list, selectedLine)
	preview := m.ensureSelectedPRPreview()
	return tea.Batch(start, preview, m.startSpinner())
}

func (m *Model) syncDetailScreen(start tea.Cmd) tea.Cmd {
	// The comment and review keys act on the conversation pane only; with the
	// reviewer focused the handler forwards them to it.
	conversation := m.detailView.focus == focusConversation
	applyKeyStates(map[*key.Binding]bool{
		&m.keys.Select:       m.detailView.active == commitsTab,
		&m.keys.PreviewUp:    true,
		&m.keys.PreviewDown:  true,
		&m.keys.PrevView:     false,
		&m.keys.NextView:     false,
		&m.keys.Filter:       false,
		&m.keys.ToggleStack:  false,
		&m.keys.ToggleStacks: false,
		&m.keys.Focus:        true,
		&m.keys.FocusRight:   true,
		&m.keys.Commits:      m.fileExplorerMode() || m.detailView.active != commitsTab,
		&m.keys.Conflicts:    m.detailView.active != conflictsTab,
		&m.keys.Checks:       (m.cache.PR != nil || len(m.localCIConfig.Checks) > 0) && m.detailView.active != checksTab,
		&m.keys.RunCI:        m.canRunLocalCI(),
		&m.keys.Back:         m.detailView.active != conversationTab,
		&m.keys.PRList:       true,
		&m.keys.Browse:       m.selectedBrowseURL() != "",
		&m.keys.CopyURL:      m.selectedBrowseURL() != "",
		&m.keys.Publish:      !m.remote && m.currentBranch != "HEAD",
		&m.keys.Merge:        m.canMergeCurrentPR(),
		&m.keys.Checkout:     m.cache.PR != nil && m.cache.PR.Number > 0 && !m.isCurrentTargetPR(*m.cache.PR),
		&m.keys.Close:        false,
		&m.keys.Status:       m.cache.PR != nil && m.cache.PR.Number > 0,
		&m.keys.ManageViews:  false,
		&m.keys.AddComment:   conversation,
		&m.keys.InlineReview: conversation && m.cache.PR != nil,
		&m.keys.EditLocal:    conversation,
		&m.keys.DeleteLocal:  conversation,
		&m.keys.Review:       conversation && m.cache.PR != nil,
	})
	content, selectedLine := m.buildList()
	m.list.SetContent(content)
	warmCmd := m.warmConversation()
	// Chase the selection only when it actually moved. Syncing runs on every
	// background arrival and on every reload, and scrolling back to the
	// selection there would drag a reader who had scrolled elsewhere.
	if anchor := (listAnchor{tab: m.detailView.active, line: selectedLine, pinned: true}); anchor != m.detailView.listAnchor {
		m.detailView.listAnchor = anchor
		keepLineVisible(&m.list, selectedLine)
	}
	if m.fileExplorerMode() {
		explorer, selectedFileLine := m.buildFileExplorer()
		m.explorer.SetContent(explorer)
		keepLineVisible(&m.explorer, selectedFileLine)
	}

	detail, rawCmd := m.loadDetail()
	detailCmd := m.syncDetail(detail)
	return tea.Batch(start, rawCmd, detailCmd, warmCmd, m.startSpinner())
}

// resetListPosition starts a newly opened target at the top. The left pane's
// viewport is shared with the PR list and the cursors with the previous
// target, so both would otherwise carry over a position that means nothing
// here.
func (m *Model) resetListPosition() {
	m.detailView.cursors = [tabCount]int{}
	m.detailView.listAnchor = listAnchor{}
	m.list.GotoTop()
}

// scrollConversation moves the conversation one line. The selection stays
// put while its card is on screen and is dragged to the nearest visible card
// once it scrolls off; at either end, where the viewport cannot move, the
// selection steps instead so every card stays reachable.
func (m *Model) scrollConversation(delta int) tea.Cmd {
	before := m.list.YOffset()
	if delta > 0 {
		m.list.ScrollDown(1)
	} else {
		m.list.ScrollUp(1)
	}
	if m.list.YOffset() == before {
		return m.moveCursorBy(delta)
	}
	m.buildConversation()
	rows := m.detailView.conversationRows
	top, bottom := m.list.YOffset(), m.list.YOffset()+m.list.Height()
	cursor := m.detailView.cursors[conversationTab]
	i := cursor
	for i+1 < len(rows) && rows[i][1] <= top {
		i++
	}
	for i > 0 && i < len(rows) && rows[i][0] >= bottom {
		i--
	}
	if i == cursor {
		return nil
	}
	m.detailView.cursors[conversationTab] = i
	// Record the new selection as already anchored, or sync would scroll
	// back to the card's first line and undo the move.
	_, line := m.buildConversation()
	m.detailView.listAnchor = listAnchor{tab: conversationTab, line: line, pinned: true}
	return m.sync()
}

func keepLineVisible(v *viewport.Model, line int) {
	if line < v.YOffset() {
		v.SetYOffset(line)
		return
	}
	if bottom := v.YOffset() + v.Height() - 1; line > bottom {
		v.SetYOffset(line - v.Height() + 1)
	}
}
