package tui

import (
	"testing"

	gh "github.com/shonenm/live-pr/v2/internal/github"
)

// The shared cache used to keep a previewed row as it was when the preview
// loaded, so every process that took the view from the file went back to it.
func TestListFetchUpdatesPreviewedRowInSharedCache(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.applyPRViewState(0)
	m.navigator.PRs = []gh.PR{{Number: 7, State: "OPEN", Body: "body", Checks: []gh.PRCheck{{Status: "IN_PROGRESS"}}, PreviewLoaded: true}}
	fresh := gh.PR{Number: 7, State: "OPEN", ReviewDecision: "APPROVED", CheckRollupState: "SUCCESS"}
	m, _ = m.handlePRListRefreshed(prListRefreshed{generation: m.prList.generation, key: m.prList.activePage, page: gh.PRPage{PRs: []gh.PR{fresh}, TotalCount: 1}})
	row := m.navigator.PRs[0]
	if row.ReviewDecision != "APPROVED" || row.PreviewLoaded || len(row.Checks) != 0 || row.Body != "body" {
		t.Fatalf("shared row after a list fetch: %+v", row)
	}
}

func TestReloadKeyRestartsThePollWait(t *testing.T) {
	m := testModel()
	m.screen = prListScreen
	m.applyPRViewState(0)
	m.prList.refreshing = false
	old := m.prListPollSeq
	u, cmd := m.Update(keyPress("r"))
	m = u.(Model)
	if cmd == nil || m.prListPollSeq == old || !m.prList.refreshing {
		t.Fatalf("r: seq %d -> %d refreshing=%v", old, m.prListPollSeq, m.prList.refreshing)
	}
	m.prList.refreshing = false
	generation := m.prList.generation
	u, cmd = m.Update(prListPollTick{seq: old})
	if cmd != nil || u.(Model).prList.generation != generation {
		t.Fatal("the tick scheduled before r still polled")
	}
	u, cmd = m.Update(prListPollTick{seq: m.prListPollSeq})
	if cmd == nil || u.(Model).prList.generation == generation {
		t.Fatal("the tick scheduled by r did not poll")
	}
}

// A rebuilt Model runs Init again, which starts both session timers. The ones
// the replaced Model started kept running, so every checkout added a fetch a
// minute and a file check every two seconds.
func TestRebuiltModelDropsTheTimersOfTheOneItReplaced(t *testing.T) {
	old := testModel()
	old.screen = prListScreen
	old.applyPRViewState(0)
	next := testModel()
	next.screen = prListScreen
	next.applyPRViewState(0)
	next.advanceAsyncGenerations(old)
	next.prList.refreshing = false
	generation := next.prList.generation
	u, cmd := next.Update(prListPollTick{seq: old.prListPollSeq})
	if cmd != nil || u.(Model).prList.generation != generation {
		t.Fatal("the replaced Model's list tick still polled")
	}
	if _, cmd = next.Update(navigatorWatchTick{seq: old.navigatorWatchSeq}); cmd != nil {
		t.Fatal("the replaced Model's watch tick rescheduled itself")
	}
	if _, cmd = next.Update(navigatorWatchTick{seq: next.navigatorWatchSeq}); cmd == nil {
		t.Fatal("the rebuilt Model's watch tick did not reschedule")
	}
	if _, cmd = next.Update(prListPollTick{seq: next.prListPollSeq}); cmd == nil {
		t.Fatal("the rebuilt Model's list tick did not poll")
	}
}
