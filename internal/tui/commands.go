// Asynchronous tea.Cmd constructors that run work off the Update goroutine.
package tui

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/shonenm/live-pr/v2/internal/clipboard"
	"github.com/shonenm/live-pr/v2/internal/debugtime"
	"github.com/shonenm/live-pr/v2/internal/event"
	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	"github.com/shonenm/live-pr/v2/internal/prfilter"
	"github.com/shonenm/live-pr/v2/internal/prtemplate"
	"github.com/shonenm/live-pr/v2/internal/richcontent"
	"github.com/shonenm/live-pr/v2/internal/store"
	"github.com/shonenm/live-pr/v2/internal/timeline"
)

// startLocalLoad gathers local detail in a Cmd and applies it on localLoaded.
func (m *Model) startLocalLoad(st *store.Store, cache gh.Cache, hintedPR *gh.PR) tea.Cmd {
	m.cancelCIPoll()
	cache = cache.Clone()
	m.targetGeneration++
	generation := m.targetGeneration
	m.refreshing = true
	var hint *gh.PR
	if hintedPR != nil {
		pr := *hintedPR
		hint = &pr
	}
	return func() tea.Msg {
		data, err := loadLocalData(st, cache, hint, "")
		return localLoaded{generation: generation, st: st, data: data, err: err}
	}
}

// loadLocal is the synchronous variant for startup, before the UI runs.
func (m *Model) loadLocal(st *store.Store, cache gh.Cache, hintedPR *gh.PR) error {
	m.targetGeneration++
	data, err := loadLocalData(st, cache, hintedPR, "")
	if err != nil {
		return err
	}
	m.applyLocal(st, data)
	return nil
}

func loadLocalData(st *store.Store, cache gh.Cache, hintedPR *gh.PR, base string) (localData, error) {
	if done := debugtime.Start("tui local hydration"); done != nil {
		defer done()
	}
	if err := st.Ensure(); err != nil {
		return localData{}, err
	}
	if err := prtemplate.Seed(st); err != nil {
		return localData{}, err
	}
	if cache.PR == nil && hintedPR != nil && hintedPR.Number > 0 {
		pr := *hintedPR
		cache.PR = &pr
	}
	if base == "" {
		base = cache.Base(git.DefaultBase())
	}
	base = git.ResolveBase(base)
	diffBase, headRev, reviewRange := localReviewRange(base, cache.PR, "HEAD", false)
	fileHead := ""
	if publishedReviewHead(cache.PR) != "" {
		fileHead = headRev
	}
	// The scans below are independent once the range is known. Run one after
	// another, hydration cost the sum of some twenty git spawns.
	var (
		wg               sync.WaitGroup
		events           []event.Event
		commits          []git.Commit
		remoteCommits    []git.Commit
		files            []git.ChangedFile
		stats            git.ChangeStats
		localHeadOID     string
		localSnapshot    git.LocalSnapshot
		revisionRelation git.RevisionRelation
		publishedCommits int
		localDiverged    bool
		revisionAhead    int
		revisionBehind   int
		mergeReadiness   git.MergeReadiness

		syncErr, eventsErr, commitErr, fileErr, statsErr error
		headErr, snapshotErr, revisionErr                error
		mergeReadinessErr                                error
	)
	wg.Go(func() {
		_, syncErr = timeline.SyncCommits(st.Timeline(), diffBase)
		events, eventsErr = event.Load(st.Timeline())
	})
	wg.Go(func() {
		commits, commitErr = git.Commits(diffBase)
		revisionRelation, publishedCommits, localDiverged, remoteCommits = commitSections(diffBase, commits, cache.PR)
		if cache.PR != nil && cache.PR.HeadRefOID != "" {
			revisionAhead, revisionBehind, revisionErr = git.RevisionDistance("HEAD", cache.PR.HeadRefOID)
			if revisionErr != nil {
				revisionRelation = git.RevisionUnknown
			}
		}
	})
	wg.Go(func() { files, fileErr = git.ChangedFilesRange(diffBase, fileHead) })
	wg.Go(func() { stats, statsErr = git.DiffStats(diffBase, fileHead) })
	wg.Go(func() { localHeadOID, headErr = git.Revision("HEAD") })
	wg.Go(func() { localSnapshot, snapshotErr = git.CurrentLocalSnapshot() })
	wg.Go(func() { mergeReadiness, mergeReadinessErr = git.CheckMergeReadiness(base, "HEAD") })
	wg.Wait()
	if eventsErr != nil {
		return localData{}, eventsErr
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].TS < events[j].TS })
	if len(files) > stats.Files {
		stats.Files = len(files)
	}
	if snapshotErr == nil && localSnapshot.State.Branch != st.Branch {
		return localData{}, fmt.Errorf("checkout changed during local load: %s → %s", st.Branch, localSnapshot.State.Branch)
	}
	worktree := localSnapshot.Worktree
	dirty := worktree.Total() > 0
	conclusion, conclusionErr := os.ReadFile(st.Conclusion())
	if errors.Is(conclusionErr, os.ErrNotExist) {
		conclusionErr = nil
	}
	var warnings []string
	for _, failure := range []struct {
		name string
		err  error
	}{
		{"timeline sync", syncErr}, {"commits", commitErr}, {"files", fileErr},
		{"diff statistics", statsErr}, {"HEAD", headErr}, {"worktree", snapshotErr},
		{"revision distance", revisionErr}, {"conclusion", conclusionErr},
	} {
		if failure.err != nil {
			warnings = append(warnings, failure.name+": "+failure.err.Error())
		}
	}
	if cache.Warning != "" {
		warnings = append(warnings, cache.Warning)
	}
	return localData{
		cache:            cache,
		base:             base,
		diffBase:         diffBase,
		headRev:          headRev,
		reviewRange:      reviewRange,
		events:           events,
		commits:          commits,
		remoteCommits:    remoteCommits,
		files:            files,
		stats:            stats,
		localHeadOID:     localHeadOID,
		localFingerprint: localSnapshot.State.Fingerprint,
		revisionRelation: revisionRelation,
		revisionAhead:    revisionAhead,
		revisionBehind:   revisionBehind,
		publishedCommits: publishedCommits,
		localDiverged:    localDiverged,
		dirty:            dirty,
		worktree:         worktree,
		incomplete:       len(warnings) > 0,
		warning:          strings.Join(warnings, "; "),
		commitsErr:       commitErr, filesErr: fileErr, statsErr: statsErr,
		headErr: headErr, snapshotErr: snapshotErr, revisionErr: revisionErr, conclusionErr: conclusionErr,
		conclusion:        string(conclusion),
		mergeReadiness:    mergeReadiness,
		mergeReadinessErr: mergeReadinessErr,
	}, nil
}

func fetchPRList(client githubClient, generation uint64, key, query, cursor string, appendPage bool, minCount int) tea.Cmd {
	return func() tea.Msg {
		page, err := client.SearchPRs(query, cursor)
		// Replace a refreshed list only after recovering its loaded range.
		// Publishing the first page alone drops cross-page stack parents.
		for err == nil && !appendPage && page.PageInfo.HasNextPage && len(page.PRs) < minCount {
			var next gh.PRPage
			next, err = client.SearchPRs(query, page.PageInfo.EndCursor)
			if err == nil {
				page.PRs = appendUniquePRs(page.PRs, next.PRs)
				page.TotalCount, page.PageInfo = next.TotalCount, next.PageInfo
			}
		}
		var pausedUntil time.Time
		if gh.IsRateLimited(err) {
			pausedUntil = client.RateLimitReset()
			if pausedUntil.IsZero() {
				pausedUntil = time.Now().Add(rateLimitPause)
			}
		}
		return prListRefreshed{generation: generation, key: key, appendPage: appendPage, page: page, err: err, pausedUntil: pausedUntil}
	}
}

// fetchCurrentBranchPRState re-checks the branch's PR purely to refresh what
// the list believes about it.
func fetchCurrentBranchPRState(client githubClient, head string) tea.Cmd {
	return func() tea.Msg {
		msg, _ := fetchCurrentBranchPR(client, head)().(currentBranchPRLoaded)
		msg.stateOnly = true
		return msg
	}
}

func fetchCurrentBranchPR(client githubClient, head string) tea.Cmd {
	return func() tea.Msg {
		pr, err := client.FindForHead(head)
		return currentBranchPRLoaded{pr: pr, err: err}
	}
}

func fetchPRPreview(client githubClient, number int, generation uint64) tea.Cmd {
	return func() tea.Msg {
		pr, err := client.FindPreview(number)
		return prPreviewLoaded{generation: generation, number: number, pr: pr, err: err}
	}
}

func fetchGitHub(client githubClient, head string, number int, generation uint64) tea.Cmd {
	if number == 0 {
		// Resolve the branch once and feed both halves from it: looking it up
		// per half doubled every gh pr list call.
		return func() tea.Msg {
			pr, err := client.FindForHead(head)
			metadata := func() tea.Msg { return githubMetadataRefreshed{generation: generation, pr: pr, err: err} }
			if err != nil {
				return tea.BatchMsg{metadata, func() tea.Msg { return githubConversationRefreshed{generation: generation, err: err} }}
			}
			return tea.BatchMsg{metadata, fetchConversation(client, pr.Number, generation)}
		}
	}
	metadata := func() tea.Msg {
		pr, err := client.FindPreview(number)
		return githubMetadataRefreshed{generation: generation, pr: pr, err: err}
	}
	return tea.Batch(metadata, fetchConversation(client, number, generation))
}

const (
	localPollInterval      = 2 * time.Second
	prListPollInterval     = time.Minute
	rateLimitPause         = 5 * time.Minute // when GitHub does not say how long
	navigatorWatchInterval = 2 * time.Second
)

// scheduleNavigatorWatch runs for the whole session, like the PR list poll.
func scheduleNavigatorWatch(seq int) tea.Cmd {
	cmd, _ := schedulePoll(navigatorWatchInterval, navigatorWatchTick{seq: seq})
	return cmd
}

// schedulePRListPoll runs for the whole session: the tick reschedules itself
// and refreshes only while the list is on screen.
func schedulePRListPoll(seq int) tea.Cmd {
	cmd, _ := schedulePoll(prListPollInterval, prListPollTick{seq: seq})
	return cmd
}

type pollTimers struct {
	local context.CancelFunc
	ci    context.CancelFunc
}

func schedulePoll(delay time.Duration, msg tea.Msg) (tea.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	return func() tea.Msg {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			return msg
		case <-ctx.Done():
			return nil
		}
	}, cancel
}

func scheduleLocalPoll(generation uint64) (tea.Cmd, context.CancelFunc) {
	return schedulePoll(localPollInterval, localPollTick{generation: generation})
}

func pollLocalState(generation uint64) tea.Cmd {
	return func() tea.Msg {
		// The poll only observes checkouts, so it asks for the branch alone
		// instead of scanning and hashing the worktree every two seconds.
		branch, err := git.CurrentBranch()
		return localStatePolled{generation: generation, state: git.LocalState{Branch: branch}, err: err}
	}
}

func (m *Model) nextLocalPoll() tea.Cmd {
	if m.pollTimers == nil {
		m.pollTimers = &pollTimers{}
	}
	if m.pollTimers.local != nil {
		m.pollTimers.local()
	}
	m.pollTimers.local = nil
	cmd, cancel := scheduleLocalPoll(m.localGeneration)
	m.pollTimers.local = cancel
	return cmd
}

func ciPollDelay(failures int) time.Duration {
	return 15 * time.Second * time.Duration(1<<min(max(failures, 0), 3))
}

func scheduleCIPoll(generation uint64, number, failures int) (tea.Cmd, context.CancelFunc) {
	return schedulePoll(ciPollDelay(failures), ciPollTick{generation: generation, number: number})
}

func (m *Model) nextCIPoll() tea.Cmd {
	if m.pollTimers == nil {
		m.pollTimers = &pollTimers{}
	}
	if m.pollTimers.ci != nil {
		m.pollTimers.ci()
	}
	m.pollTimers.ci = nil
	if m.screen == detailScreen && m.cache.PR != nil && m.detailMode() == modeLive && (m.cache.PR.State == "" || strings.EqualFold(m.cache.PR.State, "OPEN")) {
		cmd, cancel := scheduleCIPoll(m.targetGeneration, m.cache.PR.Number, m.ciPollFailures)
		m.pollTimers.ci = cancel
		return cmd
	}
	return nil
}

// pollableCI reports whether a PR's checks are still worth polling. Only an
// open PR can change them; a sparse row with no state yet is given the
// benefit of the doubt.
func pollableCI(pr gh.PR) bool {
	if pr.State != "" && !strings.EqualFold(pr.State, "OPEN") {
		return false
	}
	return prfilter.CIHealth(pr) == "pending"
}

func pollCI(client githubClient, generation uint64, number int) tea.Cmd {
	return func() tea.Msg {
		pr, err := client.FindChecks(number)
		return ciPolled{generation: generation, pr: pr, err: err}
	}
}

func richContentKey(width int, pr *gh.PR, comments []gh.Comment, activities []gh.Activity) [sha256.Size]byte {
	h := sha256.New()
	var buffer [1024]byte
	write := func(value string) {
		for len(value) > 0 {
			n := copy(buffer[:], value)
			_, _ = h.Write(buffer[:n])
			value = value[n:]
		}
		_, _ = h.Write([]byte{0})
	}
	// Stream fields without allocating a concatenated copy of every body.
	// Width still invalidates rendered mermaid on resize.
	write(strconv.Itoa(width))
	if pr != nil {
		write(pr.Author.Login)
		write(pr.Author.AvatarURL)
		write(pr.Body)
	}
	for _, comment := range comments {
		write(comment.User.Login)
		write(comment.User.AvatarURL)
		write(comment.Body)
	}
	for _, activity := range activities {
		write(activity.Actor.Login)
		write(activity.Actor.AvatarURL)
	}
	var key [sha256.Size]byte
	h.Sum(key[:0])
	return key
}

func loadAvatarColors(avatars map[string]string) map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	colors := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for login, avatarURL := range avatars {
		if login == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if avatarURL == "" {
				avatarURL = "https://avatars.githubusercontent.com/" + login
			}
			if color, err := richcontent.AvatarColorContext(ctx, avatarURL); err == nil {
				mu.Lock()
				colors[login] = color
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return colors
}

func loadListAvatarColors(generation uint64, prs []gh.PR) tea.Cmd {
	avatars := map[string]string{}
	for _, pr := range prs {
		avatars[pr.Author.Login] = pr.Author.AvatarURL
		for _, comment := range pr.Conversation {
			avatars[comment.Author.Login] = comment.Author.AvatarURL
		}
		for _, user := range pr.Assignees {
			avatars[user.Login] = user.AvatarURL
		}
		for _, user := range pr.ReviewRequests {
			avatars[user.Login] = user.AvatarURL
		}
	}
	return func() tea.Msg {
		return listAvatarColorsLoaded{generation: generation, colors: loadAvatarColors(avatars)}
	}
}

// dispatchRichContent dispatches mermaid rendering and avatar resolution only
// when the content key (bodies + width) changed since the last dispatch:
// refreshes with unchanged conversations re-rendered every diagram and
// re-downloaded every avatar otherwise. It records the dispatched key on
// m.detailView.lastRichContentKey — a mutation, not a pure Cmd builder — so
// callers must keep the receiver they invoked it on.
func (m *Model) dispatchRichContent() tea.Cmd {
	width := m.list.Width() - 7
	if width <= 0 {
		// Init can run before the first WindowSizeMsg; rendering mermaid at a
		// negative width wastes the work and caches garbage.
		return nil
	}
	key := richContentKey(width, m.cache.PR, m.cache.Comments, m.cache.Activities)
	if key == m.detailView.lastRichContentKey {
		return nil
	}
	m.detailView.lastRichContentKey = key
	cached := m.detailView.richBodies
	if m.detailView.richContentWidth != width {
		cached = nil
		m.detailView.richContentWidth = width
	}
	resolved := make(map[string]bool, len(m.avatarColors))
	for login := range m.avatarColors {
		resolved[login] = true
	}
	return loadRichContent(width, m.cache.PR, m.cache.Comments, m.cache.Activities, resolved, cached)
}

func loadRichContent(width int, pr *gh.PR, comments []gh.Comment, activities []gh.Activity, resolved map[string]bool, cached map[string]string) tea.Cmd {
	key := richContentKey(width, pr, comments, activities)
	bodies := make([]string, 0, len(comments)+1)
	avatars := map[string]string{}
	if pr != nil {
		bodies = append(bodies, pr.Body)
		avatars[pr.Author.Login] = pr.Author.AvatarURL
	}
	for _, comment := range comments {
		bodies = append(bodies, comment.Body)
		avatars[comment.User.Login] = comment.User.AvatarURL
	}
	for _, activity := range activities {
		avatars[activity.Actor.Login] = activity.Actor.AvatarURL
	}
	for login := range resolved {
		delete(avatars, login)
	}
	return tea.Batch(
		func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results := make(map[string]string, len(cached))
			for _, body := range bodies {
				if rendered, ok := cached[body]; ok {
					results[body] = rendered
					continue
				}
				rendered := map[string]string{}
				for _, source := range richcontent.MermaidSources(body) {
					if len(rendered) >= 32 {
						break
					}
					if diagram, err := richcontent.RenderMermaidContext(ctx, source, width); err == nil {
						rendered[source] = diagram
					}
				}
				// Bodies without mermaid come back unchanged: storing them
				// would key the map by their full text for a value that is
				// the same text again. richBody falls back to the raw body
				// on a miss, so only rewritten bodies are kept.
				if replaced := richcontent.ReplaceMermaid(body, rendered); replaced != body {
					results[body] = replaced
				}
			}
			return richBodiesLoaded{key: key, bodies: results}
		},
		func() tea.Msg {
			return avatarColorsLoaded{key: key, colors: loadAvatarColors(avatars)}
		},
	)
}

func remoteSnapshotError(metadataOID, fetchedOID string) error {
	if metadataOID == "" || fetchedOID == "" || strings.EqualFold(metadataOID, fetchedOID) {
		return nil
	}
	return fmt.Errorf("PR head changed during refresh (%s != %s); retry", shortSHA(metadataOID), shortSHA(fetchedOID))
}

func fetchConversation(client githubClient, number int, generation uint64) tea.Cmd {
	return func() tea.Msg {
		loaded := client.LoadConversation(number)
		return githubConversationRefreshed{generation: generation, number: number, comments: loaded.Comments, activities: loaded.Activities, reviews: loaded.Reviews, reviewComments: loaded.ReviewComments, commentsErr: loaded.CommentsErr, activitiesErr: loaded.ActivitiesErr, reviewsErr: loaded.ReviewsErr, reviewCommentsErr: loaded.ReviewCommentsErr}
	}
}

// pollConversation reloads the conversation after the CI poll saw the PR's
// updatedAt move: a comment, review, or label change.
func pollConversation(client githubClient, number int, generation uint64) tea.Cmd {
	fetch := fetchConversation(client, number, generation)
	return func() tea.Msg {
		msg := fetch().(githubConversationRefreshed)
		msg.background = true
		return msg
	}
}

func fetchRemotePR(client githubClient, pr gh.PR, generation uint64) tea.Cmd {
	metadata := func() tea.Msg {
		fresh, err := client.FindPreview(pr.Number)
		return githubMetadataRefreshed{generation: generation, pr: fresh, err: err}
	}
	refs := func() tea.Msg {
		headRef, headOID, err := git.FetchPull(pr.Number, pr.BaseRefName)
		return remoteRefsLoaded{generation: generation, number: pr.Number, prURL: pr.URL, headRef: headRef, headOID: headOID, base: git.ResolveBase(pr.BaseRefName), diffBase: remoteReviewBase(pr), err: err}
	}
	// No CI poll here: the preview above already carries statusCheckRollup,
	// and the conversation result starts the poll timer.
	return tea.Batch(metadata, fetchConversation(client, pr.Number, generation), refs, cachedRemoteRefs(pr, generation))
}

// cachedRemoteRefs starts the review from the listed head and base when both
// commits are already local, so the reviewer does not wait on the network
// fetch. Without them it delivers nothing and the fetch result starts it.
func cachedRemoteRefs(pr gh.PR, generation uint64) tea.Cmd {
	if pr.HeadRefOID == "" || pr.BaseRefOID == "" {
		return nil
	}
	return func() tea.Msg {
		existing, err := git.ExistingCommits([]string{pr.HeadRefOID, pr.BaseRefOID})
		if err != nil || !existing[pr.HeadRefOID] || !existing[pr.BaseRefOID] {
			return nil
		}
		return remoteRefsLoaded{generation: generation, number: pr.Number, prURL: pr.URL, headRef: pr.HeadRefOID, headOID: pr.HeadRefOID, base: git.ResolveBase(pr.BaseRefName), diffBase: pr.BaseRefOID, cached: true}
	}
}

func fetchRemoteCommits(number int, generation uint64, diffBase, headRef string) tea.Cmd {
	return func() tea.Msg {
		commits, err := git.CommitsRange(diffBase, headRef)
		return remoteCommitsLoaded{generation: generation, number: number, commits: commits, err: err}
	}
}

func fetchRemoteConflicts(number int, generation uint64, base, headRef string) tea.Cmd {
	return func() tea.Msg {
		readiness, err := git.CheckMergeReadiness(base, headRef)
		return remoteConflictsLoaded{generation: generation, number: number, readiness: readiness, err: err}
	}
}

func fetchRemoteFiles(number int, generation uint64, diffBase, headRef string) tea.Cmd {
	return func() tea.Msg {
		files, err := git.ChangedFilesRange(diffBase, headRef)
		stats, statsErr := git.DiffStats(diffBase, headRef)
		if err == nil {
			err = statsErr
		}
		return remoteFilesLoaded{generation: generation, number: number, files: files, stats: stats, err: err}
	}
}

func browserCommand(url string) *exec.Cmd {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url)
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return exec.Command("xdg-open", url)
	}
}

func copyToClipboard(text string) error { return clipboard.Write(text) }
