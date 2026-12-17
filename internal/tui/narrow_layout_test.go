package tui

import (
	"strings"
	"testing"
)

func TestNarrowWindowShowsOneSide(t *testing.T) {
	m := testModel()
	m.minSplitWidth = 100
	m.w, m.h = 80, 30

	m.screen = prListScreen
	m.layout()
	if got := m.prListPaneWidth(); got != m.w {
		t.Fatalf("narrow list pane = %d, want the whole window %d", got, m.w)
	}
	u, _ := m.Update(keyPress("tab"))
	m = u.(Model)
	if !m.prList.previewShown || m.prListPaneWidth() != 0 {
		t.Fatalf("tab did not swap the list for the preview: shown=%v width=%d", m.prList.previewShown, m.prListPaneWidth())
	}
	if view := m.View().Content; !strings.Contains(view, "Preview") {
		t.Fatal("narrow preview is not rendered")
	}

	m.screen = detailScreen
	m.layout()
	if !m.singleSide() || m.list.Width() != m.w-paneChromeW {
		t.Fatalf("narrow detail split: singleSide=%v list=%d", m.singleSide(), m.list.Width())
	}

	m.w = 120
	m.layout()
	if m.singleSide() || m.list.Width() >= m.w-paneChromeW {
		t.Fatalf("wide detail did not split: singleSide=%v list=%d", m.singleSide(), m.list.Width())
	}
}
