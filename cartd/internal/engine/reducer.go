package engine

import "github.com/faultysegment/cart/cartd/internal/plan"

// NewRunState constructs an initial RunState before any events are folded.
func NewRunState(runID, repoDir string, graph *plan.GraphIR, rootCommitSHA, rootTreeSHA string) RunState {
	nodes := make(map[string]NodeRuntimeState, len(graph.Nodes))
	for id, n := range graph.Nodes {
		var mode plan.ExecutionMode
		if n.Kind == plan.KindNode || n.Kind == plan.KindMerge {
			mode = n.Mode
		}
		nodes[id] = NodeRuntimeState{
			ID:          id,
			Kind:        n.Kind,
			Status:      StatusPending,
			RetriesLeft: n.Retries,
			Executor:    n.Executor,
			Mode:        mode,
		}
	}
	return RunState{
		RunID:         runID,
		RepoDir:       repoDir,
		Graph:         graph,
		RootCommitSHA: rootCommitSHA,
		RootTreeSHA:   rootTreeSHA,
		Status:        RunRunning,
		Nodes:         nodes,
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func cloneRunState(s RunState) RunState {
	cp := s
	cp.Nodes = make(map[string]NodeRuntimeState, len(s.Nodes))
	for k, v := range s.Nodes {
		cp.Nodes[k] = v
	}
	cp.ResolvedImages = cloneStringMap(s.ResolvedImages)
	cp.ResolvedPlatforms = cloneStringMap(s.ResolvedPlatforms)
	return cp
}

// Reduce is the 100% pure deterministic state transition function for a Run.
// It performs zero I/O, reads no wall clocks, and emits impure work as Commands.
func Reduce(state RunState, ev Event) (RunState, []Command) {
	next := cloneRunState(state)
	var cmds []Command

	switch ev.Type {
	case EventPlanFrozen:
		if next.Graph == nil && ev.Graph != nil {
			next = NewRunState(ev.RunID, ev.RepoDir, ev.Graph, ev.RootCommitSHA, ev.RootTreeSHA)
			next.Revalidate = ev.Revalidate
			if !ev.Timestamp.IsZero() {
				next.CreatedAt = ev.Timestamp.UTC().Format("2006-01-02T15:04:05Z07:00")
			}
		}
		next.SandboxRuntime = ev.SandboxRuntime
		next.DefaultImage = ev.DefaultImage
		next.ResolvedImages = cloneStringMap(ev.ResolvedImages)
		next.ResolvedPlatforms = cloneStringMap(ev.ResolvedPlatforms)
		if next.Graph != nil {
			for id, n := range next.Graph.Nodes {
				ns, ok := next.Nodes[id]
				if !ok {
					continue
				}
				if n.Kind == plan.KindNode || n.Kind == plan.KindMerge {
					ns.Mode = n.Mode
				} else {
					ns.Mode = ""
				}
				effectiveRef, digest, _ := next.ResolvedImageFor(n)
				ns.Image = effectiveRef
				ns.ResolvedImageDigest = digest
				next.Nodes[id] = ns
			}
		}
		next.Status = RunRunning
		cmds = append(cmds, scheduleReady(&next)...)

	case EventAttemptStarted:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		if ns, ok := next.Nodes[ev.NodeID]; ok {
			ns.Attempt = ev.Attempt
			if ns.Status == StatusPending {
				ns.Status = StatusRunning
			}
			next.Nodes[ev.NodeID] = ns
		}

	case EventCandidateCaptured:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		if ns, ok := next.Nodes[ev.NodeID]; ok {
			ns.Status = StatusVerifying
			if ev.LogBlob != "" {
				ns.LastLogBlob = ev.LogBlob
			}
			next.Nodes[ev.NodeID] = ns
		}

	case EventAttemptBlocked:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		if ns, ok := next.Nodes[ev.NodeID]; ok {
			ns.Status = StatusPausedBlocked
			ns.LastError = ev.Summary
			if ev.LogBlob != "" {
				ns.LastLogBlob = ev.LogBlob
			}
			next.Nodes[ev.NodeID] = ns
			updateRunPauseStatus(&next)
		}

	case EventBoundaryChecked:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		ns, ok := next.Nodes[ev.NodeID]
		if !ok {
			return next, nil
		}
		if ev.Passed {
			ns.Status = StatusVerifying
			next.Nodes[ev.NodeID] = ns
			return next, nil
		}
		cmds = append(cmds, handleAttemptFailure(&next, ev.NodeID, ev.Summary, ev.LogBlob)...)

	case EventOracleChecked:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		ns, ok := next.Nodes[ev.NodeID]
		if !ok {
			return next, nil
		}
		if ev.LogBlob != "" {
			ns.LastLogBlob = ev.LogBlob
		}
		if ev.Passed {
			next.Nodes[ev.NodeID] = ns
			return next, nil
		}
		next.Nodes[ev.NodeID] = ns
		cmds = append(cmds, handleAttemptFailure(&next, ev.NodeID, ev.Summary, ev.LogBlob)...)

	case EventNodeAccepted:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		ns, ok := next.Nodes[ev.NodeID]
		if !ok {
			return next, nil
		}
		ns.Status = StatusPassed
		ns.AcceptedSnapshotSHA = ev.SnapshotSHA
		ns.AcceptedCommitSHA = ev.CommitSHA
		ns.ExportedBranch = ev.Branch
		ns.LastError = ""
		next.Nodes[ev.NodeID] = ns

		if next.Graph != nil && ev.NodeID == next.Graph.TargetID {
			next.Status = RunCompleted
			next.FinalBranch = ev.Branch
			return next, nil
		}
		next.Status = RunRunning
		cmds = append(cmds, scheduleReady(&next)...)
		updateRunPauseStatus(&next)

	case EventHumanActed:
		if next.Status == RunStopped || next.Status == RunCompleted {
			return next, nil
		}
		ns, ok := next.Nodes[ev.NodeID]
		if !ok && ev.Action != ActionRejectToReplan {
			return next, nil
		}
		switch ev.Action {
		case ActionApproveGate:
			if ns.Kind == plan.KindGate && ns.Status == StatusAwaitingHuman {
				cmds = append(cmds, Command{
					Kind:   CmdAcceptGate,
					RunID:  next.RunID,
					NodeID: ev.NodeID,
				})
			}
		case ActionRetryWithHint:
			if ns.Status == StatusPausedFailed || ns.Status == StatusPausedBlocked {
				ns.Attempt++
				ns.Status = StatusRetrying
				next.Nodes[ev.NodeID] = ns
				next.Status = RunRunning
				if ns.Kind == plan.KindJoin {
					cmds = append(cmds, Command{
						Kind:    CmdRunJoin,
						RunID:   next.RunID,
						NodeID:  ev.NodeID,
						Attempt: ns.Attempt,
					})
				} else {
					cmds = append(cmds, Command{
						Kind:           CmdRunExecutor,
						RunID:          next.RunID,
						NodeID:         ev.NodeID,
						Attempt:        ns.Attempt,
						Executor:       ns.Executor,
						FailureSummary: ns.LastError,
						HumanHint:      ev.Hint,
					})
				}
			}
		case ActionRejectToReplan:
			next.Status = RunStopped
		}

	case EventRunFinished:
		if ev.FinalStatus != "" {
			next.Status = ev.FinalStatus
		}
	}

	return next, cmds
}

func handleAttemptFailure(next *RunState, nodeID, summary, logBlob string) []Command {
	ns := next.Nodes[nodeID]
	ns.LastError = summary
	if logBlob != "" {
		ns.LastLogBlob = logBlob
	}
	if ns.RetriesLeft > 0 {
		ns.RetriesLeft--
		ns.Attempt++
		ns.Status = StatusRetrying
		next.Nodes[nodeID] = ns
		return []Command{{
			Kind:           CmdRunExecutor,
			RunID:          next.RunID,
			NodeID:         nodeID,
			Attempt:        ns.Attempt,
			Executor:       ns.Executor,
			FailureSummary: summary,
		}}
	}
	ns.Status = StatusPausedFailed
	next.Nodes[nodeID] = ns
	updateRunPauseStatus(next)
	return nil
}

func scheduleReady(next *RunState) []Command {
	if next.Graph == nil || next.Status == RunStopped || next.Status == RunCompleted {
		return nil
	}
	var cmds []Command
	for _, id := range next.Graph.Order {
		ns := next.Nodes[id]
		if ns.Status != StatusPending {
			continue
		}
		nodeIR := next.Graph.Nodes[id]
		if !allDepsPassed(next, nodeIR) {
			continue
		}
		switch nodeIR.Kind {
		case plan.KindNode, plan.KindMerge:
			ns.Attempt = 1
			ns.Status = StatusRunning
			next.Nodes[id] = ns
			cmds = append(cmds, Command{
				Kind:     CmdRunExecutor,
				RunID:    next.RunID,
				NodeID:   id,
				Attempt:  1,
				Executor: nodeIR.Executor,
			})
		case plan.KindJoin:
			ns.Attempt = 1
			ns.Status = StatusRunning
			next.Nodes[id] = ns
			cmds = append(cmds, Command{
				Kind:    CmdRunJoin,
				RunID:   next.RunID,
				NodeID:  id,
				Attempt: 1,
			})
		case plan.KindGate:
			ns.Status = StatusAwaitingHuman
			next.Nodes[id] = ns
		}
	}
	updateRunPauseStatus(next)
	return cmds
}

func allDepsPassed(state *RunState, n plan.NodeIR) bool {
	for _, dep := range n.AllDependencies() {
		if dep == state.Graph.RootID {
			continue
		}
		if state.Nodes[dep].Status != StatusPassed {
			return false
		}
	}
	return true
}

func updateRunPauseStatus(next *RunState) {
	if next.Status == RunCompleted || next.Status == RunStopped || next.Status == RunFailed {
		return
	}
	anyActive := false
	anyPaused := false
	for _, ns := range next.Nodes {
		switch ns.Status {
		case StatusRunning, StatusVerifying, StatusRetrying:
			anyActive = true
		case StatusAwaitingHuman, StatusPausedFailed, StatusPausedBlocked:
			anyPaused = true
		}
	}
	if !anyActive && anyPaused {
		next.Status = RunPaused
	} else if anyActive {
		next.Status = RunRunning
	}
}
