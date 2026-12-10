package tui

import (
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
