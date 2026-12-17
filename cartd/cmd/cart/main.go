package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"github.com/faultysegment/cart/cartd/internal/tui"
	"google.golang.org/grpc"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	if sub == "-h" || sub == "--help" || sub == "help" {
		usage()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch sub {
	case "tui":
		cmdTUI(ctx, args)
		return
	case "analyze":
		cmdAnalyze(ctx, args)
		return
	case "plan":
		cmdPlan(ctx, args)
		return
	}

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	switch sub {
	case "eval":
		cmdEval(ctx, client, args)
	case "run":
		cmdRun(ctx, client, args)
	case "status":
		cmdStatus(ctx, client, args)
	case "logs":
		cmdLogs(client, args)
	case "blob":
		cmdBlob(ctx, client, args)
	case "doctor":
		cmdDoctor(ctx, client)
	case "ack":
		cmdAck(ctx, client, args)
	case "login":
		cmdLogin(client, args)
	case "approve":
		cmdApprove(ctx, client, args)
	case "retry":
		cmdRetry(ctx, client, args)
	case "intervene":
		cmdIntervene(ctx, client, args)
	case "complete":
		cmdComplete(ctx, client, args)
	case "reject":
		cmdReject(ctx, client, args)
	case "attach":
		cmdAttach(client, args)
	case "apply":
		cmdApply(ctx, client, args)
	case "clean":
		cmdClean(ctx, client, args)
	default:
		fatalf("unknown subcommand %q", sub)
	}
}

func usage() {
	fmt.Println(`cart - deterministic execution harness CLI

Usage:
  cart tui [--repo <dir>] [--plan <path>] [--spec <path>]
  cart analyze [--harness <name>] [--spec <path>] [--repo <dir>] [goal...]
  cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--repo <dir>] [goal...]
  cart eval <plan.star>
  cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>
  cart status [run-id]
  cart logs [--jsonl] [--follow] <run-id>
  cart blob <sha256>
  cart doctor
  cart ack <harness>
  cart login <harness>
  cart approve <run-id> <gate-id>
  cart retry [--hint <text>] <run-id> <node-id>
  cart intervene <run-id> <node-id>
  cart complete <session-id>
  cart reject <run-id> [node-id]
  cart attach <session-id>
  cart apply [--ff-only] [--repo <dir>] <run-id> <branch>
  cart clean [--repo <dir>] <run-id>`)
}

func probeUnixSocket(sockPath string, timeout time.Duration) bool {
	c, err := net.DialTimeout("unix", sockPath, timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func connect(ctx context.Context) (cartv1.CartServiceClient, *grpc.ClientConn, error) {
	if remote := os.Getenv("CART_REMOTE"); remote != "" {
		return rpc.DialTLS(ctx, remote, os.Getenv("CART_TLS_CA"), os.Getenv("CART_BEARER_TOKEN"))
	}
	cfgPath := envOr("CART_CONFIG", config.DefaultPath())
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, err
	}
	sockPath := cfg.SocketPath
	if s := os.Getenv("CART_SOCKET"); s != "" {
		sockPath = s
	}
	stateDir := cfg.StateDir
	if s := os.Getenv("CART_STATE_DIR"); s != "" {
		stateDir = s
	}

	if !probeUnixSocket(sockPath, 300*time.Millisecond) {
		if err := autoStartDaemon(sockPath, stateDir, cfgPath); err != nil {
			return nil, nil, err
		}
	}
	return rpc.DialUnix(ctx, sockPath)
}

func autoStartDaemon(sockPath, stateDir, cfgPath string) error {
	bin := os.Getenv("CART_DAEMON_BIN")
	if bin == "" {
		if self, err := os.Executable(); err == nil {
			cand := filepath.Join(filepath.Dir(self), "cartd")
			if _, err := os.Stat(cand); err == nil {
				bin = cand
			}
		}
	}
	if bin == "" {
		resolved, err := exec.LookPath("cartd")
		if err != nil {
			return fmt.Errorf("cartd is not running at %q and cartd binary not found in PATH", sockPath)
		}
		bin = resolved
	}
	cmd := exec.Command(bin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("auto-start cartd: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if probeUnixSocket(sockPath, 100*time.Millisecond) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for cartd socket %q", sockPath)
}

func cmdTUI(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("tui", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart tui [--repo <dir>] [--plan <path>] [--spec <path>]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	repoDir := fs.String("repo", "", "target Git repository directory (default: current directory)")
	planPath := fs.String("plan", "plan.star", "default plan file path for Plan/Run actions")
	specPath := fs.String("spec", "", "explicit default specification file path for Analyze actions (default: auto-generated under docs/cart/)")
	_ = fs.Parse(args)

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	targetRepo := resolveRepoDir(*repoDir)
	targetPlan := strings.TrimSpace(*planPath)
	if targetPlan == "" {
		targetPlan = "plan.star"
	}
	isRemote := os.Getenv("CART_REMOTE") != ""
	if err := tui.Run(context.Background(), client, tui.Config{
		RepoDir:  targetRepo,
		PlanPath: targetPlan,
		SpecPath: strings.TrimSpace(*specPath),
		IsRemote: isRemote,
	}); err != nil {
		fatalf("tui error: %v", err)
	}
}

func resolveRepoDir(repoDir string) string {
	dir := strings.TrimSpace(repoDir)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			fatalf("getwd: %v", err)
		}
		return wd
	}
	if os.Getenv("CART_REMOTE") == "" && !filepath.IsAbs(dir) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			fatalf("resolve repo path %q: %v", dir, err)
		}
		return abs
	}
	return dir
}

func resolveInteractiveHarness(ctx context.Context, client cartv1.CartServiceClient, explicit string) (string, error) {
	h := strings.TrimSpace(explicit)
	if strings.EqualFold(h, "shell") {
		return "", nil
	}
	if h != "" {
		return h, nil
	}
	resp, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
	if err != nil {
		return "", fmt.Errorf("doctor: %w", err)
	}
	for _, st := range resp.GetHarnesses() {
		if st.GetReady() && st.GetName() != "mock" {
			return st.GetName(), nil
		}
	}
	fmt.Fprintf(os.Stderr, "note: no ready vendor harness found via doctor; falling back to $SHELL (run 'cart doctor' or pass --harness <name>)\n")
	return "", nil
}

func cmdAnalyze(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("analyze", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart analyze [--harness <name>] [--spec <path>] [--repo <dir>] [goal...]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	harnessFlag := fs.String("harness", "", "executor harness to use (default: first ready non-mock harness, or $SHELL if none ready; 'shell' for $SHELL)")
	specPath := fs.String("spec", "", "target Markdown specification file path (default: auto-generated under docs/cart/)")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	_ = fs.Parse(args)

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	targetRepo := resolveRepoDir(*repoDir)
	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	targetSpec := strings.TrimSpace(*specPath)
	if targetSpec == "" && os.Getenv("CART_REMOTE") == "" {
		targetSpec = plan.GenerateSpecPath(targetRepo, prompt, time.Now())
	}
	harness, err := resolveInteractiveHarness(ctx, client, *harnessFlag)
	if err != nil {
		fatalf("select analysis harness: %v", err)
	}
	rows, cols := rpc.TerminalSize(os.Stdin)

	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness:  harness,
		RepoDir:  targetRepo,
		Rows:     rows,
		Cols:     cols,
		Prompt:   prompt,
		SpecPath: targetSpec,
	})
	if err != nil {
		fatalf("start analysis PTY: %v", err)
	}
	attachSession(context.Background(), client, startResp.GetSessionId())
	postAnalyzeSpecCheck(targetRepo, targetSpec, os.Stderr)
}

func cmdPlan(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--repo <dir>] [goal...]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	harnessFlag := fs.String("harness", "", "executor harness to use (default: first ready non-mock harness, or $SHELL if none ready; 'shell' for $SHELL)")
	planPath := fs.String("plan", "plan.star", "target Starlark plan file path")
	specPath := fs.String("spec", "", "optional approved Markdown specification file path")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	_ = fs.Parse(args)

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	targetRepo := resolveRepoDir(*repoDir)
	targetPlan := strings.TrimSpace(*planPath)
	if targetPlan == "" {
		targetPlan = "plan.star"
	}
	targetSpec := strings.TrimSpace(*specPath)
	harness, err := resolveInteractiveHarness(ctx, client, *harnessFlag)
	if err != nil {
		fatalf("select planning harness: %v", err)
	}
	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	rows, cols := rpc.TerminalSize(os.Stdin)

	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness:  harness,
		RepoDir:  targetRepo,
		Rows:     rows,
		Cols:     cols,
		Prompt:   prompt,
		PlanPath: targetPlan,
		SpecPath: targetSpec,
	})
	if err != nil {
		fatalf("start planning PTY: %v", err)
	}
	attachSession(context.Background(), client, startResp.GetSessionId())
}

func cmdEval(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart eval <plan.star>")
	}
	src, err := os.ReadFile(args[0])
	if err != nil {
		fatalf("read plan: %v", err)
	}
	resp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: filepath.Base(args[0]),
		Source:   src,
	})
	if err != nil {
		fatalf("eval failed: %v", err)
	}
	fmt.Print(resp.GetPreview())
}

func cmdRun(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if code := runCmdRun(ctx, client, args, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func runCmdRun(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	approve := fs.Bool("approve", false, "approve and freeze the evaluated plan immediately")
	revalidate := fs.Bool("revalidate", false, "bypass prefix replay and hermetic cache")
	includeDirty := fs.Bool("include-dirty", false, "include uncommitted working tree edits in root snapshot")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if fs.NArg() < 1 {
		fmt.Fprintln(stderr, "error: usage: cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>")
		return 1
	}
	planPath := fs.Arg(0)
	src, err := os.ReadFile(planPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: read plan: %v\n", err)
		return 1
	}
	evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: filepath.Base(planPath),
		Source:   src,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: eval failed: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, evalResp.GetPreview())

	targetRepo := resolveRepoDir(*repoDir)
	preflightResp, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
		RepoDir:      targetRepo,
		Filename:     filepath.Base(planPath),
		Source:       src,
		IncludeDirty: *includeDirty,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: pre-flight failed: %v\n", err)
		return 1
	}

	printPreflightWarnings(stderr, preflightResp.GetDirtyInputs())
	if missing := preflightResp.GetMissingInputs(); len(missing) > 0 {
		printPreflightMissing(stderr, missing)
		return 1
	}

	if !*approve {
		fmt.Fprintln(stdout, "Plan evaluated. Re-run with --approve to freeze and execute.")
		return 0
	}
	resp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        targetRepo,
		Filename:       filepath.Base(planPath),
		Source:         src,
		ExpectedDigest: evalResp.GetGraph().GetDigest(),
		IncludeDirty:   *includeDirty,
		Revalidate:     *revalidate,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: start run: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "run_id=%s\ndigest=%s\n", resp.GetRunId(), resp.GetGraphDigest())
	return 0
}

func printPreflightWarnings(w io.Writer, dirty []*cartv1.InputIssue) {
	if len(dirty) == 0 {
		return
	}
	fmt.Fprintf(w, "warning: pre-flight found %d input(s) with uncommitted local changes:\n", len(dirty))
	for _, iss := range dirty {
		if detail := strings.TrimSpace(iss.GetDetail()); detail != "" {
			fmt.Fprintf(w, "  ! [%s] %s: %s\n", iss.GetNodeId(), iss.GetPattern(), detail)
		} else {
			fmt.Fprintf(w, "  ! [%s] %s\n", iss.GetNodeId(), iss.GetPattern())
		}
	}
}

func printPreflightMissing(w io.Writer, missing []*cartv1.InputIssue) {
	if len(missing) == 0 {
		return
	}
	fmt.Fprintf(w, "error: pre-flight input validation failed (%d missing input(s)):\n", len(missing))
	for _, iss := range missing {
		if detail := strings.TrimSpace(iss.GetDetail()); detail != "" {
			fmt.Fprintf(w, "  - [%s] %s: %s\n", iss.GetNodeId(), iss.GetPattern(), detail)
		} else {
			fmt.Fprintf(w, "  - [%s] %s\n", iss.GetNodeId(), iss.GetPattern())
		}
	}
}

func postAnalyzeSpecCheck(targetRepo, targetSpec string, stderr io.Writer) {
	if os.Getenv("CART_REMOTE") != "" || strings.TrimSpace(targetSpec) == "" {
		return
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	maybePrintSpecGitReminder(checkCtx, targetRepo, targetSpec, stderr)
}

func maybePrintSpecGitReminder(ctx context.Context, repoDir, specPath string, stderr io.Writer) {
	status, relSlash, ok := inspectSpecGitStatus(ctx, repoDir, specPath)
	if !ok || status == "" {
		return
	}
	base := filepath.Base(relSlash)
	commitMsg := fmt.Sprintf("docs(cart): add spec %s", base)
	quotedRel := shellQuoteIfNeeded(relSlash)
	switch status {
	case "ignored":
		fmt.Fprintf(stderr, "note: spec %q is ignored by .gitignore (not committed to HEAD; even --include-dirty excludes ignored files); force-track and commit it (e.g. git add -f -- %s && git commit --only -m %q -- %s)\n",
			relSlash, quotedRel, commitMsg, quotedRel)
	default:
		fmt.Fprintf(stderr, "note: spec %q is %s (not committed to HEAD); commit it (e.g. git add -- %s && git commit --only -m %q -- %s) or pass --include-dirty when running a plan\n",
			relSlash, status, quotedRel, commitMsg, quotedRel)
	}
}

// inspectSpecGitStatus checks a spec file's local Git status using strictly read-only git
// commands. It returns (status, repoRelSlash, true) when the spec file exists inside a Git
// repository and is uncommitted ("staged", "untracked", "modified", or "ignored"). If the
// file does not exist, is outside a Git repo, is already committed and clean, or git cannot
// be queried, it returns ("", "", false).
func inspectSpecGitStatus(ctx context.Context, repoDir, specPath string) (string, string, bool) {
	specPath = strings.TrimSpace(specPath)
	if specPath == "" {
		return "", "", false
	}
	absSpec := specPath
	if !filepath.IsAbs(absSpec) {
		absSpec = filepath.Join(repoDir, absSpec)
	}
	absSpec = filepath.Clean(absSpec)
	info, err := os.Stat(absSpec)
	if err != nil || info.IsDir() {
		return "", "", false
	}

	queryDir := repoDir
	if strings.TrimSpace(queryDir) == "" {
		queryDir = filepath.Dir(absSpec)
	}
	topOut, err := runReadOnlyGit(ctx, "-C", queryDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", false
	}
	gitRoot := strings.TrimSpace(string(topOut))
	if gitRoot == "" {
		return "", "", false
	}

	resolvedRoot := evalSymlinksOrClean(gitRoot)
	resolvedSpec := filepath.Join(evalSymlinksOrClean(filepath.Dir(absSpec)), filepath.Base(absSpec))
	rel, err := filepath.Rel(resolvedRoot, resolvedSpec)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", false
	}
	relSlash := filepath.ToSlash(rel)

	statusOut, err := runReadOnlyGit(ctx,
		"-C", gitRoot,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--", relSlash,
	)
	if err != nil {
		return "", "", false
	}
	status := classifySpecPorcelainZ(statusOut, relSlash)
	if status == "" {
		return "", "", false
	}
	return status, relSlash, true
}

func runReadOnlyGit(ctx context.Context, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "--no-optional-locks"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func classifySpecPorcelainZ(out []byte, relSlash string) string {
	if len(out) == 0 {
		return ""
	}
	tokens := bytes.Split(out, []byte{0})
	for i := 0; i < len(tokens); i++ {
		rec := tokens[i]
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		x := rec[0]
		y := rec[1]
		path := string(rec[3:])
		if x == 'R' || x == 'C' {
			if i+1 < len(tokens) {
				i++
			}
		}

		matched := path == relSlash || (x == '!' && y == '!' && strings.HasSuffix(path, "/") && strings.HasPrefix(relSlash, path))
		if !matched {
			continue
		}
		switch {
		case x == '!' && y == '!':
			return "ignored"
		case x == '?' && y == '?':
			return "untracked"
		case x == 'A':
			return "staged"
		case (x == 'M' || x == 'R' || x == 'C' || x == 'T') && y == ' ':
			return "staged"
		default:
			return "modified"
		}
	}
	return ""
}

func evalSymlinksOrClean(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func shellQuoteIfNeeded(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '_' || r == '-' || r == '+' || r == ':' {
			continue
		}
		return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
	}
	return s
}

func cmdStatus(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) == 0 {
		resp, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
		if err != nil {
			fatalf("list runs: %v", err)
		}
		for _, r := range resp.GetRuns() {
			fmt.Printf("%s\t%s\t%s\t%s\n", r.GetRunId(), r.GetStatus().String(), r.GetFinalBranch(), r.GetRepoDir())
		}
		return
	}
	resp, err := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: args[0]})
	if err != nil {
		fatalf("get run: %v", err)
	}
	s := resp.GetSummary()
	fmt.Printf("Run: %s  Status: %s  Digest: %s  FinalBranch: %s\n",
		s.GetRunId(), s.GetStatus().String(), s.GetGraphDigest(), s.GetFinalBranch())
	for _, n := range resp.GetNodes() {
		fmt.Printf("  %-20s %-10s %-26s attempt=%d retries_left=%d branch=%s\n",
			n.GetId(), n.GetKind().String(), n.GetStatus().String(), n.GetAttempt(), n.GetRetriesLeft(), n.GetExportedBranch())
		if n.GetLastError() != "" {
			fmt.Printf("    last_error: %s\n", strings.ReplaceAll(n.GetLastError(), "\n", " | "))
		}
		if n.GetStatus() == cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN {
			fmt.Printf("    next: cart approve %s %s\n", s.GetRunId(), n.GetId())
		}
	}
	if s.GetStatus() == cartv1.RunStatus_RUN_STATUS_COMPLETED && s.GetFinalBranch() != "" {
		fmt.Printf("Apply result with: cart apply %s <new-branch>  (or: cart apply --ff-only %s <existing-branch>)\n", s.GetRunId(), s.GetRunId())
	}
}

func cmdLogs(client cartv1.CartServiceClient, args []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	jsonl := fs.Bool("jsonl", false, "output raw JSONL event records")
	follow := fs.Bool("follow", false, "keep streaming live events")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fatalf("usage: cart logs [--jsonl] [--follow] <run-id>")
	}
	runID := fs.Arg(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.SubscribeRunEvents(ctx, &cartv1.SubscribeRunEventsRequest{
		RunId:   runID,
		FromSeq: 1,
	})
	if err != nil {
		fatalf("subscribe events: %v", err)
	}

	evCh := make(chan *cartv1.RunEvent, 32)
	errCh := make(chan error, 1)
	go func() {
		for {
			ev, rerr := stream.Recv()
			if rerr != nil {
				errCh <- rerr
				return
			}
			evCh <- ev
		}
	}()

	idleTimer := time.NewTimer(250 * time.Millisecond)
	defer idleTimer.Stop()

	for {
		if *follow {
			select {
			case ev := <-evCh:
				printEvent(ev, *jsonl)
			case rerr := <-errCh:
				if rerr == io.EOF {
					return
				}
				fatalf("stream error: %v", rerr)
			}
			continue
		}
		select {
		case ev := <-evCh:
			printEvent(ev, *jsonl)
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(150 * time.Millisecond)
		case rerr := <-errCh:
			if rerr == io.EOF {
				return
			}
			fatalf("stream error: %v", rerr)
		case <-idleTimer.C:
			cancel()
			return
		}
	}
}

func printEvent(ev *cartv1.RunEvent, jsonl bool) {
	if jsonl {
		rec := map[string]any{
			"seq":       ev.GetSeq(),
			"run_id":    ev.GetRunId(),
			"type":      ev.GetType(),
			"timestamp": ev.GetTimestamp(),
			"payload":   json.RawMessage(ev.GetPayloadJson()),
		}
		raw, _ := json.Marshal(rec)
		fmt.Println(string(raw))
		return
	}
	fmt.Printf("[%d] %s %s %s\n", ev.GetSeq(), ev.GetTimestamp(), ev.GetType(), string(ev.GetPayloadJson()))
}

func cmdBlob(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart blob <sha256>")
	}
	resp, err := client.GetBlob(ctx, &cartv1.GetBlobRequest{Sha256: args[0]})
	if err != nil {
		fatalf("get blob: %v", err)
	}
	_, _ = os.Stdout.Write(resp.GetData())
}

func cmdDoctor(ctx context.Context, client cartv1.CartServiceClient) {
	resp, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
	if err != nil {
		fatalf("doctor: %v", err)
	}
	for _, h := range resp.GetHarnesses() {
		fmt.Printf("%-10s installed=%-5v ready=%-5v risk_acked=%-5v max_concurrency=%d  (%s)\n",
			h.GetName(), h.GetInstalled(), h.GetReady(), h.GetRiskAcked(), h.GetMaxConcurrency(), h.GetDetail())
	}
}

func cmdAck(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart ack <harness>")
	}
	resp, err := client.AckHarnessRisk(ctx, &cartv1.AckHarnessRiskRequest{Harness: args[0]})
	if err != nil {
		fatalf("ack failed: %v", err)
	}
	fmt.Printf("Acknowledged legal/ToS risk responsibility for harness %q at %s\n", resp.GetHarness(), resp.GetAckedAt())
}

func cmdLogin(client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart login <harness>")
	}
	rows, cols := rpc.TerminalSize(os.Stdin)
	wd, _ := os.Getwd()
	ctx := context.Background()
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN,
		Harness: args[0],
		RepoDir: wd,
		Rows:    rows,
		Cols:    cols,
	})
	if err != nil {
		fatalf("start login PTY: %v", err)
	}
	attachSession(ctx, client, startResp.GetSessionId())
}

func cmdApprove(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 2 {
		fatalf("usage: cart approve <run-id> <gate-id>")
	}
	resp, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:  args[0],
		NodeId: args[1],
		Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_APPROVE_GATE,
	})
	if err != nil {
		fatalf("approve gate: %v", err)
	}
	fmt.Println(resp.GetDetail())
}

func cmdRetry(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	fs := flag.NewFlagSet("retry", flag.ExitOnError)
	hint := fs.String("hint", "", "optional human hint appended to failure summary")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		fatalf("usage: cart retry [--hint <text>] <run-id> <node-id>")
	}
	resp, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:  fs.Arg(0),
		NodeId: fs.Arg(1),
		Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_RETRY_WITH_HINT,
		Hint:   *hint,
	})
	if err != nil {
		fatalf("retry: %v", err)
	}
	fmt.Println(resp.GetDetail())
}

func cmdIntervene(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 2 {
		fatalf("usage: cart intervene <run-id> <node-id>")
	}
	resp, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:  args[0],
		NodeId: args[1],
		Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
	})
	if err != nil {
		fatalf("start intervention: %v", err)
	}
	fmt.Fprintf(os.Stderr, "session_id=%s\nworktree=%s\nWhen finished editing, exit the shell and run: cart complete %s\n",
		resp.GetSessionId(), resp.GetDetail(), resp.GetSessionId())
	attachSession(context.Background(), client, resp.GetSessionId())
}

func cmdComplete(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart complete <session-id>")
	}
	resp, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		SessionId: args[0],
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION,
	})
	if err != nil {
		fatalf("complete intervention: %v", err)
	}
	fmt.Println(resp.GetDetail())
}

func cmdReject(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart reject <run-id> [node-id]")
	}
	nodeID := ""
	if len(args) >= 2 {
		nodeID = args[1]
	}
	resp, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:  args[0],
		NodeId: nodeID,
		Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_REJECT_TO_REPLAN,
	})
	if err != nil {
		fatalf("reject run: %v", err)
	}
	fmt.Println(resp.GetDetail())
}

func cmdAttach(client cartv1.CartServiceClient, args []string) {
	if len(args) < 1 {
		fatalf("usage: cart attach <session-id>")
	}
	attachSession(context.Background(), client, args[0])
}

func attachSession(ctx context.Context, client cartv1.CartServiceClient, sessionID string) {
	code, err := rpc.AttachPTYInteractive(ctx, client, sessionID, os.Stdin, os.Stdout)
	if err != nil {
		fatalf("%v", err)
	}
	if code != 0 {
		os.Exit(code)
	}
}

func cmdApply(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	fs := flag.NewFlagSet("apply", flag.ExitOnError)
	ffOnly := fs.Bool("ff-only", false, "fast-forward an already-existing branch (default requires a new branch)")
	repoDir := fs.String("repo", "", "target repository directory (default: run's repo_dir)")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		fatalf("usage: cart apply [--ff-only] [--repo <dir>] <run-id> <branch>")
	}
	runID := fs.Arg(0)
	targetBranch := fs.Arg(1)

	resp, err := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
	if err != nil {
		fatalf("get run: %v", err)
	}
	s := resp.GetSummary()
	if s.GetStatus() != cartv1.RunStatus_RUN_STATUS_COMPLETED || s.GetFinalBranch() == "" {
		fatalf("run %q is not completed yet (status=%s, final_branch=%q)", runID, s.GetStatus().String(), s.GetFinalBranch())
	}
	dir := *repoDir
	if dir == "" {
		dir = s.GetRepoDir()
	}
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			fatalf("getwd: %v", err)
		}
		dir = wd
	}

	res, err := snapshot.ApplyBranch(ctx, dir, s.GetFinalBranch(), targetBranch, snapshot.ApplyOptions{
		FFOnly: *ffOnly,
	})
	if err != nil {
		fatalf("apply run %q to %q: %v", runID, targetBranch, err)
	}
	switch res.Action {
	case "created":
		fmt.Printf("Created branch %s from %s (%s)\nSwitch with: git checkout %s\n", res.TargetBranch, res.SourceBranch, res.CommitSHA, res.TargetBranch)
	case "up-to-date":
		fmt.Printf("Branch %s is already up to date with %s (%s)\n", res.TargetBranch, res.SourceBranch, res.CommitSHA)
	default:
		if res.WorkingTreeUpdated {
			fmt.Printf("Fast-forwarded checked-out branch %s to %s (%s)\n", res.TargetBranch, res.SourceBranch, res.CommitSHA)
		} else {
			fmt.Printf("Fast-forwarded branch %s to %s (%s)\n", res.TargetBranch, res.SourceBranch, res.CommitSHA)
		}
	}
}

func cmdClean(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	fs := flag.NewFlagSet("clean", flag.ExitOnError)
	repoDir := fs.String("repo", "", "target repository directory")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fatalf("usage: cart clean [--repo <dir>] <run-id>")
	}
	if _, err := client.CleanRun(ctx, &cartv1.CleanRunRequest{
		RunId:   fs.Arg(0),
		RepoDir: *repoDir,
	}); err != nil {
		fatalf("clean run: %v", err)
	}
	fmt.Printf("Cleaned exported branches for %s\n", fs.Arg(0))
}

func envOr(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
