// Pane size computation for both screens.
package tui

import (
	"charm.land/bubbles/v2/viewport"
)

const (
	footerLines     = 1
	paneChromeW     = 4 // border + one space padding per side
	paneChromeH     = 2 // top and bottom border
	dividerW        = 3 // padded rule between the file list and the diff
	listRatio       = 52
	reviewListRatio = 38
	prListPaneRatio = 45
)

// narrow reports a window below layout.min_split_width, where both screens
// show one side at full width.
func (m Model) narrow() bool { return m.w < m.minSplitWidth }

// singleSide reports whether the detail screen shows only the focused side:
// Shift+Tab asked for it, or the window is too narrow for two.
func (m Model) singleSide() bool { return m.detailView.reviewWide || m.narrow() }

// prListPaneWidth is the PR list pane's outer width: the whole window, or 0
// when a narrow window shows the preview instead.
func (m Model) prListPaneWidth() int {
	if m.narrow() {
		if m.prList.previewShown {
			return 0
		}
		return m.w
	}
	ratio := m.listSplitRatio
	if ratio <= 0 {
		ratio = prListPaneRatio
	}
	listPaneW := max(4, m.w*ratio/100)
	minPaneW := max(14, m.diffMinPaneWidth)
	if listPaneW < minPaneW {
		listPaneW = minPaneW
	}
	if m.w-listPaneW < minPaneW {
		listPaneW = max(minPaneW, m.w-minPaneW)
	}
	return listPaneW
}

func (m *Model) layout() {
	if m.w <= 0 || m.h <= 0 {
		return
	}
	if m.screen == prListScreen {
		bodyH := max(3, m.h-m.headerHeight()-footerLines-paneChromeH)
		// The list screen has its own ratio: diff.split_ratio shapes the
		// detail screen's conversation/review split, and a narrow reviewer
		// setting must not squeeze the PR list too.
		listPaneW := m.prListPaneWidth()
		listW := max(4, listPaneW-paneChromeW)
		detailW := max(4, m.w-listPaneW-paneChromeW)
		if !m.ready {
			m.list = viewport.New(viewport.WithWidth(listW), viewport.WithHeight(bodyH))
			m.detail = viewport.New(viewport.WithWidth(detailW), viewport.WithHeight(bodyH))
			m.ready = true
		} else {
			if m.list.Width() != listW {
				clear(m.prList.rowCache)
			}
			m.list.SetWidth(listW)
			m.list.SetHeight(bodyH)
			m.detail.SetWidth(detailW)
			m.detail.SetHeight(bodyH)
		}
		return
	}
	ratio := m.diffSplitRatio
	if ratio <= 0 {
		ratio = listRatio
	}
	minPaneW := max(14, m.diffMinPaneWidth)
	if minPaneW > m.w/2 {
		minPaneW = max(8, m.w/2)
	}
	var leftPaneW, rightPaneW int
	conversationWide := m.singleSide() && m.detailView.focus == focusConversation
	if conversationWide {
		leftPaneW, rightPaneW = m.w, 0
	} else if m.singleSide() {
		leftPaneW, rightPaneW = 0, m.w
	} else {
		leftPaneW = max(minPaneW, m.w*ratio/100)
		rightPaneW = m.w - leftPaneW
		if rightPaneW < minPaneW {
			rightPaneW = minPaneW
			leftPaneW = max(minPaneW, m.w-minPaneW)
		}
	}
	listW, rightW := 0, max(4, rightPaneW-paneChromeW)
	if leftPaneW > 0 {
		listW = max(4, leftPaneW-paneChromeW)
	}
	bodyH := m.h - m.headerHeight() - footerLines - paneChromeH
	if bodyH < 3 {
		bodyH = 3
	}
	// The file list and the diff share one frame, split by an inner rule, so
	// the review side reads as a single region instead of two boxes.
	explorerW, detailW := 1, rightW
	if m.fileExplorerMode() {
		explorerW = max(14, rightW/3)
		if rightW-explorerW-dividerW < 20 {
			explorerW = max(8, rightW-dividerW-20)
		}
		detailW = max(4, rightW-explorerW-dividerW)
	}
	if !m.ready {
		m.list = viewport.New(viewport.WithWidth(listW), viewport.WithHeight(max(1, bodyH-1)))
		m.explorer = viewport.New(viewport.WithWidth(explorerW), viewport.WithHeight(bodyH))
		m.detail = viewport.New(viewport.WithWidth(detailW), viewport.WithHeight(bodyH))
		m.ready = true
	} else {
		m.list.SetWidth(listW)
		m.list.SetHeight(bodyH)
		if m.detailView.active == conversationTab {
			m.list.SetHeight(max(1, bodyH-1))
		}
		m.explorer.SetWidth(explorerW)
		m.explorer.SetHeight(bodyH)
		m.detail.SetWidth(detailW)
		m.detail.SetHeight(bodyH)
	}
	// A hidden review side keeps the reviewer at its last size: shrinking
	// Neovim to the placeholder width collapses its windows for good.
	if m.diffTerminal != nil && rightPaneW > 0 {
		m.diffTerminal.Resize(detailW, bodyH)
	}
}
