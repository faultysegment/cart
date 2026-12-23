package tui

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
)

var (
	styleHeader      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("57")).Padding(0, 1)
	styleStatusOK    = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleStatusWarn  = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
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
		if m.height > 0 && m.height < lay.h {
			lay.h = m.height
		}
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
	if sbBadge := sandboxHeaderBadge(m.sandbox); sbBadge != "" {
		badges = append(badges, sbBadge)
	}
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
		msg := truncate("Ready. Press 's' to analyze/spec, 'p' to plan, 'A' for ADRs, 'n' to run, 'd' for doctor.", w)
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
			left := fmt.Sprintf("%s%s %-16s %-5s",
				prefix,
				nodeStatusGlyph(n.GetStatus()),
				n.GetId(),
				shortNodeKind(n.GetKind()),
			)
			right := fmt.Sprintf("%-14s att=%d",
				shortNodeStatus(n.GetStatus()),
				n.GetAttempt(),
			)
			if n.GetExecutor() != "" {
				right += " (" + n.GetExecutor() + ")"
			}
			modeBadge := ""
			if n.GetKind() == cartv1.NodeKind_NODE_KIND_NODE || n.GetKind() == cartv1.NodeKind_NODE_KIND_MERGE {
				switch effectiveNodeMode(n, m.currentRun.GetGraph()) {
				case cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED:
					modeBadge = "[ISO]"
				case cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED:
					modeBadge = "[HOST]"
				default:
					modeBadge = "[UNSP]"
				}
			}
			var plainLine string
			if modeBadge != "" {
				plainLine = fmt.Sprintf("%s %-6s %s", left, modeBadge, right)
			} else {
				plainLine = fmt.Sprintf("%s %s", left, right)
			}
			plainLine = truncate(plainLine, contentW)

			var line string
			if modeBadge == "[HOST]" || modeBadge == "[UNSP]" {
				if idx := strings.Index(plainLine, modeBadge); idx >= 0 {
					before := plainLine[:idx]
					after := plainLine[idx+len(modeBadge):]
					if i == m.nodeCursor {
						warnSel := styleStatusWarn.Background(lipgloss.Color("62"))
						line = styleSelected.Render(before) + warnSel.Render(modeBadge) + styleSelected.Render(after)
					} else {
						line = before + styleStatusWarn.Render(modeBadge) + after
					}
				} else if i == m.nodeCursor {
					line = styleSelected.Render(plainLine)
				} else {
					line = plainLine
				}
			} else if i == m.nodeCursor {
				line = styleSelected.Render(plainLine)
			} else {
				line = plainLine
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
				} else if digest := strings.TrimSpace(sel.GetResolvedImageDigest()); digest != "" {
					detail := "  image: " + shortDigest(digest)
					if sel.GetExportedBranch() != "" {
						detail += "  branch: " + sel.GetExportedBranch()
					} else if img := strings.TrimSpace(sel.GetImage()); img != "" {
						detail = fmt.Sprintf("  image: %s (%s)", img, shortDigest(digest))
					}
					lines = append(lines, styleMuted.Render(truncate(detail, contentW)))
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
		"A:ADRs",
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
		case 2:
			label2 = "▸ Analysis harness:       "
		}
		harness := "shell"
		if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
			harness = m.planHarnesses[m.planHarnessIdx]
		}
		b.WriteString(label0 + "\n  " + m.textInput.View() + "\n")
		b.WriteString(label1 + "\n  " + m.specPathInput.View() + "\n")
		b.WriteString(fmt.Sprintf("%s < %s >  (←/→)\n", label2, harness))
		b.WriteString(m.renderADRPickerField(m.analyzeFocusField == 3, innerW) + "\n\n")
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Tab/↑/↓: field  •  ←/→: choice  •  Space: toggle ADR  •  Enter: launch analysis PTY  •  Esc: cancel"))

	case ModalSpecReview:
		b.WriteString(styleTitle.Render(truncate("Spec Review: "+m.specReviewPath, innerW)) + "\n")
		if m.specReviewErr != "" {
			b.WriteString("\n" + styleStatusErr.Render("Failed to load spec:\n"+m.specReviewErr) + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("s: Re-open Analysis  •  e: Edit in $EDITOR  •  Esc: close"))
		} else if strings.TrimSpace(m.specReviewContent) == "" {
			b.WriteString("\n" + styleStatusErr.Render("Spec file is empty.") + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("s: Re-open Analysis  •  e: Edit in $EDITOR  •  Esc: close"))
		} else {
			gitLine := ""
			gitLines := 0
			if !m.cfg.IsRemote {
				gitLine = renderSpecGitStatusLine(m.specGitStatus, innerW)
			}
			if gitLine != "" {
				b.WriteString(gitLine + "\n")
				gitLines = 1
			}
			b.WriteString("\n")

			footer := "Enter: Proceed to Plan  •  e: Edit in $EDITOR  •  s: Re-open Analysis  •  Esc: close"
			if !m.cfg.IsRemote && m.specGitStatus.NeedsCommit() {
				footer = "Enter: Commit & Proceed to Plan  •  e: Edit in $EDITOR  •  s: Re-open Analysis  •  Esc: close"
			}
			wrapW := modalW - 4
			if wrapW < innerW {
				wrapW = innerW
			}
			footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
			errLines := 0
			if m.statusMsg != "" && m.statusErr {
				errLines = 2
			}
			// Overhead: 4 (modal border+padding) + 2 (title+blank) + gitLines + 1 (blank after preview) + errLines + footerLines.
			availPreview := lay.h - (7 + gitLines + errLines + footerLines)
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
		case 3:
			label3 = "▸ Planner harness:      "
		}
		harness := "shell"
		if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
			harness = m.planHarnesses[m.planHarnessIdx]
		}
		b.WriteString(label0 + "\n  " + m.textInput.View() + "\n")
		b.WriteString(label1 + "\n  " + m.specPathInput.View() + "\n")
		b.WriteString(label2 + "\n  " + m.planPathInput.View() + "\n")
		b.WriteString(fmt.Sprintf("%s < %s >  (←/→)\n", label3, harness))
		b.WriteString(m.renderADRPickerField(m.planFocusField == 4, innerW) + "\n\n")
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Tab/↑/↓: field  •  ←/→: choice  •  Space: toggle ADR  •  Enter: launch planner PTY  •  Esc: cancel"))

	case ModalRunPlan:
		tabs := styleActiveTab.Render("Run plan.star") + " " + styleInactiveTab.Render("Single-Task Run")
		b.WriteString(lipgloss.NewStyle().MaxWidth(innerW).MaxHeight(1).Render(tabs) + "\n\n")
		b.WriteString("Plan file path:\n  " + m.textInput.View() + "\n\n")
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Tab/Ctrl+T: Single-Task Run  •  Enter: evaluate plan  •  Esc: cancel"))

	case ModalQuickRun:
		tabs := styleInactiveTab.Render("Run plan.star") + " " + styleActiveTab.Render("Single-Task Run")
		tabsLine := lipgloss.NewStyle().MaxWidth(innerW).MaxHeight(1).Render(tabs)

		footer := "Tab/↑/↓: field  •  ←/→: choice  •  Space: toggle  •  Ctrl+T: Run plan.star  •  Enter: synthesize  •  Esc: cancel"
		wrapW := modalW - 4
		if wrapW < innerW {
			wrapW = innerW
		}
		footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
		hasErr := m.statusMsg != "" && m.statusErr
		errLines := 0
		if hasErr {
			errLines = 1
		}

		prefixFor := func(idx int) string {
			if m.quickFocusField == idx {
				return "▸ "
			}
			return "  "
		}
		executor := "agy"
		if m.quickExecutorIdx >= 0 && m.quickExecutorIdx < len(m.quickExecutors) {
			executor = m.quickExecutors[m.quickExecutorIdx]
		}
		isUnisolated := m.quickMode == cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED
		modeLine := fmt.Sprintf("%sMode:       < isolated >  (←/→)", prefixFor(5))
		if isUnisolated {
			modeLine = prefixFor(5) + "Mode:       < " + styleStatusWarn.Render("unisolated [HOST]") + " >  (←/→)"
		}

		var oracleNetLine string
		if isUnisolated {
			oracleNetLine = styleMuted.Render(truncate(prefixFor(6)+"Oracle net: [ ] (disabled in unisolated mode)", innerW))
		} else {
			chk := "[ ]"
			if m.quickOracleNetwork {
				chk = "[x]"
			}
			oracleNetLine = truncate(fmt.Sprintf("%sOracle net: %s allow network (Space)", prefixFor(6), chk), innerW)
		}

		var imageLine string
		if isUnisolated {
			imageLine = styleMuted.Render(truncate(prefixFor(7)+"Image:      (disabled in unisolated mode)", innerW))
		} else {
			imageLine = prefixFor(7) + "Image:      " + m.quickImageInput.View()
		}

		fieldLines := []string{
			prefixFor(0) + "Goal:       " + m.quickGoalInput.View(),
			prefixFor(1) + "Inputs:     " + m.quickInputsInput.View(),
			prefixFor(2) + "AllowWrite: " + m.quickAllowWriteInput.View(),
			truncate(fmt.Sprintf("%sExecutor:   < %s >  (←/→)", prefixFor(3), executor), innerW),
			prefixFor(4) + "Oracle:     " + m.quickOracleInput.View(),
			modeLine,
			oracleNetLine,
			imageLine,
		}
		adrLines := strings.Split(m.renderADRPickerField(m.quickFocusField == 8, innerW), "\n")
		bodyLines := append(fieldLines, adrLines...)

		// Focus target line index for tight viewport scrolling.
		focusLine := m.quickFocusField
		if m.quickFocusField == 8 {
			focusLine = len(fieldLines)
		}

		// Determine airy vs compact spacing strictly within lay.h.
		// Chrome = 4 (modal border+padding) + 1 (tabs) + errLines + footerLines.
		airyNeed := 4 + 1 + 1 + len(bodyLines) + 1 + errLines + footerLines
		if hasErr {
			airyNeed++ // extra blank after error in airy mode
		}
		gap := "\n"
		if lay.h >= airyNeed {
			gap = "\n\n"
		}
		availBody := lay.h - (4 + 1 + errLines + footerLines)
		if gap == "\n\n" {
			availBody -= 2
			if hasErr {
				availBody--
			}
		}
		if availBody < 1 {
			availBody = 1
		}
		if len(bodyLines) > availBody {
			start := 0
			if focusLine >= availBody {
				start = focusLine - availBody + 1
			}
			if start+availBody > len(bodyLines) {
				start = len(bodyLines) - availBody
			}
			if start < 0 {
				start = 0
			}
			bodyLines = bodyLines[start : start+availBody]
		}

		b.WriteString(tabsLine + gap)
		b.WriteString(strings.Join(bodyLines, "\n") + gap)
		if hasErr {
			b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + gap)
		}
		b.WriteString(styleMuted.Render(footer))

	case ModalPlanReview:
		b.WriteString(styleTitle.Render(truncate("Plan Review: "+m.planReviewPath, innerW)) + "\n")
		if m.planReviewErr != "" {
			footer := "r: Re-evaluate  •  p: Re-open Planner  •  e: Edit in $EDITOR  •  Esc: close"
			wrapW := modalW - 4
			if wrapW < innerW {
				wrapW = innerW
			}
			footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
			hasErr := m.statusMsg != "" && m.statusErr
			errLines := 0
			if hasErr {
				errLines = 2
			}
			// Check whether airy double-newline gaps fit; fall back to compact single-newline gaps on short terminals.
			tight := lay.h-(8+errLines+footerLines) < 3
			gap := "\n\n"
			baseOverhead := 8 // 4(chrome) + 2(title+gap) + 1(heading) + 1(body gap)
			if tight {
				gap = "\n"
				baseOverhead = 6 // 4(chrome) + 1(title) + 1(heading)
				if hasErr {
					errLines = 1
				}
			}

			availErrLines := lay.h - (baseOverhead + errLines + footerLines)
			if availErrLines < 1 {
				availErrLines = 1
			}

			wrappedLines := wrapText(strings.TrimRight(m.planReviewErr, "\r\n"), innerW)
			rendered := make([]string, 0, availErrLines)
			if len(wrappedLines) > availErrLines {
				if availErrLines >= 2 {
					showCount := availErrLines - 1
					for i := 0; i < showCount; i++ {
						rendered = append(rendered, styleStatusErr.Render(wrappedLines[i]))
					}
					more := fmt.Sprintf("... (+%d more lines)", len(wrappedLines)-showCount)
					rendered = append(rendered, styleMuted.Render(truncate(more, innerW)))
				} else {
					rendered = append(rendered, styleStatusErr.Render(wrappedLines[0]))
				}
			} else {
				for _, line := range wrappedLines {
					rendered = append(rendered, styleStatusErr.Render(line))
				}
			}

			if !tight {
				b.WriteString("\n")
			}
			b.WriteString(styleStatusErr.Render(truncate("Evaluation failed:", innerW)) + "\n")
			b.WriteString(strings.Join(rendered, "\n") + gap)
			if hasErr {
				b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + gap)
			}
			b.WriteString(styleMuted.Render(footer))
		} else if m.planEval != nil {
			hasMissing := len(m.planPreflight.GetMissingInputs()) > 0
			hasSandboxErr := len(m.planPreflight.GetSandboxErrors()) > 0
			var footer string
			if m.planReviewSynthesized {
				switch {
				case hasMissing:
					footer = "r: Re-check  •  d: Toggle include-dirty  •  e: Edit Task  •  Esc: close"
				case hasSandboxErr:
					footer = "r: Re-check  •  e: Edit Task  •  Esc: close"
				default:
					footer = "Enter: Approve & Run  •  r: Re-check  •  e: Edit Task  •  Esc: close"
				}
			} else {
				switch {
				case hasMissing:
					footer = "r: Re-check  •  d: Toggle include-dirty  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close"
				case hasSandboxErr:
					footer = "r: Re-check  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close"
				default:
					footer = "Enter: Approve & Run  •  r: Re-check  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close"
				}
			}
			wrapW := modalW - 4
			if wrapW < innerW {
				wrapW = innerW
			}
			footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
			hasErr := m.statusMsg != "" && m.statusErr
			errLines := 0
			if hasErr {
				errLines = 2
			}
			// Check whether airy double-newline gaps fit; fall back to compact single-newline gaps on very short terminals.
			tight := lay.h-(9+errLines+footerLines) < 3
			gap := "\n\n"
			baseOverhead := 9 // 4(chrome) + 2(title+gap) + 1(preview gap) + 2(options+gap)
			if tight {
				gap = "\n"
				baseOverhead = 6 // 4(chrome) + 1(title) + 1(options)
				if hasErr {
					errLines = 1
				}
			}

			maxPreflight := lay.h - (baseOverhead + errLines + footerLines) - 1
			if !tight {
				maxPreflight-- // reserve blank line after preflight block
			}
			if maxPreflight < 1 {
				maxPreflight = 1
			}
			preflightBlock := m.renderPlanPreflightBlock(innerW, maxPreflight)
			preflightLines := 0
			if preflightBlock != "" {
				preflightLines = lipgloss.Height(preflightBlock)
				if !tight {
					preflightLines++
				}
			}

			availPreview := lay.h - (baseOverhead + preflightLines + errLines + footerLines)
			if availPreview < 1 {
				availPreview = 1
			}
			rawLines := strings.Split(strings.TrimRight(strings.TrimSpace(m.planEval.GetPreview()), "\r\n"), "\n")
			maxPreviewLines := availPreview
			if len(rawLines) > availPreview {
				maxPreviewLines = availPreview - 1
				if maxPreviewLines < 1 {
					maxPreviewLines = 1
				}
			}
			clamped := make([]string, 0, availPreview)
			for i := 0; i < len(rawLines) && i < maxPreviewLines; i++ {
				line := strings.ReplaceAll(strings.TrimRight(rawLines[i], "\r"), "\t", "  ")
				clamped = append(clamped, truncate(line, innerW))
			}
			if len(rawLines) > maxPreviewLines && availPreview >= 2 {
				clamped = append(clamped, styleMuted.Render(truncate("... (truncated)", innerW)))
			}

			if !tight {
				b.WriteString("\n")
			}
			b.WriteString(strings.Join(clamped, "\n") + gap)
			optLine := fmt.Sprintf("Options: [d] include-dirty=%v   [v] revalidate=%v", m.planIncludeDirty, m.planRevalidate)
			b.WriteString(truncate(optLine, innerW) + gap)
			if preflightBlock != "" {
				b.WriteString(preflightBlock + gap)
			}
			if hasErr {
				b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + gap)
			}
			b.WriteString(styleMuted.Render(footer))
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
		b.WriteString(styleTitle.Render(truncate("Harness Doctor & Risk Acknowledgment", innerW)) + "\n")
		footer := "↑/↓: select  •  l: Login (isolated)  •  L: Login (host)  •  k: Ack risk  •  r: refresh  •  Esc: close"
		wrapW := modalW - 4
		if wrapW < innerW {
			wrapW = innerW
		}
		footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
		hasErr := m.statusMsg != "" && m.statusErr
		errLines := 0
		if hasErr {
			errLines = 1
		}
		sandboxLines := m.renderDoctorSandboxLines(innerW)

		// Compute airy vs compact spacing within lay.h.
		// Base lines: 4(chrome) + 1(title) + len(sandboxLines) + errLines + footerLines.
		tight := lay.h-(4+1+len(sandboxLines)+errLines+footerLines+3) < 2
		gap := "\n\n"
		gapOverhead := 3 // after title, after sandbox, after harnesses
		if hasErr {
			gapOverhead++
		}
		if tight {
			gap = "\n"
			gapOverhead = 0
		}

		availRows := lay.h - (4 + 1 + len(sandboxLines) + errLines + footerLines + gapOverhead)
		if availRows < 1 {
			availRows = 1
		}

		var bodyLines []string
		if len(m.harnesses) == 0 {
			bodyLines = append(bodyLines, styleMuted.Render(truncate("(loading harness status...)", innerW)))
		} else {
			maxRows := availRows
			var selIsoDetail string
			if m.doctorCursor >= 0 && m.doctorCursor < len(m.harnesses) {
				selIsoDetail = sanitizeSingleLine(m.harnesses[m.doctorCursor].GetIsolatedDetail())
			}
			showIsoDetail := selIsoDetail != "" && maxRows >= len(m.harnesses)+1
			if showIsoDetail {
				maxRows--
			}
			if maxRows < 1 {
				maxRows = 1
			}
			start := 0
			if m.doctorCursor >= maxRows {
				start = m.doctorCursor - maxRows + 1
			}
			for i := start; i < len(m.harnesses) && i < start+maxRows; i++ {
				h := m.harnesses[i]
				prefix := "  "
				if i == m.doctorCursor {
					prefix = "▸ "
				}
				hostState := "off"
				if h.GetReady() {
					hostState = "ok"
				}
				isoState := "off"
				if h.GetIsolatedReady() {
					isoState = "ok"
				}
				profState := "no"
				if h.GetProfileInitialized() {
					profState = "yes"
				}
				ackState := "no"
				if h.GetRiskAcked() {
					ackState = "yes"
				}
				line := fmt.Sprintf("%s%-8s host=%-3s iso=%-3s prof=%-3s ack=%-3s c=%d",
					prefix, h.GetName(), hostState, isoState, profState, ackState, h.GetMaxConcurrency())
				if detail := sanitizeSingleLine(h.GetDetail()); detail != "" {
					line += " (" + detail + ")"
				}
				line = truncate(line, innerW)
				if i == m.doctorCursor {
					line = styleSelected.Render(line)
				}
				bodyLines = append(bodyLines, line)
			}
			if showIsoDetail {
				bodyLines = append(bodyLines, styleMuted.Render(truncate("  iso detail: "+selIsoDetail, innerW)))
			}
		}

		if !tight {
			b.WriteString("\n")
		}
		b.WriteString(strings.Join(sandboxLines, "\n") + gap)
		b.WriteString(strings.Join(bodyLines, "\n") + gap)
		if hasErr {
			b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + gap)
		}
		b.WriteString(styleMuted.Render(footer))

	case ModalADRs:
		b.WriteString(styleTitle.Render(truncate("Architecture Decision Records (ADRs)", innerW)) + "\n")
		footer := "↑/↓: select  •  Enter: view  •  n: new ADR  •  a: approve  •  i: implement  •  c: commit  •  r: refresh  •  Esc: close"
		wrapW := modalW - 4
		if wrapW < innerW {
			wrapW = innerW
		}
		footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))
		hasErr := m.statusMsg != "" && m.statusErr
		errLines := 0
		if hasErr {
			errLines = 2
		}
		// Overhead in airy mode: 4 (chrome) + 2 (title+blank) + 2 (options+blank) + 1 (blank before footer) + errLines + footerLines.
		tight := lay.h-(9+errLines+footerLines) < 3
		gap := "\n\n"
		baseOverhead := 9
		if tight {
			gap = "\n"
			baseOverhead = 6 // 4 (chrome) + 1 (title) + 1 (options)
			if hasErr {
				errLines = 1
			}
		}

		availBody := lay.h - (baseOverhead + errLines + footerLines)
		if availBody < 1 {
			availBody = 1
		}

		optText := fmt.Sprintf("Options: [c] --commit=%v", m.adrCommit)
		if m.adrCommit {
			optText += " (auto-commit single ADR)"
		} else {
			optText += " (working tree only)"
		}
		if !tight {
			b.WriteString("\n")
		}
		b.WriteString(styleMuted.Render(truncate(optText, innerW)) + gap)

		var bodyLines []string
		if m.adrsErr != "" {
			bodyLines = append(bodyLines, styleStatusErr.Render(truncate("Failed to load ADRs: "+sanitizeSingleLine(m.adrsErr), innerW)))
		}
		if len(m.adrValidationErrors) > 0 {
			// Reserve space for at least 1 ADR row when valid ADRs are also present,
			// and cap validation errors so valid ADRs remain visible on normal terminals.
			maxValLines := availBody - len(bodyLines)
			if len(m.adrs) > 0 {
				if maxValLines > 1 {
					maxValLines--
				}
				if maxValLines > 4 {
					maxValLines = 4
				}
			}
			if maxValLines < 1 {
				maxValLines = 1
			}
			header := fmt.Sprintf("Validation errors (%d):", len(m.adrValidationErrors))
			bodyLines = append(bodyLines, styleStatusErr.Render(truncate(header, innerW)))
			remSlots := maxValLines - 1
			if remSlots > 0 {
				showCount := len(m.adrValidationErrors)
				truncated := false
				if showCount > remSlots {
					if remSlots == 1 {
						showCount = 0
					} else {
						showCount = remSlots - 1
					}
					truncated = true
				}
				for i := 0; i < showCount; i++ {
					ve := m.adrValidationErrors[i]
					text := fmt.Sprintf("! %s: %s", ve.GetPath(), sanitizeSingleLine(ve.GetMessage()))
					bodyLines = append(bodyLines, styleStatusErr.Render(truncate(text, innerW)))
				}
				if truncated {
					if showCount == 0 {
						ve := m.adrValidationErrors[0]
						text := fmt.Sprintf("! %s: %s (+%d more)", ve.GetPath(), sanitizeSingleLine(ve.GetMessage()), len(m.adrValidationErrors)-1)
						bodyLines = append(bodyLines, styleStatusErr.Render(truncate(text, innerW)))
					} else {
						bodyLines = append(bodyLines, styleStatusErr.Render(truncate(fmt.Sprintf("... (+%d more validation errors)", len(m.adrValidationErrors)-showCount), innerW)))
					}
				}
			}
		}

		maxRows := availBody - len(bodyLines)
		if m.adrsLoading && len(m.adrs) == 0 && len(m.adrValidationErrors) == 0 && m.adrsErr == "" {
			bodyLines = append(bodyLines, styleMuted.Render(truncate("(loading ADRs...)", innerW)))
		} else if len(m.adrs) == 0 {
			if maxRows > 0 || len(bodyLines) == 0 {
				emptyMsg := "(no ADRs yet — press 'n' to create a new ADR)"
				if m.cfg.IsRemote {
					emptyMsg = "(no ADRs found)"
				}
				bodyLines = append(bodyLines, styleMuted.Render(truncate(emptyMsg, innerW)))
			}
		} else if maxRows > 0 {
			start := 0
			if m.adrCursor >= maxRows {
				start = m.adrCursor - maxRows + 1
			}
			for i := start; i < len(m.adrs) && i < start+maxRows; i++ {
				a := m.adrs[i]
				prefix := "  "
				if i == m.adrCursor {
					prefix = "▸ "
				}
				title := sanitizeSingleLine(a.GetTitle())
				if title == "" {
					title = a.GetId()
				}
				line := fmt.Sprintf("%s%-13s %-10s  %s", prefix, adrStatusBadge(a.GetStatus()), a.GetDate(), title)
				line = truncate(line, innerW)
				if i == m.adrCursor {
					line = styleSelected.Render(line)
				}
				bodyLines = append(bodyLines, line)
			}
		}

		b.WriteString(strings.Join(bodyLines, "\n") + gap)
		if hasErr {
			b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + gap)
		}
		b.WriteString(styleMuted.Render(footer))

	case ModalADRReview:
		reviewTarget := m.adrReviewID
		if reviewTarget == "" {
			reviewTarget = m.adrReviewPath
		}
		b.WriteString(styleTitle.Render(truncate("ADR Review: "+reviewTarget, innerW)) + "\n")
		if m.adrReviewErr != "" {
			b.WriteString("\n" + styleStatusErr.Render("Failed to load ADR:\n"+m.adrReviewErr) + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("e: Edit in $EDITOR  •  Esc: back to ADRs"))
		} else if strings.TrimSpace(m.adrReviewContent) == "" {
			b.WriteString("\n" + styleStatusErr.Render("ADR file is empty.") + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render("e: Edit in $EDITOR  •  Esc: back to ADRs"))
		} else {
			if m.adrReviewInfo != nil {
				meta := fmt.Sprintf("%s  %s  %s  |  [c] --commit=%v",
					adrStatusBadge(m.adrReviewInfo.GetStatus()),
					m.adrReviewInfo.GetDate(),
					sanitizeSingleLine(m.adrReviewInfo.GetTitle()),
					m.adrCommit,
				)
				b.WriteString(styleMuted.Render(truncate(meta, innerW)) + "\n")
			}
			b.WriteString("\n")

			availPreview := m.adrReviewAvailPreview(lay)
			rawLines := strings.Split(strings.TrimRight(m.adrReviewContent, "\r\n"), "\n")
			start, end, total, _ := adrPreviewWindow(m.adrReviewContent, m.adrReviewScroll, availPreview)
			clamped := make([]string, 0, availPreview)
			for i := start; i < end && i < total; i++ {
				line := strings.ReplaceAll(strings.TrimRight(rawLines[i], "\r"), "\t", "  ")
				clamped = append(clamped, truncate(line, innerW))
			}
			if total > availPreview && availPreview >= 2 {
				var indicator string
				if start == 0 {
					indicator = fmt.Sprintf("... (%d more lines)", total-end)
				} else if end < total {
					indicator = fmt.Sprintf("... (lines %d-%d of %d, %d more below)", start+1, end, total, total-end)
				} else {
					indicator = fmt.Sprintf("... (lines %d-%d of %d — end)", start+1, end, total)
				}
				clamped = append(clamped, styleMuted.Render(truncate(indicator, innerW)))
			}
			b.WriteString(strings.Join(clamped, "\n") + "\n\n")
			m.appendModalError(&b, innerW)
			b.WriteString(styleMuted.Render(m.adrReviewFooter()))
		}

	case ModalADRPropose:
		b.WriteString(styleTitle.Render(truncate("New ADR (StartPTY ADR_PROPOSE)", innerW)) + "\n\n")
		label0 := "  Topic / title (optional):"
		label1 := "  ADR file path:           "
		label3 := "  ADR harness:             "
		switch m.adrProposeFocusField {
		case 0:
			label0 = "▸ Topic / title (optional):"
		case 1:
			label1 = "▸ ADR file path:           "
		case 3:
			label3 = "▸ ADR harness:             "
		}
		harness := "shell"
		if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
			harness = m.planHarnesses[m.planHarnessIdx]
		}
		b.WriteString(label0 + "\n  " + m.textInput.View() + "\n")
		b.WriteString(label1 + "\n  " + m.adrPathInput.View() + "\n")
		b.WriteString(m.renderADRPickerField(m.adrProposeFocusField == 2, innerW) + "\n")
		b.WriteString(fmt.Sprintf("%s < %s >  (←/→)\n\n", label3, harness))
		m.appendModalError(&b, innerW)
		b.WriteString(styleMuted.Render("Tab/↑/↓: field  •  ←/→: choice  •  Space: toggle ADR  •  Enter: launch New ADR PTY  •  Esc: cancel"))
	}

	box := styleModal.Width(modalW).Render(b.String())
	return lipgloss.Place(lay.w, lay.h, lipgloss.Center, lipgloss.Center, box)
}

func (m *Model) renderADRPickerField(focused bool, innerW int) string {
	prefix := "  "
	if focused {
		prefix = "▸ "
	}
	selectedIDs := m.selectedADRList()
	header := prefix + "Related Approved ADRs (optional):"
	if len(selectedIDs) > 0 {
		header = fmt.Sprintf("%sRelated Approved ADRs (optional) (%d selected):", prefix, len(selectedIDs))
	}

	var lines []string
	lines = append(lines, truncate(header, innerW))

	approved := m.approvedADRs()
	switch {
	case len(approved) > 0:
		idx := m.adrPickerCursor
		if idx < 0 || idx >= len(approved) {
			idx = 0
		}
		a := approved[idx]
		check := "[ ]"
		if m.selectedADRs[a.GetId()] {
			check = "[x]"
		}
		itemText := a.GetId()
		if title := sanitizeSingleLine(a.GetTitle()); title != "" {
			itemText += " — " + title
		}
		prefixText := fmt.Sprintf("  < %s ", check)
		suffixText := fmt.Sprintf(" >  (%d/%d ←/→ Space)", idx+1, len(approved))
		availItem := innerW - len([]rune(prefixText)) - len([]rune(suffixText))
		var itemLine string
		if availItem >= 8 {
			itemLine = prefixText + truncate(itemText, availItem) + suffixText
		} else {
			itemLine = truncate(fmt.Sprintf("  < %s %s > (%d/%d)", check, itemText, idx+1, len(approved)), innerW)
		}
		if focused {
			itemLine = styleSelected.Render(itemLine)
		}
		lines = append(lines, itemLine)
		if len(selectedIDs) > 0 {
			lines = append(lines, styleMuted.Render(truncate("  Selected: "+strings.Join(selectedIDs, ", "), innerW)))
		}
	case m.adrsLoading:
		if len(selectedIDs) > 0 {
			lines = append(lines, styleMuted.Render(truncate("  Selected: "+strings.Join(selectedIDs, ", "), innerW)))
		} else {
			lines = append(lines, styleMuted.Render(truncate("  (loading ADRs...)", innerW)))
		}
	default:
		lines = append(lines, styleMuted.Render(truncate("  (none available — all Implemented ADRs auto-included)", innerW)))
	}

	lines = append(lines, styleMuted.Render(truncate("  All Implemented ADRs are automatically included", innerW)))
	return strings.Join(lines, "\n")
}

func (m *Model) appendModalError(b *strings.Builder, innerW int) {
	if m.statusMsg != "" && m.statusErr {
		b.WriteString(styleStatusErr.Render("! "+truncate(sanitizeSingleLine(m.statusMsg), innerW-2)) + "\n\n")
	}
}

func renderSpecGitStatusLine(status SpecGitStatus, innerW int) string {
	switch status {
	case SpecGitCommitted:
		return styleMuted.Render(truncate("Git: committed", innerW))
	case SpecGitStaged:
		return styleStatusWarn.Render(truncate("Git: staged (not committed) — pressing Enter will auto-commit this spec", innerW))
	case SpecGitUntracked:
		return styleStatusWarn.Render(truncate("Git: untracked — pressing Enter will auto-commit this spec", innerW))
	case SpecGitModified:
		return styleStatusWarn.Render(truncate("Git: modified (uncommitted) — pressing Enter will auto-commit this spec", innerW))
	case SpecGitIgnored:
		return styleStatusWarn.Render(truncate("Git: ignored by .gitignore — clean HEAD runs will not see this spec", innerW))
	case SpecGitOutsideRepo:
		return styleStatusWarn.Render(truncate("Git: outside repository — runs will not see this spec", innerW))
	default:
		return ""
	}
}

func (m *Model) renderPlanPreflightBlock(innerW, maxLines int) string {
	if m.planPreflightLoading {
		return styleMuted.Render(truncate("Pre-flight: checking inputs...", innerW))
	}
	if m.planPreflightErr != "" {
		msg := fmt.Sprintf("Pre-flight check failed: %s (press [r] to retry)", sanitizeSingleLine(m.planPreflightErr))
		return styleStatusErr.Render(truncate(msg, innerW))
	}
	if maxLines < 1 {
		maxLines = 1
	}

	missing := m.planPreflight.GetMissingInputs()
	sbErrs := m.planPreflight.GetSandboxErrors()
	dirty := m.planPreflight.GetDirtyInputs()
	sbWarns := m.planPreflight.GetSandboxWarnings()

	if len(missing) > 0 || len(sbErrs) > 0 {
		var blocks []string
		used := 0
		switch {
		case len(missing) > 0 && len(sbErrs) == 0:
			return renderInputIssues(missing, "•", 4, maxLines, innerW, styleStatusErr)
		case len(missing) == 0 && len(sbErrs) > 0:
			sbMax := maxLines
			if len(sbWarns) > 0 && maxLines >= 2 {
				sbMax = maxLines - 1
				if sbMax > 4 {
					sbMax = 4
				}
			}
			errBlock := renderSandboxIssues(sbErrs, "✗", 4, sbMax, innerW, styleStatusErr)
			if errBlock != "" {
				blocks = append(blocks, errBlock)
				used += lipgloss.Height(errBlock)
			}
			if rem := maxLines - used; rem > 0 && len(sbWarns) > 0 {
				warnBlock := renderSandboxIssues(sbWarns, "!", 3, rem, innerW, styleStatusWarn)
				if warnBlock != "" {
					blocks = append(blocks, warnBlock)
				}
			}
			return strings.Join(blocks, "\n")
		default:
			// Both missing_inputs and sandbox_errors present: split budget cleanly.
			if maxLines == 1 {
				iss := missing[0]
				totalRem := len(missing) + len(sbErrs) - 1
				text := fmt.Sprintf("• %s: %s (+%d more)", iss.GetNodeId(), sanitizeSingleLine(iss.GetDetail()), totalRem)
				return styleStatusErr.Render(truncate(text, innerW))
			}
			missMax := maxLines / 2
			if missMax < 1 {
				missMax = 1
			}
			missBlock := renderInputIssues(missing, "•", 4, missMax, innerW, styleStatusErr)
			if missBlock != "" {
				blocks = append(blocks, missBlock)
				used += lipgloss.Height(missBlock)
			}
			if rem := maxLines - used; rem > 0 {
				sbBlock := renderSandboxIssues(sbErrs, "✗", 4, rem, innerW, styleStatusErr)
				if sbBlock != "" {
					blocks = append(blocks, sbBlock)
				}
			}
			return strings.Join(blocks, "\n")
		}
	}

	if len(dirty) > 0 || len(sbWarns) > 0 {
		switch {
		case len(dirty) > 0 && len(sbWarns) == 0:
			return renderInputIssues(dirty, "!", 3, maxLines, innerW, styleStatusWarn)
		case len(dirty) == 0 && len(sbWarns) > 0:
			return renderSandboxIssues(sbWarns, "!", 3, maxLines, innerW, styleStatusWarn)
		default:
			if maxLines == 1 {
				text := fmt.Sprintf("%s (+%d more)", formatSandboxIssue("!", sbWarns[0]), len(sbWarns)+len(dirty)-1)
				return styleStatusWarn.Render(truncate(text, innerW))
			}
			sbMax := maxLines / 2
			if sbMax < 1 {
				sbMax = 1
			}
			var blocks []string
			sbBlock := renderSandboxIssues(sbWarns, "!", 3, sbMax, innerW, styleStatusWarn)
			used := 0
			if sbBlock != "" {
				blocks = append(blocks, sbBlock)
				used += lipgloss.Height(sbBlock)
			}
			if rem := maxLines - used; rem > 0 {
				dirtyBlock := renderInputIssues(dirty, "!", 3, rem, innerW, styleStatusWarn)
				if dirtyBlock != "" {
					blocks = append(blocks, dirtyBlock)
				}
			}
			return strings.Join(blocks, "\n")
		}
	}
	return ""
}

func formatSandboxIssue(bullet string, iss *cartv1.SandboxIssue) string {
	detail := sanitizeSingleLine(iss.GetDetail())
	if detail == "" {
		detail = strings.TrimPrefix(iss.GetKind().String(), "SANDBOX_ISSUE_KIND_")
	}
	if nodeID := strings.TrimSpace(iss.GetNodeId()); nodeID != "" {
		return fmt.Sprintf("%s sandbox [%s]: %s", bullet, nodeID, detail)
	}
	return fmt.Sprintf("%s sandbox: %s", bullet, detail)
}

func renderSandboxIssues(issues []*cartv1.SandboxIssue, bullet string, defaultCap, maxLines, innerW int, style lipgloss.Style) string {
	if len(issues) == 0 {
		return ""
	}
	if maxLines < 1 {
		maxLines = 1
	}
	capItems := defaultCap
	if len(issues) > capItems {
		if maxLines == 1 {
			capItems = 0
		} else if capItems+1 > maxLines {
			capItems = maxLines - 1
		}
	} else if len(issues) > maxLines {
		if maxLines == 1 {
			capItems = 0
		} else {
			capItems = maxLines - 1
		}
	}
	lines := make([]string, 0, capItems+1)
	for i := 0; i < len(issues) && i < capItems; i++ {
		lines = append(lines, style.Render(truncate(formatSandboxIssue(bullet, issues[i]), innerW)))
	}
	if rem := len(issues) - capItems; rem > 0 {
		if capItems == 0 {
			text := fmt.Sprintf("%s (+%d more)", formatSandboxIssue(bullet, issues[0]), len(issues)-1)
			lines = append(lines, style.Render(truncate(text, innerW)))
		} else {
			lines = append(lines, style.Render(truncate(fmt.Sprintf("... (+%d more)", rem), innerW)))
		}
	}
	return strings.Join(lines, "\n")
}

func sandboxHeaderBadge(sb *cartv1.SandboxStatus) string {
	if sb == nil || !sb.GetAvailable() {
		return "oci:off"
	}
	rt := strings.TrimSpace(sb.GetRuntime())
	if rt == "" {
		rt = "oci"
	}
	if sb.GetRootless() {
		return fmt.Sprintf("oci:%s(rootless)", rt)
	}
	return fmt.Sprintf("oci:%s", rt)
}

func effectiveNodeMode(n *cartv1.NodeState, g *cartv1.GraphIR) cartv1.ExecutionMode {
	if n == nil {
		return cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
	}
	if n.GetKind() != cartv1.NodeKind_NODE_KIND_NODE && n.GetKind() != cartv1.NodeKind_NODE_KIND_MERGE {
		return cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
	}
	if mode := n.GetMode(); mode != cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED {
		return mode
	}
	if spec := findNodeSpec(g, n.GetId()); spec != nil && spec.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED {
		return spec.GetMode()
	}
	return cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
}

func shortDigest(d string) string {
	d = strings.TrimSpace(d)
	if strings.HasPrefix(d, "sha256:") {
		hex := strings.TrimPrefix(d, "sha256:")
		if len(hex) > 12 {
			return "sha256:" + hex[:12]
		}
		return d
	}
	if len(d) > 19 {
		return d[:19]
	}
	return d
}

func (m *Model) renderDoctorSandboxLines(innerW int) []string {
	sb := m.sandbox
	if sb == nil {
		return []string{styleMuted.Render(truncate("Sandbox: (unavailable / not reported)", innerW))}
	}
	if !sb.GetAvailable() {
		rt := strings.TrimSpace(sb.GetRuntime())
		if rt == "" {
			rt = "none"
		}
		lines := []string{styleStatusErr.Render(truncate(fmt.Sprintf("Sandbox: unavailable (runtime=%s)", rt), innerW))}
		if detail := sanitizeSingleLine(sb.GetDetail()); detail != "" {
			lines = append(lines, styleMuted.Render(truncate("  "+detail, innerW)))
		}
		return lines
	}
	rt := strings.TrimSpace(sb.GetRuntime())
	if rt == "" {
		rt = "oci"
	}
	ver := ""
	if v := strings.TrimSpace(sb.GetVersion()); v != "" {
		ver = " " + v
	}
	rootStr := "rootful"
	if sb.GetRootless() {
		rootStr = "rootless"
	}
	img := strings.TrimSpace(sb.GetDefaultImage())
	if img == "" {
		img = "cart-sandbox:local"
	}
	if sb.GetDefaultImageReady() {
		line1 := fmt.Sprintf("Sandbox: %s%s (%s)", rt, ver, rootStr)
		line2 := fmt.Sprintf("  image: %s  ready", img)
		if dig := shortDigest(sb.GetDefaultImageDigest()); dig != "" {
			line2 += "  " + dig
		}
		if plat := strings.TrimSpace(sb.GetPlatform()); plat != "" {
			line2 += "  (" + plat + ")"
		}
		return []string{
			styleStatusOK.Render(truncate(line1, innerW)),
			styleStatusOK.Render(truncate(line2, innerW)),
		}
	}
	line1 := fmt.Sprintf("Sandbox: %s%s (%s)", rt, ver, rootStr)
	line2 := fmt.Sprintf("  image: %s  missing", img)
	if detail := sanitizeSingleLine(sb.GetDetail()); detail != "" {
		line2 += " — " + detail
	}
	return []string{
		styleStatusWarn.Render(truncate(line1, innerW)),
		styleStatusWarn.Render(truncate(line2, innerW)),
	}
}

func renderInputIssues(issues []*cartv1.InputIssue, bullet string, defaultCap, maxLines, innerW int, style lipgloss.Style) string {
	if len(issues) == 0 {
		return ""
	}
	if maxLines < 1 {
		maxLines = 1
	}
	capItems := defaultCap
	if len(issues) > capItems {
		if maxLines == 1 {
			capItems = 0
		} else if capItems+1 > maxLines {
			capItems = maxLines - 1
		}
	} else if len(issues) > maxLines {
		if maxLines == 1 {
			capItems = 0
		} else {
			capItems = maxLines - 1
		}
	}
	lines := make([]string, 0, capItems+1)
	for i := 0; i < len(issues) && i < capItems; i++ {
		iss := issues[i]
		text := fmt.Sprintf("%s %s: %s", bullet, iss.GetNodeId(), sanitizeSingleLine(iss.GetDetail()))
		lines = append(lines, style.Render(truncate(text, innerW)))
	}
	if rem := len(issues) - capItems; rem > 0 {
		if capItems == 0 {
			iss := issues[0]
			text := fmt.Sprintf("%s %s: %s (+%d more)", bullet, iss.GetNodeId(), sanitizeSingleLine(iss.GetDetail()), len(issues)-1)
			lines = append(lines, style.Render(truncate(text, innerW)))
		} else {
			lines = append(lines, style.Render(truncate(fmt.Sprintf("... (+%d more)", rem), innerW)))
		}
	}
	return strings.Join(lines, "\n")
}

func sanitizeSingleLine(s string) string {
	r := strings.NewReplacer("\r\n", " | ", "\n", " | ", "\r", " | ", "\t", " ")
	return strings.TrimSpace(r.Replace(s))
}

func wrapText(text string, maxW int) []string {
	if maxW < 1 {
		maxW = 1
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	norm = strings.ReplaceAll(norm, "\t", "  ")

	rawLines := strings.Split(norm, "\n")
	out := make([]string, 0, len(rawLines))
	for _, raw := range rawLines {
		raw = strings.TrimRight(raw, " ")
		if raw == "" {
			out = append(out, "")
			continue
		}
		if lipgloss.Width(raw) <= maxW {
			out = append(out, raw)
			continue
		}
		out = append(out, wrapLine(raw, maxW)...)
	}
	return out
}

func wrapLine(line string, maxW int) []string {
	runes := []rune(line)
	var out []string
	start := 0
	for start < len(runes) {
		if start > 0 {
			for start < len(runes) && unicode.IsSpace(runes[start]) {
				start++
			}
			if start >= len(runes) {
				break
			}
		}

		curW := 0
		end := start
		lastSpace := -1
		seenNonSpace := false

		for end < len(runes) {
			r := runes[end]
			rw := 1
			if r < 0x20 || r >= 0x7f {
				rw = lipgloss.Width(string(r))
			}
			if curW+rw > maxW {
				break
			}
			curW += rw
			if unicode.IsSpace(r) {
				if seenNonSpace {
					lastSpace = end
				}
			} else {
				seenNonSpace = true
			}
			end++
		}

		if end == start {
			end = start + 1
		}

		if end >= len(runes) {
			seg := strings.TrimRightFunc(string(runes[start:]), unicode.IsSpace)
			if seg != "" || len(out) == 0 {
				out = append(out, seg)
			}
			break
		}

		if !seenNonSpace {
			for end < len(runes) && unicode.IsSpace(runes[end]) {
				end++
			}
			start = end
			continue
		}

		if unicode.IsSpace(runes[end]) {
			seg := strings.TrimRightFunc(string(runes[start:end]), unicode.IsSpace)
			out = append(out, seg)
			start = end
			continue
		}

		if lastSpace > start {
			seg := strings.TrimRightFunc(string(runes[start:lastSpace]), unicode.IsSpace)
			out = append(out, seg)
			start = lastSpace + 1
			continue
		}

		out = append(out, string(runes[start:end]))
		start = end
	}
	return out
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

func adrStatusBadge(st cartv1.ADRStatus) string {
	switch st {
	case cartv1.ADRStatus_ADR_STATUS_PROPOSED:
		return "[PROPOSED]"
	case cartv1.ADRStatus_ADR_STATUS_APPROVED:
		return "[APPROVED]"
	case cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED:
		return "[IMPLEMENTED]"
	default:
		return "[UNKNOWN]"
	}
}

func adrStatusLabel(st cartv1.ADRStatus) string {
	switch st {
	case cartv1.ADRStatus_ADR_STATUS_PROPOSED:
		return "proposed"
	case cartv1.ADRStatus_ADR_STATUS_APPROVED:
		return "approved"
	case cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED:
		return "implemented"
	default:
		return "unknown"
	}
}

func (m *Model) adrReviewFooter() string {
	parts := []string{"↑/↓: scroll"}
	if m.adrReviewInfo != nil {
		switch m.adrReviewInfo.GetStatus() {
		case cartv1.ADRStatus_ADR_STATUS_PROPOSED:
			parts = append(parts, "a: Approve", "c: Commit")
		case cartv1.ADRStatus_ADR_STATUS_APPROVED:
			parts = append(parts, "i: Implement", "c: Commit")
			if !m.cfg.IsRemote {
				parts = append(parts, "p: Plan")
			}
		}
	}
	if !m.cfg.IsRemote {
		parts = append(parts, "e: Edit")
	}
	parts = append(parts, "Esc: back")
	return strings.Join(parts, "  •  ")
}

func (m *Model) adrReviewAvailPreview(lay uiLayout) int {
	innerW := lay.modalW - 6
	if innerW < 24 {
		innerW = 24
	}
	wrapW := lay.modalW - 4
	if wrapW < innerW {
		wrapW = innerW
	}
	footerLines := lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(m.adrReviewFooter()))
	metaLines := 0
	if m.adrReviewInfo != nil {
		metaLines = 1
	}
	errLines := 0
	if m.statusMsg != "" && m.statusErr {
		errLines = 2
	}
	// Overhead: 4 (modal border+padding) + 2 (title+blank) + metaLines + 1 (blank after preview) + errLines + footerLines.
	avail := lay.h - (7 + metaLines + errLines + footerLines)
	if avail < 1 {
		avail = 1
	}
	return avail
}

func adrPreviewWindow(content string, scroll, availPreview int) (start, end, total, maxScroll int) {
	if availPreview < 1 {
		availPreview = 1
	}
	rawLines := strings.Split(strings.TrimRight(content, "\r\n"), "\n")
	total = len(rawLines)
	if total <= availPreview {
		return 0, total, total, 0
	}
	visible := availPreview - 1
	if visible < 1 {
		visible = 1
	}
	maxScroll = total - visible
	if maxScroll < 0 {
		maxScroll = 0
	}
	start = scroll
	if start < 0 {
		start = 0
	}
	if start > maxScroll {
		start = maxScroll
	}
	end = start + visible
	if end > total {
		end = total
	}
	return start, end, total, maxScroll
}
