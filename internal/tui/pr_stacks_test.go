package tui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/shonenm/live-pr/v2/internal/git"
	gh "github.com/shonenm/live-pr/v2/internal/github"
)

func extractStackResolutionCmd(cmd tea.Cmd) (prStacksResolved, bool) {
	if cmd == nil {
		return prStacksResolved{}, false
	}
	msg := cmd()
	switch msg := msg.(type) {
	case prStacksResolved:
		return msg, true
	case tea.BatchMsg:
		for _, sub := range msg {
			if resolved, ok := extractStackResolutionCmd(sub); ok {
				return resolved, true
			}
		}
	}
	return prStacksResolved{}, false
}

func TestPRListSupplementsCrossPageDirectAndSyntheticStacks(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.defaultBranch = "main"
	m.prList.view = allPRsView
	m.prList.state = openPRListState
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")

	pr1898 := gh.PR{
		Number:         1898,
		State:          "OPEN",
		Title:          "feat: credential command",
		BaseRefName:    "1867-feat-credential-command-stack-base",
		BaseRefOID:     "23ec1994b",
		BaseRefParents: []string{"de7d68e1a", "cd5451179"},
		HeadRefName:    "1867-feat-credential-command",
		HeadRefOID:     "67b8220d7",
	}
	pr2056 := gh.PR{
		Number:      2056,
		State:       "OPEN",
		Title:       "feat: follow-up",
		BaseRefName: "feat/1985",
		BaseRefOID:  "aaa1985",
		HeadRefName: "feat/2056",
		HeadRefOID:  "bbb2056",
	}
	pr1989 := gh.PR{
		Number:      1989,
		State:       "OPEN",
		Title:       "docs: credential command output",
		BaseRefName: "1898-docs-time-encodings",
		BaseRefOID:  "c7d340708",
		HeadRefName: "1898-docs-credential-command-output",
		HeadRefOID:  "cd5451179",
	}
	pr1984 := gh.PR{
		Number:      1984,
		State:       "OPEN",
		Title:       "docs: time encodings",
		BaseRefName: "main",
		BaseRefOID:  "main0001",
		HeadRefName: "1898-docs-time-encodings",
		HeadRefOID:  "c7d340708",
	}
	pr1985 := gh.PR{
		Number:      1985,
		State:       "OPEN",
		Title:       "feat: base for 2056",
		BaseRefName: "main",
		BaseRefOID:  "main0001",
		HeadRefName: "feat/1985",
		HeadRefOID:  "aaa1985",
	}

	var fetchedNumbers []int
	m.client = &fakeGH{
		listOpenPRRefs: func() ([]gh.PR, error) {
			return []gh.PR{pr1898, pr2056, pr1984, pr1989, pr1985}, nil
		},
		findPRListRows: func(numbers []int) ([]gh.PR, error) {
			fetchedNumbers = append([]int(nil), numbers...)
			byNum := map[int]gh.PR{1984: pr1984, 1989: pr1989, 1985: pr1985}
			out := make([]gh.PR, 0, len(numbers))
			for _, n := range numbers {
				if pr, ok := byNum[n]; ok {
					out = append(out, pr)
				}
			}
			return out, nil
		},
	}

	// Page 1 only contains #2056 and #1898; #1984, #1989, #1985 are on page 3.
	var cmd tea.Cmd
	m, cmd = m.handlePRListRefreshed(prListRefreshed{
		generation: m.prList.generation,
		key:        m.prList.activePage,
		page: gh.PRPage{
			PRs:        []gh.PR{pr2056, pr1898},
			TotalCount: 74,
			PageInfo:   gh.PageInfo{HasNextPage: true, EndCursor: "C1"},
		},
	})
	resolved, ok := extractStackResolutionCmd(cmd)
	if !ok {
		t.Fatal("handlePRListRefreshed did not dispatch stack resolution")
	}
	slices.Sort(fetchedNumbers)
	if !reflect.DeepEqual(fetchedNumbers, []int{1984, 1985, 1989}) {
		t.Fatalf("fetchedNumbers = %v, want [1984 1985 1989]", fetchedNumbers)
	}

	m, _ = m.handlePRStacksResolved(resolved)

	// Paged row count must remain 2 so refreshes do not ratchet into page 2.
	page := m.prList.pages[m.prList.activePage]
	if len(page.prs) != 2 || len(page.stackPRs) != 3 {
		t.Fatalf("page counts = prs:%d stackPRs:%d, want 2 and 3", len(page.prs), len(page.stackPRs))
	}
	if len(m.prList.stacks) != 2 {
		t.Fatalf("stacks = %#v, want 2 grouped stacks", m.prList.stacks)
	}
	// Stack 0 (contains #2056, highest number): #1985 -> #2056.
	// Stack 1 (contains #1989/#1984/#1898): #1984 -> #1989 -> #1898.
	wantStacks := [][]int{{1985, 2056}, {1984, 1989, 1898}}
	for si, want := range wantStacks {
		entries := m.prList.stacks[si].Entries
		if len(entries) != len(want) {
			t.Fatalf("stack[%d] = %#v, want %v", si, entries, want)
		}
		for ei, num := range want {
			if entries[ei].PR.Number != num || entries[ei].Depth != ei {
				t.Fatalf("stack[%d][%d] = #%d depth %d, want #%d depth %d", si, ei, entries[ei].PR.Number, entries[ei].Depth, num, ei)
			}
		}
	}
}

func TestPRListSupplementRespectsViewFilter(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.defaultBranch = "main"
	m.viewerLogin = "me"
	m.prList.view = assignedView
	m.prList.state = openPRListState
	m.prList.activePage = prPageKey(assignedView, openPRListState, "")

	child := gh.PR{Number: 3, State: "OPEN", BaseRefName: "mid", HeadRefName: "leaf", Assignees: []gh.PRUser{{Login: "me"}}}
	mid := gh.PR{Number: 2, State: "OPEN", BaseRefName: "root", HeadRefName: "mid", Assignees: []gh.PRUser{{Login: "me"}}}
	root := gh.PR{Number: 1, State: "OPEN", BaseRefName: "main", HeadRefName: "root", Assignees: []gh.PRUser{{Login: "bob"}}}

	m.prList.pages = map[string]prPageState{
		m.prList.activePage: {
			prs:      []gh.PR{child},
			stackPRs: []gh.PR{mid, root},
			total:    2,
			hasNext:  true,
			loaded:   true,
			fresh:    true,
		},
	}
	m.applyPRFilters(3)
	if len(m.prList.open) != 2 || m.prList.open[0].Number != 2 || m.prList.open[1].Number != 3 {
		t.Fatalf("Assigned view leaked unassigned root or dropped assigned parent: %#v", m.prList.open)
	}
	if len(m.prList.stacks) != 1 || len(m.prList.stacks[0].Entries) != 2 {
		t.Fatalf("Assigned stacks = %#v, want #2 -> #3", m.prList.stacks)
	}
}

func TestPreviewLoadPreservesBaseRefParentsForSyntheticStack(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.defaultBranch = "main"
	m.prList.view = allPRsView
	m.prList.state = openPRListState
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")

	parent := gh.PR{Number: 1989, State: "OPEN", BaseRefName: "main", BaseRefOID: "m0", HeadRefName: "spec-2", HeadRefOID: "cd5451179"}
	child := gh.PR{
		Number:         1898,
		State:          "OPEN",
		BaseRefName:    "1867-stack-base",
		BaseRefOID:     "23ec1994b",
		BaseRefParents: []string{"de7d68e1a", "cd5451179"},
		HeadRefName:    "1867-feat",
		HeadRefOID:     "67b8220d7",
	}
	m.navigator.PRs = []gh.PR{parent, child}
	m.prList.pages = map[string]prPageState{
		m.prList.activePage: {prs: []gh.PR{parent, child}, total: 2, loaded: true, fresh: true},
	}
	m.applyPRFilters(1898)
	if len(m.prList.stacks) != 1 || len(m.prList.stacks[0].Entries) != 2 {
		t.Fatalf("initial stack = %#v", m.prList.stacks)
	}

	// FindPreview does not return BaseRefParents; preview load must keep the stack intact.
	preview := child
	preview.BaseRefParents = nil
	preview.Body = "full description"
	preview.PreviewLoaded = true
	m, _ = m.handlePRPreviewLoaded(prPreviewLoaded{generation: m.prList.generation, number: 1898, pr: preview})
	if len(m.prList.stacks) != 1 || len(m.prList.stacks[0].Entries) != 2 {
		t.Fatalf("preview load broke synthetic merge stack: %#v", m.prList.stacks)
	}
}

func TestNavigatorSyncAndSeedRestoreStackMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-prs.json")
	cache := gh.NewNavigatorCache()
	parent := gh.PR{Number: 1989, State: "OPEN", BaseRefName: "main", HeadRefName: "spec-2"}
	child := gh.PR{Number: 1898, State: "OPEN", BaseRefName: "1867-stack-base", HeadRefName: "1867-feat"}
	cache.PRs = []gh.PR{child, parent}
	cache.SetView("All", []gh.PR{child}, 74, "2026-12-09T10:00:00Z")
	cache.SetViewStacks("All", []gh.PR{parent}, map[int]int{1898: 1989})
	if err := gh.SaveNavigatorCache(path, cache); err != nil {
		t.Fatal(err)
	}

	// Startup cache restore preserves both supplemented ancestors and git parent links.
	loaded, err := gh.LoadNavigatorCache(path)
	if err != nil {
		t.Fatal(err)
	}
	m := testModel()
	m.defaultBranch = "main"
	m.navigator = loaded
	m.prList.view = allPRsView
	m.prList.state = openPRListState
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	m.seedPRPages()
	m.applyPRFilters(1898)
	if len(m.prList.stacks) != 1 || len(m.prList.stacks[0].Entries) != 2 {
		t.Fatalf("seeded stacks = %#v, want #1989 -> #1898", m.prList.stacks)
	}

	// A peer process with the same FetchedAt still takes over newly written stack metadata.
	peer := testModel()
	peer.defaultBranch = "main"
	peer.prList.view = allPRsView
	peer.prList.state = openPRListState
	peer.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	peer.navigator.PRs = []gh.PR{child}
	peer.navigator.SetView("All", []gh.PR{child}, 74, "2026-12-09T10:00:00Z")
	peer.prList.pages = map[string]prPageState{
		peer.prList.activePage: {prs: []gh.PR{child}, total: 74, loaded: true, fresh: true},
	}
	peer, _ = peer.handleNavigatorChanged(navigatorChanged{modTime: time.Now(), cache: loaded})
	if len(peer.prList.stacks) != 1 || len(peer.prList.stacks[0].Entries) != 2 {
		t.Fatalf("peer stacks after navigatorChanged = %#v, want #1989 -> #1898", peer.prList.stacks)
	}
}

func TestResolveStackParentsGitHandlesDeepAndStaleSyntheticMergeBases(t *testing.T) {
	dir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	mustRev := func(rev string) string {
		t.Helper()
		oid, revErr := git.Revision(rev)
		if revErr != nil {
			t.Fatalf("git.Revision(%q): %v", rev, revErr)
		}
		return oid
	}

	run("init", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("commit", "--allow-empty", "-m", "main 0")
	main0 := mustRev("HEAD")

	// #1984: main -> spec-1
	run("switch", "-c", "spec-1")
	run("commit", "--allow-empty", "-m", "spec 1")
	oid1984 := mustRev("HEAD")

	// Sibling PR #1990 branched from #1984 (must NOT match #1898).
	run("switch", "-c", "sibling", "spec-1")
	run("commit", "--allow-empty", "-m", "sibling commit")
	oidSibling := mustRev("HEAD")

	// #1989: spec-1 -> spec-2
	run("switch", "-c", "spec-2", "spec-1")
	run("commit", "--allow-empty", "-m", "spec 2 initial")
	oid1989Initial := mustRev("HEAD")

	// main advances twice.
	run("switch", "main")
	run("commit", "--allow-empty", "-m", "main 1")
	run("commit", "--allow-empty", "-m", "main 2")

	// Deep synthetic merge branch for #1898: merge spec-2, then merge main again twice.
	run("switch", "-c", "1867-stack-base", "main")
	run("merge", "--no-ff", "--no-edit", oid1989Initial)
	run("switch", "main")
	run("commit", "--allow-empty", "-m", "main 3")
	run("switch", "1867-stack-base")
	run("merge", "--no-ff", "--no-edit", "main")
	run("switch", "main")
	run("commit", "--allow-empty", "-m", "main 4")
	run("switch", "1867-stack-base")
	run("merge", "--no-ff", "--no-edit", "main")
	stackBaseDeep := mustRev("HEAD")

	// Feature #1898 on top of deep stack-base.
	run("switch", "-c", "1867-feat")
	run("commit", "--allow-empty", "-m", "feat work")
	oid1898 := mustRev("HEAD")

	// Long-lived release branch (must NOT match any open feature PR).
	run("switch", "-c", "release/1.x", main0)
	run("commit", "--allow-empty", "-m", "release commit")
	oidRelease := mustRev("HEAD")
	run("switch", "-c", "backport-fix")
	run("commit", "--allow-empty", "-m", "backport fix")
	oidBackport := mustRev("HEAD")

	// Case 1: Deep synthetic merge where #1989 head matches oid1989Initial.
	prs := []gh.PR{
		{Number: 1898, BaseRefName: "1867-stack-base", BaseRefOID: stackBaseDeep, HeadRefName: "1867-feat", HeadRefOID: oid1898},
		{Number: 1990, BaseRefName: "spec-1", BaseRefOID: oid1984, HeadRefName: "sibling", HeadRefOID: oidSibling},
		{Number: 1989, BaseRefName: "spec-1", BaseRefOID: oid1984, HeadRefName: "spec-2", HeadRefOID: oid1989Initial},
		{Number: 1984, BaseRefName: "main", BaseRefOID: main0, HeadRefName: "spec-1", HeadRefOID: oid1984},
		{Number: 1500, BaseRefName: "release/1.x", BaseRefOID: oidRelease, HeadRefName: "backport-fix", HeadRefOID: oidBackport},
	}
	got := resolveStackParentsGit(prs, []int{0, 4}, "main")
	if got[1898] != 1989 || got[1500] != 0 {
		t.Fatalf("deep synthetic merge resolved = %#v, want map[1898:1989]", got)
	}

	// Case 2: #1989 moves forward after stack-base was created (stale synthetic merge base).
	run("switch", "spec-2")
	run("commit", "--allow-empty", "-m", "spec 2 typo fix")
	oid1989Moved := mustRev("HEAD")
	prs[2].HeadRefOID = oid1989Moved

	got = resolveStackParentsGit(prs, []int{0, 4}, "main")
	if got[1898] != 1989 || got[1500] != 0 {
		t.Fatalf("stale synthetic merge resolved = %#v, want map[1898:1989]", got)
	}
}

// twoStackModel lists #1 <- #2 <- #3, #1 <- #4 and #10 <- #11, plus the lone #20.
func twoStackModel(t *testing.T) Model {
	t.Helper()
	m := testModel()
	m.screen, m.defaultBranch = prListScreen, "main"
	m.prList.view, m.prList.state = allPRsView, openPRListState
	m.prList.activePage = prPageKey(allPRsView, openPRListState, "")
	m.prList.pages = map[string]prPageState{m.prList.activePage: {prs: twoStackPRs(), total: 7, loaded: true, fresh: true}}
	m.applyPRFilters(0)
	u, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	return u.(Model)
}

func twoStackPRs() []gh.PR {
	return []gh.PR{
		{Number: 20, State: "OPEN", Title: "lone", BaseRefName: "main", HeadRefName: "lone"},
		{Number: 11, State: "OPEN", Title: "other leaf", BaseRefName: "other", HeadRefName: "other-leaf"},
		{Number: 10, State: "OPEN", Title: "other root", BaseRefName: "main", HeadRefName: "other"},
		{Number: 4, State: "OPEN", Title: "sibling", BaseRefName: "root", HeadRefName: "sibling"},
		{Number: 3, State: "OPEN", Title: "leaf", BaseRefName: "mid", HeadRefName: "leaf"},
		{Number: 2, State: "OPEN", Title: "needle", BaseRefName: "root", HeadRefName: "mid"},
		{Number: 1, State: "OPEN", Title: "root", BaseRefName: "main", HeadRefName: "root"},
	}
}

func openNumbers(m Model) []int {
	numbers := make([]int, 0, len(m.prList.open))
	for _, pr := range m.prList.open {
		numbers = append(numbers, pr.Number)
	}
	return numbers
}

func pressKeys(m Model, names ...string) Model {
	for _, name := range names {
		u, _ := m.Update(keyPress(name))
		m = u.(Model)
	}
	return m
}

func TestShiftSpaceTogglesEveryStack(t *testing.T) {
	m := twoStackModel(t)
	expanded := openNumbers(m)
	m.prList.restorePRSelection(3)

	m = pressKeys(m, "shift+space")
	if got := openNumbers(m); !slices.Equal(got, []int{20, 10, 1}) {
		t.Fatalf("collapsed rows = %v", got)
	}
	if got := m.prList.selectedPRNumber(); got != 1 {
		t.Fatalf("selection = #%d, want the root of the stack it was in", got)
	}

	// A stack that loads later follows the bulk state too.
	page := m.prList.pages[m.prList.activePage]
	page.prs = append(page.prs,
		gh.PR{Number: 31, State: "OPEN", BaseRefName: "late", HeadRefName: "late-leaf"},
		gh.PR{Number: 30, State: "OPEN", BaseRefName: "main", HeadRefName: "late"})
	m.prList.pages[m.prList.activePage] = page
	m.applyPRFilters(1)
	if got := openNumbers(m); !slices.Equal(got, []int{30, 20, 10, 1}) {
		t.Fatalf("rows after a later page = %v", got)
	}

	// One open stack is enough for the next press to collapse them all.
	m = pressKeys(m, "space")
	if got := openNumbers(m); len(got) != 7 {
		t.Fatalf("Space did not expand the selected stack alone: %v", got)
	}
	m = pressKeys(m, "shift+space")
	if got := openNumbers(m); len(got) != 4 {
		t.Fatalf("a mixed list did not collapse: %v", got)
	}
	m = pressKeys(m, "shift+space")
	if got := openNumbers(m); len(got) != len(expanded)+2 || m.prList.selectedPRNumber() != 1 {
		t.Fatalf("expanded rows = %v selected #%d", got, m.prList.selectedPRNumber())
	}
}

func TestSearchShowsWholeStackAndSelectsTheMatch(t *testing.T) {
	all := twoStackPRs()
	m := twoStackModel(t)
	m.navigator.PRs = nil
	var fetched []int
	m.client = &fakeGH{
		listOpenPRRefs: func() ([]gh.PR, error) { return all, nil },
		findPRListRows: func(numbers []int) ([]gh.PR, error) {
			fetched = append([]int(nil), numbers...)
			var rows []gh.PR
			for _, pr := range all {
				if slices.Contains(numbers, pr.Number) {
					rows = append(rows, pr)
				}
			}
			return rows, nil
		},
	}
	m = pressKeys(m, "shift+space", "/", "needle", "enter")
	// #3 matches too and is listed first until the stack puts it below #2.
	m, cmd := m.handlePRListRefreshed(prListRefreshed{generation: m.prList.generation, key: m.prList.activePage, page: gh.PRPage{PRs: []gh.PR{all[4], all[5]}, TotalCount: 2}})
	resolved, ok := extractStackResolutionCmd(cmd)
	if !ok {
		t.Fatal("the search did not resolve the stack around its match")
	}
	slices.Sort(fetched)
	if !slices.Equal(fetched, []int{1, 4}) {
		t.Fatalf("fetched = %v, want the ancestor and the sibling", fetched)
	}
	m, _ = m.handlePRStacksResolved(resolved)
	if got := openNumbers(m); !slices.Equal(got, []int{1, 4, 2, 3}) || m.prList.selectedPRNumber() != 2 {
		t.Fatalf("search rows = %v selected #%d", got, m.prList.selectedPRNumber())
	}
	if len(m.prList.filtered) != 4 {
		t.Fatalf("listed = %d, want the stack only", len(m.prList.filtered))
	}

	// Moving onto a PR the search did not match survives a refresh.
	m.prList.restorePRSelection(4)
	m.applyPRFilters(m.prList.selectedPRNumber())
	if got := m.prList.selectedPRNumber(); got != 4 {
		t.Fatalf("selection jumped to #%d", got)
	}

	// Searching again from there starts on the match, and clearing the search
	// brings back the folds from before it.
	m = pressKeys(m, "/", "enter")
	if got := m.prList.selectedPRNumber(); got != 2 {
		t.Fatalf("repeated search selected #%d", got)
	}
	m = pressKeys(m, "esc")
	if got := openNumbers(m); !slices.Equal(got, []int{20, 10, 1}) {
		t.Fatalf("rows after clearing the search = %v", got)
	}
}

func TestResolveStackMembersFindsDescendants(t *testing.T) {
	all := twoStackPRs()
	var fetched []int
	client := &fakeGH{
		listOpenPRRefs: func() ([]gh.PR, error) { return all, nil },
		findPRListRows: func(numbers []int) ([]gh.PR, error) {
			fetched = append([]int(nil), numbers...)
			return nil, nil
		},
	}
	stackResolver{client: client, defaultBranch: "main"}.members([]gh.PR{all[5]}, true, true)
	slices.Sort(fetched)
	if !slices.Equal(fetched, []int{1, 3, 4}) {
		t.Fatalf("fetched = %v, want the ancestor, descendant and sibling of #2", fetched)
	}
}

func TestOpenPRScanIsReusedUntilAStackChanges(t *testing.T) {
	root := gh.PR{Number: 1, State: "OPEN", BaseRefName: "main", HeadRefName: "root"}
	mid := gh.PR{Number: 2, State: "OPEN", BaseRefName: "root", HeadRefName: "mid"}
	leaf := gh.PR{Number: 3, State: "OPEN", BaseRefName: "mid", HeadRefName: "leaf"}
	orphan := gh.PR{Number: 4, State: "OPEN", BaseRefName: "release/1.x", BaseRefOID: "r1", HeadRefName: "orphan"}
	open := []gh.PR{root, mid, leaf, orphan}
	rows := map[int]gh.PR{1: root, 2: mid}
	scans := 0
	var scanErr error
	resolver := stackResolver{defaultBranch: "main", refs: &openPRRefs{}, client: &fakeGH{
		listOpenPRRefs: func() ([]gh.PR, error) {
			scans++
			return open, scanErr
		},
		findPRListRows: func(numbers []int) ([]gh.PR, error) {
			var out []gh.PR
			for _, n := range numbers {
				out = append(out, rows[n])
			}
			return out, nil
		},
	}}
	expect := func(step string, loaded []gh.PR, wantScans int, want ...int) {
		t.Helper()
		stackPRs, _ := resolver.ancestors(loaded, true)
		var got []int
		for _, pr := range stackPRs {
			got = append(got, pr.Number)
		}
		slices.Sort(got)
		if scans != wantScans || !slices.Equal(got, want) {
			t.Fatalf("%s: scans = %d, ancestors = %v, want %d, %v", step, scans, got, wantScans, want)
		}
	}
	expect("first load", []gh.PR{leaf, orphan}, 1, 1, 2)
	expect("next poll, with a base no PR has", []gh.PR{leaf, orphan}, 1, 1, 2)
	expect("another view", []gh.PR{mid}, 1, 1)

	orphan.BaseRefOID = "r2"
	expect("moved base", []gh.PR{leaf, orphan}, 2, 1, 2)
	expect("after the moved base", []gh.PR{leaf, orphan}, 2, 1, 2)

	// #1 is merged and #2 retargeted, which only the fetched rows show.
	merged, retargeted := root, mid
	merged.State, retargeted.BaseRefName = "MERGED", "main"
	rows[1], rows[2] = merged, retargeted
	open = []gh.PR{retargeted, leaf, orphan}
	expect("changed ancestor", []gh.PR{leaf, orphan}, 3, 2)

	resolver.refs.expire()
	expect("manual refresh", []gh.PR{leaf}, 4, 2)

	resolver.refs.scannedAt = time.Now().Add(-maxOpenPRRefsAge)
	scanErr = errors.New("API rate limit exceeded")
	expect("failed scan keeps the last one", []gh.PR{leaf}, 5, 2)
	scanErr = nil
	expect("retry after the failure", []gh.PR{leaf}, 6, 2)
	expect("reuse again", []gh.PR{leaf}, 6, 2)
}

func TestResolveStackMembersFollowsBaseParentsOfFetchedRows(t *testing.T) {
	root := gh.PR{Number: 1, State: "OPEN", BaseRefName: "main", HeadRefName: "root", HeadRefOID: "root-tip"}
	// #2 sits on a synthetic merge of #1, which only its own row says.
	ref := gh.PR{Number: 2, State: "OPEN", BaseRefName: "stack-base", BaseRefOID: "merge", HeadRefName: "mid"}
	row := ref
	row.BaseRefParents = []string{"main-tip", "root-tip"}
	leaf := gh.PR{Number: 3, State: "OPEN", BaseRefName: "mid", HeadRefName: "leaf"}
	client := &fakeGH{
		listOpenPRRefs: func() ([]gh.PR, error) { return []gh.PR{leaf, ref, root}, nil },
		findPRListRows: func(numbers []int) ([]gh.PR, error) {
			if slices.Equal(numbers, []int{2}) {
				return []gh.PR{row}, nil
			}
			return []gh.PR{root}, nil
		},
	}
	stackPRs, _ := stackResolver{client: client, defaultBranch: "main"}.ancestors([]gh.PR{leaf}, true)
	if len(stackPRs) != 2 || stackPRs[0].Number != 2 || stackPRs[1].Number != 1 {
		t.Fatalf("ancestors = %#v, want #2 then #1", stackPRs)
	}
}

func TestRefreshKeyScansOpenPRsAgain(t *testing.T) {
	m := twoStackModel(t)
	m.openPRRefs = &openPRRefs{}
	pressKeys(m, "r")
	if !m.openPRRefs.expired.Load() {
		t.Fatal("r kept the last scan of the open PRs")
	}
}
