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
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"github.com/faultysegment/cart/cartd/internal/tui"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	case "adr":
		cmdADR(ctx, args)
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
		cmdRun(client, args)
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
	writeUsage(os.Stdout)
}

func writeUsage(w io.Writer) {
	fmt.Fprintln(w, `cart - deterministic execution harness CLI

Usage:
  cart tui [--repo <dir>] [--plan <path>] [--spec <path>]
  cart analyze [--harness <name>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]
  cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]
  cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]
  cart adr show [--repo <dir>] <id>
  cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]
  cart adr approve [--commit] [--repo <dir>] <id>
  cart adr implement [--commit] [--repo <dir>] <id>
  cart adr validate [--repo <dir>]
  cart eval <plan.star>
  cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>
  cart run --goal <text> --executor <harness> --oracle <cmd>... [--oracle-network] [--input <glob>...] [--allow-write <glob>...] [--adr <id>...] [--retries <n>] [--mode <isolated|unisolated>] [--image <ref>] [--approve] [--revalidate] [--include-dirty] [--repo <dir>]
  cart status [run-id]
  cart logs [--jsonl] [--follow] <run-id>
  cart blob <sha256>
  cart doctor
  cart ack <harness>
  cart login [--isolated|--unisolated] [--image <ref>] [--port <port>...] <harness>
  cart approve <run-id> <gate-id>
  cart retry [--hint <text>] <run-id> <node-id>
  cart intervene <run-id> <node-id>
  cart complete <session-id>
  cart reject <run-id> [node-id]
  cart attach <session-id>
  cart apply [--ff-only] [--repo <dir>] <run-id> <branch>
  cart clean [--repo <dir>] <run-id>`)
}

func adrUsage(w io.Writer) {
	fmt.Fprintln(w, `cart adr - manage Architecture Decision Records (docs/adr/)

Usage:
  cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]
  cart adr show [--repo <dir>] <id>
  cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]
  cart adr approve [--commit] [--repo <dir>] <id>
  cart adr implement [--commit] [--repo <dir>] <id>
  cart adr validate [--repo <dir>]`)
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

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	if s == nil {
		return ""
	}
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	v := strings.TrimSpace(val)
	if v == "" {
		return fmt.Errorf("value must not be empty")
	}
	*s = append(*s, v)
	return nil
}

type portSliceFlag []uint32

func (p *portSliceFlag) String() string {
	if p == nil || len(*p) == 0 {
		return ""
	}
	parts := make([]string, len(*p))
	for i, v := range *p {
		parts[i] = strconv.FormatUint(uint64(v), 10)
	}
	return strings.Join(parts, ",")
}

func (p *portSliceFlag) Set(val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return fmt.Errorf("port must not be empty")
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return fmt.Errorf("invalid port %q: must be an integer between 1024 and 65535", val)
	}
	if n < 1024 || n > 65535 {
		return fmt.Errorf("invalid port %d: must be between 1024 and 65535", n)
	}
	*p = append(*p, uint32(n))
	return nil
}

func resolveInteractiveHarness(ctx context.Context, client cartv1.CartServiceClient, explicit string, stderr io.Writer) (string, error) {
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
	if stderr != nil {
		fmt.Fprintf(stderr, "note: no ready vendor harness found via doctor; falling back to $SHELL (run 'cart doctor' or pass --harness <name>)\n")
	}
	return "", nil
}

type analyzeOptions struct {
	harness  string
	specPath string
	repoDir  string
	adrIDs   []string
	prompt   string
}

func parseAnalyzeArgs(args []string, stderr io.Writer) (analyzeOptions, int, bool) {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart analyze [--harness <name>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	harnessFlag := fs.String("harness", "", "executor harness to use (default: first ready non-mock harness, or $SHELL if none ready; 'shell' for $SHELL)")
	specPath := fs.String("spec", "", "target Markdown specification file path (default: auto-generated under docs/cart/)")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	var adrIDs stringSliceFlag
	fs.Var(&adrIDs, "adr", "approved ADR ID or path to include as context (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return analyzeOptions{}, 0, false
		}
		return analyzeOptions{}, 2, false
	}
	return analyzeOptions{
		harness:  strings.TrimSpace(*harnessFlag),
		specPath: strings.TrimSpace(*specPath),
		repoDir:  strings.TrimSpace(*repoDir),
		adrIDs:   []string(adrIDs),
		prompt:   strings.TrimSpace(strings.Join(fs.Args(), " ")),
	}, 0, true
}

func startAnalyzePTY(ctx context.Context, client cartv1.CartServiceClient, opts analyzeOptions, rows, cols uint32, stderr io.Writer) (sessionID, targetRepo, targetSpec string, err error) {
	targetRepo = resolveRepoDir(opts.repoDir)
	targetSpec = opts.specPath
	if targetSpec == "" && os.Getenv("CART_REMOTE") == "" {
		targetSpec = plan.GenerateSpecPath(targetRepo, opts.prompt, time.Now())
	}
	harness, err := resolveInteractiveHarness(ctx, client, opts.harness, stderr)
	if err != nil {
		return "", "", "", fmt.Errorf("select analysis harness: %w", err)
	}
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness:  harness,
		RepoDir:  targetRepo,
		Rows:     rows,
		Cols:     cols,
		Prompt:   opts.prompt,
		SpecPath: targetSpec,
		AdrIds:   opts.adrIDs,
	})
	if err != nil {
		return "", "", "", fmt.Errorf("start analysis PTY: %w", err)
	}
	return startResp.GetSessionId(), targetRepo, targetSpec, nil
}

func cmdAnalyze(ctx context.Context, args []string) {
	opts, code, ok := parseAnalyzeArgs(args, os.Stderr)
	if !ok {
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	rows, cols := rpc.TerminalSize(os.Stdin)
	sessionID, targetRepo, targetSpec, err := startAnalyzePTY(ctx, client, opts, rows, cols, os.Stderr)
	if err != nil {
		fatalf("%v", err)
	}
	attachSession(context.Background(), client, sessionID)
	postAnalyzeSpecCheck(targetRepo, targetSpec, os.Stderr)
}

type planOptions struct {
	harness  string
	planPath string
	specPath string
	repoDir  string
	adrIDs   []string
	prompt   string
}

func parsePlanArgs(args []string, stderr io.Writer) (planOptions, int, bool) {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	harnessFlag := fs.String("harness", "", "executor harness to use (default: first ready non-mock harness, or $SHELL if none ready; 'shell' for $SHELL)")
	planPath := fs.String("plan", "plan.star", "target Starlark plan file path")
	specPath := fs.String("spec", "", "optional approved Markdown specification file path")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	var adrIDs stringSliceFlag
	fs.Var(&adrIDs, "adr", "approved ADR ID or path to include as context (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return planOptions{}, 0, false
		}
		return planOptions{}, 2, false
	}
	targetPlan := strings.TrimSpace(*planPath)
	if targetPlan == "" {
		targetPlan = "plan.star"
	}
	return planOptions{
		harness:  strings.TrimSpace(*harnessFlag),
		planPath: targetPlan,
		specPath: strings.TrimSpace(*specPath),
		repoDir:  strings.TrimSpace(*repoDir),
		adrIDs:   []string(adrIDs),
		prompt:   strings.TrimSpace(strings.Join(fs.Args(), " ")),
	}, 0, true
}

func startPlanPTY(ctx context.Context, client cartv1.CartServiceClient, opts planOptions, rows, cols uint32, stderr io.Writer) (string, error) {
	targetRepo := resolveRepoDir(opts.repoDir)
	targetPlan := opts.planPath
	if targetPlan == "" {
		targetPlan = "plan.star"
	}
	harness, err := resolveInteractiveHarness(ctx, client, opts.harness, stderr)
	if err != nil {
		return "", fmt.Errorf("select planning harness: %w", err)
	}
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness:  harness,
		RepoDir:  targetRepo,
		Rows:     rows,
		Cols:     cols,
		Prompt:   opts.prompt,
		PlanPath: targetPlan,
		SpecPath: opts.specPath,
		AdrIds:   opts.adrIDs,
	})
	if err != nil {
		return "", fmt.Errorf("start planning PTY: %w", err)
	}
	return startResp.GetSessionId(), nil
}

func cmdPlan(ctx context.Context, args []string) {
	opts, code, ok := parsePlanArgs(args, os.Stderr)
	if !ok {
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	targetRepo := resolveRepoDir(opts.repoDir)
	rows, cols := rpc.TerminalSize(os.Stdin)
	sessionID, err := startPlanPTY(ctx, client, opts, rows, cols, os.Stderr)
	if err != nil {
		fatalf("%v", err)
	}
	attachSession(context.Background(), client, sessionID)

	evalCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if code := postPlanEvalCheck(evalCtx, client, targetRepo, opts.planPath, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func postPlanEvalCheck(ctx context.Context, client cartv1.CartServiceClient, repoDir, planPath string, stdout, stderr io.Writer) int {
	if os.Getenv("CART_REMOTE") != "" {
		return 0
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	displayPath := strings.TrimSpace(planPath)
	if displayPath == "" {
		displayPath = "plan.star"
	}
	fullPath := displayPath
	if !filepath.IsAbs(fullPath) {
		fullPath = filepath.Join(repoDir, fullPath)
	}
	fullPath = filepath.Clean(fullPath)

	src, err := os.ReadFile(fullPath)
	if err != nil {
		fmt.Fprintf(stderr, "plan evaluation failed: read %q: %v\nRun 'cart plan' to create or fix the plan, or 'cart eval %s' after editing.\n",
			fullPath, err, shellQuoteIfNeeded(displayPath))
		return 1
	}

	resp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: filepath.Base(fullPath),
		Source:   src,
	})
	if err != nil {
		fmt.Fprintf(stderr, "plan evaluation failed:\n%s\nFix %s and verify with 'cart eval %s', or re-run 'cart plan'.\n",
			unwrapRPCError(err), displayPath, shellQuoteIfNeeded(displayPath))
		return 1
	}
	if err := rpc.ValidateGraphExecutionModes(resp.GetGraph()); err != nil {
		fmt.Fprintf(stderr, "plan evaluation failed:\n%s\nFix %s and verify with 'cart eval %s', or re-run 'cart plan'.\n",
			err.Error(), displayPath, shellQuoteIfNeeded(displayPath))
		return 1
	}

	digest := resp.GetGraph().GetDigest()
	nodeCount := len(resp.GetGraph().GetNodes())
	fmt.Fprintf(stdout, "Plan %s evaluated successfully (%d node(s), digest=%s).\nNext: cart run --approve %s\n",
		displayPath, nodeCount, digest, shellQuoteIfNeeded(displayPath))
	return 0
}

const adrWorkingTreeReminder = "Note: updated in working tree; commit it or pass --include-dirty to 'cart run' so HEAD reflects the approved status."

type adrProposeOptions struct {
	harness string
	adrPath string
	repoDir string
	adrIDs  []string
	prompt  string
}

func parseADRProposeArgs(args []string, stderr io.Writer) (adrProposeOptions, int, bool) {
	fs := flag.NewFlagSet("adr propose", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	harnessFlag := fs.String("harness", "", "executor harness to use (default: first ready non-mock harness, or $SHELL if none ready; 'shell' for $SHELL)")
	adrPath := fs.String("adr-path", "", "optional target ADR file path (default: auto-generated under docs/adr/)")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	var adrIDs stringSliceFlag
	fs.Var(&adrIDs, "adr", "approved ADR ID or path to include as context (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return adrProposeOptions{}, 0, false
		}
		return adrProposeOptions{}, 2, false
	}
	return adrProposeOptions{
		harness: strings.TrimSpace(*harnessFlag),
		adrPath: strings.TrimSpace(*adrPath),
		repoDir: strings.TrimSpace(*repoDir),
		adrIDs:  []string(adrIDs),
		prompt:  strings.TrimSpace(strings.Join(fs.Args(), " ")),
	}, 0, true
}

func startADRProposePTY(ctx context.Context, client cartv1.CartServiceClient, opts adrProposeOptions, rows, cols uint32, stderr io.Writer) (string, error) {
	targetRepo := resolveRepoDir(opts.repoDir)
	harness, err := resolveInteractiveHarness(ctx, client, opts.harness, stderr)
	if err != nil {
		return "", fmt.Errorf("select ADR propose harness: %w", err)
	}
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
		Harness: harness,
		RepoDir: targetRepo,
		Rows:    rows,
		Cols:    cols,
		Prompt:  opts.prompt,
		AdrIds:  opts.adrIDs,
		AdrPath: opts.adrPath,
	})
	if err != nil {
		return "", fmt.Errorf("start ADR propose PTY: %w", err)
	}
	return startResp.GetSessionId(), nil
}

func cmdADRPropose(ctx context.Context, args []string) {
	opts, code, ok := parseADRProposeArgs(args, os.Stderr)
	if !ok {
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	rows, cols := rpc.TerminalSize(os.Stdin)
	sessionID, err := startADRProposePTY(ctx, client, opts, rows, cols, os.Stderr)
	if err != nil {
		fatalf("%v", err)
	}
	attachSession(context.Background(), client, sessionID)
}

func cmdADR(ctx context.Context, args []string) {
	if len(args) == 0 {
		adrUsage(os.Stderr)
		os.Exit(2)
	}
	sub := args[0]
	if sub == "-h" || sub == "--help" || sub == "help" {
		adrUsage(os.Stdout)
		return
	}
	if sub == "propose" {
		cmdADRPropose(ctx, args[1:])
		return
	}
	switch sub {
	case "list", "show", "approve", "implement", "validate":
	default:
		fatalf("unknown adr subcommand %q (expected: list, show, propose, approve, implement, validate)", sub)
	}

	client, conn, err := connect(ctx)
	if err != nil {
		fatalf("connect to cartd: %v", err)
	}
	defer conn.Close()

	if code := runCmdADR(ctx, client, args, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func runCmdADR(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		adrUsage(stderr)
		return 2
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "-h", "--help", "help":
		adrUsage(stdout)
		return 0
	case "list":
		return runCmdADRList(ctx, client, rest, stdout, stderr)
	case "show":
		return runCmdADRShow(ctx, client, rest, stdout, stderr)
	case "approve":
		return runCmdADRTransition(ctx, client, "approve", cartv1.ADRStatus_ADR_STATUS_APPROVED, rest, stdout, stderr)
	case "implement":
		return runCmdADRTransition(ctx, client, "implement", cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, rest, stdout, stderr)
	case "validate":
		return runCmdADRValidate(ctx, client, rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "error: unknown adr subcommand %q (expected: list, show, propose, approve, implement, validate)\n", sub)
		return 2
	}
}

type adrJSONRecord struct {
	ID            string `json:"id"`
	Path          string `json:"path"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	Date          string `json:"date"`
	ApprovedAt    string `json:"approved_at,omitempty"`
	ImplementedAt string `json:"implemented_at,omitempty"`
}

func parseADRStatusFilter(raw string) (cartv1.ADRStatus, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED, nil
	}
	st, err := adr.ParseStatus(trimmed)
	if err != nil {
		return cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED, err
	}
	switch st {
	case adr.StatusProposed:
		return cartv1.ADRStatus_ADR_STATUS_PROPOSED, nil
	case adr.StatusApproved:
		return cartv1.ADRStatus_ADR_STATUS_APPROVED, nil
	case adr.StatusImplemented:
		return cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, nil
	default:
		return cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED, fmt.Errorf("unknown ADR status %q", raw)
	}
}

func formatADRStatus(st cartv1.ADRStatus) string {
	switch st {
	case cartv1.ADRStatus_ADR_STATUS_PROPOSED:
		return string(adr.StatusProposed)
	case cartv1.ADRStatus_ADR_STATUS_APPROVED:
		return string(adr.StatusApproved)
	case cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED:
		return string(adr.StatusImplemented)
	default:
		return "unknown"
	}
}

func formatADRValidationError(ve *cartv1.ADRValidationError) string {
	if ve == nil {
		return ""
	}
	if ve.GetPath() == "" {
		return ve.GetMessage()
	}
	return fmt.Sprintf("%s: %s", ve.GetPath(), ve.GetMessage())
}

func runCmdADRList(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("adr list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	statusFlag := fs.String("status", "", "filter ADRs by status (proposed, approved, or implemented)")
	asJSON := fs.Bool("json", false, "output ADRs as JSON")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "error: usage: cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]")
		return 2
	}

	statusFilter, err := parseADRStatusFilter(*statusFlag)
	if err != nil {
		fmt.Fprintf(stderr, "error: invalid --status: %v\n", err)
		return 2
	}

	resp, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{
		RepoDir:      resolveRepoDir(*repoDir),
		StatusFilter: statusFilter,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: list ADRs: %v\n", err)
		return 1
	}

	if *asJSON {
		records := make([]adrJSONRecord, 0, len(resp.GetAdrs()))
		for _, a := range resp.GetAdrs() {
			records = append(records, adrJSONRecord{
				ID:            a.GetId(),
				Path:          a.GetPath(),
				Title:         a.GetTitle(),
				Status:        formatADRStatus(a.GetStatus()),
				Date:          a.GetDate(),
				ApprovedAt:    a.GetApprovedAt(),
				ImplementedAt: a.GetImplementedAt(),
			})
		}
		raw, err := json.MarshalIndent(records, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "error: encode ADR JSON: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(raw))
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tSTATUS\tDATE\tTITLE\tPATH")
		for _, a := range resp.GetAdrs() {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				a.GetId(), formatADRStatus(a.GetStatus()), a.GetDate(), a.GetTitle(), a.GetPath())
		}
		_ = tw.Flush()
	}

	if valErrs := resp.GetValidationErrors(); len(valErrs) > 0 {
		for _, ve := range valErrs {
			fmt.Fprintln(stderr, formatADRValidationError(ve))
		}
		return 1
	}
	return 0
}

func runCmdADRShow(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("adr show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart adr show [--repo <dir>] <id>\n\nFlags:\n")
		fs.PrintDefaults()
	}
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "error: usage: cart adr show [--repo <dir>] <id>")
		return 2
	}

	resp, err := client.GetADR(ctx, &cartv1.GetADRRequest{
		RepoDir: resolveRepoDir(*repoDir),
		Id:      fs.Arg(0),
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: get ADR: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, resp.GetContent())
	return 0
}

func runCmdADRTransition(ctx context.Context, client cartv1.CartServiceClient, verb string, targetStatus cartv1.ADRStatus, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("adr "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart adr %s [--commit] [--repo <dir>] <id>\n\nFlags:\n", verb)
		fs.PrintDefaults()
	}
	commit := fs.Bool("commit", false, "commit only the updated ADR file to Git")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "error: usage: cart adr %s [--commit] [--repo <dir>] <id>\n", verb)
		return 2
	}

	resp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      resolveRepoDir(*repoDir),
		Id:           fs.Arg(0),
		TargetStatus: targetStatus,
		Commit:       *commit,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %s ADR: %v\n", verb, err)
		return 1
	}

	if detail := strings.TrimSpace(resp.GetDetail()); detail != "" {
		fmt.Fprintln(stdout, detail)
	} else {
		info := resp.GetInfo()
		adrID := fs.Arg(0)
		statusStr := formatADRStatus(targetStatus)
		if info != nil {
			if info.GetId() != "" {
				adrID = info.GetId()
			}
			if info.GetStatus() != cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED {
				statusStr = formatADRStatus(info.GetStatus())
			}
		}
		if resp.GetCommitted() && resp.GetCommitSha() != "" {
			fmt.Fprintf(stdout, "%s: %s (committed %s)\n", adrID, statusStr, resp.GetCommitSha())
		} else {
			fmt.Fprintf(stdout, "%s: %s\n", adrID, statusStr)
		}
	}
	if !*commit {
		fmt.Fprintln(stdout, adrWorkingTreeReminder)
	}
	return 0
}

func runCmdADRValidate(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("adr validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart adr validate [--repo <dir>]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "error: usage: cart adr validate [--repo <dir>]")
		return 2
	}

	resp, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{
		RepoDir: resolveRepoDir(*repoDir),
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: validate ADRs: %v\n", err)
		return 1
	}

	if resp.GetValid() && len(resp.GetErrors()) == 0 {
		fmt.Fprintf(stdout, "OK: %d ADRs validated\n", len(resp.GetAdrs()))
		return 0
	}
	if len(resp.GetErrors()) == 0 {
		fmt.Fprintln(stderr, "error: ADR validation failed")
		return 1
	}
	for _, ve := range resp.GetErrors() {
		fmt.Fprintln(stderr, formatADRValidationError(ve))
	}
	return 1
}

func cmdEval(ctx context.Context, client cartv1.CartServiceClient, args []string) {
	if code := runCmdEval(ctx, client, args, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func runCmdEval(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "error: usage: cart eval <plan.star>")
		return 1
	}
	src, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "error: read plan: %v\n", err)
		return 1
	}
	resp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: filepath.Base(args[0]),
		Source:   src,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: eval failed: %s\n", unwrapRPCError(err))
		return 1
	}
	if err := rpc.ValidateGraphExecutionModes(resp.GetGraph()); err != nil {
		fmt.Fprintf(stderr, "error: eval failed: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, resp.GetPreview())
	return 0
}

const runRPCTimeout = 5 * time.Minute

var singleTaskRunFlags = map[string]bool{
	"goal":           true,
	"input":          true,
	"allow-write":    true,
	"executor":       true,
	"oracle":         true,
	"oracle-network": true,
	"adr":            true,
	"retries":        true,
	"mode":           true,
	"image":          true,
}

func writeRunUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>
  cart run --goal <text> --executor <harness> --oracle <cmd>... [--oracle-network]
           [--input <glob>...] [--allow-write <glob>...] [--adr <id>...]
           [--retries <n>] [--mode <isolated|unisolated>] [--image <ref>]
           [--approve] [--revalidate] [--include-dirty] [--repo <dir>]`)
}

func parseRunExecutionMode(raw string) (cartv1.ExecutionMode, error) {
	switch strings.TrimSpace(raw) {
	case "", "isolated":
		return cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED, nil
	case "unisolated":
		return cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED, nil
	default:
		return cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED, fmt.Errorf("invalid --mode %q (expected \"isolated\" or \"unisolated\")", raw)
	}
}

func cmdRun(client cartv1.CartServiceClient, args []string) {
	ctx, cancel := context.WithTimeout(context.Background(), runRPCTimeout)
	defer cancel()
	if code := runCmdRun(ctx, client, args, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func runCmdRun(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		writeRunUsage(fs.Output())
		fmt.Fprintln(fs.Output(), "\nFlags:")
		fs.PrintDefaults()
	}

	// Shared flags.
	approve := fs.Bool("approve", false, "approve and freeze the evaluated plan immediately")
	revalidate := fs.Bool("revalidate", false, "bypass prefix replay and hermetic cache")
	includeDirty := fs.Bool("include-dirty", false, "include uncommitted working tree edits in root snapshot")
	repoDir := fs.String("repo", "", "target repository directory (default: current directory)")

	// Single-task flags.
	goal := fs.String("goal", "", "single-task objective (mutually exclusive with <plan.star>)")
	executor := fs.String("executor", "", "single-task executor harness name (mutually exclusive with <plan.star>)")
	var oracles stringSliceFlag
	fs.Var(&oracles, "oracle", "single-task verification command (repeatable; mutually exclusive with <plan.star>)")
	oracleNetwork := fs.Bool("oracle-network", false, "enable network access for isolated single-task oracles")
	var inputs stringSliceFlag
	fs.Var(&inputs, "input", "single-task focus input file/glob pattern (repeatable)")
	var allowWrite stringSliceFlag
	fs.Var(&allowWrite, "allow-write", "single-task repository-relative write boundary glob (repeatable)")
	var adrIDs stringSliceFlag
	fs.Var(&adrIDs, "adr", "single-task approved ADR ID or path (repeatable)")
	retries := fs.Int("retries", 0, "single-task bounded retry budget (>= 0)")
	modeFlag := fs.String("mode", "", "single-task execution mode: isolated (default) or unisolated")
	imageFlag := fs.String("image", "", "single-task OCI image reference override (valid only with --mode=isolated)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	hasSingleTaskFlag := false
	fs.Visit(func(f *flag.Flag) {
		if singleTaskRunFlags[f.Name] {
			hasSingleTaskFlag = true
		}
	})

	if fs.NArg() > 0 && hasSingleTaskFlag {
		fmt.Fprintln(stderr, "error: <plan.star> cannot be combined with single-task flags (--goal, --input, --allow-write, --executor, --oracle, --oracle-network, --adr, --retries, --mode, --image); edit plan.star to change node modes or images")
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintf(stderr, "error: expected at most one <plan.star> positional argument (got %d)\n", fs.NArg())
		return 2
	}
	if fs.NArg() == 0 && !hasSingleTaskFlag {
		writeRunUsage(stderr)
		return 2
	}

	var (
		filename string
		src      []byte
		digest   string
		preview  string
	)

	if hasSingleTaskFlag {
		var missing []string
		if strings.TrimSpace(*goal) == "" {
			missing = append(missing, "--goal")
		}
		if strings.TrimSpace(*executor) == "" {
			missing = append(missing, "--executor")
		}
		if len(oracles) == 0 {
			missing = append(missing, "--oracle")
		}
		if len(missing) > 0 {
			fmt.Fprintf(stderr, "error: single-task mode requires %s\n", strings.Join(missing, ", "))
			return 2
		}
		if *retries < 0 {
			fmt.Fprintf(stderr, "error: --retries must be >= 0 (got %d)\n", *retries)
			return 2
		}
		modeProto, err := parseRunExecutionMode(*modeFlag)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 2
		}
		if modeProto == cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
			if *imageFlag != "" {
				fmt.Fprintln(stderr, "error: --image cannot be combined with --mode unisolated")
				return 2
			}
			if *oracleNetwork {
				fmt.Fprintln(stderr, "error: --oracle-network cannot be combined with --mode unisolated")
				return 2
			}
		}

		synthResp, err := client.SynthesizePlan(ctx, &cartv1.SynthesizePlanRequest{
			Task: &cartv1.SingleTaskSpec{
				Goal:          strings.TrimSpace(*goal),
				Inputs:        []string(inputs),
				AllowWrite:    []string(allowWrite),
				Executor:      strings.TrimSpace(*executor),
				Oracles:       []string(oracles),
				Adrs:          []string(adrIDs),
				Retries:       int32(*retries),
				Mode:          modeProto,
				Image:         *imageFlag,
				OracleNetwork: *oracleNetwork,
			},
		})
		if err != nil {
			fmt.Fprintf(stderr, "error: synthesize plan: %s\n", unwrapRPCError(err))
			return 1
		}
		if err := rpc.ValidateGraphExecutionModes(synthResp.GetGraph()); err != nil {
			fmt.Fprintf(stderr, "error: synthesize plan: %v\n", err)
			return 1
		}
		filename = synthResp.GetFilename()
		src = synthResp.GetSource()
		digest = synthResp.GetGraph().GetDigest()
		preview = synthResp.GetPreview()
	} else {
		planPath := fs.Arg(0)
		var err error
		src, err = os.ReadFile(planPath)
		if err != nil {
			fmt.Fprintf(stderr, "error: read plan: %v\n", err)
			return 1
		}
		filename = filepath.Base(planPath)
		evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
			Filename: filename,
			Source:   src,
		})
		if err != nil {
			fmt.Fprintf(stderr, "error: eval failed: %s\n", unwrapRPCError(err))
			return 1
		}
		if err := rpc.ValidateGraphExecutionModes(evalResp.GetGraph()); err != nil {
			fmt.Fprintf(stderr, "error: eval failed: %v\n", err)
			return 1
		}
		digest = evalResp.GetGraph().GetDigest()
		preview = evalResp.GetPreview()
	}

	fmt.Fprint(stdout, preview)

	targetRepo := resolveRepoDir(*repoDir)
	preflightCtx, preflightCancel := context.WithTimeout(ctx, runRPCTimeout)
	defer preflightCancel()
	preflightResp, err := client.PreflightPlan(preflightCtx, &cartv1.PreflightPlanRequest{
		RepoDir:      targetRepo,
		Filename:     filename,
		Source:       src,
		IncludeDirty: *includeDirty,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: pre-flight failed: %s\n", unwrapRPCError(err))
		return 1
	}

	printPreflightWarnings(stderr, preflightResp.GetDirtyInputs())
	printPreflightSandboxWarnings(stderr, preflightResp.GetSandboxWarnings())

	missing := preflightResp.GetMissingInputs()
	sandboxErrs := preflightResp.GetSandboxErrors()
	if len(missing) > 0 {
		printPreflightMissing(stderr, missing)
	}
	if len(sandboxErrs) > 0 {
		printPreflightSandboxErrors(stderr, sandboxErrs)
	}
	if len(missing) > 0 || len(sandboxErrs) > 0 {
		return 1
	}

	if !*approve {
		fmt.Fprintln(stdout, "Plan evaluated. Re-run with --approve to freeze and execute.")
		return 0
	}

	startCtx, startCancel := context.WithTimeout(ctx, runRPCTimeout)
	defer startCancel()
	resp, err := client.ApproveAndStartRun(startCtx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        targetRepo,
		Filename:       filename,
		Source:         src,
		ExpectedDigest: digest,
		IncludeDirty:   *includeDirty,
		Revalidate:     *revalidate,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: start run: %s\n", unwrapRPCError(err))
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

func formatSandboxIssueKind(k cartv1.SandboxIssueKind) string {
	switch k {
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE:
		return "runtime_unavailable"
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_MISSING:
		return "image_missing"
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_INVALID:
		return "image_invalid"
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_HARNESS_MISSING_IN_IMAGE:
		return "harness_missing_in_image"
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_HARNESS_UNACKED:
		return "harness_unacked"
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_PROFILE_UNINITIALIZED:
		return "profile_uninitialized"
	case cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING:
		return "rootless_docker_uid_warning"
	default:
		return "sandbox_issue"
	}
}

func printSandboxIssues(w io.Writer, bullet string, issues []*cartv1.SandboxIssue) {
	for _, iss := range issues {
		scope := strings.TrimSpace(iss.GetNodeId())
		if scope == "" {
			scope = "sandbox"
		}
		kind := formatSandboxIssueKind(iss.GetKind())
		if detail := strings.TrimSpace(iss.GetDetail()); detail != "" {
			fmt.Fprintf(w, "  %s [%s] %s: %s\n", bullet, scope, kind, detail)
		} else {
			fmt.Fprintf(w, "  %s [%s] %s\n", bullet, scope, kind)
		}
	}
}

func printPreflightSandboxWarnings(w io.Writer, warnings []*cartv1.SandboxIssue) {
	if len(warnings) == 0 {
		return
	}
	fmt.Fprintf(w, "warning: sandbox pre-flight reported %d warning(s):\n", len(warnings))
	printSandboxIssues(w, "!", warnings)
}

func printPreflightSandboxErrors(w io.Writer, errs []*cartv1.SandboxIssue) {
	if len(errs) == 0 {
		return
	}
	fmt.Fprintf(w, "error: sandbox pre-flight validation failed (%d error(s)):\n", len(errs))
	printSandboxIssues(w, "-", errs)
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
	if code := runCmdStatus(ctx, client, args, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func formatNodeExecutionMode(n *cartv1.NodeState) string {
	switch n.GetMode() {
	case cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED:
		return "isolated"
	case cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED:
		return "unisolated[HOST]"
	default:
		if n.GetKind() == cartv1.NodeKind_NODE_KIND_NODE || n.GetKind() == cartv1.NodeKind_NODE_KIND_MERGE {
			return "unspecified"
		}
		return "-"
	}
}

func runCmdStatus(ctx context.Context, client cartv1.CartServiceClient, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		resp, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
		if err != nil {
			fmt.Fprintf(stderr, "error: list runs: %s\n", unwrapRPCError(err))
			return 1
		}
		for _, r := range resp.GetRuns() {
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", r.GetRunId(), r.GetStatus().String(), r.GetFinalBranch(), r.GetRepoDir())
		}
		return 0
	}
	resp, err := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: args[0]})
	if err != nil {
		fmt.Fprintf(stderr, "error: get run: %s\n", unwrapRPCError(err))
		return 1
	}
	s := resp.GetSummary()
	fmt.Fprintf(stdout, "Run: %s  Status: %s  Digest: %s  FinalBranch: %s\n",
		s.GetRunId(), s.GetStatus().String(), s.GetGraphDigest(), s.GetFinalBranch())
	for _, n := range resp.GetNodes() {
		fmt.Fprintf(stdout, "  %-20s %-15s %-26s mode=%-16s attempt=%d retries_left=%d branch=%s\n",
			n.GetId(), n.GetKind().String(), n.GetStatus().String(), formatNodeExecutionMode(n), n.GetAttempt(), n.GetRetriesLeft(), n.GetExportedBranch())
		if n.GetLastError() != "" {
			fmt.Fprintf(stdout, "    last_error: %s\n", strings.ReplaceAll(n.GetLastError(), "\n", " | "))
		}
		if n.GetStatus() == cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN {
			fmt.Fprintf(stdout, "    next: cart approve %s %s\n", s.GetRunId(), n.GetId())
		}
	}
	if s.GetStatus() == cartv1.RunStatus_RUN_STATUS_COMPLETED && s.GetFinalBranch() != "" {
		fmt.Fprintf(stdout, "Apply result with: cart apply %s <new-branch>  (or: cart apply --ff-only %s <existing-branch>)\n", s.GetRunId(), s.GetRunId())
	}
	return 0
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

func shortDigest(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return ""
	}
	if strings.HasPrefix(d, "sha256:") && len(d) > len("sha256:")+12 {
		return d[:len("sha256:")+12]
	}
	if len(d) > 19 {
		return d[:19]
	}
	return d
}

func formatHarnessReadiness(installed, ready, backendAvailable bool) string {
	switch {
	case ready:
		return "ready"
	case installed:
		return "installed"
	case !backendAvailable:
		return "unavailable"
	default:
		return "missing"
	}
}

func formatDoctorHarnessDetail(hostDetail, isoDetail string) string {
	hd := strings.TrimSpace(hostDetail)
	id := strings.TrimSpace(isoDetail)
	switch {
	case hd != "" && id != "":
		return fmt.Sprintf("host: %s; isolated: %s", hd, id)
	case hd != "":
		return fmt.Sprintf("host: %s", hd)
	case id != "":
		return fmt.Sprintf("isolated: %s", id)
	default:
		return "-"
	}
}

func cmdDoctor(ctx context.Context, client cartv1.CartServiceClient) {
	if code := runCmdDoctor(ctx, client, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func runCmdDoctor(ctx context.Context, client cartv1.CartServiceClient, stdout, stderr io.Writer) int {
	resp, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
	if err != nil {
		fmt.Fprintf(stderr, "error: doctor: %s\n", unwrapRPCError(err))
		return 1
	}

	sb := resp.GetSandbox()
	rtName := strings.TrimSpace(sb.GetRuntime())
	if rtName == "" {
		rtName = "none"
	}
	rtParts := []string{
		fmt.Sprintf("available=%v", sb.GetAvailable()),
		fmt.Sprintf("rootless=%v", sb.GetRootless()),
	}
	if v := strings.TrimSpace(sb.GetVersion()); v != "" {
		rtParts = append(rtParts, fmt.Sprintf("version=%s", v))
	}
	if b := strings.TrimSpace(sb.GetBinary()); b != "" {
		rtParts = append(rtParts, fmt.Sprintf("binary=%s", b))
	}

	defaultImg := strings.TrimSpace(sb.GetDefaultImage())
	if defaultImg == "" {
		defaultImg = "-"
	}
	imgParts := []string{
		fmt.Sprintf("ready=%v", sb.GetDefaultImageReady()),
	}
	if d := shortDigest(sb.GetDefaultImageDigest()); d != "" {
		imgParts = append(imgParts, fmt.Sprintf("digest=%s", d))
	}
	if p := strings.TrimSpace(sb.GetPlatform()); p != "" {
		imgParts = append(imgParts, fmt.Sprintf("platform=%s", p))
	}

	fmt.Fprintln(stdout, "Sandbox:")
	fmt.Fprintf(stdout, "  runtime:       %s (%s)\n", rtName, strings.Join(rtParts, ", "))
	fmt.Fprintf(stdout, "  default_image: %s (%s)\n", defaultImg, strings.Join(imgParts, ", "))
	if detail := strings.TrimSpace(sb.GetDetail()); detail != "" {
		fmt.Fprintf(stdout, "  detail:        %s\n", detail)
	}
	fmt.Fprintln(stdout)

	sandboxReady := sb != nil && sb.GetAvailable() && sb.GetDefaultImageReady()
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HARNESS\tHOST\tISOLATED\tPROFILE\tRISK_ACKED\tMAX_CONC\tDETAIL")
	for _, h := range resp.GetHarnesses() {
		hostState := formatHarnessReadiness(h.GetInstalled(), h.GetReady(), true)
		isoState := formatHarnessReadiness(h.GetIsolatedInstalled(), h.GetIsolatedReady(), sandboxReady)
		profileState := "empty"
		if h.GetProfileInitialized() {
			profileState = "initialized"
		}
		detail := formatDoctorHarnessDetail(h.GetDetail(), h.GetIsolatedDetail())
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%d\t%s\n",
			h.GetName(), hostState, isoState, profileState, h.GetRiskAcked(), h.GetMaxConcurrency(), detail)
	}
	_ = tw.Flush()
	return 0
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

type loginOptions struct {
	harness string
	mode    cartv1.ExecutionMode
	image   string
	ports   []uint32
}

func parseLoginArgs(args []string, stderr io.Writer) (loginOptions, int, bool) {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: cart login [--isolated|--unisolated] [--image <ref>] [--port <port>...] <harness>\n\nFlags:\n")
		fs.PrintDefaults()
	}
	isolated := fs.Bool("isolated", false, "run vendor login inside isolated sandbox container (default)")
	unisolated := fs.Bool("unisolated", false, "run vendor login directly on the host")
	imageFlag := fs.String("image", "", "OCI image reference override for isolated login")
	var ports portSliceFlag
	fs.Var(&ports, "port", "localhost callback port to forward into isolated login container (1024..65535, repeatable)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return loginOptions{}, 0, false
		}
		return loginOptions{}, 2, false
	}

	var sawIsolated, sawUnisolated, sawImage, sawPort bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "isolated":
			sawIsolated = true
		case "unisolated":
			sawUnisolated = true
		case "image":
			sawImage = true
		case "port":
			sawPort = true
		}
	})

	if sawIsolated && sawUnisolated {
		fmt.Fprintln(stderr, "error: --isolated and --unisolated are mutually exclusive")
		return loginOptions{}, 2, false
	}

	mode := cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED
	if *unisolated || (sawIsolated && !*isolated) {
		mode = cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED
	}

	if mode == cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
		if sawImage || *imageFlag != "" {
			fmt.Fprintln(stderr, "error: --image cannot be combined with --unisolated")
			return loginOptions{}, 2, false
		}
		if sawPort || len(ports) > 0 {
			fmt.Fprintln(stderr, "error: --port cannot be combined with --unisolated")
			return loginOptions{}, 2, false
		}
	}

	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		fmt.Fprintln(stderr, "error: usage: cart login [--isolated|--unisolated] [--image <ref>] [--port <port>...] <harness>")
		return loginOptions{}, 2, false
	}

	return loginOptions{
		harness: strings.TrimSpace(fs.Arg(0)),
		mode:    mode,
		image:   *imageFlag,
		ports:   []uint32(ports),
	}, 0, true
}

func startLoginPTY(ctx context.Context, client cartv1.CartServiceClient, opts loginOptions, repoDir string, rows, cols uint32, goos string, stderr io.Writer) (string, error) {
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:         cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN,
		Harness:      opts.harness,
		RepoDir:      repoDir,
		Rows:         rows,
		Cols:         cols,
		Mode:         opts.mode,
		Image:        opts.image,
		ForwardPorts: opts.ports,
	})
	if err != nil {
		return "", fmt.Errorf("start login PTY: %s", unwrapRPCError(err))
	}
	if opts.mode == cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED && len(opts.ports) == 0 && (goos == "darwin" || goos == "windows") && stderr != nil {
		fmt.Fprintf(stderr, "note: running isolated login inside a container VM on %s without --port; if the vendor CLI uses a random localhost callback port, choose its device-code / copy-paste auth flow or re-run with --port <port>.\n", goos)
	}
	return startResp.GetSessionId(), nil
}

func cmdLogin(client cartv1.CartServiceClient, args []string) {
	opts, code, ok := parseLoginArgs(args, os.Stderr)
	if !ok {
		if code != 0 {
			os.Exit(code)
		}
		return
	}
	rows, cols := rpc.TerminalSize(os.Stdin)
	wd, _ := os.Getwd()
	startCtx, cancel := context.WithTimeout(context.Background(), runRPCTimeout)
	defer cancel()
	sessionID, err := startLoginPTY(startCtx, client, opts, wd, rows, cols, runtime.GOOS, os.Stderr)
	if err != nil {
		fatalf("%v", err)
	}
	attachSession(context.Background(), client, sessionID)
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

func unwrapRPCError(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.OK && strings.TrimSpace(st.Message()) != "" {
		return st.Message()
	}
	return err.Error()
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
