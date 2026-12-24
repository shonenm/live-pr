package tui

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/shonenm/live-pr/v2/internal/embeddedterm"
	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
	"github.com/shonenm/live-pr/v2/internal/prfilter"
	"github.com/shonenm/live-pr/v2/internal/publish"
	"github.com/shonenm/live-pr/v2/internal/store"
)

func TestTMUXColorProfileDetectsClientFeatures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tmux    string
		profile colorprofile.Profile
		query   bool
	}{
		{"tmux 256 colors", "/tmp/tmux-1000/default,123,0", colorprofile.ANSI256, true},
		{"tmux 16 colors", "/tmp/tmux-1000/default,123,0", colorprofile.ANSI, true},
		{"already truecolor", "/tmp/tmux-1000/default,123,0", colorprofile.TrueColor, false},
		{"no color", "/tmp/tmux-1000/default,123,0", colorprofile.ASCII, false},
		{"no tty", "/tmp/tmux-1000/default,123,0", colorprofile.NoTTY, false},
		{"outside tmux", "", colorprofile.ANSI256, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX", tc.tmux)
			for _, modal := range []bool{false, true} {
				m := testModel()
				if modal {
					m.overlay = viewManagerOverlay{}
				}
				_, cmd := m.Update(tea.ColorProfileMsg{Profile: tc.profile})
				if tc.tmux != "" && tc.profile == colorprofile.TrueColor {
					if cmd == nil || !reflect.DeepEqual(cmd(), tea.ClearScreen()) {
						t.Fatal("TrueColor must repaint previously downsampled cells")
					}
					continue
				}
				if !tc.query {
					if cmd != nil {
						t.Fatalf("modal=%v: unexpected capability query", modal)
					}
					continue
				}
				if cmd == nil {
					t.Fatalf("modal=%v: missing capability query", modal)
				}
				// The command is exercised separately with a fake tmux, never
				// against the developer's running server.
			}
		})
	}
}

func TestDetectTMUXTrueColor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake executable")
	}
	for _, tc := range []struct {
		name, features, pane string
		fail, wantRGB        bool
	}{
		{"RGB feature without terminfo flags", "bpaste,RGB,title", "%42", false, true},
		{"RGB only", "RGB", "", false, true},
		{"256 colors", "bpaste,title", "%42", false, false},
		{"no attached client", "", "%42", false, false},
		{"not an exact feature", "notRGB", "%42", false, false},
		{"command failure", "RGB", "%42", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("TMUX_PANE", tc.pane)
			script := "#!/bin/sh\n[ \"$1\" = display-message ] && [ \"$2\" = -p ] || exit 1\nshift 2\n"
			if tc.pane != "" {
				script += "[ \"$1\" = -t ] && [ \"$2\" = \"$TMUX_PANE\" ] || exit 1\nshift 2\n"
			}
			script += "[ \"$#\" = 1 ] && [ \"$1\" = '#{client_termfeatures}' ] || exit 1\n"
			script += "printf '%s\\n' '" + tc.features + "'\n"
			if tc.fail {
				script += "exit 1\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMUX", "/tmp/tmux-1000/default,123,0")
			_, probe := testModel().Update(tea.ColorProfileMsg{Profile: colorprofile.ANSI256})
			if probe == nil {
				t.Fatal("missing tmux feature probe")
			}
			msg := probe()
			if !tc.wantRGB {
				if msg != nil {
					t.Fatalf("unexpected upgrade: %#v", msg)
				}
				return
			}
			if got, ok := msg.(tea.ColorProfileMsg); !ok || got.Profile != colorprofile.TrueColor {
				t.Fatalf("expected TrueColor, got %#v", msg)
			}
			// Applying the successful detection repaints, without another probe.
			if _, cmd := testModel().Update(msg); cmd == nil || !reflect.DeepEqual(cmd(), tea.ClearScreen()) {
				t.Fatal("TrueColor update must clear the downsampled screen")
			}
		})
	}
}

func TestCurrentBranchResolutionKeepsLocalOrShowsMergedPR(t *testing.T) {
	m := testModel()
	m.screen, m.prList.view = prListScreen, assignedView
	m.currentBranch, m.defaultBranch = "feature/x", "main"
	m.localAvailable, m.autoOpenCurrent = true, true
	m.navigatorPath = filepath.Join(t.TempDir(), "prs.json")

	u, _ := m.Update(currentBranchPRLoaded{err: gh.ErrPRNotFound})
	m = u.(Model)
	if len(m.prList.open) != 1 || m.prList.open[0].Number != 0 || m.prList.open[0].HeadRefName != "feature/x" {
		t.Fatalf("empty branch local PR = %#v", m.prList.open)
	}

	m.autoOpenCurrent = false
	u, _ = m.Update(currentBranchPRLoaded{pr: gh.PR{Number: 9, State: "MERGED", HeadRefName: "feature/x"}})
	m = u.(Model)
	if m.localAvailable || m.prList.view != closedPRsView || m.prList.state != closedPRListState || len(m.prList.open) != 1 || m.prList.open[0].Number != 9 {
		t.Fatalf("merged branch PR = local:%v view:%v state:%v prs:%#v", m.localAvailable, m.prList.view, m.prList.state, m.prList.open)
	}
}

// A PR closed on GitHub used to sit in the open list forever: the list keeps
// injecting the checked-out branch's PR, whose cached state only refreshed on
// the detail screen.
// The CI poll is the only thing that runs while live-pr sits idle. It used to
// push its cached copy of the PR back into the list wholesale, reverting a
// merged row to open until the next manual reload.
// Merge and close used to only refetch, and GitHub often still answers with
// the old state right afterwards — so nothing visibly changed until a manual
// reload. The outcome now lands immediately, everywhere the PR is shown.
func TestMergeAndCloseApplyWithoutAReload(t *testing.T) {
	pr := gh.PR{Number: 12, State: "OPEN", HeadRefName: "feature", Title: "x"}

	// List screen: the merged PR leaves the open page at once.
	m := testModel()
	m.screen, m.prList.view, m.prList.state = prListScreen, allPRsView, openPRListState
	m.navigator = gh.NewNavigatorCache()
	m.navigatorPath = filepath.Join(t.TempDir(), "prs.json")
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	m.prList.pages = map[string]prPageState{m.prList.activePage: {prs: []gh.PR{pr}, total: 1, loaded: true, fresh: true}}
	m.navigator.PRs = []gh.PR{pr}
	u, _ := m.Update(prActionDone{action: mergePR, pr: pr, number: 12})
	m = u.(Model)
	for _, listed := range m.prList.open {
		if listed.Number == 12 {
			t.Fatalf("merged PR still on the open list: %#v", m.prList.open)
		}
	}
	if m.navigator.PRs[0].State != "MERGED" {
		t.Fatalf("navigator state = %q", m.navigator.PRs[0].State)
	}

	// Detail screen: the header state flips without leaving the screen.
	d := testModel()
	d.screen = detailScreen
	shown := pr
	d.cache = gh.NewCache("feature")
	d.cache.PR = &shown
	u, _ = d.Update(prActionDone{action: closePR, pr: shown, number: 12})
	if got := u.(Model).cache.PR.State; got != "CLOSED" {
		t.Fatalf("detail state after close = %q", got)
	}
}

func TestCIPollDoesNotRevertAMergedPR(t *testing.T) {
	m := testModel()
	m.screen, m.detailView.active = detailScreen, conversationTab
	m.currentBranch = "feature"
	m.navigator = gh.NewNavigatorCache()
	stale := gh.PR{Number: 12, State: "OPEN", HeadRefName: "feature", HeadRefOID: "abc",
		Checks: []gh.PRCheck{{Name: "test", Status: "IN_PROGRESS"}}, PreviewLoaded: true}
	m.cache = gh.NewCache("feature")
	m.cache.PR = &stale
	merged := stale
	merged.State = "MERGED"
	m.navigator.PRs = []gh.PR{merged}

	u, cmd := m.Update(ciPolled{generation: m.targetGeneration, pr: gh.PR{
		Number: 12, State: "MERGED", HeadRefOID: "abc",
		Checks: []gh.PRCheck{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}},
	}})
	m = u.(Model)
	if m.navigator.PRs[0].State != "MERGED" || m.cache.PR.State != "MERGED" {
		t.Fatalf("poll reverted the state: navigator=%q cache=%q", m.navigator.PRs[0].State, m.cache.PR.State)
	}
	if len(m.cache.PR.Checks) != 1 || m.cache.PR.Checks[0].Conclusion != "SUCCESS" {
		t.Fatalf("poll dropped the checks it fetched: %#v", m.cache.PR.Checks)
	}
	// Nothing left to watch, so the poll stops rather than looping forever.
	if cmd != nil && pollableCI(*m.cache.PR) {
		t.Fatal("kept polling a merged PR")
	}
	if pollableCI(gh.PR{State: "CLOSED", Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}}) {
		t.Fatal("a closed PR is still considered pollable")
	}
	if !pollableCI(gh.PR{State: "OPEN", Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}}) {
		t.Fatal("an open PR with pending checks must stay pollable")
	}
}

func TestListRowReplacesPreviewedLineCounts(t *testing.T) {
	previewed := gh.PR{Number: 7, Body: "body", Additions: 1, Deletions: 1, ChangedFiles: 1, PreviewLoaded: true}
	row := gh.PR{Number: 7, Additions: 20, Deletions: 5, ChangedFiles: 3}
	got := appendUniquePRs([]gh.PR{previewed}, []gh.PR{row})[0]
	if got.Additions != 20 || got.Deletions != 5 || got.ChangedFiles != 3 || got.Body != "body" {
		t.Fatalf("merged row = %#v", got)
	}
}

func TestClosedBranchPRLeavesTheOpenList(t *testing.T) {
	m := testModel()
	m.screen, m.prList.view, m.prList.state = prListScreen, allPRsView, openPRListState
	m.currentBranch, m.viewerLogin = "feature", "me"
	m.navigator = gh.NewNavigatorCache()
	m.navigatorPath = filepath.Join(t.TempDir(), "prs.json")
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	stale := gh.PR{Number: 1, State: "OPEN", HeadRefName: "feature", Title: "closed upstream"}
	m.cache = gh.NewCache("feature")
	m.cache.PR = &stale
	m.prList.pages = map[string]prPageState{m.prList.activePage: {
		prs: []gh.PR{{Number: 2, State: "OPEN", Title: "other"}}, total: 1, loaded: true, fresh: true,
	}}
	m.applyPRFilters(0)
	if len(m.prList.open) != 2 {
		t.Fatalf("setup: expected the stale PR to be listed, got %#v", m.prList.open)
	}

	// The refresh-triggered lookup reports it closed: it leaves the open list
	// without dragging the user to the closed tab or moving the selection.
	m.prList.cursor = 1
	u, _ := m.Update(currentBranchPRLoaded{pr: gh.PR{Number: 1, State: "CLOSED", HeadRefName: "feature"}, stateOnly: true})
	m = u.(Model)
	if m.prList.view != allPRsView {
		t.Fatalf("refresh switched to view %d", m.prList.view)
	}
	for _, pr := range m.prList.open {
		if pr.Number == 1 {
			t.Fatalf("closed PR still listed: %#v", m.prList.open)
		}
	}
	if m.cache.PR.State != "CLOSED" {
		t.Fatalf("cached state = %q", m.cache.PR.State)
	}

	// A list page carrying a newer state reconciles the cache the same way.
	reopened := testModel()
	reopened.screen, reopened.prList.view, reopened.prList.state = prListScreen, allPRsView, openPRListState
	reopened.currentBranch = "feature"
	reopened.navigator = gh.NewNavigatorCache()
	reopened.navigatorPath = filepath.Join(t.TempDir(), "prs.json")
	reopened.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	draft := gh.PR{Number: 1, State: "OPEN", IsDraft: false, HeadRefName: "feature"}
	reopened.cache = gh.NewCache("feature")
	reopened.cache.PR = &draft
	u, _ = reopened.Update(prListRefreshed{key: reopened.prList.activePage, page: gh.PRPage{PRs: []gh.PR{{Number: 1, State: "OPEN", IsDraft: true, HeadRefName: "feature"}}, TotalCount: 1}})
	if got := u.(Model).cache.PR; !got.IsDraft {
		t.Fatalf("list page did not refresh the cached PR: %#v", got)
	}
}

func TestRefreshOnDefaultBranchDoesNotInventLocalPR(t *testing.T) {
	m := testModel()
	m.screen, m.prList.view, m.prList.state = prListScreen, allPRsView, openPRListState
	m.currentBranch, m.defaultBranch = "main", "main"
	m.navigator = gh.NewNavigatorCache()
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	m.cache = gh.NewCache("main")
	m.prList.pages = map[string]prPageState{m.prList.activePage: {
		prs: []gh.PR{{Number: 2, State: "OPEN", Title: "other"}}, total: 1, loaded: true, fresh: true,
	}}

	// The refresh-triggered lookup finds no PR for main: that must not
	// mark the default branch as local work with a synthetic PR row.
	u, _ := m.Update(currentBranchPRLoaded{err: gh.ErrPRNotFound, stateOnly: true})
	m = u.(Model)
	if m.localAvailable {
		t.Fatal("default branch marked as an unpublished local PR")
	}
	for _, pr := range m.prList.open {
		if pr.State == "LOCAL" {
			t.Fatalf("synthetic Local PR row injected: %#v", m.prList.open)
		}
	}
}

func TestPRListRefreshAssociatesCurrentLocalBranch(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	m.currentBranch = "feature/x"
	m.localAvailable = true
	m.prList.generation = 1
	m.navigatorPath = filepath.Join(t.TempDir(), "prs.json")
	pr := gh.PR{Number: 8, HeadRefName: "feature/x", BaseRefName: "main", State: "OPEN", HeadRefOID: "head"}
	u, _ := m.Update(prListRefreshed{generation: 1, key: m.prList.activePage, page: gh.PRPage{ViewerLogin: "me", PRs: []gh.PR{pr}, TotalCount: 1}})
	m = u.(Model)
	if m.cache.PR == nil || m.cache.PR.Number != 8 || m.localAvailable {
		t.Fatalf("current PR association = cache:%#v local:%v", m.cache.PR, m.localAvailable)
	}
}

func TestLocalOnlyFilterContinuesUntilVisiblePage(t *testing.T) {
	m := testModel()
	m.screen, m.prList.view, m.prList.state = prListScreen, allPRsView, openPRListState
	m.prList.filterQuery = "ci:failed"
	m.prList.activePage = prPageKey(allPRsView, openPRListState, m.prList.filterQuery)
	m.prList.pages = map[string]prPageState{m.prList.activePage: {loading: true}}
	m.navigatorPath = filepath.Join(t.TempDir(), "navigator.json")
	u, cmd := m.Update(prListRefreshed{
		key: m.prList.activePage,
		page: gh.PRPage{
			PRs:        []gh.PR{{Number: 1, CheckRollupState: "SUCCESS"}},
			TotalCount: 2,
			PageInfo:   gh.PageInfo{HasNextPage: true, EndCursor: "C1"},
		},
	})
	m = u.(Model)
	if cmd == nil || len(m.prList.open) != 0 || !m.prList.pages[m.prList.activePage].loading {
		t.Fatalf("local filter did not continue: visible=%#v page=%#v", m.prList.open, m.prList.pages[m.prList.activePage])
	}
}

func TestLazyPreviewKeepsCurrentPRSelection(t *testing.T) {
	m := testModel()
	m.screen, m.prList.generation = prListScreen, 1
	m.navigator.PRs = []gh.PR{{Number: 1, State: "OPEN"}, {Number: 2, State: "OPEN"}}
	m.applyPRFilters(0)
	m.prList.restorePRSelection(2)
	u, _ := m.Update(prPreviewLoaded{generation: 1, number: 1, pr: gh.PR{Number: 1, State: "OPEN", PreviewLoaded: true}})
	m = u.(Model)
	if m.prList.selectedPRNumber() != 2 {
		t.Fatalf("lazy preview moved selection to PR #%d", m.prList.selectedPRNumber())
	}
}

func TestPRListRefreshPreservesCacheAndSelection(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.currentBranch = "main"
	m.defaultBranch = "main"
	m.navigatorPath = filepath.Join(t.TempDir(), "github-prs.json")
	m.navigator = gh.NewNavigatorCache()
	m.prList.open = []gh.PR{{Number: 1}, {Number: 2}}
	m.prList.cursor = 1
	u, _ := m.Update(prListRefreshed{err: errors.New("offline")})
	m = u.(Model)
	if len(m.prList.open) != 2 || m.prList.cursor != 1 {
		t.Fatalf("failed refresh lost cache/selection: prs=%v cursor=%d", m.prList.open, m.prList.cursor)
	}
	u, _ = m.Update(prListRefreshed{page: gh.PRPage{PRs: []gh.PR{{Number: 2}, {Number: 3}}, TotalCount: 2}})
	m = u.(Model)
	if len(m.prList.open) != 2 || m.prList.open[m.prList.cursor].Number != 2 {
		t.Fatalf("successful refresh lost selection: prs=%v cursor=%d", m.prList.open, m.prList.cursor)
	}
	// Persisting rides an async Cmd; run it here to check the payload.
	if msg := m.saveNavigatorCacheCmd(m.navigatorPath, m.navigator)(); msg != nil {
		t.Fatalf("navigator save failed: %#v", msg)
	}
	cached, err := gh.LoadNavigatorCache(m.navigatorPath)
	if err != nil || len(cached.PRs) != 2 {
		t.Fatalf("navigator cache not saved: %#v err=%v", cached, err)
	}
}

func TestPRListRefreshFailureNamesSetupProblems(t *testing.T) {
	m := testModel()
	m.navigator.FetchedAt = time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	authErr := errors.New("gh pr list: exit status 4: To get started with GitHub CLI, please run:  gh auth login")
	u, _ := m.Update(prListRefreshed{err: authErr})
	m = u.(Model)
	if strings.Contains(m.githubStatus, "Offline") || !strings.Contains(m.githubStatus, "gh auth login") {
		t.Fatalf("auth failure reported as offline: %q", m.githubStatus)
	}
	for _, want := range []string{"showing cached PR list", "cached 2h ago", "r retry"} {
		if !strings.Contains(m.githubStatus, want) {
			t.Fatalf("offline status missing %q: %q", want, m.githubStatus)
		}
	}
}

func TestLocalGitHubFailureKeepsReviewAndShowsRecoveryHint(t *testing.T) {
	m := testModel()
	m.screen, m.remote = detailScreen, false
	m.cache.FetchedAt = time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339)
	u, _ := m.Update(githubConversationRefreshed{generation: m.targetGeneration, err: errors.New("network unavailable")})
	status := u.(Model).githubStatus
	for _, want := range []string{"Offline", "showing cached conversation", "cached 30m ago", "r retry"} {
		if !strings.Contains(status, want) {
			t.Fatalf("recovery status missing %q: %q", want, status)
		}
	}
}

func TestStalePRListGenerationKeepsCurrentRequestLoading(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.prList.generation = 2
	m.prList.refreshing = true
	m.prList.activePage = "active"
	m.prList.pages = map[string]prPageState{"active": {loading: true, loaded: true, hasNext: true, endCursor: "C1"}}

	u, cmd := m.Update(prListRefreshed{generation: 1, key: "active", appendPage: true})
	m = u.(Model)
	if cmd != nil || !m.prList.refreshing || !m.prList.pages["active"].loading {
		t.Fatalf("stale generation canceled current request: refreshing=%v page=%#v cmd=%v", m.prList.refreshing, m.prList.pages["active"], cmd)
	}
}

func TestStalePRListRefreshCannotRestoreMergedPR(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.prList.generation = 2
	m.prList.refreshing = true
	m.prList.activePage = "new"
	m.prList.pages = map[string]prPageState{"old": {loading: true}}
	m.prList.open = []gh.PR{{Number: 2}}
	u, cmd := m.Update(prListRefreshed{generation: 1, key: "old", page: gh.PRPage{PRs: []gh.PR{{Number: 1}}, TotalCount: 1}})
	m = u.(Model)
	if cmd != nil || len(m.prList.open) != 1 || m.prList.open[0].Number != 2 || !m.prList.refreshing || m.prList.pages["old"].loading {
		t.Fatalf("stale PR list applied: prs=%v refreshing=%v old=%#v cmd=%v", m.prList.open, m.prList.refreshing, m.prList.pages["old"], cmd)
	}
}

func TestPRListMergeCompletionRefreshesAndReportsErrors(t *testing.T) {
	m := testModel()
	m.screen, m.overlay = prListScreen, prActionOverlay{action: mergePR, pr: gh.PR{Number: 14}, running: true}
	u, cmd := m.Update(prActionDone{action: mergePR, number: 14})
	m = u.(Model)
	if cmd == nil || !m.prList.refreshing || m.notice != "Merge submitted for PR #14" || m.prActionRunning() != noPRAction {
		t.Fatalf("merge completion = refreshing:%v notice:%q running:%v cmd:%v", m.prList.refreshing, m.notice, m.prActionRunning(), cmd)
	}

	m.overlay = prActionOverlay{action: mergePR, pr: gh.PR{Number: 15}, running: true}
	u, cmd = m.Update(prActionDone{action: mergePR, number: 15, err: errors.New("blocked")})
	m = u.(Model)
	if cmd != nil || !strings.Contains(m.status, "PR #15") || !strings.Contains(m.status, "blocked") {
		t.Fatalf("merge error = status:%q cmd:%v", m.status, cmd)
	}
}

func TestPRListCloseCompletionRefreshes(t *testing.T) {
	m := testModel()
	m.screen, m.overlay = prListScreen, prActionOverlay{action: closePR, pr: gh.PR{Number: 14}, running: true}
	u, cmd := m.Update(prActionDone{action: closePR, number: 14})
	m = u.(Model)
	if cmd == nil || !m.prList.refreshing || m.notice != "Closed PR #14" || m.prActionRunning() != noPRAction {
		t.Fatalf("close completion = refreshing:%v notice:%q running:%v cmd:%v", m.prList.refreshing, m.notice, m.prActionRunning(), cmd)
	}
}

func TestCheckoutReloadEpochRejectsPreCheckoutMessages(t *testing.T) {
	old := testModel()
	old.targetGeneration = 7
	old.prList.generation = 5
	next := testModel()
	next.advanceAsyncGenerations(old)
	next.cache.PR = &gh.PR{Number: 2}
	next.prList.open = []gh.PR{{Number: 2}}
	u, _ := next.Update(githubMetadataRefreshed{generation: 7, pr: gh.PR{Number: 1}})
	next = u.(Model)
	if next.cache.PR == nil || next.cache.PR.Number != 2 {
		t.Fatalf("pre-checkout remote result replaced target: %#v", next.cache.PR)
	}
	u, _ = next.Update(prListRefreshed{generation: 5, page: gh.PRPage{PRs: []gh.PR{{Number: 1}}, TotalCount: 1}})
	next = u.(Model)
	if len(next.prList.open) != 1 || next.prList.open[0].Number != 2 {
		t.Fatalf("pre-checkout PR list result replaced list: %#v", next.prList.open)
	}
	next.detailView.diffCache = map[string]string{"same-range": "new branch"}
	u, _ = next.Update(diffRendered{generation: 7, key: "same-range", output: "old branch"})
	next = u.(Model)
	if next.detailView.diffCache["same-range"] != "new branch" {
		t.Fatalf("pre-checkout diff replaced new branch: %#v", next.detailView.diffCache)
	}
}

func TestStaleLocalAndPublishResultsCannotReplaceTarget(t *testing.T) {
	m := testModel()
	m.targetGeneration = 2
	m.currentBranch = "feature"
	m.cache.PR = &gh.PR{Number: 2, HeadRefName: "feature"}
	u, _ := m.Update(githubMetadataRefreshed{generation: 1, pr: gh.PR{Number: 1, HeadRefName: "feature"}})
	m = u.(Model)
	if m.cache.PR == nil || m.cache.PR.Number != 2 {
		t.Fatalf("stale local refresh replaced target: %#v", m.cache.PR)
	}
	m.publishing = true
	u, _ = m.Update(publishDone{head: "other", result: publish.Result{PR: gh.PR{Number: 1}}})
	m = u.(Model)
	if m.cache.PR == nil || m.cache.PR.Number != 2 {
		t.Fatalf("stale publish replaced target: %#v", m.cache.PR)
	}
}

func TestStaleRemoteResultCannotReplaceNewTarget(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.currentBranch = "main"
	m.prList.open = []gh.PR{
		{Number: 1, Title: "A", HeadRefName: "a", BaseRefName: "main"},
		{Number: 2, Title: "B", HeadRefName: "b", BaseRefName: "main"},
	}
	m.navigator.PRs = append([]gh.PR(nil), m.prList.open...)
	u, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	m = u.(Model)
	u, _ = m.Update(keyPress("enter"))
	m = completePRSelection(u.(Model))
	generationA := m.targetGeneration
	m.autoOpenCurrent = true
	u, _ = m.Update(keyPress("b"))
	m = u.(Model)
	if m.autoOpenCurrent {
		t.Fatal("explicit PR-list navigation must disable startup auto-open")
	}
	m.prList.restorePRSelection(2)
	u, _ = m.Update(keyPress("enter"))
	m = completePRSelection(u.(Model))
	if m.cache.PR == nil || m.cache.PR.Number != 2 {
		t.Fatalf("target B not opened: %#v", m.cache.PR)
	}
	u, _ = m.Update(remoteRefsLoaded{generation: generationA, number: 1, headRef: "HEAD"})
	m = u.(Model)
	if m.cache.PR == nil || m.cache.PR.Number != 2 || m.diffTerminal != nil {
		t.Fatalf("stale A replaced B: %#v terminal=%v", m.cache.PR, m.diffTerminal)
	}
}

func TestRemoteRefsPointCodeDiffAtFetchedHeadOID(t *testing.T) {
	m := testModel()
	m.remote, m.refreshing, m.targetGeneration = true, true, 5
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "abc123"}
	m.remoteRefreshGeneration, m.remoteRefreshMetadataOID = 5, "abc123"

	u, _ := m.Update(remoteRefsLoaded{
		generation: 5, number: 12,
		headRef: "refs/live-pr/pulls/12/head", headOID: "abc123",
		base: "main", diffBase: "baseoid",
	})
	m = u.(Model)
	if m.detailView.headRev != "abc123" || m.detailView.reviewRange != "baseoid...abc123" {
		t.Fatalf("codediff range = head:%q range:%q", m.detailView.headRev, m.detailView.reviewRange)
	}

	u, _ = m.Update(remoteRefsLoaded{
		generation: 5, number: 12,
		headRef: "refs/live-pr/pulls/12/head",
		base:    "main", diffBase: "baseoid",
	})
	m = u.(Model)
	if m.detailView.headRev != "refs/live-pr/pulls/12/head" || m.detailView.reviewRange != "baseoid...refs/live-pr/pulls/12/head" {
		t.Fatalf("empty oid fallback = head:%q range:%q", m.detailView.headRev, m.detailView.reviewRange)
	}
}

func TestRemoteSectionsApplyIndependentlyAfterRefs(t *testing.T) {
	m := testModel()
	m.remote, m.refreshing, m.targetGeneration = true, true, 5
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head"}
	m.remoteRefreshGeneration, m.remoteRefreshMetadataOID = 5, "head"
	initialFiles := len(m.detailView.files)

	u, cmd := m.Update(remoteRefsLoaded{generation: 5, number: 12, headRef: "refs/live-pr/12", headOID: "head", base: "main", diffBase: "base"})
	m = u.(Model)
	if cmd == nil || m.remoteSectionsPending != 3 || m.detailView.headRev != "head" || m.detailView.reviewRange != "base...head" {
		t.Fatalf("refs phase = pending:%d head:%q range:%q cmd:%v", m.remoteSectionsPending, m.detailView.headRev, m.detailView.reviewRange, cmd)
	}

	u, _ = m.Update(remoteCommitsLoaded{generation: 5, number: 12, commits: []git.Commit{{SHA: "abc"}}})
	m = u.(Model)
	if !m.refreshing || m.remoteSectionsPending != 2 || len(m.detailView.commits) != 1 || len(m.detailView.files) != initialFiles {
		t.Fatalf("commits phase = pending:%d commits:%#v files:%#v", m.remoteSectionsPending, m.detailView.commits, m.detailView.files)
	}
	u, _ = m.Update(remoteConflictsLoaded{generation: 5, number: 12, readiness: git.MergeReadiness{Behind: 2}})
	m = u.(Model)
	if !m.refreshing || m.remoteSectionsPending != 1 || m.detailView.mergeReadiness.Behind != 2 {
		t.Fatalf("conflicts phase = pending:%d readiness:%#v", m.remoteSectionsPending, m.detailView.mergeReadiness)
	}
	u, _ = m.Update(remoteFilesLoaded{generation: 5, number: 12, files: []git.ChangedFile{{Path: "a.go"}}})
	m = u.(Model)
	if m.refreshing || m.remoteSectionsPending != 0 || len(m.detailView.files) != 1 {
		t.Fatalf("files phase = refreshing:%v pending:%d files:%#v", m.refreshing, m.remoteSectionsPending, m.detailView.files)
	}
}

func TestConflictDisplayUsesLatestMetadataRegardlessOfCompletionOrder(t *testing.T) {
	for _, transition := range []struct {
		old, fresh   string
		wantConflict bool
	}{
		{old: "CONFLICTING", fresh: "MERGEABLE", wantConflict: false},
		{old: "MERGEABLE", fresh: "CONFLICTING", wantConflict: true},
	} {
		for _, metadataFirst := range []bool{false, true} {
			order := "conflicts-first"
			if metadataFirst {
				order = "metadata-first"
			}
			t.Run(transition.old+"-to-"+transition.fresh+"/"+order, func(t *testing.T) {
				m := testModel()
				m.remote, m.refreshing, m.targetGeneration, m.remoteSectionsPending = true, true, 7, 1
				m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head", Mergeable: transition.old, State: "OPEN"}
				m.remoteRefreshGeneration, m.remoteRefreshMetadataOID, m.remoteRefreshReferenceOID = 7, "head", "head"
				metadata := githubMetadataRefreshed{generation: 7, pr: gh.PR{Number: 12, HeadRefOID: "head", Mergeable: transition.fresh, State: "OPEN"}}
				conflicts := remoteConflictsLoaded{generation: 7, number: 12}

				if metadataFirst {
					m, _ = m.handleGitHubMetadataRefreshed(metadata)
					m, _ = m.handleRemoteConflictsLoaded(conflicts)
				} else {
					m, _ = m.handleRemoteConflictsLoaded(conflicts)
					m, _ = m.handleGitHubMetadataRefreshed(metadata)
				}

				view, _ := m.buildConflicts()
				gotConflict := strings.Contains(view, "GitHub reports conflicts")
				if gotConflict != transition.wantConflict || (!transition.wantConflict && !strings.Contains(view, "no conflicting files")) {
					t.Fatalf("latest metadata=%s, git=%#v, view=%q", m.cache.PR.Mergeable, m.detailView.gitMergeReadiness, view)
				}
			})
		}
	}
}

func TestConflictDisplayPreservesGitFilesAndUnavailableState(t *testing.T) {
	m := testModel()
	m.remote, m.targetGeneration = true, 4
	m.cache.PR = &gh.PR{Number: 7, HeadRefOID: "head", Mergeable: "CONFLICTING"}
	m.remoteRefreshGeneration, m.remoteRefreshMetadataOID, m.remoteRefreshReferenceOID = 4, "head", "head"

	m, _ = m.handleRemoteConflictsLoaded(remoteConflictsLoaded{
		generation: 4,
		number:     7,
		readiness:  git.MergeReadiness{Behind: 2, ConflictFiles: []string{"real-conflict.go"}},
	})
	m, _ = m.handleGitHubMetadataRefreshed(githubMetadataRefreshed{
		generation: 4,
		pr:         gh.PR{Number: 7, HeadRefOID: "head", Mergeable: "MERGEABLE"},
	})
	view, _ := m.buildConflicts()
	if !strings.Contains(view, "real-conflict.go") || strings.Contains(view, "GitHub reports conflicts") {
		t.Fatalf("Git conflict files were replaced: source=%#v view=%q", m.detailView.gitMergeReadiness, view)
	}

	unavailable := errors.New("merge readiness unavailable")
	m.setGitMergeReadiness(git.MergeReadiness{}, unavailable)
	m, _ = m.handleGitHubMetadataRefreshed(githubMetadataRefreshed{
		generation: 4,
		pr:         gh.PR{Number: 7, HeadRefOID: "head", Mergeable: "UNKNOWN"},
	})
	view, _ = m.buildConflicts()
	if !errors.Is(m.detailView.mergeReadinessErr, unavailable) || !strings.Contains(view, "conflict status unavailable") || strings.Contains(view, "no conflicting files") {
		t.Fatalf("unavailable readiness became clean: err=%v view=%q", m.detailView.mergeReadinessErr, view)
	}
}

func TestRemoteRefsStartTerminalBeforeSections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("embedded PTY is not supported on Windows")
	}
	m := testModel()
	m.root, m.diffCommand = t.TempDir(), "cat"
	m.remote, m.refreshing, m.targetGeneration = true, true, 5
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head"}
	m.remoteRefreshGeneration, m.remoteRefreshMetadataOID = 5, "head"

	u, _ := m.Update(remoteRefsLoaded{generation: 5, number: 12, headRef: "refs/live-pr/12", headOID: "head", base: "main", diffBase: "base"})
	m = u.(Model)
	defer m.close()
	if m.diffTerminal == nil || strings.Contains(m.diffTerminal.View(80, 5), "Starting CodeDiff") {
		t.Fatal("the reviewer waited for the commit, file, and conflict scans")
	}
	if m.remoteSectionsPending != 3 || !m.refreshing {
		t.Fatalf("sections still load after the reviewer: pending=%d refreshing=%v", m.remoteSectionsPending, m.refreshing)
	}
	for _, msg := range []tea.Msg{
		remoteCommitsLoaded{generation: 5, number: 12, commits: []git.Commit{{SHA: "abc"}}},
		remoteConflictsLoaded{generation: 5, number: 12, readiness: git.MergeReadiness{Behind: 2}},
		remoteFilesLoaded{generation: 5, number: 12, files: []git.ChangedFile{{Path: "a.go"}}},
	} {
		u, _ = m.Update(msg)
		m = u.(Model)
	}
	if m.refreshing || m.remoteSectionsPending != 0 {
		t.Fatalf("sections did not complete: pending=%d refreshing=%v", m.remoteSectionsPending, m.refreshing)
	}
	if cmd := m.diffTerminal.Init(); cmd != nil {
		t.Fatal("terminal startup was not idempotently completed")
	}
}

func TestRemoteSectionCompletionRejectsStaleAndWrongPRResults(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("embedded PTY is not supported on Windows")
	}
	m := testModel()
	m.root, m.diffCommand = t.TempDir(), "cat"
	m.remote, m.refreshing, m.targetGeneration, m.remoteSectionsPending = true, true, 5, 3
	m.cache.PR = &gh.PR{Number: 12}
	m.diffTerminal = embeddedterm.New(m.diffCommand, m.root, nil)
	defer m.close()

	for _, msg := range []tea.Msg{
		remoteCommitsLoaded{generation: 4, number: 12},
		remoteConflictsLoaded{generation: 5, number: 13},
		remoteFilesLoaded{generation: 4, number: 13},
	} {
		u, cmd := m.Update(msg)
		m = u.(Model)
		if cmd != nil || m.remoteSectionsPending != 3 || !strings.Contains(m.diffTerminal.View(80, 5), "Starting CodeDiff") {
			t.Fatalf("irrelevant result changed lifecycle: pending=%d cmd=%v view=%q", m.remoteSectionsPending, cmd, m.diffTerminal.View(80, 5))
		}
	}
}

func TestRemoteSectionErrorsCompleteAndPreserveCachedData(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("embedded PTY is not supported on Windows")
	}
	m := testModel()
	m.root, m.diffCommand = t.TempDir(), "cat"
	m.remote, m.refreshing, m.targetGeneration, m.remoteSectionsPending = true, true, 5, 3
	m.cache.PR = &gh.PR{Number: 12}
	m.detailView.commits = []git.Commit{{SHA: "cached"}}
	m.detailView.files = []git.ChangedFile{{Path: "cached.go"}}
	m.detailView.mergeReadiness = git.MergeReadiness{Behind: 7}
	m.diffTerminal = embeddedterm.New(m.diffCommand, m.root, nil)
	defer m.close()

	for _, msg := range []tea.Msg{
		remoteFilesLoaded{generation: 5, number: 12, err: errors.New("files failed")},
		remoteCommitsLoaded{generation: 5, number: 12, err: errors.New("commits failed")},
		remoteConflictsLoaded{generation: 5, number: 12, err: errors.New("conflicts failed")},
	} {
		u, _ := m.Update(msg)
		m = u.(Model)
	}
	if m.refreshing || m.remoteSectionsPending != 0 {
		t.Fatalf("error lifecycle incomplete: refreshing=%v pending=%d", m.refreshing, m.remoteSectionsPending)
	}
	if m.detailView.commits[0].SHA != "cached" || m.detailView.files[0].Path != "cached.go" || m.detailView.mergeReadiness.Behind != 7 || m.detailView.mergeReadinessErr == nil {
		t.Fatalf("errors replaced cached data: commits=%#v files=%#v readiness=%#v err=%v", m.detailView.commits, m.detailView.files, m.detailView.mergeReadiness, m.detailView.mergeReadinessErr)
	}
}

func TestLocalSectionsApplyIndependently(t *testing.T) {
	m := testModel()
	m.remote, m.refreshing, m.targetGeneration, m.remoteSectionsPending = false, true, 6, 3
	m.cache.PR = &gh.PR{Number: 4}

	u, _ := m.Update(remoteFilesLoaded{generation: 6, number: 4, files: []git.ChangedFile{{Path: "local.go"}}})
	m = u.(Model)
	if !m.refreshing || m.remoteSectionsPending != 2 || len(m.detailView.files) != 1 || m.detailView.files[0].Path != "local.go" {
		t.Fatalf("local files phase = refreshing:%v pending:%d files:%#v", m.refreshing, m.remoteSectionsPending, m.detailView.files)
	}
	u, _ = m.Update(remoteCommitsLoaded{generation: 6, number: 4, commits: []git.Commit{{SHA: "local"}}})
	m = u.(Model)
	u, _ = m.Update(remoteConflictsLoaded{generation: 6, number: 4, readiness: git.MergeReadiness{Behind: 1}})
	m = u.(Model)
	if m.refreshing || m.remoteSectionsPending != 0 || len(m.detailView.commits) != 1 || m.detailView.mergeReadiness.Behind != 1 {
		t.Fatalf("local sections complete = refreshing:%v pending:%d commits:%#v readiness:%#v", m.refreshing, m.remoteSectionsPending, m.detailView.commits, m.detailView.mergeReadiness)
	}
}

func TestRemoteSnapshotMismatchPreservesCurrentDetail(t *testing.T) {
	m := testModel()
	m.screen, m.remote, m.targetGeneration, m.refreshing = detailScreen, true, 3, true
	old := gh.PR{Number: 14, Title: "old", HeadRefOID: "old"}
	m.cache.PR, m.detailView.headRev, m.detailView.title = &old, "old-ref", "old"
	m.detailView.commits = []git.Commit{{SHA: "old"}}
	// Metadata reported one head, the fetched ref another.
	m.remoteRefreshGeneration, m.remoteRefreshMetadataOID = 3, "new"
	u, _ := m.Update(remoteRefsLoaded{generation: 3, number: 14, headRef: "new-ref", headOID: "newer"})
	m = u.(Model)
	if m.refreshing || m.cache.PR.Title != "old" || m.detailView.headRev != "old-ref" || m.detailView.commits[0].SHA != "old" || !strings.Contains(m.githubStatus, "retry required") {
		t.Fatalf("mismatch applied: pr=%#v head=%q commits=%#v status=%q", m.cache.PR, m.detailView.headRev, m.detailView.commits, m.githubStatus)
	}
}

func TestLocalRefreshKeepsGitMetadataAuthoritative(t *testing.T) {
	m := testModel()
	m.localStats = git.ChangeStats{Files: 3, Additions: 12, Deletions: 4}
	m.detailView.commits = []git.Commit{{SHA: "abc1234", Date: "2026-08-29T10:00", Subject: "local subject"}}
	pr := gh.PR{Number: 9, HeadRefName: m.currentBranch, Additions: 999, Deletions: 999, ChangedFiles: 999,
		Commits: []gh.PRCommit{{OID: "abc123456789", CommittedDate: "remote", MessageHeadline: "remote subject", CheckRollupState: "SUCCESS"}}}
	u, _ := m.Update(githubMetadataRefreshed{generation: m.targetGeneration, pr: pr})
	got := u.(Model).cache.PR
	if got == nil || got.Additions != 12 || got.Deletions != 4 || got.ChangedFiles != 3 || got.CommitCount != 1 || got.Commits[0].CommittedDate != "2026-08-29T10:00" || got.Commits[0].MessageHeadline != "local subject" || got.Commits[0].CheckRollupState != "SUCCESS" {
		t.Fatalf("local Git metadata was not authoritative: %#v", got)
	}
}

func TestLocalRefreshRejectsSameNamedFork(t *testing.T) {
	m := testModel()
	m.currentBranch = "feature"
	m.cachePath = filepath.Join(t.TempDir(), "github.json")
	u, _ := m.Update(githubMetadataRefreshed{pr: gh.PR{Number: 9, HeadRefName: "feature", IsCrossRepository: true}})
	m = u.(Model)
	if m.cache.PR != nil || !strings.Contains(m.githubStatus, "Local only") {
		t.Fatalf("same-named fork bound as local PR: cache=%#v status=%q", m.cache.PR, m.githubStatus)
	}
}

func TestEmptyLocalPRStaysOpenAfterGitHubLookup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	st := store.ForBranch(root, "feature")
	if err := st.Ensure(); err != nil {
		t.Fatal(err)
	}
	m := testModel()
	m.screen = detailScreen
	m.root, m.currentBranch, m.defaultBranch = root, "feature", "main"
	m.timelinePath, m.cachePath = st.Timeline(), st.GitHubCache()
	m.detailView.files = nil

	u, _ := m.Update(githubMetadataRefreshed{err: gh.ErrPRNotFound})
	m = u.(Model)
	if m.screen != detailScreen || !m.localAvailable {
		t.Fatalf("empty explicitly opened Local PR was closed: screen=%v local=%v", m.screen, m.localAvailable)
	}
}

func TestGitHubRefreshIsExplicitAfterStartup(t *testing.T) {
	m := testModel()
	m.cachePath = filepath.Join(t.TempDir(), "github.json")
	m.cache = gh.NewCache(m.detailView.head)
	u, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = u.(Model)
	m.cache.LastPublishedManagedBodyHash = "published-hash"
	m.refreshing = false
	if m.Init() == nil {
		t.Fatal("opening the TUI should schedule one background refresh")
	}

	u, cmd := m.Update(keyPress("r"))
	m = u.(Model)
	if cmd == nil || !m.refreshing {
		t.Fatal("r should start one GitHub refresh")
	}
	if _, duplicate := m.Update(keyPress("r")); duplicate != nil {
		t.Fatal("r must not start a second in-flight refresh")
	}

	u, _ = m.Update(githubMetadataRefreshed{generation: m.targetGeneration, pr: gh.PR{Number: 9, State: "OPEN", Body: "remotely edited"}})
	m = u.(Model)
	if m.cache.PR == nil || m.cache.PR.Number != 9 {
		t.Fatalf("refresh result not cached: %#v", m.cache)
	}
	if m.cache.LastPublishedManagedBodyHash != "published-hash" {
		t.Fatal("refresh must not move the last-published conflict baseline")
	}
	if !strings.Contains(m.viewContent(), "#9 open") {
		t.Fatal("cached PR metadata should be visible in the header")
	}

	u, _ = m.Update(githubMetadataRefreshed{generation: m.targetGeneration, err: gh.ErrPRNotFound})
	m = u.(Model)
	if m.cache.LastPublishedManagedBodyHash != "published-hash" {
		t.Fatal("a pull-only refresh must preserve the publish baseline when no open PR is found")
	}
}

func TestApplyLocalGitMetadataMatchesCommitsBySHA(t *testing.T) {
	m := testModel()
	m.localStats = git.ChangeStats{Additions: 3, Deletions: 2, Files: 1}
	m.detailView.commits = []git.Commit{{SHA: "aaa111", Date: "2026-08-31", Subject: "local one"}, {SHA: "bbb222", Date: "2026-09-01", Subject: "local two"}}
	pr := m.applyLocalGitMetadata(gh.PR{Commits: []gh.PRCommit{{OID: "bbb222", MessageHeadline: "remote"}, {OID: "missing", MessageHeadline: "unchanged"}}})
	if pr.Additions != 3 || pr.Deletions != 2 || pr.ChangedFiles != 1 || pr.CommitCount != 2 || pr.Commits[0].MessageHeadline != "local two" || pr.Commits[0].CommittedDate != "2026-09-01" || pr.Commits[1].MessageHeadline != "unchanged" {
		t.Fatalf("local metadata = %#v", pr)
	}
}

func TestGitHubMetadataRefreshRendersBeforeConversation(t *testing.T) {
	m := testModel()
	m.cachePath = filepath.Join(t.TempDir(), "github.json")
	m.navigatorPath = filepath.Join(t.TempDir(), "navigator.json")
	m.targetGeneration, m.refreshing = 4, true
	m.cache.Comments = []gh.Comment{{ID: 1, Body: "cached"}}

	u, cmd := m.Update(githubMetadataRefreshed{generation: 4, pr: gh.PR{Number: 1, HeadRefName: m.currentBranch, Title: "fresh"}})
	m = u.(Model)
	if cmd == nil || !m.refreshing || m.cache.PR == nil || m.cache.PR.Title != "fresh" || len(m.cache.Comments) != 1 {
		t.Fatalf("metadata phase = refreshing:%v cache:%#v cmd:%v", m.refreshing, m.cache, cmd)
	}
	if !strings.Contains(m.githubStatus, "conversation loading") {
		t.Fatalf("metadata status = %q", m.githubStatus)
	}

	u, _ = m.Update(githubMetadataRefreshed{generation: 3, pr: gh.PR{Number: 1, HeadRefName: m.currentBranch, Title: "stale"}})
	if got := u.(Model).cache.PR.Title; got != "fresh" {
		t.Fatalf("stale metadata replaced current PR: %q", got)
	}
}

func TestGitHubMetadataRefreshRebuildsConversationDescription(t *testing.T) {
	m := testModel()
	m.remote, m.targetGeneration = true, 4
	m.cache.PR = &gh.PR{Number: 7, URL: "https://example.test/7", Title: "old", Body: "old body"}
	if items := m.conversationItems(); len(items) == 0 || items[0].pr == nil || items[0].pr.Body != "old body" {
		t.Fatalf("seed conversation = %#v", items)
	}

	u, _ := m.Update(githubMetadataRefreshed{
		generation: 4,
		pr:         gh.PR{Number: 7, URL: "https://example.test/7", Title: "fresh", Body: "fresh body"},
	})
	m = u.(Model)
	items := m.conversationItems()
	if len(items) == 0 || items[0].pr == nil || items[0].pr.Body != "fresh body" {
		t.Fatalf("metadata left stale conversation description: %#v", items)
	}
}

func TestRemoteGitHubMetadataRefreshMatchesExplicitPR(t *testing.T) {
	m := testModel()
	m.remote, m.refreshing, m.targetGeneration = true, true, 4
	m.cache.PR = &gh.PR{Number: 7, Title: "cached"}
	m.setGitMergeReadiness(git.MergeReadiness{}, nil)

	u, _ := m.Update(githubMetadataRefreshed{generation: 4, pr: gh.PR{Number: 7, Title: "fresh", Additions: 12, Mergeable: "CONFLICTING"}})
	m = u.(Model)
	if !m.refreshing || m.cache.PR.Title != "fresh" || m.cache.PR.Additions != 12 {
		t.Fatalf("remote metadata phase = refreshing:%v pr:%#v", m.refreshing, m.cache.PR)
	}

	for _, msg := range []githubMetadataRefreshed{
		{generation: 4, pr: gh.PR{Number: 8, Title: "wrong target", Mergeable: "MERGEABLE"}},
		{generation: 3, pr: gh.PR{Number: 7, Title: "stale", Mergeable: "MERGEABLE"}},
	} {
		u, _ = m.Update(msg)
		m = u.(Model)
	}
	view, _ := m.buildConflicts()
	if m.cache.PR.Title != "fresh" || !strings.Contains(view, "GitHub reports conflicts") {
		t.Fatalf("irrelevant metadata changed target: pr=%#v view=%q", m.cache.PR, view)
	}
}

func TestConversationRefreshAppliesWithoutReplacingMetadata(t *testing.T) {
	m := testModel()
	m.cachePath = filepath.Join(t.TempDir(), "github.json")
	m.targetGeneration, m.refreshing = 4, true
	m.cache.PR = &gh.PR{Number: 7, Title: "metadata"}

	u, cmd := m.Update(githubConversationRefreshed{generation: 4, number: 7, comments: []gh.Comment{{ID: 2}}, activities: []gh.Activity{{ID: 3}}})
	m = u.(Model)
	if cmd == nil || m.refreshing || m.cache.PR.Title != "metadata" || len(m.cache.Comments) != 1 || m.cache.Comments[0].ID != 2 || len(m.cache.Activities) != 1 {
		t.Fatalf("conversation phase = refreshing:%v cache:%#v cmd:%v", m.refreshing, m.cache, cmd)
	}
}

func TestCommentFailureKeepsCachedCommentsAndUpdatesPR(t *testing.T) {
	m := testModel()
	m.cachePath = filepath.Join(t.TempDir(), "github.json")
	m.cache.Comments = []gh.Comment{{ID: 1, Body: "cached"}}
	m.cache.Activities = []gh.Activity{{ID: 2, Event: "labeled"}}
	m.cache.PR = &gh.PR{Number: 9}
	u, _ := m.Update(githubConversationRefreshed{number: 9, commentsErr: errors.New("comments unavailable"), activitiesErr: errors.New("activity unavailable")})
	m = u.(Model)
	if m.cache.PR == nil || m.cache.PR.Number != 9 || len(m.cache.Comments) != 1 || len(m.cache.Activities) != 1 {
		t.Fatalf("partial refresh lost usable state: %#v", m.cache)
	}
	if !strings.Contains(m.githubStatus, "comments/activity stale") {
		t.Fatalf("missing partial-refresh status: %q", m.githubStatus)
	}
}

func TestRemoteDetailObservesCheckoutWithoutHydratingWorktreeChanges(t *testing.T) {
	m := testModel()
	m.screen, m.remote, m.currentBranch, m.localGeneration = detailScreen, true, "main", 4
	m.cache.PR = &gh.PR{Number: 9, HeadRefName: "feature"}
	next, cmd := m.handleLocalStatePolled(localStatePolled{generation: 4, state: git.LocalState{Branch: "main", Fingerprint: "new"}})
	if cmd == nil || !next.remote || next.refreshing || next.localReloading {
		t.Fatalf("remote worktree poll = remote:%v refreshing:%v local:%v cmd:%v", next.remote, next.refreshing, next.localReloading, cmd)
	}
	next, cmd = m.handleLocalStatePolled(localStatePolled{generation: 4, state: git.LocalState{Branch: "feature", Fingerprint: "new"}})
	if cmd == nil || !next.checkoutReloading {
		t.Fatal("remote detail missed an external checkout")
	}
}

func TestLocalStatePollReportsFailureAndRecovery(t *testing.T) {
	m := testModel()
	m.screen, m.currentBranch, m.localFingerprint, m.localGeneration = detailScreen, "feature", "same", 4
	failed, cmd := m.handleLocalStatePolled(localStatePolled{generation: 4, err: errors.New("git unavailable")})
	if cmd == nil || failed.localPollError == "" || !strings.Contains(failed.status, "git unavailable") {
		t.Fatalf("poll failure = %#v cmd=%v", failed, cmd)
	}
	failed.status = "publish: denied"
	repeated, _ := failed.handleLocalStatePolled(localStatePolled{generation: 4, err: errors.New("git unavailable")})
	if repeated.status != "publish: denied" {
		t.Fatalf("poll replaced operational error: %q", repeated.status)
	}
	recovered, _ := repeated.handleLocalStatePolled(localStatePolled{generation: 4, state: git.LocalState{Branch: "feature", Fingerprint: "same"}})
	if recovered.localPollError != "" || recovered.status != "publish: denied" || recovered.notice != "Local polling recovered" {
		t.Fatalf("poll recovery = error:%q status:%q notice:%q", recovered.localPollError, recovered.status, recovered.notice)
	}
}

func TestLocalStatePollDoesNotReloadOnFingerprintChange(t *testing.T) {
	m := testModel()
	m.screen, m.currentBranch, m.localFingerprint = detailScreen, "feature", "same"
	m.targetGeneration, m.localGeneration = 4, 4
	if unchanged, cmd := m.handleLocalStatePolled(localStatePolled{generation: 4, state: git.LocalState{Branch: "feature", Fingerprint: "same"}}); cmd == nil || unchanged.localReloading {
		t.Fatalf("unchanged local state = reloading:%v cmd:%v", unchanged.localReloading, cmd)
	}
	changed, cmd := m.handleLocalStatePolled(localStatePolled{generation: 4, state: git.LocalState{Branch: "feature", Fingerprint: "new"}})
	if cmd == nil || changed.localReloading || changed.refreshing || changed.targetGeneration != 4 {
		t.Fatalf("fingerprint change auto-reloaded local files: reloading:%v refreshing:%v generation:%d cmd:%v", changed.localReloading, changed.refreshing, changed.targetGeneration, cmd)
	}
}

func TestDetachedLocalLoadSkipsGitHub(t *testing.T) {
	m := testModel()
	m.screen, m.currentBranch, m.targetGeneration = detailScreen, "HEAD", 3
	st := store.ForBranch(t.TempDir(), "HEAD")
	data := localData{cache: gh.NewCache("HEAD"), base: "main", diffBase: "main", headRev: "HEAD", reviewRange: "main"}
	loaded, cmd := m.handleLocalLoaded(localLoaded{generation: 3, st: st, data: data})
	if cmd == nil || loaded.refreshing || loaded.githubStatus != "Local only · detached HEAD" {
		t.Fatalf("detached load = refreshing:%v status:%q cmd:%v", loaded.refreshing, loaded.githubStatus, cmd)
	}
}

func TestAutomaticLocalReloadPreservesNavigation(t *testing.T) {
	m := testModel()
	m.screen, m.targetGeneration, m.localReloading = detailScreen, 3, true
	m.detailView.active, m.detailView.focus = commitsTab, focusReview
	m.detailView.cursors[commitsTab], m.detailView.fileCursor = 1, 1
	st := store.ForBranch(t.TempDir(), "feature")
	data := localData{cache: gh.NewCache("feature"), base: "main", diffBase: "main", headRev: "HEAD", reviewRange: "main", localFingerprint: "new",
		commits: []git.Commit{{SHA: "one"}, {SHA: "two"}}, files: []git.ChangedFile{{Path: "a"}, {Path: "b"}}}
	reloaded, cmd := m.handleLocalLoaded(localLoaded{generation: 3, st: st, data: data})
	if cmd == nil || reloaded.localReloading || reloaded.refreshing || reloaded.detailView.active != commitsTab || reloaded.detailView.focus != focusReview || reloaded.detailView.cursors[commitsTab] != 1 || reloaded.detailView.fileCursor != 1 {
		t.Fatalf("local reload lost state: active=%v focus=%v cursor=%d file=%d reloading=%v refreshing=%v", reloaded.detailView.active, reloaded.detailView.focus, reloaded.detailView.cursors[commitsTab], reloaded.detailView.fileCursor, reloaded.localReloading, reloaded.refreshing)
	}
}

func TestLivePollingContinuesAfterTerminalCI(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	m.targetGeneration = 4
	m.localHeadOID, m.revisionRelation = "head", git.RevisionSynced
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head", PreviewLoaded: true, Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}}

	u, cmd := m.Update(ciPollTick{generation: 4, number: 12})
	m = u.(Model)
	if cmd == nil {
		t.Fatal("pending CI tick did not request fresh checks")
	}
	u, cmd = m.Update(ciPolled{generation: 4, pr: gh.PR{Number: 12, HeadRefOID: "head", PreviewLoaded: true, Checks: []gh.PRCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}}}})
	m = u.(Model)
	if cmd == nil || prfilter.CIHealth(*m.cache.PR) != "passed" || m.githubStatus != "GitHub: CI updated now" {
		t.Fatalf("completed CI = health:%s status:%q cmd:%v", prfilter.CIHealth(*m.cache.PR), m.githubStatus, cmd)
	}
	if _, stale := m.Update(ciPollTick{generation: 3, number: 12}); stale != nil {
		t.Fatal("stale CI tick started a request")
	}
}

func TestCIPollBackoffAndSuccessfulRefreshReset(t *testing.T) {
	m := testModel()
	m.screen, m.targetGeneration = detailScreen, 2
	m.localHeadOID, m.revisionRelation = "head", git.RevisionSynced
	m.cache.PR = &gh.PR{Number: 12, HeadRefName: m.currentBranch, HeadRefOID: "head", State: "OPEN"}

	u, cmd := m.Update(ciPolled{generation: 2, err: errors.New("offline")})
	m = u.(Model)
	if cmd == nil || m.ciPollFailures != 1 || !strings.Contains(m.githubStatus, "retrying in 30s") {
		t.Fatalf("failed poll = failures:%d status:%q cmd:%v", m.ciPollFailures, m.githubStatus, cmd)
	}
	u, _ = m.Update(githubMetadataRefreshed{generation: 2, pr: *m.cache.PR})
	if got := u.(Model).ciPollFailures; got != 0 {
		t.Fatalf("failures after refresh = %d", got)
	}
}

func TestCIPollDoesNotOverlapManualRefresh(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	m.targetGeneration = 2
	m.refreshing = true
	m.cache.PR = &gh.PR{Number: 12, PreviewLoaded: true, Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}}
	if _, cmd := m.Update(ciPollTick{generation: 2, number: 12}); cmd != nil {
		t.Fatal("CI poll overlapped a full refresh")
	}
}

func TestCIPollUpdatesHeadCommitActivity(t *testing.T) {
	m := testModel()
	m.screen, m.targetGeneration = detailScreen, 2
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head", PreviewLoaded: true, Commits: []gh.PRCommit{{OID: "head", CheckRollupState: "PENDING"}}}
	m.detailView.conversationDirty = false
	u, _ := m.Update(ciPolled{generation: 2, pr: gh.PR{Number: 12, HeadRefOID: "head", Checks: []gh.PRCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}}}})
	m = u.(Model)
	if m.cache.PR.Commits[0].CheckRollupState != "SUCCESS" || !m.detailView.conversationDirty {
		t.Fatalf("commit CI = %#v dirty=%v", m.cache.PR.Commits, m.detailView.conversationDirty)
	}
}

func TestCIPollStopsWhenHeadChanges(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	m.targetGeneration = 2
	m.cachePath = filepath.Join(t.TempDir(), "github.json")
	m.localHeadOID, m.revisionRelation = "old", git.RevisionSynced
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "old", PreviewLoaded: true, Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}}
	u, cmd := m.Update(ciPolled{generation: 2, pr: gh.PR{Number: 12, HeadRefOID: "new", Checks: []gh.PRCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}}}})
	m = u.(Model)
	if cmd == nil || !strings.Contains(m.githubStatus, "head changed") || prfilter.CIHealth(*m.cache.PR) != "pending" || m.detailMode() != modeLive {
		t.Fatalf("changed head = health:%s status:%q cmd:%v", prfilter.CIHealth(*m.cache.PR), m.githubStatus, cmd)
	}
}

func TestCIPollUnchangedResultSkipsCacheInvalidation(t *testing.T) {
	m := testModel()
	m.screen, m.targetGeneration = detailScreen, 2
	m.localHeadOID, m.revisionRelation = "head", git.RevisionSynced
	m.cache.PR = &gh.PR{Number: 12, State: "OPEN", HeadRefOID: "head", PreviewLoaded: true,
		Checks:           []gh.PRCheck{{Name: "test", Status: "IN_PROGRESS"}},
		CheckRollupState: "PENDING",
		Commits:          []gh.PRCommit{{OID: "head", CheckRollupState: "PENDING"}}}
	m.detailView.conversationDirty = false
	key := prRowCacheKey{number: 12}
	m.prList.rowCache = map[prRowCacheKey][]string{key: {"row"}}
	u, cmd := m.Update(ciPolled{generation: 2, pr: gh.PR{Number: 12, State: "OPEN", HeadRefOID: "head",
		Checks: []gh.PRCheck{{Name: "test", Status: "IN_PROGRESS"}}}})
	m = u.(Model)
	if m.detailView.conversationDirty {
		t.Fatal("unchanged CI result rebuilt the conversation cards")
	}
	if _, ok := m.prList.rowCache[key]; !ok {
		t.Fatal("unchanged CI result dropped the PR row cache")
	}
	// A pending PR still needs the next tick even when nothing changed.
	if cmd == nil {
		t.Fatal("unchanged CI result stopped the poll chain")
	}
}

func TestCIPollReplacesCommitsWholesaleForAsyncSave(t *testing.T) {
	m := testModel()
	m.screen, m.targetGeneration = detailScreen, 2
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head", PreviewLoaded: true,
		Commits: []gh.PRCommit{{OID: "head", CheckRollupState: "PENDING"}}}
	// Handlers also avoid in-place writes, so any reader holding the prior
	// snapshot remains stable while CI results land.
	shared := m.cache.PR.Commits
	u, _ := m.Update(ciPolled{generation: 2, pr: gh.PR{Number: 12, HeadRefOID: "head",
		Checks: []gh.PRCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}}}})
	m = u.(Model)
	if shared[0].CheckRollupState != "PENDING" {
		t.Fatal("CI poll wrote the shared commits slice in place")
	}
	if m.cache.PR.Commits[0].CheckRollupState != "SUCCESS" {
		t.Fatalf("cloned commits missed the rollup: %#v", m.cache.PR.Commits)
	}
}

func TestAsyncCacheSaveUsesDispatchSnapshot(t *testing.T) {
	m := testModel()
	path := filepath.Join(t.TempDir(), "github.json")
	cache := gh.NewCache("feature")
	cache.PR = &gh.PR{Number: 1, Commits: []gh.PRCommit{{OID: "old"}}}
	cache.Comments = []gh.Comment{{Body: "old"}}
	cmd := m.saveCacheCmd(path, cache)
	cache.PR.Number, cache.PR.Commits[0].OID, cache.Comments[0].Body = 2, "new", "new"
	if msg := cmd(); msg != nil {
		if saved, ok := msg.(cacheSaved); !ok || saved.err != nil {
			t.Fatalf("save = %#v", msg)
		}
	}
	got, err := gh.LoadCache(path, "feature")
	if err != nil || got.PR == nil || got.PR.Number != 1 || got.PR.Commits[0].OID != "old" || got.Comments[0].Body != "old" {
		t.Fatalf("saved snapshot = %#v err=%v", got, err)
	}
}

func TestAsyncCacheSaveSkipsRemoteWithoutPath(t *testing.T) {
	m := testModel()
	if cmd := m.saveCacheCmd("", gh.NewCache("feature")); cmd != nil {
		t.Fatal("remote cache without a path scheduled a save")
	}
}

func TestConversationRefreshKeepsCIPollAlive(t *testing.T) {
	// scheduled reports whether the update armed the CI poll timer. The
	// returned cmd is never run: it would block for the whole poll delay.
	scheduled := func(pr gh.PR) bool {
		m := testModel()
		m.screen = detailScreen
		m.navigator = gh.NewNavigatorCache()
		m.cache = gh.NewCache("feature")
		m.cache.PR = &pr
		u, cmd := m.Update(githubConversationRefreshed{generation: m.targetGeneration, number: pr.Number})
		got := u.(Model)
		if got.pollTimers == nil || got.pollTimers.ci == nil {
			return false
		}
		got.pollTimers.ci()
		return cmd != nil
	}
	pending := gh.PR{Number: 12, State: "OPEN", HeadRefOID: "head", PreviewLoaded: true,
		Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}}
	done := pending
	done.Checks = []gh.PRCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}}
	// LIVE polling monitors head/state even after CI reaches a terminal state.
	if pendingPoll, donePoll := scheduled(pending), scheduled(done); !pendingPoll || !donePoll {
		t.Fatalf("conversation refresh did not keep LIVE polling: pending=%t terminal=%t", pendingPoll, donePoll)
	}
}

// Async completions must land even while a modal popup owns the keyboard;
// dropping them used to leave reviewSubmitting/refreshing stuck until restart.
func TestModalPopupsDoNotDropAsyncCompletions(t *testing.T) {
	// reviewSubmitted arrives while the status popup is open.
	m := testModel()
	m.reviewSubmitting = true
	m.overlay = prStatusOverlay{pr: gh.PR{Number: 12, State: "OPEN"}}
	u, _ := m.Update(reviewSubmitted{event: gh.ReviewApproveEvent})
	if got := u.(Model); got.reviewSubmitting {
		t.Fatal("reviewSubmitted was dropped by the status popup")
	}

	// githubConversationRefreshed arrives while the local editor is open.
	m = testModel()
	m.refreshing = true
	m.overlay = localEditOverlay{mode: addLocalComment}
	u, _ = m.Update(githubConversationRefreshed{generation: m.targetGeneration, err: gh.ErrPRNotFound})
	if got := u.(Model); got.refreshing {
		t.Fatal("githubConversationRefreshed was dropped by the editor overlay")
	}

	// Keys still go to the modal, not the main handler.
	m = testModel()
	m.overlay = prStatusOverlay{pr: gh.PR{Number: 12, State: "OPEN"}}
	u, _ = m.Update(keyPress("q"))
	if got := u.(Model); got.overlay != nil {
		t.Fatal("q did not close the status popup")
	}
}

func TestLocalLoadRunsOffTheUpdateGoroutine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := testModel()
	m.root = t.TempDir()
	m.screen, m.prList.view = prListScreen, assignedView
	m.currentBranch, m.defaultBranch = "feature/x", "main"
	m.autoOpenCurrent = true
	m.navigatorPath = filepath.Join(t.TempDir(), "prs.json")

	u, cmd := m.Update(currentBranchPRLoaded{pr: gh.PR{Number: 7, State: "OPEN", HeadRefName: "feature/x"}})
	m = u.(Model)
	// The handler only dispatches: the git subprocess work happens in the Cmd.
	if m.screen != prListScreen || cmd == nil || !m.refreshing {
		t.Fatalf("local load not deferred: screen=%v cmd=%v refreshing=%v", m.screen, cmd, m.refreshing)
	}

	// Stale completions are dropped.
	stale, _ := m.Update(localLoaded{generation: m.targetGeneration - 1, st: store.ForBranch(m.root, "feature/x")})
	if stale.(Model).screen != prListScreen {
		t.Fatal("stale localLoaded applied")
	}

	pr := gh.PR{Number: 7, State: "OPEN", HeadRefName: "feature/x", Title: "Seven"}
	cache := gh.NewCache("feature/x")
	cache.PR = &pr
	done, _ := m.Update(localLoaded{
		generation: m.targetGeneration,
		st:         store.ForBranch(m.root, "feature/x"),
		data:       localData{cache: cache, base: "main", diffBase: "main", headRev: "HEAD"},
	})
	m = done.(Model)
	if m.screen != detailScreen || m.detailView.title != "Seven" {
		t.Fatalf("localLoaded not applied: screen=%v title=%q", m.screen, m.detailView.title)
	}
}

func TestCacheSavedUpdatesStatus(t *testing.T) {
	m := testModel()
	u, _ := m.Update(cacheSaved{err: errors.New("disk full")})
	if got := u.(Model).status; got != "GitHub cache: disk full" {
		t.Fatalf("error status = %q", got)
	}
	m.status = "GitHub cache: disk full"
	u, _ = m.Update(cacheSaved{})
	if got := u.(Model).status; got != "" {
		t.Fatalf("stale cache error kept: %q", got)
	}
}

func TestCheckoutReloadRunsAsCommandAndKeepsModelOnFailure(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	u, cmd := m.Update(prActionDone{action: checkoutPR, number: 14, pr: gh.PR{Number: 14}})
	m = u.(Model)
	// The rebuild (New + local hydration) runs in the Cmd, not the handler.
	if cmd == nil || !m.refreshing || !strings.Contains(m.status, "reloading") {
		t.Fatalf("checkout rebuild not deferred: cmd=%v refreshing=%v status=%q", cmd, m.refreshing, m.status)
	}
	// A failed rebuild keeps the old model alive instead of a closed husk.
	u, _ = m.Update(checkoutReloaded{number: 14, err: errors.New("checkout reload: boom")})
	m = u.(Model)
	if m.refreshing || m.status != "checkout reload: boom" || m.screen != prListScreen {
		t.Fatalf("failure did not keep old model: refreshing=%v status=%q", m.refreshing, m.status)
	}
}

func TestConversationRefreshKeepsCachedReviewsOnFetchFailure(t *testing.T) {
	m := testModel()
	m.remote, m.screen = true, detailScreen
	m.cache = gh.NewCache("feature")
	m.cache.Reviews = []gh.Review{{ID: 1}}
	m.cache.ReviewComments = []gh.ReviewThreadComment{{ID: 2}}
	m.cache.PR = &gh.PR{Number: 5}

	u, _ := m.Update(githubConversationRefreshed{
		number:            5,
		reviewsErr:        errors.New("api down"),
		reviewCommentsErr: errors.New("api down"),
	})
	m = u.(Model)
	if len(m.cache.Reviews) != 1 || len(m.cache.ReviewComments) != 1 {
		t.Fatalf("failed fetch wiped cached reviews: %#v", m.cache)
	}
	if !strings.Contains(m.githubStatus, "reviews") {
		t.Fatalf("stale reviews not reported: %q", m.githubStatus)
	}
}

func TestCurrentBranchPRLoadedKeepsListStateOnDetailScreen(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	m.currentBranch, m.defaultBranch = "feature/x", "main"
	m.prList.view, m.prList.state = assignedView, openPRListState
	m.navigatorPath = filepath.Join(t.TempDir(), "prs.json")
	u, _ := m.Update(currentBranchPRLoaded{pr: gh.PR{Number: 9, State: "MERGED", HeadRefName: "feature/x"}})
	m = u.(Model)
	if m.prList.view != assignedView || m.prList.state != openPRListState {
		t.Fatalf("detail screen rewrote list state: view=%v state=%v", m.prList.view, m.prList.state)
	}
}

func TestModalPopupsDoNotDropDetailAsyncCompletions(t *testing.T) {
	// localLoaded arrives while the status popup is open.
	m := testModel()
	m.refreshing = true
	m.overlay = prStatusOverlay{pr: gh.PR{Number: 12, State: "OPEN"}}
	u, _ := m.Update(localLoaded{generation: m.targetGeneration, err: errors.New("load failed")})
	if got := u.(Model); got.refreshing {
		t.Fatal("localLoaded was dropped by the status popup")
	}

	// checkoutReloaded arrives while the view manager is open.
	m = testModel()
	m.refreshing = true
	m.overlay = viewManagerOverlay{}
	u, _ = m.Update(checkoutReloaded{generation: m.targetGeneration, number: 7, err: errors.New("checkout reload: boom")})
	if got := u.(Model); got.refreshing {
		t.Fatal("checkoutReloaded was dropped by the view manager")
	}

	// rawDetailLoaded arrives while the editor overlay is open.
	m = testModel()
	m.overlay = localEditOverlay{mode: addLocalComment}
	m.detailView.rawPending = map[string]uint64{"k": m.targetGeneration}
	m.detailView.rawCache = map[string]string{}
	u, _ = m.Update(rawDetailLoaded{generation: m.targetGeneration, key: "k", raw: "diff"})
	if got := u.(Model); len(got.detailView.rawPending) != 0 || got.detailView.rawCache["k"] != "diff" {
		t.Fatal("rawDetailLoaded was dropped by the editor overlay")
	}

	// baseResolved arrives while the delete confirm is open.
	m = testModel()
	m.overlay = localDeleteOverlay{target: "c1"}
	u, _ = m.Update(baseResolved{
		generation: m.targetGeneration, base: m.detailView.base, diffBase: m.detailView.diffBase,
		files: []git.ChangedFile{{Status: "A", Path: "new.go"}},
	})
	if got := u.(Model); len(got.detailView.files) != 1 || got.detailView.files[0].Path != "new.go" {
		t.Fatal("baseResolved was dropped by the delete confirm")
	}
}

func TestStaleCheckoutReloadCannotReplaceModel(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	m.targetGeneration = 2
	next := testModel()
	next.screen = prListScreen
	u, _ := m.Update(checkoutReloaded{generation: 1, number: 9, next: &next})
	got := u.(Model)
	if got.screen != detailScreen || got.notice != "" {
		t.Fatalf("stale checkout reload replaced the model: screen=%v notice=%q", got.screen, got.notice)
	}
}

func TestStalePRPreviewResultClearsLoadingTicket(t *testing.T) {
	m := testModel()
	m.prList.generation = 2
	m.prList.previewLoading = map[int]bool{7: true}
	u, _ := m.Update(prPreviewLoaded{generation: 1, number: 7, pr: gh.PR{Number: 7}})
	got := u.(Model)
	if len(got.prList.previewLoading) != 0 {
		t.Fatalf("stale preview result orphaned the loading ticket: %#v", got.prList.previewLoading)
	}
	if got.isLoading() {
		t.Fatal("orphaned ticket kept the spinner alive")
	}
	if got.prList.previewLoaded[7] {
		t.Fatal("stale preview result was applied")
	}
}

func TestCIPollReloadsConversationWhenPRUpdated(t *testing.T) {
	m := testModel()
	m.screen, m.targetGeneration = detailScreen, 4
	m.localHeadOID, m.revisionRelation = "head", git.RevisionSynced
	checks := []gh.PRCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}}
	m.cache.PR = &gh.PR{Number: 12, HeadRefOID: "head", State: "OPEN", UpdatedAt: "t1", PreviewLoaded: true, Checks: checks, CheckRollupState: "SUCCESS"}
	loads := 0
	m.client = &fakeGH{loadConversation: func(int) gh.ConversationDetail {
		loads++
		return gh.ConversationDetail{Comments: []gh.Comment{{Body: "new comment"}}}
	}}

	same := gh.PR{Number: 12, HeadRefOID: "head", State: "OPEN", UpdatedAt: "t1", PreviewLoaded: true, Checks: checks}
	u, cmd := m.Update(ciPolled{generation: 4, pr: same})
	m = u.(Model)
	drain(cmd)
	if loads != 0 {
		t.Fatalf("an unchanged PR reloaded the conversation %d times", loads)
	}

	m.githubStatus = "GitHub: PR head changed · refresh required"
	updated := same
	updated.UpdatedAt, updated.ReviewDecision = "t2", "APPROVED"
	u, cmd = m.Update(ciPolled{generation: 4, pr: updated})
	m = u.(Model)
	for _, msg := range drain(cmd) {
		if reload, ok := msg.(githubConversationRefreshed); ok {
			u, _ = m.Update(reload)
			m = u.(Model)
		}
	}
	if loads != 1 || len(m.cache.Comments) != 1 || m.cache.PR.ReviewDecision != "APPROVED" {
		t.Fatalf("updated PR: loads=%d comments=%d decision=%q", loads, len(m.cache.Comments), m.cache.PR.ReviewDecision)
	}
	if m.githubStatus != "GitHub: PR head changed · refresh required" {
		t.Fatalf("a background reload replaced the status: %q", m.githubStatus)
	}
}

func TestPRListPollRefreshesOnlyOnListScreen(t *testing.T) {
	m := testModel()
	m.screen = detailScreen
	generation := m.prList.generation
	u, cmd := m.Update(prListPollTick{})
	m = u.(Model)
	if cmd == nil || m.prList.generation != generation {
		t.Fatalf("detail screen tick: rescheduled=%v generation %d -> %d", cmd != nil, generation, m.prList.generation)
	}
	m.screen = prListScreen
	u, _ = m.Update(prListPollTick{})
	m = u.(Model)
	if m.prList.generation == generation || !m.prList.refreshing {
		t.Fatal("list screen tick did not refresh the list")
	}
	refreshing := m.prList.generation
	u, _ = m.Update(prListPollTick{})
	if u.(Model).prList.generation != refreshing {
		t.Fatal("a tick during a refresh started another one")
	}
}

func TestRateLimitPausesThePRListPoll(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	reset := time.Now().Add(20 * time.Minute)
	limited := errors.New("gh api graphql: exit status 1: gh: API rate limit already exceeded for user ID 1.")
	client := &fakeGH{searchPRs: func(string, string) (gh.PRPage, error) { return gh.PRPage{}, limited }, rateLimitReset: reset}
	m.client = client
	fetch := func(m Model) Model {
		u, _ := m.Update(fetchPRList(client, m.prList.generation, m.prList.activePage, "", "", false, 0)())
		return u.(Model)
	}
	m = fetch(m)
	if !m.pollPausedUntil.Equal(reset) || !strings.Contains(m.githubStatus, "API rate limit reached · auto refresh paused until "+reset.Format("15:04")) {
		t.Fatalf("paused until %v, status %q", m.pollPausedUntil, m.githubStatus)
	}
	generation := m.prList.generation
	u, cmd := m.Update(prListPollTick{})
	m = u.(Model)
	if cmd == nil || m.prList.generation != generation || m.prList.refreshing {
		t.Fatal("the tick asked GitHub while the rate limit was used up")
	}

	// Without a reset time the pause is a fixed one, and a response ends it.
	client.rateLimitReset = time.Time{}
	m = fetch(m)
	if until := time.Until(m.pollPausedUntil); until <= 0 || until > rateLimitPause {
		t.Fatalf("fallback pause = %v", until)
	}
	limited = nil
	m = fetch(m)
	if !m.pollPausedUntil.IsZero() {
		t.Fatal("a response did not end the pause")
	}
	u, _ = m.Update(prListPollTick{})
	if u.(Model).prList.generation == generation {
		t.Fatal("the poll did not resume")
	}
}

// drain runs cmd and every command it batches, collecting their messages.
// Commands still blocked after a short wait (poll timers) are skipped.
func drain(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		if batch, ok := msg.(tea.BatchMsg); ok {
			var msgs []tea.Msg
			for _, c := range batch {
				msgs = append(msgs, drain(c)...)
			}
			return msgs
		}
		return []tea.Msg{msg}
	case <-time.After(100 * time.Millisecond):
		return nil
	}
}

func TestNavigatorWatchTakesAnotherProcessFetch(t *testing.T) {
	searches := 0
	m := testModel()
	m.client = &fakeGH{searchPRs: func(string, string) (gh.PRPage, error) { searches++; return gh.PRPage{}, nil }}
	m.screen = prListScreen
	m.navigatorPath = filepath.Join(t.TempDir(), "github-prs.json")
	m.applyPRViewState(0)
	searches = 0
	active := m.viewName(m.prList.view)
	other := prView(0)
	if other == m.prList.view {
		other = 1
	}
	save := func(stamp string, numbers ...int) {
		cache := gh.NewNavigatorCache()
		for _, number := range numbers {
			cache.PRs = append(cache.PRs, gh.PR{Number: number, State: "OPEN"})
		}
		cache.SetView(active, cache.PRs, len(cache.PRs), stamp)
		cache.SetView(m.viewName(other), cache.PRs[:1], 9, stamp)
		if err := gh.SaveNavigatorCache(m.navigatorPath, cache); err != nil {
			t.Fatal(err)
		}
	}
	watch := func() (navigatorChanged, bool) {
		msg, ok := watchNavigator(m.navigatorPath, m.navigatorModTime)().(navigatorChanged)
		return msg, ok
	}

	save("2026-12-03T00:00:00Z", 7, 8)
	changed, ok := watch()
	if !ok {
		t.Fatal("a write by another process was not noticed")
	}
	generation := m.prList.generation
	u, _ := m.Update(changed)
	m = u.(Model)
	page := m.prList.pages[m.prList.activePage]
	tab := m.prList.pages[prPageKey(other, m.standardPRListState(other), "")]
	if searches != 0 || m.prList.generation != generation || len(page.prs) != 2 || m.navigator.Views[active].FetchedAt != "2026-12-03T00:00:00Z" || tab.total != 9 || !tab.fresh {
		t.Fatalf("taken: searches=%d generation %d -> %d page=%+v tab=%+v", searches, generation, m.prList.generation, page.prs, tab)
	}
	if _, again := watch(); again {
		t.Fatal("an unchanged file was reported again")
	}

	// A fetch that loaded fewer rows than are on screen must not shrink the list.
	save("2026-12-03T00:01:00Z", 7)
	changed, _ = watch()
	u, _ = m.Update(changed)
	m = u.(Model)
	if rows := m.prList.pages[m.prList.activePage].prs; len(rows) != 2 {
		t.Fatalf("a shorter fetch replaced the list: %+v", rows)
	}
}

func TestPollLockHolderPollsOnlyViewsOnScreen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-prs.json")
	searches := 0
	newModel := func() Model {
		m := testModel()
		m.client = &fakeGH{searchPRs: func(query, _ string) (gh.PRPage, error) {
			searches++
			return gh.PRPage{PRs: []gh.PR{{Number: 7, State: "OPEN"}}, TotalCount: 1}, nil
		}}
		m.navigatorPath, m.poller = path, &pollLock{}
		t.Cleanup(m.poller.close)
		return m
	}
	holderTick := func(holder Model) Model {
		u, cmd := holder.Update(prListPollTick{})
		holder = u.(Model)
		for _, msg := range drain(cmd) {
			if polled, ok := msg.(viewPolled); ok {
				u, cmd = holder.Update(polled)
				holder = u.(Model)
				drain(cmd)
			}
		}
		return holder
	}
	// With no list on screen anywhere, the holder asks GitHub for nothing.
	holder := newModel()
	holder.screen = detailScreen
	holder = holderTick(holder)
	if searches != 0 {
		t.Fatalf("holder searched %d times with no list on screen", searches)
	}

	// Another process showing a view makes the holder fetch that view only,
	// even while the holder itself shows a pull request.
	other := newModel()
	other.screen = prListScreen
	other.applyPRViewState(0)
	u, cmd := other.Update(prListPollTick{})
	other = u.(Model)
	drain(cmd)
	searches = 0
	holder = holderTick(holder)
	if searches != 1 {
		t.Fatalf("holder searched %d times for the one view on screen", searches)
	}

	changed, ok := watchNavigator(path, other.navigatorModTime)().(navigatorChanged)
	if !ok {
		t.Fatal("the holder's fetch did not reach the shared cache")
	}
	u, _ = other.Update(changed)
	other = u.(Model)
	other.prList.refreshing = false
	searches = 0
	generation := other.prList.generation
	u, cmd = other.Update(prListPollTick{})
	other = u.(Model)
	drain(cmd)
	if searches != 0 || other.prList.generation != generation || len(other.prList.pages[other.prList.activePage].prs) != 1 {
		t.Fatalf("a process without the lock polled: searches=%d generation %d -> %d", searches, generation, other.prList.generation)
	}

	// An overdue shared fetch is the safety net for a holder that stopped polling.
	name := other.viewName(other.prList.view)
	view := other.navigator.Views[name]
	view.FetchedAt = time.Now().Add(-3 * prListPollInterval).UTC().Format(time.RFC3339)
	other.navigator.Views[name] = view
	u, _ = other.Update(prListPollTick{})
	if !u.(Model).prList.refreshing {
		t.Fatal("an overdue view was not refetched by the process showing it")
	}

	// The lock passes on when its holder ends.
	holder.close()
	if !other.poller.hold(path) {
		t.Fatal("the poll lock was not taken over")
	}
}
