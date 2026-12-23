package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"github.com/faultysegment/cart/cartd/internal/store"
)

// ErrSandboxUnavailable is wrapped by SandboxPreflightError when an isolated run fails closed
// due to unavailable/invalid OCI runtime, sandbox image, or container harness readiness.
var ErrSandboxUnavailable = errors.New("sandbox preflight failed")

// SandboxPreflightError is returned by StartRun when blocking sandbox issues prevent
// starting a run containing isolated nodes.
type SandboxPreflightError struct {
	Issues []SandboxIssue
}

func (e *SandboxPreflightError) Error() string {
	return FormatSandboxIssuesError(e.Issues)
}

func (e *SandboxPreflightError) Unwrap() error {
	return ErrSandboxUnavailable
}

type staleContainerCleaner interface {
	CleanupStaleContainers(ctx context.Context, rt runner.OCIRuntimeInfo, labelFilters map[string]string) ([]string, error)
}

type rootlessDirRemover interface {
	RemoveDirWithRootlessFallback(ctx context.Context, rt runner.OCIRuntimeInfo, image string, dir string) error
}

type replayRecord struct {
	SnapshotSHA string `json:"snapshot_sha"`
}

// Orchestrator bridges the pure Reduce state machine with Embedded NATS JetStream,
// Git Snapshot worktrees/materializations, and pluggable host/container Runners.
type Orchestrator struct {
	cfg      *config.Config
	store    *store.Store
	runner   runner.Runner
	registry *runner.Registry
	oracle   *runner.OracleExecutor

	mu              sync.Mutex
	ociClient       runner.OCIClient
	containerRunner runner.Runner
	runs            map[string]*RunState
	runLocks        map[string]*sync.Mutex
	snapStores      map[string]*snapshot.Store
	stopFuncs       []func()
}

// NewOrchestrator constructs an Orchestrator wired to cfg, store, runner, and harness registry.
func NewOrchestrator(cfg *config.Config, st *store.Store, r runner.Runner, reg *runner.Registry) *Orchestrator {
	return &Orchestrator{
		cfg:        cfg,
		store:      st,
		runner:     r,
		registry:   reg,
		oracle:     runner.NewOracleExecutor(r, st),
		runs:       make(map[string]*RunState),
		runLocks:   make(map[string]*sync.Mutex),
		snapStores: make(map[string]*snapshot.Store),
	}
}

// SetContainerBackend configures the OCI client and container Runner used for ModeIsolated steps.
// Passing a non-nil oci with a nil cr defaults cr to runner.NewContainerRunner(oci).
func (o *Orchestrator) SetContainerBackend(oci runner.OCIClient, cr runner.Runner) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ociClient = oci
	if cr == nil && oci != nil {
		cr = runner.NewContainerRunner(oci)
	}
	o.containerRunner = cr
}

func (o *Orchestrator) containerBackend() (runner.OCIClient, runner.Runner) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.ociClient, o.containerRunner
}

func (o *Orchestrator) runLock(runID string) *sync.Mutex {
	o.mu.Lock()
	defer o.mu.Unlock()
	if l, ok := o.runLocks[runID]; ok {
		return l
	}
	l := &sync.Mutex{}
	o.runLocks[runID] = l
	return l
}

// StartWorkers launches JetStream WorkQueue consumers for every configured harness and join jobs.
func (o *Orchestrator) StartWorkers(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	// Ensure a consumer exists for every configured harness, respecting per-harness max_concurrency.
	harnesses := o.cfg.SnapshotHarnesses()
	for _, hcfg := range harnesses {
		hName := hcfg.Name
		maxConc := hcfg.MaxConcurrency
		if maxConc < 1 {
			maxConc = 1
		}
		stop, err := o.store.ConsumeWork(
			ctx,
			"executor-"+sanitizeConsumer(hName),
			"work.executor."+hName,
			maxConc,
			func(wctx context.Context, msg store.WorkMsg) error {
				var cmd Command
				if err := json.Unmarshal(msg.Payload, &cmd); err != nil {
					return nil // drop malformed work
				}
				return o.executeNodeCommand(wctx, cmd)
			},
		)
		if err != nil {
			return fmt.Errorf("start worker for harness %q: %w", hName, err)
		}
		o.stopFuncs = append(o.stopFuncs, stop)
	}

	stopJoin, err := o.store.ConsumeWork(ctx, "join-workers", "work.join", 4, func(wctx context.Context, msg store.WorkMsg) error {
		var cmd Command
		if err := json.Unmarshal(msg.Payload, &cmd); err != nil {
			return nil
		}
		return o.executeJoinCommand(wctx, cmd)
	})
	if err != nil {
		return fmt.Errorf("start join worker: %w", err)
	}
	o.stopFuncs = append(o.stopFuncs, stopJoin)
	return nil
}

// Stop shuts down all active JetStream work consumers cleanly.
func (o *Orchestrator) Stop() {
	o.mu.Lock()
	stops := append([]func(){}, o.stopFuncs...)
	o.stopFuncs = nil
	o.mu.Unlock()
	for _, fn := range stops {
		fn()
	}
}

// StartRun validates harness acknowledgments and isolated sandbox readiness fail-closed,
// captures root Snapshot, pins resolved image digests in PlanFrozen, and dispatches initial ready Nodes.
func (o *Orchestrator) StartRun(ctx context.Context, repoDir string, graph *plan.GraphIR, opts StartOptions) (string, error) {
	if graph == nil {
		return "", fmt.Errorf("graph is nil")
	}
	if err := graph.ValidateExecutionModes(); err != nil {
		return "", err
	}
	// Fail fast before any side effects if any referenced harness is unacknowledged or unregistered.
	for _, id := range graph.Order {
		n := graph.Nodes[id]
		if n.Kind == plan.KindNode || n.Kind == plan.KindMerge {
			if err := o.cfg.RequireAcked(n.Executor); err != nil {
				return "", err
			}
			if _, err := o.registry.Get(n.Executor); err != nil {
				return "", err
			}
		}
	}

	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", err
	}
	// Fail closed on any blocking sandbox errors BEFORE CaptureRoot and BEFORE EventPlanFrozen.
	sb := o.preflightSandbox(ctx, absRepo, graph)
	if len(sb.Errors) > 0 {
		return "", &SandboxPreflightError{Issues: sb.Errors}
	}

	snapStore, err := o.snapshotStoreFor(repoDir)
	if err != nil {
		return "", err
	}
	rootCommit, rootTree, err := snapStore.CaptureRoot(ctx, opts.IncludeDirty)
	if err != nil {
		return "", fmt.Errorf("capture root snapshot: %w", err)
	}

	rootADREntries, err := snapStore.ReadSubtreeEntries(ctx, rootTree, adr.DefaultDir)
	if err != nil {
		return "", fmt.Errorf("read %s from root snapshot: %w", adr.DefaultDir, err)
	}
	rootADRIdx, rootADRValErrs := adr.LoadFromEntries(rootADREntries)
	if len(rootADRValErrs) > 0 {
		return "", fmt.Errorf("%s", formatADRValidationErrors("ADR validation failed in root snapshot", rootADRValErrs))
	}
	var adrAccessErrs []string
	for _, id := range graph.Order {
		n := graph.Nodes[id]
		if n.Kind != plan.KindNode && n.Kind != plan.KindMerge {
			continue
		}
		if _, _, _, err := adr.ResolveAccess(rootADRIdx, n.ADRs); err != nil {
			adrAccessErrs = append(adrAccessErrs, fmt.Sprintf("node %q: %v", n.ID, err))
		}
	}
	if len(adrAccessErrs) > 0 {
		return "", fmt.Errorf("ADR access validation failed:\n- %s", strings.Join(adrAccessErrs, "\n- "))
	}

	rootFiles, err := snapStore.ListTreeFiles(ctx, rootTree)
	if err != nil {
		return "", fmt.Errorf("list root snapshot files: %w", err)
	}
	wtStatus, _ := snapStore.InspectWorktreeStatus(ctx)
	preflight := ValidateGraphInputs(graph, rootFiles, wtStatus, opts.IncludeDirty)
	if len(preflight.MissingInputs) > 0 {
		return "", fmt.Errorf("%s", FormatMissingInputsError(preflight.MissingInputs))
	}

	runID := newRunID()
	ev := Event{
		Type:          EventPlanFrozen,
		RunID:         runID,
		RepoDir:       snapStore.UserRepoDir(),
		Graph:         graph,
		RootCommitSHA: rootCommit,
		RootTreeSHA:   rootTree,
		Revalidate:    opts.Revalidate,
		Timestamp:     time.Now().UTC(),
	}
	if sb.HasIsolated {
		ev.SandboxRuntime = sb.Runtime.Kind
		ev.DefaultImage = sb.DefaultImage
		ev.ResolvedImages = sb.ResolvedImages
		ev.ResolvedPlatforms = sb.ResolvedPlatforms
	}
	if err := o.applyAndDispatch(ctx, runID, runID+":plan-frozen", ev); err != nil {
		return "", err
	}
	return runID, nil
}

// RecoverRuns replays all persisted CART_RUNS from CART_EVENTS, cleans up any stale
// cart.managed=true containers for interrupted isolated attempts, and re-dispatches
// any in-flight Nodes that lacked a terminal event before daemon restart using pinned
// RunState.ResolvedImages.
func (o *Orchestrator) RecoverRuns(ctx context.Context) error {
	metas, err := o.store.ListRunMeta(ctx)
	if err != nil {
		return err
	}
	ociClient, _ := o.containerBackend()
	cleaner, hasCleaner := ociClient.(staleContainerCleaner)
	runtimeCache := make(map[string]runner.OCIRuntimeInfo)
	detectRuntimeFor := func(pref string) runner.OCIRuntimeInfo {
		if pref == "" {
			pref = o.cfg.SandboxSnapshot().Runtime
		}
		if cached, ok := runtimeCache[pref]; ok {
			return cached
		}
		rt := ociClient.DetectRuntime(ctx, pref)
		runtimeCache[pref] = rt
		return rt
	}

	for runID := range metas {
		rl := o.runLock(runID)
		rl.Lock()
		o.mu.Lock()
		_, alreadyLoaded := o.runs[runID]
		o.mu.Unlock()
		if alreadyLoaded {
			rl.Unlock()
			continue
		}
		rs, err := o.replayRunFromStore(ctx, runID)
		if err != nil {
			rl.Unlock()
			continue
		}
		o.mu.Lock()
		o.runs[runID] = rs
		o.mu.Unlock()
		rl.Unlock()

		if rs.Status != RunRunning {
			continue
		}
		// Re-enqueue unfinished running/retrying/verifying nodes idempotently.
		for _, id := range rs.Graph.Order {
			ns := rs.Nodes[id]
			if ns.Status != StatusRunning && ns.Status != StatusRetrying && ns.Status != StatusVerifying {
				continue
			}
			nodeIR := rs.Graph.Nodes[id]
			switch nodeIR.Kind {
			case plan.KindNode, plan.KindMerge:
				att := ns.Attempt
				if att < 1 {
					att = 1
				}
				if !nodeIR.Mode.IsValid() {
					_ = o.applyAndDispatch(ctx, runID, fmt.Sprintf("%s:%s:%d:blocked", runID, id, att), Event{
						Type:      EventAttemptBlocked,
						RunID:     runID,
						NodeID:    id,
						Attempt:   att,
						Summary:   fmt.Sprintf("node %q has unspecified or invalid execution mode %q; refusing to execute on host (reject run to replan with explicit mode)", id, nodeIR.Mode),
						Timestamp: time.Now().UTC(),
					})
					continue
				}
				if nodeIR.Mode == plan.ModeIsolated && hasCleaner {
					if rt := detectRuntimeFor(rs.SandboxRuntime); rt.Available {
						_, _ = cleaner.CleanupStaleContainers(ctx, rt, map[string]string{
							"cart.run_id":  runID,
							"cart.node_id": id,
							"cart.attempt": strconv.Itoa(att),
						})
						if ns.Status == StatusVerifying {
							_, _ = cleaner.CleanupStaleContainers(ctx, rt, map[string]string{
								"cart.run_id":  runID,
								"cart.node_id": id,
								"cart.role":    "oracle",
							})
						}
					}
				}
				_ = o.dispatchCommand(ctx, Command{
					Kind:           CmdRunExecutor,
					RunID:          runID,
					NodeID:         id,
					Attempt:        att,
					Executor:       nodeIR.Executor,
					FailureSummary: ns.LastError,
				})
			case plan.KindJoin:
				att := ns.Attempt
				if att < 1 {
					att = 1
				}
				_ = o.dispatchCommand(ctx, Command{
					Kind:    CmdRunJoin,
					RunID:   runID,
					NodeID:  id,
					Attempt: att,
				})
			}
		}
	}
	return nil
}

// SeedInterruptedRunForTest creates a durable run with PlanFrozen + AttemptStarted (no completion)
// to verify crash recovery cleanly in tests.
func (o *Orchestrator) SeedInterruptedRunForTest(ctx context.Context, repoDir string, graph *plan.GraphIR, nodeID string) (string, error) {
	snapStore, err := o.snapshotStoreFor(repoDir)
	if err != nil {
		return "", err
	}
	rootCommit, rootTree, err := snapStore.CaptureRoot(ctx, false)
	if err != nil {
		return "", err
	}
	runID := newRunID()
	now := time.Now().UTC()
	ev1 := Event{
		Type:          EventPlanFrozen,
		RunID:         runID,
		RepoDir:       snapStore.UserRepoDir(),
		Graph:         graph,
		RootCommitSHA: rootCommit,
		RootTreeSHA:   rootTree,
		Timestamp:     now,
	}
	raw1, _ := json.Marshal(ev1)
	if _, _, err := o.store.AppendEvent(ctx, runID, runID+":plan-frozen", raw1); err != nil {
		return "", err
	}
	ev2 := Event{
		Type:      EventAttemptStarted,
		RunID:     runID,
		NodeID:    nodeID,
		Attempt:   1,
		Executor:  graph.Nodes[nodeID].Executor,
		Timestamp: now,
	}
	raw2, _ := json.Marshal(ev2)
	if _, _, err := o.store.AppendEvent(ctx, runID, runID+":"+nodeID+":1:started", raw2); err != nil {
		return "", err
	}
	sum := RunSummary{
		RunID:       runID,
		RepoDir:     snapStore.UserRepoDir(),
		GraphDigest: graph.Digest,
		Status:      RunRunning,
		CreatedAt:   now.Format(time.RFC3339),
	}
	rawSum, _ := json.Marshal(sum)
	if err := o.store.PutRunMeta(ctx, runID, rawSum); err != nil {
		return "", err
	}
	return runID, nil
}

// GetRunState returns the current RunState (replaying from JetStream if not yet cached in memory).
func (o *Orchestrator) GetRunState(ctx context.Context, runID string) (*RunState, error) {
	o.mu.Lock()
	if rs, ok := o.runs[runID]; ok {
		cp := cloneRunState(*rs)
		o.mu.Unlock()
		return &cp, nil
	}
	o.mu.Unlock()

	rs, err := o.replayRunFromStore(ctx, runID)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.runs[runID] = rs
	cp := cloneRunState(*rs)
	o.mu.Unlock()
	return &cp, nil
}

// ListRuns returns summaries of all persisted runs.
func (o *Orchestrator) ListRuns(ctx context.Context) ([]RunSummary, error) {
	metas, err := o.store.ListRunMeta(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RunSummary, 0, len(metas))
	for _, raw := range metas {
		var s RunSummary
		if err := json.Unmarshal(raw, &s); err == nil {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

// HandleHumanAction processes gate approvals, retry-with-hint, and reject-to-replan actions.
func (o *Orchestrator) HandleHumanAction(ctx context.Context, runID, nodeID string, action HumanAction) error {
	ev := Event{
		Type:      EventHumanActed,
		RunID:     runID,
		NodeID:    nodeID,
		Action:    action.Kind,
		Hint:      action.Hint,
		Timestamp: time.Now().UTC(),
	}
	msgID := fmt.Sprintf("%s:%s:human:%s:%d", runID, nodeID, action.Kind, time.Now().UnixNano())
	return o.applyAndDispatch(ctx, runID, msgID, ev)
}

// PreparePausedNodeWorktree provisions a detached worktree for a paused node or gate so
// the human can inspect/edit it in a workflow-scoped PTY shell.
func (o *Orchestrator) PreparePausedNodeWorktree(ctx context.Context, runID, nodeID string) (string, error) {
	rs, err := o.GetRunState(ctx, runID)
	if err != nil {
		return "", err
	}
	nodeIR, ok := rs.Graph.Nodes[nodeID]
	if !ok {
		return "", fmt.Errorf("unknown node %q in run %q", nodeID, runID)
	}
	ns := rs.Nodes[nodeID]
	if ns.Status != StatusPausedFailed && ns.Status != StatusPausedBlocked && ns.Status != StatusAwaitingHuman {
		return "", fmt.Errorf("node %q is in status %s (not paused/awaiting_human)", nodeID, ns.Status)
	}
	snapStore, err := o.snapshotStoreFor(rs.RepoDir)
	if err != nil {
		return "", err
	}
	_, baseTree, err := resolveSnapshot(rs, nodeIR.BaseID)
	if err != nil {
		return "", err
	}
	checkoutTree := baseTree
	if nodeIR.Kind == plan.KindNode || nodeIR.Kind == plan.KindMerge {
		baseADREntries, err := snapStore.ReadSubtreeEntries(ctx, baseTree, adr.DefaultDir)
		if err != nil {
			return "", fmt.Errorf("read %s from base snapshot for node %q: %w", adr.DefaultDir, nodeID, err)
		}
		baseADRIdx, baseADRValErrs := adr.LoadFromEntries(baseADREntries)
		if len(baseADRValErrs) > 0 {
			return "", fmt.Errorf("%s", formatADRValidationErrors("ADR validation failed in base snapshot", baseADRValErrs))
		}
		_, _, hiddenPaths, err := adr.ResolveAccess(baseADRIdx, nodeIR.ADRs)
		if err != nil {
			return "", fmt.Errorf("resolve ADR access for node %q: %w", nodeID, err)
		}
		checkoutTree, err = snapStore.CreateFilteredTree(ctx, baseTree, hiddenPaths)
		if err != nil {
			return "", fmt.Errorf("create filtered tree for node %q: %w", nodeID, err)
		}
	}
	orphan, err := snapStore.CreateOrphanBase(ctx, checkoutTree)
	if err != nil {
		return "", err
	}
	wtDir := filepath.Join(o.cfg.StateDir, "interventions", fmt.Sprintf("%s-%s-%d", runID, sanitizePathComponent(nodeID), time.Now().UnixNano()))
	if err := snapStore.ProvisionWorktree(ctx, wtDir, orphan); err != nil {
		return "", err
	}
	return wtDir, nil
}

// CompletePausedNodeByHand captures a human-edited worktree, enforces allow_write + ADR trust
// boundaries + external Oracle (for node/merge) or records an explicit human-authored gate commit
// with structural docs/adr/ validation (for gate), exports the step branch, and resumes the frozen
// graph. On boundary or Oracle failure, wtDir is preserved so the human can keep editing and
// re-submit.
func (o *Orchestrator) CompletePausedNodeByHand(ctx context.Context, runID, nodeID, wtDir string) error {
	rs, err := o.GetRunState(ctx, runID)
	if err != nil {
		return err
	}
	nodeIR, ok := rs.Graph.Nodes[nodeID]
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	snapStore, err := o.snapshotStoreFor(rs.RepoDir)
	if err != nil {
		return err
	}

	baseCommit, baseTree, err := resolveSnapshot(rs, nodeIR.BaseID)
	if err != nil {
		return err
	}

	if nodeIR.Kind == plan.KindGate {
		candTree, err := snapStore.CaptureWorkspace(ctx, wtDir, baseTree)
		if err != nil {
			return fmt.Errorf("capture human worktree: %w", err)
		}
		candADREntries, err := snapStore.ReadSubtreeEntries(ctx, candTree, adr.DefaultDir)
		if err != nil {
			return fmt.Errorf("read %s from candidate gate snapshot: %w", adr.DefaultDir, err)
		}
		if _, candADRValErrs := adr.LoadFromEntries(candADREntries); len(candADRValErrs) > 0 {
			return fmt.Errorf("%s", formatADRValidationErrors("human gate edit produced invalid ADRs", candADRValErrs))
		}
		commitSHA, branch, err := snapStore.RecordAcceptedStep(ctx, runID, nodeID, []string{baseCommit}, candTree, "human:gate", "human gate approved with edits: "+nodeID)
		if err != nil {
			return err
		}
		if err := o.applyAndDispatch(ctx, runID, fmt.Sprintf("%s:%s:accepted:human", runID, nodeID), Event{
			Type:        EventNodeAccepted,
			RunID:       runID,
			NodeID:      nodeID,
			SnapshotSHA: candTree,
			CommitSHA:   commitSHA,
			Branch:      branch,
			Author:      "human",
			Timestamp:   time.Now().UTC(),
		}); err != nil {
			return err
		}
		_ = snapStore.RemoveWorktree(ctx, wtDir)
		return nil
	}

	// For node/merge: resolve hidden ADRs from baseTree, capture with collision detection, and
	// enforce the exact same allow_write + ADR trust boundaries + external Oracle as automated attempts.
	baseADREntries, err := snapStore.ReadSubtreeEntries(ctx, baseTree, adr.DefaultDir)
	if err != nil {
		return fmt.Errorf("read %s from base snapshot for node %q: %w", adr.DefaultDir, nodeID, err)
	}
	baseADRIdx, baseADRValErrs := adr.LoadFromEntries(baseADREntries)
	if len(baseADRValErrs) > 0 {
		return fmt.Errorf("%s", formatADRValidationErrors("ADR validation failed in base snapshot", baseADRValErrs))
	}
	_, _, hiddenPaths, err := adr.ResolveAccess(baseADRIdx, nodeIR.ADRs)
	if err != nil {
		return fmt.Errorf("resolve ADR access for node %q: %w", nodeID, err)
	}
	candTree, collidedHidden, err := snapStore.CaptureFilteredWorkspace(ctx, wtDir, baseTree, hiddenPaths)
	if err != nil {
		return fmt.Errorf("capture human worktree: %w", err)
	}
	if len(collidedHidden) > 0 {
		return fmt.Errorf("human edit wrote to hidden ADR path(s): %s", strings.Join(collidedHidden, ", "))
	}

	rep, err := snapStore.VerifyBoundaries(ctx, baseTree, candTree, nodeIR.AllowWrite)
	if err != nil {
		return err
	}
	adrViolations, err := snapStore.VerifyADRBoundaries(ctx, baseTree, candTree, rep.Changed)
	if err != nil {
		return err
	}
	if !rep.Passed && len(adrViolations) > 0 {
		all := append(append([]string(nil), rep.Violations...), adrViolations...)
		return fmt.Errorf("human edit violated boundaries: %s", strings.Join(all, "; "))
	}
	if !rep.Passed {
		return fmt.Errorf("human edit violated allow_write: %s", strings.Join(rep.Violations, "; "))
	}
	if len(adrViolations) > 0 {
		return fmt.Errorf("human edit violated ADR boundaries: %s", strings.Join(adrViolations, "; "))
	}

	oracleOutcome, err := o.runOracleForNode(ctx, snapStore, rs, nodeIR, "human", candTree)
	if err != nil {
		return err
	}
	if !oracleOutcome.Passed {
		return fmt.Errorf("human edit failed oracle: %s", oracleOutcome.Summary)
	}

	parents := parentCommitsForNode(rs, nodeIR)
	commitSHA, branch, err := snapStore.RecordAcceptedStep(ctx, runID, nodeID, parents, candTree, "human:intervention", "human completed node "+nodeID)
	if err != nil {
		return err
	}
	o.recordReplay(ctx, rs, baseTree, nodeIR, candTree)
	if err := o.applyAndDispatch(ctx, runID, fmt.Sprintf("%s:%s:accepted:human", runID, nodeID), Event{
		Type:        EventNodeAccepted,
		RunID:       runID,
		NodeID:      nodeID,
		SnapshotSHA: candTree,
		CommitSHA:   commitSHA,
		Branch:      branch,
		Author:      "human",
		Timestamp:   time.Now().UTC(),
	}); err != nil {
		return err
	}
	_ = snapStore.RemoveWorktree(ctx, wtDir)
	return nil
}

// CleanRun removes exported Git branches for runID from repoDir.
func (o *Orchestrator) CleanRun(ctx context.Context, runID, repoDir string) error {
	if repoDir == "" {
		if rs, err := o.GetRunState(ctx, runID); err == nil {
			repoDir = rs.RepoDir
		}
	}
	if repoDir == "" {
		return fmt.Errorf("repo_dir unknown for run %q", runID)
	}
	snapStore, err := o.snapshotStoreFor(repoDir)
	if err != nil {
		return err
	}
	return snapStore.CleanRunBranches(ctx, runID)
}

func (o *Orchestrator) executeNodeCommand(ctx context.Context, cmd Command) error {
	rs, err := o.GetRunState(ctx, cmd.RunID)
	if err != nil {
		return err
	}
	if rs.Status == RunStopped || rs.Status == RunCompleted {
		return nil
	}
	nodeIR, ok := rs.Graph.Nodes[cmd.NodeID]
	if !ok {
		return nil
	}
	ns := rs.Nodes[cmd.NodeID]
	if ns.Status == StatusPassed || ns.Status == StatusPausedFailed || ns.Status == StatusPausedBlocked {
		return nil
	}
	if !nodeIR.Mode.IsValid() {
		att := cmd.Attempt
		if att < 1 {
			att = ns.Attempt
		}
		if att < 1 {
			att = 1
		}
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:blocked", cmd.RunID, cmd.NodeID, att), Event{
			Type:      EventAttemptBlocked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   att,
			Summary:   fmt.Sprintf("node %q has unspecified or invalid execution mode %q; refusing to execute on host (reject run to replan with explicit mode)", cmd.NodeID, nodeIR.Mode),
			Timestamp: time.Now().UTC(),
		})
	}

	snapStore, err := o.snapshotStoreFor(rs.RepoDir)
	if err != nil {
		return err
	}
	_, baseTree, err := resolveSnapshot(rs, nodeIR.BaseID)
	if err != nil {
		return err
	}

	// Prefix replay check: skip Executor completely if an identical step was previously accepted.
	if !rs.Revalidate && cmd.Attempt == 1 && cmd.HumanHint == "" {
		if replayedTree, ok := o.lookupReplay(ctx, rs, baseTree, nodeIR); ok {
			parents := parentCommitsForNode(rs, nodeIR)
			commitSHA, branch, recErr := snapStore.RecordAcceptedStep(ctx, cmd.RunID, cmd.NodeID, parents, replayedTree, "cart:replay", "replayed "+cmd.NodeID)
			if recErr == nil {
				return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:accepted:replay", cmd.RunID, cmd.NodeID), Event{
					Type:        EventNodeAccepted,
					RunID:       cmd.RunID,
					NodeID:      cmd.NodeID,
					SnapshotSHA: replayedTree,
					CommitSHA:   commitSHA,
					Branch:      branch,
					Author:      "replay",
					Timestamp:   time.Now().UTC(),
				})
			}
		}
	}

	var imageDigest string
	if nodeIR.Mode == plan.ModeIsolated {
		_, imageDigest, _ = rs.ResolvedImageFor(nodeIR)
	}

	_ = o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:started", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
		Type:        EventAttemptStarted,
		RunID:       cmd.RunID,
		NodeID:      cmd.NodeID,
		Attempt:     cmd.Attempt,
		Executor:    nodeIR.Executor,
		Mode:        nodeIR.Mode,
		ImageDigest: imageDigest,
		Timestamp:   time.Now().UTC(),
	})

	if len(nodeIR.Inputs) > 0 {
		baseFiles, err := snapStore.ListTreeFiles(ctx, baseTree)
		if err != nil {
			return fmt.Errorf("list base snapshot files for node %q: %w", cmd.NodeID, err)
		}
		if summary, ok := checkBaseTreeInputs(baseTree, baseFiles, nodeIR.Inputs); !ok {
			return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:blocked", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
				Type:      EventAttemptBlocked,
				RunID:     cmd.RunID,
				NodeID:    cmd.NodeID,
				Attempt:   cmd.Attempt,
				Summary:   summary,
				Timestamp: time.Now().UTC(),
			})
		}
	}

	baseADREntries, err := snapStore.ReadSubtreeEntries(ctx, baseTree, adr.DefaultDir)
	if err != nil {
		return fmt.Errorf("read %s from base snapshot for node %q: %w", adr.DefaultDir, cmd.NodeID, err)
	}
	baseADRIdx, baseADRValErrs := adr.LoadFromEntries(baseADREntries)
	if len(baseADRValErrs) > 0 {
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:blocked", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventAttemptBlocked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Summary:   formatADRValidationErrors("ADR validation failed in base snapshot", baseADRValErrs),
			Timestamp: time.Now().UTC(),
		})
	}
	implementedADRs, selectedApprovedADRs, hiddenPaths, err := adr.ResolveAccess(baseADRIdx, nodeIR.ADRs)
	if err != nil {
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:blocked", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventAttemptBlocked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Summary:   fmt.Sprintf("ADR access check failed: %v", err),
			Timestamp: time.Now().UTC(),
		})
	}

	filteredTree, err := snapStore.CreateFilteredTree(ctx, baseTree, hiddenPaths)
	if err != nil {
		return fmt.Errorf("create filtered tree for node %q: %w", cmd.NodeID, err)
	}

	attemptRoot := filepath.Join(o.cfg.StateDir, "attempts", fmt.Sprintf("%s-%s-%d-%d", cmd.RunID, sanitizePathComponent(cmd.NodeID), cmd.Attempt, time.Now().UnixNano()))
	wtDir := filepath.Join(attemptRoot, "workspace")

	var (
		rt              runner.OCIRuntimeInfo
		containerRunner runner.Runner
		sandboxCfg      config.SandboxConfig
	)
	switch nodeIR.Mode {
	case plan.ModeIsolated:
		var ociClient runner.OCIClient
		ociClient, containerRunner = o.containerBackend()
		if containerRunner == nil {
			return fmt.Errorf("isolated node %q requires configured container runner", cmd.NodeID)
		}
		if strings.TrimSpace(imageDigest) == "" {
			return fmt.Errorf("isolated node %q missing pinned image digest", cmd.NodeID)
		}
		sandboxCfg = o.cfg.SandboxSnapshot()
		rtPref := rs.SandboxRuntime
		if rtPref == "" {
			rtPref = sandboxCfg.Runtime
		}
		if ociClient != nil {
			rt = ociClient.DetectRuntime(ctx, rtPref)
		}
		containerRunner = o.runnerForIsolated(containerRunner, rt, rtPref)

		if err := os.MkdirAll(attemptRoot, 0o700); err != nil {
			return fmt.Errorf("mkdir attempt root: %w", err)
		}
		defer func() {
			o.cleanupIsolatedDir(snapStore, rt, imageDigest, wtDir)
			o.cleanupIsolatedDir(snapStore, rt, imageDigest, attemptRoot)
		}()
		if err := snapStore.MaterializeTree(ctx, wtDir, filteredTree); err != nil {
			return fmt.Errorf("materialize filtered tree for node %q: %w", cmd.NodeID, err)
		}
		if runner.IsRootlessDockerLinux(rt) {
			_ = os.Chmod(wtDir, 0o777)
		}
	case plan.ModeUnisolated:
		orphan, err := snapStore.CreateOrphanBase(ctx, filteredTree)
		if err != nil {
			return err
		}
		defer func() {
			_ = snapStore.RemoveWorktree(ctx, wtDir)
			_ = os.RemoveAll(attemptRoot)
		}()
		if err := snapStore.ProvisionWorktree(ctx, wtDir, orphan); err != nil {
			return err
		}
	default:
		return fmt.Errorf("node %q has unspecified or invalid execution mode %q; refusing to execute on host", cmd.NodeID, nodeIR.Mode)
	}

	// For merge nodes, write read-only candidate diffs into sibling directory.
	var diffDir string
	if nodeIR.Kind == plan.KindMerge {
		diffDir = filepath.Join(attemptRoot, "candidates")
		cands := make(map[string]string, len(nodeIR.CandidateIDs))
		for _, cid := range nodeIR.CandidateIDs {
			_, cTree, cErr := resolveSnapshot(rs, cid)
			if cErr != nil {
				return cErr
			}
			cands[cid] = cTree
		}
		if err := snapStore.WriteMergeCandidateDiffs(ctx, diffDir, baseTree, cands); err != nil {
			return err
		}
	}

	adapter, err := o.registry.Get(nodeIR.Executor)
	if err != nil {
		return err
	}
	adrSection := adr.FormatPromptSection(implementedADRs, selectedApprovedADRs)

	var (
		execCmd []string
		procRes *runner.ProcessResult
		runErr  error
	)
	switch nodeIR.Mode {
	case plan.ModeIsolated:
		profileDir := filepath.Join(o.cfg.StateDir, "profiles", sanitizePathComponent(nodeIR.Executor))
		if err := os.MkdirAll(filepath.Dir(profileDir), 0o700); err != nil {
			return fmt.Errorf("create profiles dir: %w", err)
		}
		if err := os.MkdirAll(profileDir, 0o700); err != nil {
			return fmt.Errorf("create harness profile dir: %w", err)
		}
		_ = os.Chmod(profileDir, 0o700)

		containerBin := nodeIR.Executor
		var envAllowlist []string
		if hcfg, ok := o.cfg.HarnessSnapshot(nodeIR.Executor); ok {
			if strings.TrimSpace(hcfg.ContainerBinary) != "" {
				containerBin = strings.TrimSpace(hcfg.ContainerBinary)
			}
			envAllowlist = append([]string(nil), hcfg.EnvAllowlist...)
		}
		if nodeIR.Executor == "mock" {
			envAllowlist = append(envAllowlist, "CART_MOCK_CMD")
		}

		promptDiffDir := ""
		if diffDir != "" {
			promptDiffDir = "/candidates"
		}
		prompt := buildManagedPrompt(nodeIR, cmd.Attempt, adrSection, cmd.FailureSummary, cmd.HumanHint, promptDiffDir)
		execCmd = runner.BuildExecCommandForMode(adapter, containerBin, prompt, "/workspace", plan.ModeIsolated)

		mounts := []runner.SandboxMount{
			{HostPath: wtDir, ContainerPath: "/workspace", ReadOnly: false},
			{HostPath: profileDir, ContainerPath: "/home/cart", ReadOnly: false},
		}
		if diffDir != "" {
			mounts = append(mounts, runner.SandboxMount{
				HostPath:      diffDir,
				ContainerPath: "/candidates",
				ReadOnly:      true,
			})
		}

		execTimeout := 15 * time.Minute
		if sandboxCfg.ExecTimeoutSec > 0 {
			execTimeout = time.Duration(sandboxCfg.ExecTimeoutSec) * time.Second
		}
		procRes, runErr = containerRunner.Run(ctx, runner.ProcessRequest{
			Command: execCmd,
			Env:     runner.BuildContainerEnv(envAllowlist, false),
			Timeout: execTimeout,
			Sandbox: &runner.SandboxSpec{
				Image:          imageDigest,
				WorkDir:        "/workspace",
				Mounts:         mounts,
				EphemeralHome:  false,
				NetworkMode:    "default",
				MemoryLimit:    sandboxCfg.MemoryLimit,
				CPULimit:       sandboxCfg.CPULimit,
				PIDsLimit:      sandboxCfg.PIDsLimit,
				TmpfsSize:      sandboxCfg.TmpfsSize,
				SELinuxRelabel: sandboxCfg.SELinuxRelabel,
				ContainerName:  runner.GenerateContainerName("exec", cmd.RunID, cmd.NodeID, cmd.Attempt),
				Labels: map[string]string{
					"cart.managed": "true",
					"cart.role":    "exec",
					"cart.run_id":  cmd.RunID,
					"cart.node_id": cmd.NodeID,
					"cart.attempt": strconv.Itoa(cmd.Attempt),
				},
			},
		})
	case plan.ModeUnisolated:
		bin := nodeIR.Executor
		var envAllowlist []string
		if hcfg, ok := o.cfg.HarnessSnapshot(nodeIR.Executor); ok {
			if hcfg.Binary != "" {
				bin = hcfg.Binary
			}
			envAllowlist = hcfg.EnvAllowlist
		}
		prompt := buildManagedPrompt(nodeIR, cmd.Attempt, adrSection, cmd.FailureSummary, cmd.HumanHint, diffDir)
		execCmd = runner.BuildExecCommandForMode(adapter, bin, prompt, wtDir, plan.ModeUnisolated)

		procRes, runErr = o.runner.Run(ctx, runner.ProcessRequest{
			Command: execCmd,
			Dir:     wtDir,
			Env:     runner.BuildScrubbedEnv(envAllowlist),
			Timeout: 15 * time.Minute,
		})
	default:
		return fmt.Errorf("node %q has unspecified or invalid execution mode %q; refusing to execute on host", cmd.NodeID, nodeIR.Mode)
	}
	var outBytes []byte
	exitCode := 0
	if procRes != nil {
		outBytes = procRes.Output
		exitCode = procRes.ExitCode
	}
	logBlob, _ := o.store.Blobs().Put(outBytes)

	if reason, blocked := runner.DetectBlockedReason(outBytes); blocked {
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:blocked", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventAttemptBlocked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Summary:   reason,
			LogBlob:   logBlob,
			Timestamp: time.Now().UTC(),
		})
	}
	if nodeIR.Mode == plan.ModeIsolated {
		if _, isOOM := runner.DetectContainerOOM(exitCode, false); isOOM {
			summary := runner.FormatContainerFailure(strings.Join(execCmd, " "), exitCode, false, outBytes, cmd.HumanHint, runner.DefaultSummaryMaxBytes)
			return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:boundary", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
				Type:      EventBoundaryChecked,
				RunID:     cmd.RunID,
				NodeID:    cmd.NodeID,
				Attempt:   cmd.Attempt,
				Passed:    false,
				Summary:   summary,
				LogBlob:   logBlob,
				Timestamp: time.Now().UTC(),
			})
		}
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var summary string
		if nodeIR.Mode == plan.ModeIsolated {
			if exitCode == 0 {
				exitCode = 1
			}
			errOut := outBytes
			if !strings.Contains(string(errOut), runErr.Error()) {
				if len(errOut) > 0 && errOut[len(errOut)-1] != '\n' {
					errOut = append(append([]byte(nil), errOut...), '\n')
				}
				errOut = append(errOut, []byte(runErr.Error())...)
			}
			summary = runner.FormatContainerFailure(strings.Join(execCmd, " "), exitCode, false, errOut, cmd.HumanHint, runner.DefaultSummaryMaxBytes)
		} else {
			summary = runner.FormatOracleFailure(strings.Join(execCmd, " "), 1, outBytes, cmd.HumanHint, runner.DefaultSummaryMaxBytes)
		}
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:boundary", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventBoundaryChecked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Passed:    false,
			Summary:   summary,
			LogBlob:   logBlob,
			Timestamp: time.Now().UTC(),
		})
	}

	if nodeIR.Mode == plan.ModeIsolated {
		if err := snapshot.NeutralizeGitEntries(wtDir); err != nil {
			return fmt.Errorf("neutralize .git entries for node %q: %w", cmd.NodeID, err)
		}
	}

	candTree, collidedHidden, err := snapStore.CaptureFilteredWorkspace(ctx, wtDir, baseTree, hiddenPaths)
	if err != nil {
		return err
	}
	if len(collidedHidden) > 0 {
		summary := runner.FormatBoundaryFailure(
			[]string{fmt.Sprintf("executor wrote to hidden ADR path(s): %s", strings.Join(collidedHidden, ", "))},
			runner.DefaultSummaryMaxBytes,
		)
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:boundary", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventBoundaryChecked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Passed:    false,
			Summary:   summary,
			LogBlob:   logBlob,
			Timestamp: time.Now().UTC(),
		})
	}
	_ = o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:captured", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
		Type:        EventCandidateCaptured,
		RunID:       cmd.RunID,
		NodeID:      cmd.NodeID,
		Attempt:     cmd.Attempt,
		SnapshotSHA: candTree,
		LogBlob:     logBlob,
		Timestamp:   time.Now().UTC(),
	})

	// Formal host-side allow_write, symlink, and ADR trust boundary check BEFORE Oracle.
	rep, err := snapStore.VerifyBoundaries(ctx, baseTree, candTree, nodeIR.AllowWrite)
	if err != nil {
		return err
	}
	adrViolations, err := snapStore.VerifyADRBoundaries(ctx, baseTree, candTree, rep.Changed)
	if err != nil {
		return err
	}
	if !rep.Passed || len(adrViolations) > 0 {
		allViolations := append(append([]string(nil), rep.Violations...), adrViolations...)
		summary := runner.FormatBoundaryFailure(allViolations, runner.DefaultSummaryMaxBytes)
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:boundary", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventBoundaryChecked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Passed:    false,
			Summary:   summary,
			LogBlob:   logBlob,
			Timestamp: time.Now().UTC(),
		})
	}
	_ = o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:boundary", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
		Type:      EventBoundaryChecked,
		RunID:     cmd.RunID,
		NodeID:    cmd.NodeID,
		Attempt:   cmd.Attempt,
		Passed:    true,
		Timestamp: time.Now().UTC(),
	})

	// External Oracle in a fresh clean checkout (containerized for ModeIsolated, detached worktree for ModeUnisolated).
	oracleOutcome, err := o.runOracleForNode(ctx, snapStore, rs, nodeIR, fmt.Sprintf("%d", cmd.Attempt), candTree)
	if err != nil {
		return err
	}
	if !oracleOutcome.Passed {
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:oracle", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
			Type:      EventOracleChecked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   cmd.Attempt,
			Passed:    false,
			CacheHit:  oracleOutcome.CacheHit,
			Summary:   oracleOutcome.Summary,
			LogBlob:   oracleOutcome.OutputBlob,
			Timestamp: time.Now().UTC(),
		})
	}
	_ = o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:oracle", cmd.RunID, cmd.NodeID, cmd.Attempt), Event{
		Type:      EventOracleChecked,
		RunID:     cmd.RunID,
		NodeID:    cmd.NodeID,
		Attempt:   cmd.Attempt,
		Passed:    true,
		CacheHit:  oracleOutcome.CacheHit,
		LogBlob:   oracleOutcome.OutputBlob,
		Timestamp: time.Now().UTC(),
	})

	parents := parentCommitsForNode(rs, nodeIR)
	commitSHA, branch, err := snapStore.RecordAcceptedStep(ctx, cmd.RunID, cmd.NodeID, parents, candTree, "executor:"+nodeIR.Executor, "step "+cmd.NodeID)
	if err != nil {
		return err
	}
	o.recordReplay(ctx, rs, baseTree, nodeIR, candTree)
	return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:accepted", cmd.RunID, cmd.NodeID), Event{
		Type:        EventNodeAccepted,
		RunID:       cmd.RunID,
		NodeID:      cmd.NodeID,
		SnapshotSHA: candTree,
		CommitSHA:   commitSHA,
		Branch:      branch,
		Author:      "executor:" + nodeIR.Executor,
		Timestamp:   time.Now().UTC(),
	})
}

func (o *Orchestrator) executeJoinCommand(ctx context.Context, cmd Command) error {
	rs, err := o.GetRunState(ctx, cmd.RunID)
	if err != nil {
		return err
	}
	if rs.Status == RunStopped || rs.Status == RunCompleted {
		return nil
	}
	ns := rs.Nodes[cmd.NodeID]
	if ns.Status == StatusPassed || ns.Status == StatusPausedFailed {
		return nil
	}
	attempt := cmd.Attempt
	if attempt < 1 {
		attempt = ns.Attempt
	}
	if attempt < 1 {
		attempt = 1
	}
	nodeIR := rs.Graph.Nodes[cmd.NodeID]
	snapStore, err := o.snapshotStoreFor(rs.RepoDir)
	if err != nil {
		return err
	}
	_, lcaTree, err := resolveSnapshot(rs, nodeIR.LCAID)
	if err != nil {
		return err
	}
	parentCommits := make([]string, 0, len(nodeIR.ParentIDs))
	branchTrees := make([]string, 0, len(nodeIR.ParentIDs))
	for _, pid := range nodeIR.ParentIDs {
		pc, pt, err := resolveSnapshot(rs, pid)
		if err != nil {
			return err
		}
		parentCommits = append(parentCommits, pc)
		branchTrees = append(branchTrees, pt)
	}
	joinedTree, err := snapStore.JoinTrees(ctx, lcaTree, branchTrees)
	if err != nil {
		return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:%d:boundary", cmd.RunID, cmd.NodeID, attempt), Event{
			Type:      EventBoundaryChecked,
			RunID:     cmd.RunID,
			NodeID:    cmd.NodeID,
			Attempt:   attempt,
			Passed:    false,
			Summary:   fmt.Sprintf("join failed: %v", err),
			Timestamp: time.Now().UTC(),
		})
	}
	commitSHA, branch, err := snapStore.RecordAcceptedStep(ctx, cmd.RunID, cmd.NodeID, parentCommits, joinedTree, "cart:join", "join "+strings.Join(nodeIR.ParentIDs, ", "))
	if err != nil {
		return err
	}
	return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:accepted", cmd.RunID, cmd.NodeID), Event{
		Type:        EventNodeAccepted,
		RunID:       cmd.RunID,
		NodeID:      cmd.NodeID,
		SnapshotSHA: joinedTree,
		CommitSHA:   commitSHA,
		Branch:      branch,
		Author:      "cart:join",
		Timestamp:   time.Now().UTC(),
	})
}

func (o *Orchestrator) executeAcceptGateCommand(ctx context.Context, cmd Command) error {
	rs, err := o.GetRunState(ctx, cmd.RunID)
	if err != nil {
		return err
	}
	if rs.Status == RunStopped || rs.Status == RunCompleted {
		return nil
	}
	if rs.Nodes[cmd.NodeID].Status != StatusAwaitingHuman {
		return nil
	}
	nodeIR := rs.Graph.Nodes[cmd.NodeID]
	snapStore, err := o.snapshotStoreFor(rs.RepoDir)
	if err != nil {
		return err
	}
	baseCommit, baseTree, err := resolveSnapshot(rs, nodeIR.BaseID)
	if err != nil {
		return err
	}
	commitSHA, branch, err := snapStore.RecordAcceptedStep(ctx, cmd.RunID, cmd.NodeID, []string{baseCommit}, baseTree, "human:gate", "gate approved: "+cmd.NodeID)
	if err != nil {
		return err
	}
	return o.applyAndDispatch(ctx, cmd.RunID, fmt.Sprintf("%s:%s:accepted", cmd.RunID, cmd.NodeID), Event{
		Type:        EventNodeAccepted,
		RunID:       cmd.RunID,
		NodeID:      cmd.NodeID,
		SnapshotSHA: baseTree,
		CommitSHA:   commitSHA,
		Branch:      branch,
		Author:      "human",
		Timestamp:   time.Now().UTC(),
	})
}

func (o *Orchestrator) runOracleForNode(
	ctx context.Context,
	snapStore *snapshot.Store,
	rs *RunState,
	nodeIR plan.NodeIR,
	tag, candTree string,
) (*runner.OracleOutcome, error) {
	if nodeIR.Oracle == nil {
		return nil, fmt.Errorf("node %q missing oracle specification", nodeIR.ID)
	}
	switch nodeIR.Mode {
	case plan.ModeIsolated:
		// Run oracle inside a fresh pinned OCI container below.
	case plan.ModeUnisolated:
		return o.runOracleInCleanWorktree(ctx, snapStore, rs.RunID, nodeIR.ID, tag, candTree, *nodeIR.Oracle, rs.Revalidate)
	default:
		return nil, fmt.Errorf("node %q has unspecified or invalid execution mode %q; refusing to execute oracle on host", nodeIR.ID, nodeIR.Mode)
	}

	ociClient, containerRunner := o.containerBackend()
	if containerRunner == nil {
		return nil, fmt.Errorf("isolated oracle for node %q requires configured container runner", nodeIR.ID)
	}
	_, imageDigest, imagePlatform := rs.ResolvedImageFor(nodeIR)
	if strings.TrimSpace(imageDigest) == "" {
		return nil, fmt.Errorf("isolated oracle for node %q missing pinned image digest", nodeIR.ID)
	}
	sandboxCfg := o.cfg.SandboxSnapshot()
	rtPref := rs.SandboxRuntime
	if rtPref == "" {
		rtPref = sandboxCfg.Runtime
	}
	var rt runner.OCIRuntimeInfo
	if ociClient != nil {
		rt = ociClient.DetectRuntime(ctx, rtPref)
	}
	effRunner := o.runnerForIsolated(containerRunner, rt, rtPref)

	oracleRoot := filepath.Join(o.cfg.StateDir, "oracle", fmt.Sprintf("%s-%s-%s-%d", rs.RunID, sanitizePathComponent(nodeIR.ID), tag, time.Now().UnixNano()))
	if err := os.MkdirAll(oracleRoot, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir oracle root: %w", err)
	}
	oracleDir := filepath.Join(oracleRoot, "workspace")
	defer func() {
		o.cleanupIsolatedDir(snapStore, rt, imageDigest, oracleDir)
		o.cleanupIsolatedDir(snapStore, rt, imageDigest, oracleRoot)
	}()

	if err := snapStore.MaterializeTree(ctx, oracleDir, candTree); err != nil {
		return nil, fmt.Errorf("materialize candidate tree for oracle: %w", err)
	}
	if runner.IsRootlessDockerLinux(rt) {
		_ = os.Chmod(oracleDir, 0o777)
	}

	execCtx := runner.OracleExecContext{
		Mode:        plan.ModeIsolated,
		Runner:      effRunner,
		ImageDigest: imageDigest,
		Platform:    imagePlatform,
		SandboxCfg:  sandboxCfg,
		RunID:       rs.RunID,
		NodeID:      nodeIR.ID,
	}
	return o.oracle.EvaluateWithContext(ctx, execCtx, oracleDir, candTree, *nodeIR.Oracle, rs.Revalidate)
}

func (o *Orchestrator) runnerForIsolated(base runner.Runner, rt runner.OCIRuntimeInfo, rtPref string) runner.Runner {
	if cr, ok := base.(*runner.ContainerRunner); ok && cr != nil {
		if rt.Available {
			return cr.WithRuntime(rt)
		}
		if rtPref != "" {
			return cr.WithRuntimePreference(rtPref)
		}
	}
	return base
}

func (o *Orchestrator) cleanupIsolatedDir(snapStore *snapshot.Store, rt runner.OCIRuntimeInfo, imageDigest string, dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	err := snapStore.RemoveMaterializedWorkspace(dir)
	if err == nil || os.IsNotExist(err) {
		return
	}
	ociClient, _ := o.containerBackend()
	if remover, ok := ociClient.(rootlessDirRemover); ok && rt.Available && strings.TrimSpace(imageDigest) != "" {
		bgCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = remover.RemoveDirWithRootlessFallback(bgCtx, rt, imageDigest, dir)
		return
	}
	_ = os.RemoveAll(dir)
}

func (o *Orchestrator) runOracleInCleanWorktree(
	ctx context.Context,
	snapStore *snapshot.Store,
	runID, nodeID, tag, candTree string,
	spec plan.OracleSpec,
	revalidate bool,
) (*runner.OracleOutcome, error) {
	orphan, err := snapStore.CreateOrphanBase(ctx, candTree)
	if err != nil {
		return nil, err
	}
	wtDir := filepath.Join(o.cfg.StateDir, "oracle", fmt.Sprintf("%s-%s-%s-%d", runID, sanitizePathComponent(nodeID), tag, time.Now().UnixNano()))
	if err := snapStore.ProvisionWorktree(ctx, wtDir, orphan); err != nil {
		return nil, err
	}
	defer func() { _ = snapStore.RemoveWorktree(ctx, wtDir) }()
	return o.oracle.Evaluate(ctx, wtDir, candTree, spec, revalidate)
}

func (o *Orchestrator) applyAndDispatch(ctx context.Context, runID, msgID string, ev Event) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	rl := o.runLock(runID)
	rl.Lock()

	// Ensure existing runs are loaded before appending non-initial events so we never fold onto
	// an empty RunState or write events for nonexistent run IDs.
	if ev.Type != EventPlanFrozen {
		o.mu.Lock()
		_, loaded := o.runs[runID]
		o.mu.Unlock()
		if !loaded {
			rs, rErr := o.replayRunFromStore(ctx, runID)
			if rErr != nil {
				rl.Unlock()
				return rErr
			}
			o.mu.Lock()
			o.runs[runID] = rs
			o.mu.Unlock()
		}
	}

	_, dup, err := o.store.AppendEvent(ctx, runID, msgID, raw)
	if err != nil {
		rl.Unlock()
		return err
	}
	if dup {
		rl.Unlock()
		return nil
	}

	o.mu.Lock()
	var cur RunState
	if existing, ok := o.runs[runID]; ok {
		cur = *existing
	}
	next, cmds := Reduce(cur, ev)
	o.runs[runID] = &next
	summary := RunSummary{
		RunID:       next.RunID,
		RepoDir:     next.RepoDir,
		Status:      next.Status,
		FinalBranch: next.FinalBranch,
		CreatedAt:   next.CreatedAt,
	}
	if next.Graph != nil {
		summary.GraphDigest = next.Graph.Digest
	}
	o.mu.Unlock()

	if rawSum, err := json.Marshal(summary); err == nil {
		_ = o.store.PutRunMeta(ctx, runID, rawSum)
	}
	rl.Unlock()

	for _, cmd := range cmds {
		if err := o.dispatchCommand(ctx, cmd); err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) dispatchCommand(ctx context.Context, cmd Command) error {
	switch cmd.Kind {
	case CmdAcceptGate:
		return o.executeAcceptGateCommand(ctx, cmd)
	case CmdRunJoin:
		raw, err := json.Marshal(cmd)
		if err != nil {
			return err
		}
		att := cmd.Attempt
		if att < 1 {
			att = 1
		}
		return o.store.EnqueueWork(ctx, "work.join", fmt.Sprintf("%s:%s:%d:join", cmd.RunID, cmd.NodeID, att), raw)
	case CmdRunExecutor:
		raw, err := json.Marshal(cmd)
		if err != nil {
			return err
		}
		msgID := fmt.Sprintf("%s:%s:%d:exec", cmd.RunID, cmd.NodeID, cmd.Attempt)
		return o.store.EnqueueWork(ctx, "work.executor."+cmd.Executor, msgID, raw)
	}
	return nil
}

func (o *Orchestrator) replayRunFromStore(ctx context.Context, runID string) (*RunState, error) {
	evs, err := o.store.ReadEvents(ctx, runID, 1)
	if err != nil {
		return nil, err
	}
	if len(evs) == 0 {
		return nil, fmt.Errorf("run %q not found", runID)
	}
	var state RunState
	for _, se := range evs {
		var ev Event
		if err := json.Unmarshal(se.Payload, &ev); err != nil {
			return nil, fmt.Errorf("decode event seq %d: %w", se.Seq, err)
		}
		state, _ = Reduce(state, ev)
	}
	return &state, nil
}

func (o *Orchestrator) snapshotStoreFor(repoDir string) (*snapshot.Store, error) {
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.snapStores[absRepo]; ok {
		return st, nil
	}
	sum := sha256.Sum256([]byte(absRepo))
	bareDir := filepath.Join(o.cfg.StateDir, "repos", hex.EncodeToString(sum[:8])+".git")
	st, err := snapshot.Open(bareDir, absRepo)
	if err != nil {
		return nil, err
	}
	o.snapStores[absRepo] = st
	return st, nil
}

func resolveSnapshot(rs *RunState, snapID string) (commitSHA, treeSHA string, err error) {
	if snapID == rs.Graph.RootID {
		return rs.RootCommitSHA, rs.RootTreeSHA, nil
	}
	ns, ok := rs.Nodes[snapID]
	if !ok {
		return "", "", fmt.Errorf("unknown snapshot %q", snapID)
	}
	if ns.AcceptedSnapshotSHA == "" {
		return "", "", fmt.Errorf("snapshot %q has not been accepted yet", snapID)
	}
	return ns.AcceptedCommitSHA, ns.AcceptedSnapshotSHA, nil
}

func parentCommitsForNode(rs *RunState, nodeIR plan.NodeIR) []string {
	var parents []string
	seen := make(map[string]bool)
	add := func(id string) {
		c, _, err := resolveSnapshot(rs, id)
		if err != nil || c == "" || seen[c] {
			return
		}
		seen[c] = true
		parents = append(parents, c)
	}
	if nodeIR.Kind == plan.KindMerge {
		for _, cid := range nodeIR.CandidateIDs {
			add(cid)
		}
	} else {
		add(nodeIR.BaseID)
	}
	return parents
}

func replayKey(rs *RunState, baseTree string, nodeIR plan.NodeIR) string {
	type candEntry struct {
		ID          string `json:"id"`
		SnapshotSHA string `json:"snapshot_sha"`
	}
	type keyData struct {
		BaseTree    string             `json:"base_tree"`
		NodeID      string             `json:"node_id"`
		Kind        plan.NodeKind      `json:"kind"`
		Mode        plan.ExecutionMode `json:"mode,omitempty"`
		ImageDigest string             `json:"image_digest,omitempty"`
		Candidates  []candEntry        `json:"candidates,omitempty"`
		Goal        string             `json:"goal"`
		Inputs      []string           `json:"inputs"`
		AllowWrite  []string           `json:"allow_write"`
		ADRs        []string           `json:"adrs,omitempty"`
		Executor    string             `json:"executor"`
		Oracle      *plan.OracleSpec   `json:"oracle"`
	}
	var cands []candEntry
	if nodeIR.Kind == plan.KindMerge && rs != nil && len(nodeIR.CandidateIDs) > 0 {
		ids := append([]string(nil), nodeIR.CandidateIDs...)
		sort.Strings(ids)
		cands = make([]candEntry, 0, len(ids))
		for _, cid := range ids {
			_, cTree, _ := resolveSnapshot(rs, cid)
			cands = append(cands, candEntry{ID: cid, SnapshotSHA: cTree})
		}
	}
	var imageDigest string
	if rs != nil && nodeIR.Mode == plan.ModeIsolated {
		_, imageDigest, _ = rs.ResolvedImageFor(nodeIR)
	}
	raw, _ := json.Marshal(keyData{
		BaseTree:    baseTree,
		NodeID:      nodeIR.ID,
		Kind:        nodeIR.Kind,
		Mode:        nodeIR.Mode,
		ImageDigest: imageDigest,
		Candidates:  cands,
		Goal:        nodeIR.Goal,
		Inputs:      nodeIR.Inputs,
		AllowWrite:  nodeIR.AllowWrite,
		ADRs:        nodeIR.ADRs,
		Executor:    nodeIR.Executor,
		Oracle:      nodeIR.Oracle,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (o *Orchestrator) lookupReplay(ctx context.Context, rs *RunState, baseTree string, nodeIR plan.NodeIR) (string, bool) {
	raw, ok, err := o.store.GetReplayIndex(ctx, replayKey(rs, baseTree, nodeIR))
	if err != nil || !ok {
		return "", false
	}
	var rec replayRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.SnapshotSHA == "" {
		return "", false
	}
	return rec.SnapshotSHA, true
}

func (o *Orchestrator) recordReplay(ctx context.Context, rs *RunState, baseTree string, nodeIR plan.NodeIR, acceptedTree string) {
	raw, err := json.Marshal(replayRecord{SnapshotSHA: acceptedTree})
	if err == nil {
		_ = o.store.PutReplayIndex(ctx, replayKey(rs, baseTree, nodeIR), raw)
	}
}

func buildManagedPrompt(n plan.NodeIR, attempt int, adrSection, failureSummary, humanHint, diffDir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Node: %s (attempt %d)\n", n.ID, attempt)
	fmt.Fprintf(&b, "Goal: %s\n", n.Goal)
	if strings.TrimSpace(adrSection) != "" {
		fmt.Fprintf(&b, "\n%s\n\n", strings.TrimSpace(adrSection))
	}
	if len(n.Inputs) > 0 {
		fmt.Fprintf(&b, "Focus inputs: %s\n", strings.Join(n.Inputs, ", "))
	}
	fmt.Fprintf(&b, "Allowed write boundaries (strictly enforced): %s\n", strings.Join(n.AllowWrite, ", "))
	if diffDir != "" {
		fmt.Fprintf(&b, "Read-only candidate diffs directory: %s\n", diffDir)
	}
	if failureSummary != "" {
		fmt.Fprintf(&b, "\nPrevious attempt failed:\n%s\n", failureSummary)
	}
	if humanHint != "" {
		fmt.Fprintf(&b, "\nHuman hint:\n%s\n", humanHint)
	}
	fmt.Fprintf(&b, "\nIf this task cannot be satisfied within allow_write, print a line starting with %s explaining why.\n", runner.BlockedMarker)
	return b.String()
}

func formatADRValidationErrors(prefix string, errs []adr.ValidationError) string {
	lines := make([]string, 0, len(errs))
	for _, ve := range errs {
		lines = append(lines, ve.Error())
	}
	return fmt.Sprintf("%s:\n- %s", prefix, strings.Join(lines, "\n- "))
}

func newRunID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("run-%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

func sanitizeConsumer(s string) string {
	r := strings.NewReplacer(".", "_", "/", "_", " ", "_")
	return r.Replace(s)
}

func sanitizePathComponent(s string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", "..", "_")
	return r.Replace(s)
}
