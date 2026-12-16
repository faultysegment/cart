package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
)

var (
	styleHeader       = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("57")).Padding(0, 1)
	styleStatusOK     = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleStatusErr    = lipgloss.NewStyle().Foreground(lipgloss.Color("196")).Bold(true)
	stylePane         = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	stylePaneFocused  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1)
	styleTitle        = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("75"))
	styleSelected     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("62"))
	styleMuted        = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleActiveTab    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("63")).Padding(0, 1)
	styleInactiveTab  = lipgloss.NewStyle().Foreground(lipgloss.Color("248")).Padding(0, 1)
	styleFooter       = lipgloss.NewStyle().Foreground(lipgloss.Color("250")).Background(lipgloss.Color("236")).Padding(0, 1)
	styleModal        = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).BorderForeground(lipgloss.Color("63")).Padding(1, 2)
)

func (m *Model) View() string {
	w := m.width
	h := m.height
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

	if m.modal != ModalNone {
		return m.renderModal(w, h)
	}

	header := m.renderHeader(w)
	statusLine := m.renderStatusBanner(w)
	footer := m.renderFooter(w)

	bodyH := h - 4
	if bodyH < 10 {
		bodyH = 10
	}
	topH := bodyH / 2
	if topH < 5 {
		topH = 5
	}
	botH := bodyH - topH
	if botH < 5 {
		botH = 5
	}

	var topSection string
	if w < 90 {
		halfTop := topH / 2
		if halfTop < 3 {
			halfTop = 3
		}
		runsPane := m.renderRunsPane(w-2, halfTop)
		nodesPane := m.renderNodesPane(w-2, topH-halfTop)
		topSection = lipgloss.JoinVertical(lipgloss.Left, runsPane, nodesPane)
	} else {
		leftW := w / 3
		if leftW < 28 {
			leftW = 28
		}
		rightW := w - leftW
		runsPane := m.renderRunsPane(leftW-2, topH)
		nodesPane := m.renderNodesPane(rightW-2, topH)
		topSection = lipgloss.JoinHorizontal(lipgloss.Top, runsPane, nodesPane)
	}

	inspPane := m.renderInspectorPane(w-2, botH)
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
	right := strings.Join(badges, " ")
	left := fmt.Sprintf("cart tui [%s]  %s", mode, m.cfg.RepoDir)
	avail := w - len(right) - 4
	if avail < 10 {
		avail = 10
	}
	left = truncate(left, avail)
	gap := w - len(left) - len(right) - 2
	if gap < 1 {
		gap = 1
	}
	return styleHeader.Width(w).Render(left + strings.Repeat(" ", gap) + right)
}

func (m *Model) renderStatusBanner(w int) string {
	if m.statusMsg == "" {
		return styleMuted.Width(w).Render("Ready. Press 'p' to plan with an LLM, 'n' to run a plan, 'd' for doctor.")
	}
	text := truncate(m.statusMsg, w-2)
	if m.statusErr {
		return styleStatusErr.Width(w).Render("! " + text)
	}
	return styleStatusOK.Width(w).Render("✓ " + text)
}

func (m *Model) renderRunsPane(innerW, h int) string {
	box := stylePane
	if m.focus == PaneRuns {
		box = stylePaneFocused
	}
	if innerW < 10 {
		innerW = 10
	}
	var lines []string
	lines = append(lines, styleTitle.Render("Runs"))
	if len(m.runs) == 0 {
		lines = append(lines, styleMuted.Render("(no runs yet — press 'p' or 'n')"))
	} else {
		maxRows := h - 3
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
			line = truncate(line, innerW-2)
			if i == m.runCursor {
				line = styleSelected.Render(line)
			}
			lines = append(lines, line)
		}
	}
	return box.Width(innerW).Height(h - 2).Render(strings.Join(lines, "\n"))
}

func (m *Model) renderNodesPane(innerW, h int) string {
	box := stylePane
	if m.focus == PaneNodes {
		box = stylePaneFocused
	}
	if innerW < 10 {
		innerW = 10
	}
	var lines []string
	title := "Graph & Nodes"
	if m.currentRun != nil {
		s := m.currentRun.GetSummary()
		title = fmt.Sprintf("Graph & Nodes  [%s]", shortRunStatus(s.GetStatus()))
		if s.GetFinalBranch() != "" {
			title += "  final=" + s.GetFinalBranch()
		}
	}
	lines = append(lines, styleTitle.Render(truncate(title, innerW-2)))

	if m.currentRun == nil || len(m.currentRun.GetNodes()) == 0 {
		lines = append(lines, styleMuted.Render("(select a run to inspect its frozen graph)"))
	} else {
		nodes := m.currentRun.GetNodes()
		maxRows := h - 4
		if maxRows < 1 {
			maxRows = 1
		}
		for i, n := range nodes {
			if i >= maxRows {
				break
			}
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
			line = truncate(line, innerW-2)
			if i == m.nodeCursor {
				line = styleSelected.Render(line)
			}
			lines = append(lines, line)
		}
		if sel := m.selectedNode(); sel != nil {
			if spec := findNodeSpec(m.currentRun.GetGraph(), sel.GetId()); spec != nil && sel.GetKind() == cartv1.NodeKind_NODE_KIND_GATE && spec.GetPrompt() != "" {
				lines = append(lines, styleMuted.Render(truncate("  gate prompt: "+spec.GetPrompt(), innerW-2)))
			} else if sel.GetLastError() != "" {
				errLine := strings.ReplaceAll(sel.GetLastError(), "\n", " | ")
				lines = append(lines, styleStatusErr.Render(truncate("  error: "+errLine, innerW-2)))
			} else if sel.GetExportedBranch() != "" {
				lines = append(lines, styleMuted.Render(truncate("  branch: "+sel.GetExportedBranch(), innerW-2)))
			}
		}
	}
	return box.Width(innerW).Height(h - 2).Render(strings.Join(lines, "\n"))
}

func (m *Model) renderInspectorPane(innerW, h int) string {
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
		{TabEvents, "[1] Events"},
		{TabLog, "[2] Log (Blob)"},
		{TabDiffPlan, "[3] Diff / Plan"},
	}
	var tabParts []string
	for _, t := range tabs {
		if m.inspectorTab == t.tab {
			tabParts = append(tabParts, styleActiveTab.Render(t.label))
		} else {
			tabParts = append(tabParts, styleInactiveTab.Render(t.label))
		}
	}
	header := strings.Join(tabParts, " ")
	vpH := h - 4
	if vpH < 2 {
		vpH = 2
	}
	m.viewport.Width = innerW - 2
	m.viewport.Height = vpH
	content := header + "\n" + m.viewport.View()
	return box.Width(innerW).Height(h - 2).Render(content)
}

func (m *Model) renderFooter(w int) string {
	hints := []string{
		"Tab:Pane",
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
	return styleFooter.Width(w).Render(truncate(strings.Join(hints, "  "), w-2))
}

func (m *Model) renderModal(w, h int) string {
	modalW := w - 8
	if modalW > 86 {
		modalW = 86
	}
	if modalW < 36 {
		modalW = 36
	}

	var b strings.Builder
	switch m.modal {
	case ModalPlan:
		b.WriteString(styleTitle.Render("Plan with LLM (StartPTY PLANNING)") + "\n\n")
		label0 := "  Task goal (optional): "
		label1 := "  Plan file path:       "
		label2 := "  Planner harness:      "
		if m.planFocusField == 0 {
			label0 = "▸ Task goal (optional): "
		} else if m.planFocusField == 1 {
			label1 = "▸ Plan file path:       "
		} else {
			label2 = "▸ Planner harness:      "
		}
		harness := "shell"
		if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
			harness = m.planHarnesses[m.planHarnessIdx]
		}
		b.WriteString(label0 + "\n  " + m.textInput.View() + "\n\n")
		b.WriteString(label1 + "\n  " + m.planPathInput.View() + "\n\n")
		b.WriteString(fmt.Sprintf("%s < %s >  (←/→ to change)\n\n", label2, harness))
		b.WriteString(styleMuted.Render("Tab: next field  •  Enter: launch planner PTY  •  Esc: cancel"))

	case ModalRunPlan:
		b.WriteString(styleTitle.Render("Evaluate & Run Existing Plan") + "\n\n")
		b.WriteString("Plan file path:\n  " + m.textInput.View() + "\n\n")
		b.WriteString(styleMuted.Render("Enter: evaluate plan  •  Esc: cancel"))

	case ModalPlanReview:
		b.WriteString(styleTitle.Render("Plan Review: "+m.planReviewPath) + "\n\n")
		if m.planReviewErr != "" {
			b.WriteString(styleStatusErr.Render("Evaluation failed:\n"+m.planReviewErr) + "\n\n")
			b.WriteString(styleMuted.Render("p: Re-open Planner  •  e: Edit in $EDITOR  •  Esc: close"))
		} else if m.planEval != nil {
			preview := m.planEval.GetPreview()
			maxPreviewLines := h - 12
			if maxPreviewLines < 4 {
				maxPreviewLines = 4
			}
			pLines := strings.Split(strings.TrimSpace(preview), "\n")
			if len(pLines) > maxPreviewLines {
				pLines = append(pLines[:maxPreviewLines], "... (truncated)")
			}
			b.WriteString(strings.Join(pLines, "\n") + "\n\n")
			b.WriteString(fmt.Sprintf("Options: [d] include-dirty=%v   [v] revalidate=%v\n\n", m.planIncludeDirty, m.planRevalidate))
			b.WriteString(styleMuted.Render("Enter: Approve & Run  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close"))
		}

	case ModalRetryHint:
		nodeID := ""
		if n := m.selectedNode(); n != nil {
			nodeID = n.GetId()
		}
		b.WriteString(styleTitle.Render("Retry Paused Node: "+nodeID) + "\n\n")
		b.WriteString("Optional hint appended to failure summary:\n  " + m.textInput.View() + "\n\n")
		b.WriteString(styleMuted.Render("Enter: schedule retry  •  Esc: cancel"))

	case ModalCompleteIntervention:
		b.WriteString(styleTitle.Render(fmt.Sprintf("Complete Human Intervention (%s)", m.interventionNodeID)) + "\n\n")
		b.WriteString(fmt.Sprintf("Worktree: %s\n", m.interventionWorktree))
		if m.interventionErr != "" {
			b.WriteString("\n" + styleStatusErr.Render("Verification failed (worktree preserved):\n"+m.interventionErr) + "\n")
		}
		b.WriteString("\n" + styleMuted.Render("Enter: Verify allow_write + Oracle & Complete  •  i: Re-open shell in worktree  •  Esc: leave paused"))

	case ModalConfirmReject:
		b.WriteString(styleTitle.Render("Reject Run to Replan") + "\n\n")
		b.WriteString(fmt.Sprintf("Stop run %q permanently for replanning?\n\n", m.selectedRunID()))
		b.WriteString(styleMuted.Render("y / Enter: confirm stop  •  n / Esc: cancel"))

	case ModalApply:
		finalBranch := ""
		if m.currentRun != nil {
			finalBranch = m.currentRun.GetSummary().GetFinalBranch()
		}
		b.WriteString(styleTitle.Render("Apply Completed Run Branch") + "\n\n")
		b.WriteString(fmt.Sprintf("Source: %s\n\n", finalBranch))
		b.WriteString("Target branch name:\n  " + m.textInput.View() + "\n\n")
		mode := "NEW branch only (default)"
		if m.applyFFOnly {
			mode = "--ff-only (fast-forward existing branch)"
		}
		b.WriteString(fmt.Sprintf("Strategy: %s   [Ctrl+F to toggle]\n\n", mode))
		b.WriteString(styleMuted.Render("Enter: apply branch  •  Esc: cancel"))

	case ModalConfirmClean:
		b.WriteString(styleTitle.Render("Clean Exported Run Branches") + "\n\n")
		b.WriteString(fmt.Sprintf("Delete all cart/%s/* branches from local repository?\n\n", m.selectedRunID()))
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
				line = truncate(line, modalW-6)
				if i == m.doctorCursor {
					line = styleSelected.Render(line)
				}
				b.WriteString(line + "\n")
			}
		}
		b.WriteString("\n" + styleMuted.Render("↑/↓: select  •  k: Ack legal risk  •  l: Login PTY  •  r: refresh  •  Esc: close"))
	}

	box := styleModal.Width(modalW).Render(b.String())
	return lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center, box)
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
