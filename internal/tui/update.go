package tui

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	bspinner "charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

// detectTMUXTrueColor runs off the update loop and upgrades only when tmux
// explicitly advertises RGB for its client. Failure leaves the profile alone.
func detectTMUXTrueColor() tea.Msg {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	args := []string{"display-message", "-p"}
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		args = append(args, "-t", pane)
	}
	args = append(args, "#{client_termfeatures}")
	out, err := exec.CommandContext(ctx, "tmux", args...).Output()
	if err != nil {
		return nil
	}
	for feature := range strings.SplitSeq(strings.TrimSpace(string(out)), ",") {
		if feature == "RGB" {
			return tea.ColorProfileMsg{Profile: colorprofile.TrueColor}
		}
	}
	return nil
}

func isShiftTab(msg tea.KeyPressMsg) bool {
	return msg.String() == "shift+tab"
}

func reservedReviewKey(msg tea.Msg) bool {
	keyMsg, ok := msg.(tea.KeyPressMsg)
	return ok && (key.Matches(keyMsg, keys.FocusLeft) || key.Matches(keyMsg, keys.Focus) || isShiftTab(keyMsg))
}

// asyncCompletion reports messages that must reach their handlers even while a
// modal popup owns the keyboard. Dropping them used to leave in-flight state
// stuck: reviewSubmitting had no recovery path until restart, refreshing and
// remoteCommentBusy stalled, and the CI polling chain died.
func asyncCompletion(msg tea.Msg) bool {
	switch msg.(type) {
	case prListRefreshed, prStacksResolved, currentBranchPRLoaded, prPreviewDue, prPreviewLoaded,
		remoteRefsLoaded, remoteCommitsLoaded, remoteConflictsLoaded, remoteFilesLoaded,
		githubMetadataRefreshed, githubConversationRefreshed, publishDone, reviewSubmitted, remoteCommentDone,
		outboxFlushed,
		prStatusDone, prActionDone, ciPolled, ciPollTick, prListPollTick, viewPolled, navigatorWatchTick, navigatorChanged, ciCommandDone, localCIEvent, localCIDone, mergeAttestation, diffRendered,
		richBodiesLoaded, avatarColorsLoaded, listAvatarColorsLoaded, conversationWarmed,
		localLoaded, localPollTick, localStatePolled, localBranchReloaded, checkoutReloaded, prTargetPrepared, rawDetailLoaded, baseResolved,
		cacheSaved, navigatorCacheSaved,
		browserDone, tea.WindowSizeMsg, tea.ColorProfileMsg, bspinner.TickMsg:
		return true
	}
	return false
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// A modal popup owns the keyboard only; async completions fall through to
	// the main switch below so background work keeps landing. The embedded
	// PTY's lifecycle messages pass too: its output listener is re-armed only
	// by handling the previous chunk, so dropping one freezes the review pane.
	if m.overlay != nil && !asyncCompletion(msg) && !m.diffTerminal.Handles(msg) {
		if keyMsg, ok := msg.(tea.KeyPressMsg); ok {
			return m.overlay.handleKey(m, keyMsg)
		}
		// A modal popup owns the mouse too: wheel and stray clicks must not
		// scroll or activate anything underneath. Overlays opt in to their
		// own mouse handling via overlayMouseHandler; this runs before the
		// overlayMsgHandler dispatch so the editor overlay's textarea never
		// sees mouse events.
		if mouseMsg, ok := msg.(tea.MouseMsg); ok {
			if handler, ok := m.overlay.(overlayMouseHandler); ok {
				return handler.handleMouse(m, mouseMsg)
			}
			return m, nil
		}
		// The editor overlay also needs non-key messages (cursor blink).
		if handler, ok := m.overlay.(overlayMsgHandler); ok {
			return handler.handleMsg(m, msg)
		}
		return m, nil
	}
	if m.diffTerminal != nil && m.diffTerminal.Handles(msg) && !reservedReviewKey(msg) {
		cmd := m.diffTerminal.Update(msg)
		if !m.diffTerminal.Available() {
			if err := m.diffTerminal.Err(); err != nil {
				m.status = err.Error() + " · showing raw diff"
			}
			if m.detailView.focus == focusReview {
				m.detailView.focus = focusConversation
			}
			m.detailView.reviewWide = false
			m.layout()
			return m, tea.Batch(cmd, m.sync())
		}
		return m, cmd
	}

	switch msg := msg.(type) {
	case tea.ColorProfileMsg:
		if os.Getenv("TMUX") != "" && msg.Profile == colorprofile.TrueColor {
			// A profile change does not invalidate unchanged renderer cells.
			// Repaint so the initial downsampled colors do not remain onscreen.
			return m, tea.ClearScreen
		}
		// colorprofile checks RGB/Tc in `tmux info`, but terminal-features
		// can enable RGB without either terminfo flag being present.
		if os.Getenv("TMUX") != "" && (msg.Profile == colorprofile.ANSI || msg.Profile == colorprofile.ANSI256) {
			return m, detectTMUXTrueColor
		}
		return m, nil

	case bspinner.TickMsg:
		var cmd tea.Cmd
		m.loadSpinner, cmd = m.loadSpinner.Update(msg)
		if !m.isLoading() {
			m.spinnerRunning = false
			return m, nil
		}
		return m, cmd

	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.help.SetWidth(msg.Width)
		if m.overlayHostsEditor() {
			m.sizeLocalEditor() // keep the open editor overlay fitting the new size
		}
		m.layout()
		if m.screen == detailScreen {
			// Mermaid diagrams are rendered at the pane width; re-render them
			// for the new size.
			return m, tea.Batch(m.sync(), m.dispatchRichContent())
		}
		return m, m.sync()

	case prListRefreshed:
		next, cmd := m.handlePRListRefreshed(msg)
		return next, cmd
	case prStacksResolved:
		next, cmd := m.handlePRStacksResolved(msg)
		return next, cmd
	case currentBranchPRLoaded:
		next, cmd := m.handleCurrentBranchPRLoaded(msg)
		return next, cmd
	case prPreviewDue:
		next, cmd := m.handlePRPreviewDue(msg)
		return next, cmd
	case prPreviewLoaded:
		next, cmd := m.handlePRPreviewLoaded(msg)
		return next, cmd
	case ciCommandDone:
		if msg.generation == m.targetGeneration {
			m.ciCommandLoading = false
			m.ciCommandOutput, m.ciCommandSteps, m.ciCommandError = msg.output, msg.steps, ""
			if msg.err != nil {
				m.ciCommandError = msg.err.Error()
			}
			m.detailView.checksRenderValid = false
			m.layout()
		}
		return m, m.sync()
	case localCIEvent:
		m.applyLocalCIEvent(msg.event)
		m.detailView.checksRenderValid = false
		return m, tea.Batch(m.sync(), waitLocalCI(msg.events))
	case localCIDone:
		m.localCI.running, m.localCI.note = false, msg.note
		m.detailView.checksRenderValid = false
		return m, m.sync()
	case diffRendered:
		next, cmd := m.handleDiffRendered(msg)
		return next, cmd
	case rawDetailLoaded:
		next, cmd := m.handleRawDetailLoaded(msg)
		return next, cmd
	case mergeAttestation:
		if o := m.prActionPopup(); o.action == mergePR && o.pr.Number == msg.number {
			o.attestation = &msg
			m.overlay = o
		}
		return m, nil
	case prActionDone:
		next, cmd := m.handlePRActionDone(msg)
		return next, cmd
	case checkoutReloaded:
		next, cmd := m.handleCheckoutReloaded(msg)
		return next, cmd
	case browserDone:
		next, cmd := m.handleBrowserDone(msg)
		return next, cmd
	case publishDone:
		next, cmd := m.handlePublishDone(msg)
		return next, cmd
	case reviewSubmitted:
		next, cmd := m.handleReviewSubmitted(msg)
		return next, cmd
	case remoteCommentDone:
		next, cmd := m.handleRemoteCommentDone(msg)
		return next, cmd
	case outboxFlushed:
		next, cmd := m.handleOutboxFlushed(msg)
		return next, cmd
	case prStatusDone:
		next, cmd := m.handlePRStatusDone(msg)
		return next, cmd
	case remoteRefsLoaded:
		next, cmd := m.handleRemoteRefsLoaded(msg)
		return next, cmd
	case remoteCommitsLoaded:
		next, cmd := m.handleRemoteCommitsLoaded(msg)
		return next, cmd
	case remoteConflictsLoaded:
		next, cmd := m.handleRemoteConflictsLoaded(msg)
		return next, cmd
	case remoteFilesLoaded:
		next, cmd := m.handleRemoteFilesLoaded(msg)
		return next, cmd
	case localLoaded:
		next, cmd := m.handleLocalLoaded(msg)
		return next, cmd
	case prTargetPrepared:
		next, cmd := m.handlePRTargetPrepared(msg)
		return next, cmd
	case localPollTick:
		if msg.generation != m.localGeneration {
			return m, nil
		}
		return m, pollLocalState(msg.generation)
	case localStatePolled:
		next, cmd := m.handleLocalStatePolled(msg)
		return next, cmd
	case localBranchReloaded:
		next, cmd := m.handleLocalBranchReloaded(msg)
		return next, cmd
	case navigatorCacheSaved:
		if msg.err != nil {
			m.status = "PR list cache: " + msg.err.Error()
		}
		return m, nil
	case cacheSaved:
		if msg.err != nil {
			m.status = "GitHub cache: " + msg.err.Error()
		} else if strings.HasPrefix(m.status, "GitHub cache") {
			m.status = ""
		}
		return m, nil
	case baseResolved:
		next, cmd := m.handleBaseResolved(msg)
		return next, cmd
	case ciPollTick:
		if m.ciPollTargetsCurrentPR(msg.generation) && !m.refreshing && m.cache.PR.Number == msg.number && m.detailMode() == modeLive && (m.cache.PR.State == "" || strings.EqualFold(m.cache.PR.State, "OPEN")) {
			return m, pollCI(m.client, msg.generation, msg.number)
		}
		return m, nil
	case prListPollTick:
		if msg.seq != m.prListPollSeq {
			return m, nil
		}
		return m, tea.Batch(schedulePRListPoll(m.prListPollSeq), m.pollPRLists())
	case viewPolled:
		next, cmd := m.handleViewPolled(msg)
		return next, cmd
	case navigatorWatchTick:
		if msg.seq != m.navigatorWatchSeq {
			return m, nil
		}
		return m, tea.Batch(scheduleNavigatorWatch(m.navigatorWatchSeq), watchNavigator(m.navigatorPath, m.navigatorModTime))
	case navigatorChanged:
		next, cmd := m.handleNavigatorChanged(msg)
		return next, cmd
	case ciPolled:
		next, cmd := m.handleCIPolled(msg)
		return next, cmd
	case githubMetadataRefreshed:
		next, cmd := m.handleGitHubMetadataRefreshed(msg)
		return next, cmd
	case githubConversationRefreshed:
		next, cmd := m.handleGitHubConversationRefreshed(msg)
		return next, cmd
	case richBodiesLoaded:
		// The key hashes width + bodies, so a match proves the result fits the
		// current content even if the generation moved on: nothing resets
		// lastRichContentKey, so discarding here would leave dispatchRichContent
		// returning nil forever and mermaid diagrams missing until a resize.
		if msg.key != richContentKey(m.list.Width()-7, m.cache.PR, m.cache.Comments, m.cache.Activities) {
			return m, nil
		}
		for body, rendered := range msg.bodies {
			m.detailView.cacheRichBody(body, rendered)
		}
		m.detailView.invalidateConversation()
		m.layout()
		return m, m.sync()
	case conversationWarmed:
		return m, m.handleConversationWarmed(msg)
	case avatarColorsLoaded:
		// Key-only check for the same reason as richBodiesLoaded above.
		if msg.key != richContentKey(m.list.Width()-7, m.cache.PR, m.cache.Comments, m.cache.Activities) {
			return m, nil
		}
		if m.avatarColors == nil {
			m.avatarColors = map[string]string{}
		}
		for login, color := range msg.colors {
			m.avatarColors[login] = color
		}
		m.detailView.invalidateConversation()
		m.layout()
		return m, m.sync()
	case listAvatarColorsLoaded:
		if msg.generation != m.prList.generation {
			return m, nil
		}
		if m.avatarColors == nil {
			m.avatarColors = map[string]string{}
		}
		changed := false
		for login, color := range msg.colors {
			if m.avatarColors[login] != color {
				m.avatarColors[login] = color
				changed = true
			}
		}
		// Most arrivals repeat colors already applied; only a new one makes
		// the cached rows stale.
		if !changed {
			return m, nil
		}
		clear(m.prList.rowCache)
		return m, m.sync()
	case tea.MouseMsg:
		next, cmd := m.handleMouse(msg)
		return next, cmd

	case tea.PasteMsg:
		// v1 delivered pastes as key messages; v2 splits them out, so route
		// them to whichever input the equivalent key would have reached.
		if m.screen == prListScreen && m.prList.filterEditing {
			m.prList.filterQuery += msg.Content
			return m, nil
		}
		if m.detailView.focus == focusReview && m.diffTerminal != nil && m.diffTerminal.Available() {
			return m, m.diffTerminal.Update(msg)
		}
		return m, nil

	case tea.KeyPressMsg:
		// A notice reports the last action. Acting again makes it stale, and
		// leaving it up hides the status of whatever runs next — including
		// whether a refresh is running at all.
		m.notice = ""
		next, cmd := m.handleKey(msg)
		return next, cmd
	}

	var cmd tea.Cmd
	m.detail, cmd = m.detail.Update(msg)
	return m, cmd
}
