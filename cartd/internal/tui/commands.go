package tui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
)

const (
	rpcTimeout       = 15 * time.Second
	doctorRPCTimeout = 30 * time.Second
)

func listRunsCmd(client cartv1.CartServiceClient) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
		if err != nil {
			return runsLoadedMsg{err: err}
		}
		return runsLoadedMsg{runs: resp.GetRuns()}
	}
}

func getRunCmd(client cartv1.CartServiceClient, runID string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		return runDetailMsg{runID: runID, resp: resp, err: err}
	}
}

func doctorCmd(client cartv1.CartServiceClient) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), doctorRPCTimeout)
		defer cancel()
		resp, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
		if err != nil {
			return doctorLoadedMsg{err: err}
		}
		return doctorLoadedMsg{
			harnesses: resp.GetHarnesses(),
			sandbox:   resp.GetSandbox(),
		}
	}
}

func getBlobCmd(client cartv1.CartServiceClient, sha string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.GetBlob(ctx, &cartv1.GetBlobRequest{Sha256: sha})
		if err != nil {
			return blobLoadedMsg{sha: sha, err: err}
		}
		return blobLoadedMsg{sha: sha, data: string(resp.GetData())}
	}
}

func evalPlanFileCmd(client cartv1.CartServiceClient, repoDir, planPath string) tea.Cmd {
	return func() tea.Msg {
		fullPath := resolvePlanPath(repoDir, planPath)
		src, err := os.ReadFile(fullPath)
		if err != nil {
			return planEvaluatedMsg{planPath: planPath, err: fmt.Errorf("read %q: %w", fullPath, err)}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
			Filename: filepath.Base(fullPath),
			Source:   src,
		})
		return planEvaluatedMsg{planPath: planPath, source: src, resp: resp, err: err}
	}
}

func synthesizePlanCmd(client cartv1.CartServiceClient, task *cartv1.SingleTaskSpec) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.SynthesizePlan(ctx, &cartv1.SynthesizePlanRequest{
			Task: task,
		})
		return planSynthesizedMsg{resp: resp, err: err}
	}
}

func preflightPlanCmd(
	client cartv1.CartServiceClient,
	repoDir, planPath string,
	source []byte,
	includeDirty bool,
	seq uint64,
) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		fullPath := resolvePlanPath(repoDir, planPath)
		resp, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
			RepoDir:      repoDir,
			Filename:     filepath.Base(fullPath),
			Source:       source,
			IncludeDirty: includeDirty,
		})
		return planPreflightMsg{
			seq:          seq,
			planPath:     planPath,
			includeDirty: includeDirty,
			resp:         resp,
			err:          err,
		}
	}
}

func approveAndStartRunCmd(
	client cartv1.CartServiceClient,
	repoDir, planPath string,
	source []byte,
	expectedDigest string,
	includeDirty, revalidate bool,
) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		resp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
			RepoDir:        repoDir,
			Filename:       filepath.Base(planPath),
			Source:         source,
			ExpectedDigest: expectedDigest,
			IncludeDirty:   includeDirty,
			Revalidate:     revalidate,
		})
		if err != nil {
			return runStartedMsg{err: err}
		}
		return runStartedMsg{runID: resp.GetRunId()}
	}
}

func humanActionCmd(client cartv1.CartServiceClient, req *cartv1.HumanActionRequest) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		resp, err := client.HumanAction(ctx, req)
		msg := humanActionResultMsg{
			action: req.GetAction(),
			runID:  req.GetRunId(),
			nodeID: req.GetNodeId(),
			err:    err,
		}
		if resp != nil {
			msg.sessionID = resp.GetSessionId()
			msg.detail = resp.GetDetail()
		}
		return msg
	}
}

func ackHarnessCmd(client cartv1.CartServiceClient, harness string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		_, err := client.AckHarnessRisk(ctx, &cartv1.AckHarnessRiskRequest{Harness: harness})
		return ackResultMsg{harness: harness, err: err}
	}
}

func cleanRunCmd(client cartv1.CartServiceClient, runID, repoDir string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		_, err := client.CleanRun(ctx, &cartv1.CleanRunRequest{RunId: runID, RepoDir: repoDir})
		return cleanResultMsg{runID: runID, err: err}
	}
}

func loadSpecFileCmd(repoDir, specPath string, isRemote bool) tea.Cmd {
	return func() tea.Msg {
		specPath = strings.TrimSpace(specPath)
		if specPath == "" {
			specPath = plan.DefaultSpecFallback
		}
		fullPath := resolveSpecPath(repoDir, specPath)
		fi, err := os.Stat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				return specLoadedMsg{specPath: specPath, err: fmt.Errorf("spec file %q not found", fullPath)}
			}
			return specLoadedMsg{specPath: specPath, err: fmt.Errorf("stat %q: %w", fullPath, err)}
		}
		if fi.IsDir() {
			return specLoadedMsg{specPath: specPath, err: fmt.Errorf("spec path %q is a directory, expected a Markdown file", fullPath)}
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return specLoadedMsg{specPath: specPath, err: fmt.Errorf("read %q: %w", fullPath, err)}
		}
		content := string(data)
		if strings.TrimSpace(content) == "" {
			return specLoadedMsg{specPath: specPath, err: fmt.Errorf("spec file %q is empty", fullPath)}
		}
		gitStatus := SpecGitUnknown
		if !isRemote {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			gitStatus = DetectSpecGitStatus(ctx, repoDir, specPath)
		}
		return specLoadedMsg{specPath: specPath, content: content, gitStatus: gitStatus}
	}
}

func commitSpecFileCmd(repoDir, specPath string, status SpecGitStatus) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		relPath, err := CommitSpecFile(ctx, repoDir, specPath, status)
		if err != nil {
			freshStatus := DetectSpecGitStatus(ctx, repoDir, specPath)
			return specCommittedMsg{
				specPath:  specPath,
				gitStatus: freshStatus,
				err:       err,
			}
		}
		return specCommittedMsg{
			specPath:  specPath,
			relPath:   relPath,
			gitStatus: SpecGitCommitted,
		}
	}
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func startAnalysisPTYCmd(client cartv1.CartServiceClient, harness, repoDir, prompt, specPath string, adrIDs []string) tea.Cmd {
	return func() tea.Msg {
		rows, cols := rpc.TerminalSize(os.Stdin)
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
			Harness:  harness,
			RepoDir:  repoDir,
			Rows:     rows,
			Cols:     cols,
			Prompt:   prompt,
			SpecPath: specPath,
			AdrIds:   sortedUniqueStrings(adrIDs),
		})
		if err != nil {
			return analyzePTYStartedMsg{specPath: specPath, err: err}
		}
		return analyzePTYStartedMsg{sessionID: resp.GetSessionId(), specPath: specPath}
	}
}

func startPlanningPTYCmd(client cartv1.CartServiceClient, harness, repoDir, prompt, planPath, specPath string, adrIDs []string) tea.Cmd {
	return func() tea.Msg {
		rows, cols := rpc.TerminalSize(os.Stdin)
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
			Harness:  harness,
			RepoDir:  repoDir,
			Rows:     rows,
			Cols:     cols,
			Prompt:   prompt,
			PlanPath: planPath,
			SpecPath: specPath,
			AdrIds:   sortedUniqueStrings(adrIDs),
		})
		if err != nil {
			return planPTYStartedMsg{planPath: planPath, err: err}
		}
		return planPTYStartedMsg{sessionID: resp.GetSessionId(), planPath: planPath}
	}
}

func listADRsCmd(client cartv1.CartServiceClient, repoDir string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{
			RepoDir: repoDir,
		})
		if err != nil {
			return adrsLoadedMsg{err: err}
		}
		return adrsLoadedMsg{
			adrs:             resp.GetAdrs(),
			validationErrors: resp.GetValidationErrors(),
		}
	}
}

func getADRCmd(client cartv1.CartServiceClient, repoDir, id string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.GetADR(ctx, &cartv1.GetADRRequest{
			RepoDir: repoDir,
			Id:      id,
		})
		if err != nil {
			return adrLoadedMsg{id: id, err: err}
		}
		return adrLoadedMsg{
			id:      id,
			info:    resp.GetInfo(),
			content: resp.GetContent(),
		}
	}
}

func transitionADRCmd(client cartv1.CartServiceClient, repoDir, id string, target cartv1.ADRStatus, commit bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
			RepoDir:      repoDir,
			Id:           id,
			TargetStatus: target,
			Commit:       commit,
		})
		return adrTransitionedMsg{
			id:           id,
			targetStatus: target,
			commit:       commit,
			resp:         resp,
			err:          err,
		}
	}
}

func startADRProposePTYCmd(client cartv1.CartServiceClient, harness, repoDir, prompt, adrPath string, adrIDs []string) tea.Cmd {
	return func() tea.Msg {
		rows, cols := rpc.TerminalSize(os.Stdin)
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
			Harness: harness,
			RepoDir: repoDir,
			Rows:    rows,
			Cols:    cols,
			Prompt:  prompt,
			AdrPath: adrPath,
			AdrIds:  sortedUniqueStrings(adrIDs),
		})
		if err != nil {
			return adrProposePTYStartedMsg{adrPath: adrPath, err: err}
		}
		return adrProposePTYStartedMsg{sessionID: resp.GetSessionId(), adrPath: adrPath}
	}
}

func startIsolatedLoginPTYCmd(client cartv1.CartServiceClient, harness, repoDir string) tea.Cmd {
	return startLoginPTYCmd(client, harness, repoDir, cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED)
}

func startUnisolatedLoginPTYCmd(client cartv1.CartServiceClient, harness, repoDir string) tea.Cmd {
	return startLoginPTYCmd(client, harness, repoDir, cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED)
}

func startLoginPTYCmd(client cartv1.CartServiceClient, harness, repoDir string, mode cartv1.ExecutionMode) tea.Cmd {
	return func() tea.Msg {
		rows, cols := rpc.TerminalSize(os.Stdin)
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN,
			Harness: harness,
			RepoDir: repoDir,
			Rows:    rows,
			Cols:    cols,
			Mode:    mode,
		})
		if err != nil {
			return loginPTYStartedMsg{harness: harness, mode: mode, err: err}
		}
		return loginPTYStartedMsg{harness: harness, mode: mode, sessionID: resp.GetSessionId()}
	}
}

func applyBranchCmd(fn applyBranchFunc, repoDir, sourceBranch, targetBranch string, opts snapshot.ApplyOptions) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := fn(ctx, repoDir, sourceBranch, targetBranch, opts)
		return applyResultMsg{res: res, err: err}
	}
}

// startEventSubscription launches a cancellable SubscribeRunEvents reader pumping messages over ch.
func startEventSubscription(parentCtx context.Context, client cartv1.CartServiceClient, runID string, subGen uint64) (context.CancelFunc, <-chan tea.Msg) {
	ctx, cancel := context.WithCancel(parentCtx)
	ch := make(chan tea.Msg, 64)
	go func() {
		defer close(ch)
		stream, err := client.SubscribeRunEvents(ctx, &cartv1.SubscribeRunEventsRequest{
			RunId:   runID,
			FromSeq: 1,
		})
		if err != nil {
			select {
			case ch <- runStreamEndedMsg{runID: runID, err: err}:
			case <-ctx.Done():
			}
			return
		}
		for {
			ev, rerr := stream.Recv()
			if rerr != nil {
				if rerr != io.EOF && ctx.Err() == nil {
					select {
					case ch <- runStreamEndedMsg{runID: runID, err: rerr}:
					case <-ctx.Done():
					}
				}
				return
			}
			select {
			case ch <- runEventMsg{runID: runID, subGen: subGen, event: ev, subCh: ch}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return cancel, ch
}

func waitForNextEventCmd(ch <-chan tea.Msg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func loadDiffOrPlanCmd(isRemote bool, repoDir, planPath string, run *cartv1.GetRunResponse, node *cartv1.NodeState, key string) tea.Cmd {
	return func() tea.Msg {
		if isRemote {
			return diffLoadedMsg{
				key:  key,
				text: "Remote mode (CART_REMOTE): local git diff and plan.star preview are disabled.\nUse tab [1] Events or [2] Log (Blob) to inspect remote runs.",
			}
		}

		// Determine branch to diff: exported branch on selected node, or BaseID's exported branch for a pending gate.
		var branch string
		var header strings.Builder
		if run != nil && node != nil {
			spec := findNodeSpec(run.GetGraph(), node.GetId())
			if node.GetExportedBranch() != "" {
				branch = node.GetExportedBranch()
				fmt.Fprintf(&header, "Branch: %s\n", branch)
			} else if spec != nil && node.GetKind() == cartv1.NodeKind_NODE_KIND_GATE {
				fmt.Fprintf(&header, "Gate: %s\nPrompt: %s\n", node.GetId(), spec.GetPrompt())
				if len(spec.GetInspect()) > 0 {
					fmt.Fprintf(&header, "Inspect: %s\n", strings.Join(spec.GetInspect(), ", "))
				}
				if baseNode := findNodeState(run.GetNodes(), spec.GetBaseId()); baseNode != nil && baseNode.GetExportedBranch() != "" {
					branch = baseNode.GetExportedBranch()
					fmt.Fprintf(&header, "Base branch: %s\n", branch)
				}
			}
		}

		targetDir := repoDir
		if run != nil && run.GetSummary().GetRepoDir() != "" {
			targetDir = run.GetSummary().GetRepoDir()
		}

		if branch != "" && targetDir != "" {
			diffOut := runLocalGitDiff(targetDir, branch)
			if diffOut != "" {
				return diffLoadedMsg{key: key, text: header.String() + "\n" + diffOut}
			}
			return diffLoadedMsg{key: key, text: header.String() + "\n(no diff changes on branch)"}
		}

		// Fallback: display local plan.star contents if present.
		fullPath := resolvePlanPath(repoDir, planPath)
		if data, err := os.ReadFile(fullPath); err == nil {
			return diffLoadedMsg{key: key, text: fmt.Sprintf("File: %s\n\n%s", fullPath, string(data))}
		}
		if header.Len() > 0 {
			return diffLoadedMsg{key: key, text: header.String() + "\n(no exported branch yet)"}
		}
		return diffLoadedMsg{key: key, text: fmt.Sprintf("No exported branch selected and %q not found.\nPress 's' to analyze/write a spec or 'p' to plan with an LLM.", fullPath)}
	}
}

func runLocalGitDiff(repoDir, branch string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// -m --first-parent ensures multi-parent join/merge commits emit full patches instead of headers only.
	cmd := exec.CommandContext(ctx, "git", "show", "-m", "--first-parent", "--stat", "--patch", branch)
	cmd.Dir = repoDir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Sprintf("git show %s failed: %v\n%s", branch, err, strings.TrimSpace(out.String()))
	}
	return strings.TrimSpace(out.String())
}

func resolveRepoPath(repoDir, path string) string {
	osPath := filepath.FromSlash(path)
	if filepath.IsAbs(osPath) || repoDir == "" {
		return osPath
	}
	return filepath.Join(repoDir, osPath)
}

func resolvePlanPath(repoDir, planPath string) string {
	planPath = strings.TrimSpace(planPath)
	if planPath == "" {
		planPath = "plan.star"
	}
	return resolveRepoPath(repoDir, planPath)
}

func resolveSpecPath(repoDir, specPath string) string {
	specPath = strings.TrimSpace(specPath)
	if specPath == "" {
		specPath = plan.DefaultSpecFallback
	}
	return resolveRepoPath(repoDir, specPath)
}

func findNodeSpec(g *cartv1.GraphIR, id string) *cartv1.NodeSpec {
	if g == nil {
		return nil
	}
	for _, n := range g.GetNodes() {
		if n.GetId() == id {
			return n
		}
	}
	return nil
}

func findNodeState(nodes []*cartv1.NodeState, id string) *cartv1.NodeState {
	for _, n := range nodes {
		if n.GetId() == id {
			return n
		}
	}
	return nil
}
