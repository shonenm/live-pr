// Messages delivered to Update by the asynchronous commands.
package tui

import (
	"crypto/sha256"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/shonenm/live-pr/v2/internal/event"
	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	"github.com/shonenm/live-pr/v2/internal/publish"
	"github.com/shonenm/live-pr/v2/internal/store"
)

type prListRefreshed struct {
	generation   uint64
	key          string
	appendPage   bool
	page         gh.PRPage
	stackPRs     []gh.PR
	stackParents map[int]int
	err          error
	pausedUntil  time.Time // when to poll again after err, a rate limit
	// fetchedAt is set when the page is another process's fetch taken from
	// the shared navigator cache rather than a response from GitHub.
	fetchedAt string
}

// prStacksResolved carries cross-page stack ancestors and git-resolved parent
// links computed off the Update goroutine after a PR list page loads.
type prStacksResolved struct {
	generation   uint64
	key          string
	stackPRs     []gh.PR
	stackParents map[int]int
}

// viewPolled is a view the poll-lock holder fetched for the shared cache.
type viewPolled struct {
	view         prView
	name         string
	page         gh.PRPage
	stackPRs     []gh.PR
	stackParents map[int]int
	err          error
	pausedUntil  time.Time
}

// navigatorWatchTick checks the shared navigator cache for a write by another
// process.
type navigatorWatchTick struct{ seq int }

// navigatorChanged carries the navigator cache as it was last written.
type navigatorChanged struct {
	modTime time.Time
	cache   gh.NavigatorCache
}

type currentBranchPRLoaded struct {
	pr  gh.PR
	err error
	// stateOnly marks a refresh-triggered lookup: it updates what the list
	// knows about the branch's PR without moving the user to another tab or
	// disturbing the selection.
	stateOnly bool
}

// prPreviewDue fires when the preview debounce for a PR-list row elapses.
type prPreviewDue struct{ number int }

type prPreviewLoaded struct {
	generation uint64
	number     int
	pr         gh.PR
	err        error
}

type remoteRefsLoaded struct {
	generation uint64
	number     int
	prURL      string
	headRef    string
	headOID    string
	base       string
	diffBase   string
	// cached marks refs resolved from the listed OIDs without fetching. The
	// fetch result that follows still decides the snapshot check.
	cached bool
	err    error
}

type remoteCommitsLoaded struct {
	generation uint64
	number     int
	commits    []git.Commit
	err        error
}

type remoteConflictsLoaded struct {
	generation uint64
	number     int
	readiness  git.MergeReadiness
	err        error
}

type remoteFilesLoaded struct {
	generation uint64
	number     int
	files      []git.ChangedFile
	stats      git.ChangeStats
	err        error
}

type localPollTick struct{ generation uint64 }

type localStatePolled struct {
	generation uint64
	state      git.LocalState
	err        error
}

type localBranchReloaded struct {
	generation uint64
	next       *Model
	err        error
}

type ciPollTick struct {
	generation uint64
	number     int
}

type ciPolled struct {
	generation uint64
	pr         gh.PR
	err        error
}

type githubMetadataRefreshed struct {
	generation uint64
	pr         gh.PR
	err        error
}

type githubConversationRefreshed struct {
	generation        uint64
	number            int
	comments          []gh.Comment
	activities        []gh.Activity
	reviews           []gh.Review
	reviewComments    []gh.ReviewThreadComment
	err               error
	commentsErr       error
	activitiesErr     error
	reviewsErr        error
	reviewCommentsErr error
	// background marks a poll-triggered reload, which must not take over the
	// status line or end a refresh the user started.
	background bool
}

// prListPollTick refreshes the PR list while it is on screen. seq names the
// wait it ends: a reload by hand starts a new wait, and the tick of the one it
// replaced is dropped.
type prListPollTick struct{ seq int }

type publishDone struct {
	// head and cachePath name the target the publish started on.
	head      string
	cachePath string
	result    publish.Result
	err       error
}

type browserDone struct {
	err    error
	copied bool
}

type navigatorCacheSaved struct {
	err error
}

type cacheSaved struct {
	err error
}

// saveCacheCmd persists an isolated branch-cache snapshot off the Update goroutine.
func (m Model) saveCacheCmd(path string, cache gh.Cache) tea.Cmd {
	if path == "" {
		return nil
	}
	cache = cache.Clone()
	save := m.cacheWrites.prepare(path, func() error { return gh.SaveCache(path, cache) })
	return func() tea.Msg {
		return cacheSaved{err: save()}
	}
}

type baseResolved struct {
	local                                *localData
	localStore                           *store.Store
	err                                  error
	generation                           uint64
	prURL                                string
	base, diffBase, headRev, reviewRange string
	events                               []event.Event
	eventsOK                             bool
	commits                              []git.Commit
	remoteCommits                        []git.Commit
	files                                []git.ChangedFile
	stats                                git.ChangeStats
	localHeadOID                         string
	revisionRelation                     git.RevisionRelation
	revisionAhead, revisionBehind        int
	publishedCommits                     int
	localDiverged                        bool
	readiness                            git.MergeReadiness
	readinessErr                         error
	readinessOK                          bool
	localFingerprint                     string
	dirty                                bool
	worktree                             git.WorktreeSummary
	snapshotOK                           bool
}

// saveNavigatorCacheCmd persists the navigator cache off the Update goroutine.
// The clone happens here, on the Update goroutine, so the write never races
// with later handler mutations; only failures produce a message.
func (m Model) saveNavigatorCacheCmd(path string, navigator gh.NavigatorCache) tea.Cmd {
	if path == "" {
		return nil
	}
	snapshot := navigator.Clone()
	save := m.cacheWrites.prepare(path, func() error { return gh.SaveNavigatorCache(path, snapshot) })
	return func() tea.Msg {
		if err := save(); err != nil {
			return navigatorCacheSaved{err: err}
		}
		return nil
	}
}

type checkoutReloaded struct {
	generation uint64
	number     int
	next       *Model
	err        error
}

type reviewSubmitted struct {
	generation uint64
	draftPath  string
	draft      gh.ReviewDraft
	event      gh.ReviewEvent
	err        error
}

type prStatusDone struct {
	pr     gh.PR
	target string
	err    error
}

type prActionDone struct {
	action prAction
	pr     gh.PR
	number int
	err    error
}

type diffRendered struct {
	generation       uint64
	key, output, raw string
	err              error
}

// conversationWarmed reports that warmConversation rendered jobs into the
// markdown cache.
type conversationWarmed struct {
	jobs []markdownJob
}

type richBodiesLoaded struct {
	key    [sha256.Size]byte
	bodies map[string]string
}

type avatarColorsLoaded struct {
	key    [sha256.Size]byte
	colors map[string]string
}

type listAvatarColorsLoaded struct {
	generation uint64
	colors     map[string]string
}

// localData is everything loadLocalData gathers off the Update goroutine; the
// git subprocesses involved froze the UI when run inside a message handler.
type localData struct {
	warning                                                                          string
	commitsErr, filesErr, statsErr, headErr, snapshotErr, revisionErr, conclusionErr error
	cache                                                                            gh.Cache
	base                                                                             string
	diffBase                                                                         string
	headRev                                                                          string
	reviewRange                                                                      string
	events                                                                           []event.Event
	commits                                                                          []git.Commit
	remoteCommits                                                                    []git.Commit
	files                                                                            []git.ChangedFile
	stats                                                                            git.ChangeStats
	localHeadOID                                                                     string
	localFingerprint                                                                 string
	revisionRelation                                                                 git.RevisionRelation
	revisionAhead                                                                    int
	revisionBehind                                                                   int
	publishedCommits                                                                 int
	localDiverged                                                                    bool
	dirty                                                                            bool
	worktree                                                                         git.WorktreeSummary
	incomplete                                                                       bool
	conclusion                                                                       string
	mergeReadiness                                                                   git.MergeReadiness
	mergeReadinessErr                                                                error
}

type localLoaded struct {
	refresh    bool
	generation uint64
	st         *store.Store
	data       localData
	err        error
}
