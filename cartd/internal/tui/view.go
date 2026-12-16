package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
)

var (
	styleHeader      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("57")).Padding(0, 1)
	styleStatusOK    = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleStatusErr   = lipgloss.NewStyle().Foreground(lipgloss.Color("196")).Bold(true)
	stylePane        = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	stylePaneFocused = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1)
	styleTitle       = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("75"))
	styleSelected    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("62"))
	styleMuted       = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleActiveTab   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("63")).Padding(0, 1)
	styleInactiveTab = lipgloss.NewStyle().Foreground(lipgloss.Color("248")).Padding(0, 1)
	styleFooter      = lipgloss.NewStyle().Foreground(lipgloss.Color("250")).Background(lipgloss.Color("236")).Padding(0, 1)
	styleModal       = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).BorderForeground(lipgloss.Color("63")).Padding(1, 2)
)

type uiLayout struct {
	w       int
	h       int
	stacked bool
	runsW   int // inner width (excluding 2 border cols)
	runsH   int // outer height (including 2 border rows)
	nodesW  int
	nodesH  int
	inspW   int
	inspH   int
	vpW     int
	vpH     int
	modalW  int
}

// computeLayout is shared by resizeViewport() and View() so scroll math and rendering never diverge.
// Total rendered height = 1 (header) + 1 (status) + top + inspH + 1 (footer) == h.
func computeLayout(rawW, rawH int) uiLayout {
	w, h := rawW, rawH
	if w <= 0 {
		w = 100
	}
	if h <= 0 {
		h = 30
	}
	if w < 40 {
		w = 40
	}
	if h < 16 {
		h = 16
	}

	bodyH := h - 3 // header(1) + status(1) + footer(1)
	stacked := w < 90
	var runsW, runsH, nodesW, nodesH, inspH int
	if stacked {
		runsW = w - 2
		nodesW = w - 2
		// Allocate >=4 rows to Runs, >=4 rows to Nodes, remaining >=5 rows to Inspector.
		topH := (bodyH * 55) / 100
		if topH < 8 {
			topH = 8
		}
		if bodyH-topH < 5 {
			topH = bodyH - 5
		}
		runsH = topH / 2
		if runsH < 4 {
			runsH = 4
		}
		nodesH = topH - runsH
		if nodesH < 4 {
			nodesH = 4
		}
		inspH = bodyH - runsH - nodesH
	} else {
		leftW := w / 3
		if leftW < 28 {
			leftW = 28
		}
		rightW := w - leftW
		runsW = leftW - 2
		nodesW = rightW - 2
		topH := bodyH / 2
		if topH < 5 {
			topH = 5
		}
		runsH = topH
		nodesH = topH
		inspH = bodyH - topH
	}
	if inspH < 5 {
		inspH = 5
	}

	inspW := w - 2
	vpW := inspW - 2
	if vpW < 10 {
		vpW = 10
	}
	vpH := inspH - 3 // 2 borders + 1 tab header line
	if vpH < 2 {
		vpH = 2
	}

	modalW := w - 8
	if modalW > 86 {
		modalW = 86
	}
	if modalW < 36 {
		modalW = 36
	}

	return uiLayout{
		w:       w,
		h:       h,
		stacked: stacked,
		runsW:   runsW,
		runsH:   runsH,
		nodesW:  nodesW,
		nodesH:  nodesH,
		inspW:   inspW,
		inspH:   inspH,
		vpW:     vpW,
		vpH:     vpH,
		modalW:  modalW,
	}
}

func (m *Model) View() string {
	lay := computeLayout(m.width, m.height)

	if m.modal != ModalNone {
		return m.renderModal(lay)
	}

	header := m.renderHeader(lay.w)
	statusLine := m.renderStatusBanner(lay.w)
	footer := m.renderFooter(lay.w)

	var topSection string
	if lay.stacked {
		runsPane := m.renderRunsPane(lay.runsW, lay.runsH)
		nodesPane := m.renderNodesPane(lay.nodesW, lay.nodesH)
		topSection = lipgloss.JoinVertical(lipgloss.Left, runsPane, nodesPane)
	} else {
		runsPane := m.renderRunsPane(lay.runsW, lay.runsH)
		nodesPane := m.renderNodesPane(lay.nodesW, lay.nodesH)
		topSection = lipgloss.JoinHorizontal(lipgloss.Top, runsPane, nodesPane)
	}

	inspPane := m.renderInspectorPane(lay.inspW, lay.inspH, lay.vpW, lay.vpH)
	return lipgloss.JoinVertical(lipgloss.Left, header, statusLine, topSection, inspPane, footer)
}

func (m *Model) renderHeader(w int) string {
	mode := "local"
	if m.cfg.IsRemote {
		mode = "remote"
	}
	var badges []string
	for _, h := range m.harnesses {
		if h.GetName() == "mock" {
			continue
		}
		state := "off"
		if h.GetReady() && h.GetRiskAcked() {
			state = "ready"
		} else if h.GetReady() {
			state = "unacked"
		}
		badges = append(badges, fmt.Sprintf("%s:%s", h.GetName(), state))
	}
	innerW := w - 2 // Padding(0, 1)
	if innerW < 10 {
		innerW = 10
	}
	right := strings.Join(badges, " ")
	left := fmt.Sprintf("cart tui [%s] %s", mode, m.cfg.RepoDir)

	maxRight := innerW / 2
	if len([]rune(right)) > maxRight {
		right = truncate(right, maxRight)
	}
	availLeft := innerW - len([]rune(right)) - 1
	if availLeft < 8 {
		availLeft = 8
	}
	left = truncate(left, availLeft)
	gap := innerW - len([]rune(left)) - len([]rune(right))
	if gap < 1 {
		gap = 1
	}
	line := truncate(left+strings.Repeat(" ", gap)+right, innerW)
	return styleHeader.Width(w).MaxHeight(1).Render(line)
}

func (m *Model) renderStatusBanner(w int) string {
	if m.statusMsg == "" {
		msg := truncate("Ready. Press 's' to analyze/spec, 'p' to plan, 'n' to run, 'd' for doctor.", w)
		return styleMuted.Width(w).MaxHeight(1).Render(msg)
	}
	text := truncate(sanitizeSingleLine(m.statusMsg), w-2)
	if m.statusErr {
		return styleStatusErr.Width(w).MaxHeight(1).Render("! " + text)
	}
	return styleStatusOK.Width(w).MaxHeight(1).Render("✓ " + text)
}

func (m *Model) renderRunsPane(innerW, outerH int) string {
	box := stylePane
	if m.focus == PaneRuns {
		box = stylePaneFocused
	}
	if innerW < 10 {
		innerW = 10
	}
	contentW := innerW - 2 // Padding(0, 1)
	var lines []string
	lines = append(lines, styleTitle.Render(truncate("Runs", contentW)))
	if len(m.runs) == 0 {
		lines = append(lines, styleMuted.Render(truncate("(no runs yet — press 's', 'p', or 'n')", contentW)))
	} else {
		maxRows := outerH - 3 // 2 borders + 1 title
		if maxRows < 1 {
			maxRows = 1
		}
		start := 0
		if m.runCursor >= maxRows {
			start = m.runCursor - maxRows + 1
		}
		for i := start; i < len(m.runs) && i < start+maxRows; i++ {
			r := m.runs[i]
			prefix := "  "
			if i == m.runCursor {
				prefix = "▸ "
			}
			line := fmt.Sprintf("%s%-24s %s", prefix, shortRunID(r.GetRunId()), shortRunStatus(r.GetStatus()))
			line = truncate(line, contentW)
			if i == m.runCursor {
				line = styleSelected.Render(line)
			}
			lines = append(lines, line)
		}
	}
	return box.Width(innerW).Height(outerH - 2).MaxHeight(outerH).Render(strings.Join(lines, "\n"))
}

func (m *Model) renderNodesPane(innerW, outerH int) string {
	box := stylePane
	if m.focus == PaneNodes {
		box = stylePaneFocused
	}
	if innerW < 10 {
		innerW = 10
	}
	contentW := innerW - 2
	var lines []string
	title := "Graph & Nodes"
	if m.currentRun != nil {
		s := m.currentRun.GetSummary()
		title = fmt.Sprintf("Graph & Nodes [%s]", shortRunStatus(s.GetStatus()))
		if s.GetFinalBranch() != "" {
			title += " " + s.GetFinalBranch()
		}
	}
	lines = append(lines, styleTitle.Render(truncate(title, contentW)))

	if m.currentRun == nil || len(m.currentRun.GetNodes()) == 0 {
		lines = append(lines, styleMuted.Render(truncate("(select a run to inspect its frozen graph)", contentW)))
	} else {
		nodes := m.currentRun.GetNodes()
		// Reserve 1 inline detail line only when outerH >= 5 so at least 1 node row always fits cleanly.
		showDetail := outerH >= 5
		maxRows := outerH - 3
		if showDetail {
			maxRows = outerH - 4
		}
		if maxRows < 1 {
			maxRows = 1
		}
		start := 0
		if m.nodeCursor >= maxRows {
			start = m.nodeCursor - maxRows + 1
		}
		for i := start; i < len(nodes) && i < start+maxRows; i++ {
			n := nodes[i]
			prefix := "  "
			if i == m.nodeCursor {
				prefix = "▸ "
			}
			line := fmt.Sprintf("%s%s %-18s %-6s %-16s att=%d",
				prefix,
				nodeStatusGlyph(n.GetStatus()),
				n.GetId(),
				shortNodeKind(n.GetKind()),
				shortNodeStatus(n.GetStatus()),
				n.GetAttempt(),
			)
			if n.GetExecutor() != "" {
				line += " (" + n.GetExecutor() + ")"
			}
			line = truncate(line, contentW)
			if i == m.nodeCursor {
				line = styleSelected.Render(line)
			}
			lines = append(lines, line)
		}
		if showDetail {
			if sel := m.selectedNode(); sel != nil {
				if spec := findNodeSpec(m.currentRun.GetGraph(), sel.GetId()); spec != nil && sel.GetKind() == cartv1.NodeKind_NODE_KIND_GATE && spec.GetPrompt() != "" {
					promptOneLine := sanitizeSingleLine(spec.GetPrompt())
					lines = append(lines, styleMuted.Render(truncate("  gate prompt: "+promptOneLine, contentW)))
				} else if sel.GetLastError() != "" {
					errLine := sanitizeSingleLine(sel.GetLastError())
					lines = append(lines, styleStatusErr.Render(truncate("  error: "+errLine, contentW)))
				} else if sel.GetExportedBranch() != "" {
					lines = append(lines, styleMuted.Render(truncate("  branch: "+sel.GetExportedBranch(), contentW)))
				}
			}
		}
	}
	return box.Width(innerW).Height(outerH - 2).MaxHeight(outerH).Render(strings.Join(lines, "\n"))
}

func (m *Model) renderInspectorPane(innerW, outerH, vpW, vpH int) string {
	box := stylePane
	if m.focus == PaneInspector {
		box = stylePaneFocused
	}
	if innerW < 10 {
		innerW = 10
	}
	tabs := []struct {
		tab   InspectorTab
		label string
	}{
		{TabEvents, "[1]Events"},
		{TabLog, "[2]Log"},
		{TabDiffPlan, "[3]Diff/Plan"},
	}
	var tabParts []string
	for _, t := range tabs {
		if m.inspectorTab == t.tab {
			tabParts = append(tabParts, styleActiveTab.Render(t.label))
		} else {
			tabParts = append(tabParts, styleInactiveTab.Render(t.label))
		}
	}
	header := lipgloss.NewStyle().MaxWidth(vpW).MaxHeight(1).Render(strings.Join(tabParts, " "))

	// Copy viewport value so View() remains pure and never mutates model state.
	vp := m.viewport
	vp.Width = vpW
	vp.Height = vpH
	content := header + "\n" + vp.View()
	return box.Width(innerW).Height(outerH - 2).MaxHeight(outerH).Render(content)
}

func (m *Model) renderFooter(w int) string {
	hints := []string{
		"Tab:Pane",
		"s:Spec",
		"p:Plan",
		"n:Run",
		"a:Approve",
		"t:Retry",
		"i:Shell",
		"x:Reject",
		"m:Apply",
		"c:Clean",
		"d:Doctor",
		"r:Refresh",
		"q:Quit",
	}
	return styleFooter.Width(w).MaxHeight(1).Render(truncate(strings.Join(hints, "  "), w-2))
}

func (m *Model) renderModal(lay uiLayout) string {
	modalW := lay.modalW
	innerW := modalW - 6
	if innerW < 24 {
		innerW = 24
	}

	var b strings.Builder
	switch m.modal {
	case ModalAnalyze:
		b.WriteString(styleTitle.Render(truncate("Analyze & Write Spec (StartPTY ANALYSIS)", innerW)) + "\n\n")
		label0 := "  Topic / goal (optional):"
		label1 := "  Spec file path:         "
		label2 := "  Analysis harness:       "
		switch m.analyzeFocusField {
		case 0:
			label0 = "▸ Topic / goal (optional):"
		case 1:
			label1 = "▸ Spec file path:         "
		default:
			label2 = "▸ Analysis harness:       "
		}
		harness := "shell"
		if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
			harness = m.planHarnesses[m.planHarnessIdx]
		}
		b.WriteString(label0 + "\n  " + m.textInput.View() + "\n\n")
		b.WriteString(label1 + "\n  " + m.specPathInput.View() + "\n\n")
		b.WriteString(fmt.Sprintf("%s < %s >  (←/→)\n\n", label2, harness))
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Tab: next field  •  Enter: launch analysis PTY  •  Esc: cancel"))

	case ModalSpecReview:
		b.WriteString(styleTitle.Render(truncate("Spec Review: "+m.specReviewPath, innerW)) + "\n\n")
		if m.specReviewErr != "" {
			b.WriteString(styleStatusErr.Render("Failed to load spec:\n"+m.specReviewErr) + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("s: Re-open Analysis  •  e: Edit in $EDITOR  •  Esc: close"))
		} else if strings.TrimSpace(m.specReviewContent) == "" {
			b.WriteString(styleStatusErr.Render("Spec file is empty.") + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("s: Re-open Analysis  •  e: Edit in $EDITOR  •  Esc: close"))
		} else {
			footer := "Enter: Proceed to Plan  •  e: Edit in $EDITOR  •  s: Re-open Analysis  •  Esc: close"
			wrapW := modalW - 4
			if wrapW < innerW {
				wrapW = innerW
			}
			footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
			errLines := 0
			if m.statusMsg != "" && m.statusErr {
				errLines = 2
			}
			// Overhead: 4 (modal border+padding) + 2 (title+blank) + 1 (blank after preview) + errLines + footerLines.
			availPreview := lay.h - (7 + errLines + footerLines)
			if availPreview < 2 {
				availPreview = 2
			}
			rawLines := strings.Split(strings.TrimRight(m.specReviewContent, "\r\n"), "\n")
			maxPreviewLines := availPreview
			if len(rawLines) > availPreview {
				maxPreviewLines = availPreview - 1
				if maxPreviewLines < 1 {
					maxPreviewLines = 1
				}
			}
			clamped := make([]string, 0, maxPreviewLines+1)
			for i := 0; i < len(rawLines) && i < maxPreviewLines; i++ {
				line := strings.ReplaceAll(strings.TrimRight(rawLines[i], "\r"), "\t", "  ")
				clamped = append(clamped, truncate(line, innerW))
			}
			if len(rawLines) > maxPreviewLines {
				clamped = append(clamped, styleMuted.Render(truncate(fmt.Sprintf("... (%d more lines)", len(rawLines)-maxPreviewLines), innerW)))
			}
			b.WriteString(strings.Join(clamped, "\n") + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render(footer))
		}

	case ModalPlan:
		b.WriteString(styleTitle.Render(truncate("Plan with LLM (StartPTY PLANNING)", innerW)) + "\n\n")
		label0 := "  Task goal (optional): "
		label1 := "  Spec file (optional): "
		label2 := "  Plan file path:       "
		label3 := "  Planner harness:      "
		switch m.planFocusField {
		case 0:
			label0 = "▸ Task goal (optional): "
		case 1:
			label1 = "▸ Spec file (optional): "
		case 2:
			label2 = "▸ Plan file path:       "
		default:
			label3 = "▸ Planner harness:      "
		}
		harness := "shell"
		if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
			harness = m.planHarnesses[m.planHarnessIdx]
		}
		b.WriteString(label0 + "\n  " + m.textInput.View() + "\n")
		b.WriteString(label1 + "\n  " + m.specPathInput.View() + "\n")
		b.WriteString(label2 + "\n  " + m.planPathInput.View() + "\n")
		b.WriteString(fmt.Sprintf("%s < %s >  (←/→)\n\n", label3, harness))
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Tab: next field  •  Enter: launch planner PTY  •  Esc: cancel"))

	case ModalRunPlan:
		b.WriteString(styleTitle.Render("Evaluate & Run Existing Plan") + "\n\n")
		b.WriteString("Plan file path:\n  " + m.textInput.View() + "\n\n")
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Enter: evaluate plan  •  Esc: cancel"))

	case ModalPlanReview:
		b.WriteString(styleTitle.Render(truncate("Plan Review: "+m.planReviewPath, innerW)) + "\n\n")
		if m.planReviewErr != "" {
			b.WriteString(styleStatusErr.Render("Evaluation failed:\n"+m.planReviewErr) + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("p: Re-open Planner  •  e: Edit in $EDITOR  •  Esc: close"))
		} else if m.planEval != nil {
			preview := m.planEval.GetPreview()
			maxPreviewLines := lay.h - 13
			if maxPreviewLines < 3 {
				maxPreviewLines = 3
			}
			pLines := strings.Split(strings.TrimSpace(preview), "\n")
			if len(pLines) > maxPreviewLines {
				pLines = append(pLines[:maxPreviewLines], "... (truncated)")
			}
			b.WriteString(strings.Join(pLines, "\n") + "\n\n")
			b.WriteString(fmt.Sprintf("Options: [d] include-dirty=%v   [v] revalidate=%v\n\n", m.planIncludeDirty, m.planRevalidate))
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("Enter: Approve & Run  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close"))
		}

	case ModalRetryHint:
		nodeID := ""
		if n := m.selectedNode(); n != nil {
			nodeID = n.GetId()
		}
		b.WriteString(styleTitle.Render("Retry Paused Node: "+nodeID) + "\n\n")
		b.WriteString("Optional hint appended to failure summary:\n  " + m.textInput.View() + "\n\n")
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Enter: schedule retry  •  Esc: cancel"))

	case ModalCompleteIntervention:
		b.WriteString(styleTitle.Render(fmt.Sprintf("Complete Human Intervention (%s)", m.interventionNodeID)) + "\n\n")
		b.WriteString(fmt.Sprintf("Worktree: %s\n", truncate(m.interventionWorktree, innerW-10)))
		if m.interventionErr != "" {
			b.WriteString("\n" + styleStatusErr.Render("Verification failed (worktree preserved):\n"+m.interventionErr) + "\n")
		}
		m.appendModalError(&b, innerW)
		b.WriteString("\n" + styleMuted.Render("Enter: Verify allow_write + Oracle & Complete  •  i: Re-open shell  •  Esc: leave paused"))

	case ModalConfirmReject:
		b.WriteString(styleTitle.Render("Reject Run to Replan") + "\n\n")
		b.WriteString(fmt.Sprintf("Stop run %q permanently for replanning?\n\n", m.selectedRunID()))
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("y / Enter: confirm stop  •  n / Esc: cancel"))

	case ModalApply:
		finalBranch := ""
		if m.currentRun != nil {
			finalBranch = m.currentRun.GetSummary().GetFinalBranch()
		}
		b.WriteString(styleTitle.Render("Apply Completed Run Branch") + "\n\n")
		b.WriteString(fmt.Sprintf("Source: %s\n\n", truncate(finalBranch, innerW-8)))
		b.WriteString("Target branch name:\n  " + m.textInput.View() + "\n\n")
		mode := "NEW branch only (default)"
		if m.applyFFOnly {
			mode = "--ff-only (fast-forward existing branch)"
		}
		b.WriteString(fmt.Sprintf("Strategy: %s   [Ctrl+F to toggle]\n\n", mode))
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Enter: apply branch  •  Esc: cancel"))

	case ModalConfirmClean:
		b.WriteString(styleTitle.Render("Clean Exported Run Branches") + "\n\n")
		b.WriteString(fmt.Sprintf("Delete all cart/%s/* branches from local repository?\n\n", m.selectedRunID()))
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("y / Enter: confirm clean  •  n / Esc: cancel"))

	case ModalDoctor:
		b.WriteString(styleTitle.Render("Harness Doctor & Risk Acknowledgment") + "\n\n")
		if len(m.harnesses) == 0 {
			b.WriteString(styleMuted.Render("(loading harness status...)") + "\n")
		} else {
			for i, h := range m.harnesses {
				prefix := "  "
				if i == m.doctorCursor {
					prefix = "▸ "
				}
				line := fmt.Sprintf("%s%-8s installed=%-5v ready=%-5v acked=%-5v conc=%d  (%s)",
					prefix, h.GetName(), h.GetInstalled(), h.GetReady(), h.GetRiskAcked(), h.GetMaxConcurrency(), h.GetDetail())
				line = truncate(line, innerW)
				if i == m.doctorCursor {
					line = styleSelected.Render(line)
				}
				b.WriteString(line + "\n")
			}
		}
		b.WriteString("\n")
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("↑/↓: select  •  k: Ack legal risk  •  l: Login PTY  •  r: refresh  •  Esc: close"))
	}

	box := styleModal.Width(modalW).Render(b.String())
	return lipgloss.Place(lay.w, lay.h, lipgloss.Center, lipgloss.Center, box)
}

func (m *Model) appendModalError(b *strings.Builder, innerW int) {
	if m.statusMsg != "" && m.statusErr {
		b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + "\n\n")
	}
}

func sanitizeSingleLine(s string) string {
	r := strings.NewReplacer("\r\n", " | ", "\n", " | ", "\r", " | ")
	return strings.TrimSpace(r.Replace(s))
}

func truncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

func shortRunID(id string) string {
	if len(id) <= 24 {
		return id
	}
	return id[:24]
}

func shortRunStatus(st cartv1.RunStatus) string {
	switch st {
	case cartv1.RunStatus_RUN_STATUS_RUNNING:
		return "RUN"
	case cartv1.RunStatus_RUN_STATUS_PAUSED:
		return "PAU"
	case cartv1.RunStatus_RUN_STATUS_COMPLETED:
		return "OK"
	case cartv1.RunStatus_RUN_STATUS_STOPPED:
		return "STOP"
	case cartv1.RunStatus_RUN_STATUS_FAILED:
		return "ERR"
	default:
		return "?"
	}
}

func shortNodeKind(k cartv1.NodeKind) string {
	switch k {
	case cartv1.NodeKind_NODE_KIND_NODE:
		return "node"
	case cartv1.NodeKind_NODE_KIND_JOIN:
		return "join"
	case cartv1.NodeKind_NODE_KIND_MERGE:
		return "merge"
	case cartv1.NodeKind_NODE_KIND_GATE:
		return "gate"
	default:
		return "?"
	}
}

func shortNodeStatus(st cartv1.NodeStatus) string {
	return strings.TrimPrefix(st.String(), "NODE_STATUS_")
}

func nodeStatusGlyph(st cartv1.NodeStatus) string {
	switch st {
	case cartv1.NodeStatus_NODE_STATUS_PASSED:
		return "✓"
	case cartv1.NodeStatus_NODE_STATUS_RUNNING, cartv1.NodeStatus_NODE_STATUS_VERIFYING, cartv1.NodeStatus_NODE_STATUS_RETRYING:
		return "●"
	case cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN:
		return "⏸"
	case cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED, cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED, cartv1.NodeStatus_NODE_STATUS_FAILED:
		return "✗"
	default:
		return "○"
	}
}
