package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/engine"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/ptymgr"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/store"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// Deps bundles the core subsystems exposed through the gRPC CartService.
type Deps struct {
	Config       *config.Config
	ConfigPath   string
	Store        *store.Store
	Orchestrator *engine.Orchestrator
	Registry     *runner.Registry
	PTYManager   *ptymgr.Manager
	OCIClient    runner.OCIClient
}

type loginArgsBuilder interface {
	BuildLoginArgs(rt runner.OCIRuntimeInfo, req runner.LoginContainerRequest) ([]string, error)
}

// Server implements cart.v1.CartService over transport-agnostic gRPC listeners.
type Server struct {
	cartv1.UnimplementedCartServiceServer
	deps           Deps
	mu             sync.Mutex
	unixSocketPath string
	executablePath func() (string, error) // optional test seam; defaults to os.Executable
}

// NewServer constructs a CartService gRPC server.
func NewServer(deps Deps) *Server {
	return &Server{deps: deps}
}

// ServeUnix listens on a local Unix domain socket with strict 0600 permissions.
func (s *Server) ServeUnix(ctx context.Context, sockPath string) error {
	if sockPath == "" {
		return fmt.Errorf("socket path is required")
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod unix socket 0600: %w", err)
	}
	s.mu.Lock()
	s.unixSocketPath = sockPath
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.unixSocketPath == sockPath {
			s.unixSocketPath = ""
		}
		s.mu.Unlock()
	}()

	gs := grpc.NewServer()
	cartv1.RegisterCartServiceServer(gs, s)

	go func() {
		<-ctx.Done()
		gs.GracefulStop()
		_ = os.Remove(sockPath)
	}()
	return gs.Serve(ln)
}

func (s *Server) activeUnixSocketPath() string {
	s.mu.Lock()
	sock := s.unixSocketPath
	s.mu.Unlock()
	if sock != "" {
		return sock
	}
	if s.deps.Config != nil {
		return s.deps.Config.SocketPath
	}
	return ""
}

func (s *Server) siblingCartDir() string {
	execFn := os.Executable
	if s.executablePath != nil {
		execFn = s.executablePath
	}
	exe, err := execFn()
	if err != nil {
		return ""
	}
	return siblingCartDirForExecutable(exe)
}

func siblingCartDirForExecutable(exePath string) string {
	if exePath == "" {
		return ""
	}
	dir := filepath.Dir(exePath)
	info, err := os.Stat(filepath.Join(dir, "cart"))
	if err != nil {
		return ""
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return ""
	}
	return dir
}

// augmentPlanningEnv augments a scrubbed PTY_KIND_PLANNING environment with CART_SOCKET
// and an optional sibling cart binary directory prepended to PATH.
func augmentPlanningEnv(baseEnv []string, socketPath string, siblingDir string) []string {
	out := make([]string, 0, len(baseEnv)+2)
	sep := string(os.PathListSeparator)
	hasSocket := false
	hasPath := false

	for _, entry := range baseEnv {
		if socketPath != "" && strings.HasPrefix(entry, "CART_SOCKET=") {
			if !hasSocket {
				out = append(out, "CART_SOCKET="+socketPath)
				hasSocket = true
			}
			continue
		}
		if siblingDir != "" && strings.HasPrefix(entry, "PATH=") {
			if !hasPath {
				val := strings.TrimPrefix(entry, "PATH=")
				switch {
				case val == "":
					out = append(out, "PATH="+siblingDir)
				case val == siblingDir || strings.HasPrefix(val, siblingDir+sep):
					out = append(out, entry)
				default:
					out = append(out, "PATH="+siblingDir+sep+val)
				}
				hasPath = true
			}
			continue
		}
		out = append(out, entry)
	}

	if socketPath != "" && !hasSocket {
		out = append(out, "CART_SOCKET="+socketPath)
	}
	if siblingDir != "" && !hasPath {
		out = append(out, "PATH="+siblingDir)
	}
	return out
}

// ServeTLS listens on an explicitly configured TCP address with mandatory TLS and static bearer token auth.
func (s *Server) ServeTLS(ctx context.Context, addr, certFile, keyFile, bearerToken string) error {
	if addr == "" || certFile == "" || keyFile == "" || bearerToken == "" {
		return fmt.Errorf("ServeTLS requires non-empty addr, certFile, keyFile, and bearerToken")
	}
	creds, err := credentials.NewServerTLSFromFile(certFile, keyFile)
	if err != nil {
		return fmt.Errorf("load server TLS credentials: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen tcp %q: %w", addr, err)
	}
	gs := grpc.NewServer(
		grpc.Creds(creds),
		grpc.UnaryInterceptor(unaryBearerInterceptor(bearerToken)),
		grpc.StreamInterceptor(streamBearerInterceptor(bearerToken)),
	)
	cartv1.RegisterCartServiceServer(gs, s)

	go func() {
		<-ctx.Done()
		gs.GracefulStop()
	}()
	return gs.Serve(ln)
}

func (s *Server) EvalPlan(_ context.Context, req *cartv1.EvalPlanRequest) (*cartv1.EvalPlanResponse, error) {
	filename := req.GetFilename()
	if filename == "" {
		filename = "plan.star"
	}
	g, err := plan.Eval(filename, req.GetSource(), plan.DefaultEvalOptions())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	return &cartv1.EvalPlanResponse{
		Graph:   graphToProto(g),
		Preview: g.Preview(),
	}, nil
}

func (s *Server) SynthesizePlan(_ context.Context, req *cartv1.SynthesizePlanRequest) (*cartv1.SynthesizePlanResponse, error) {
	task := req.GetTask()
	if task == nil {
		return nil, status.Error(codes.InvalidArgument, "task is required")
	}
	mode, err := executionModeFromProto(task.GetMode())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	spec := plan.SingleTaskSpec{
		Goal:          task.GetGoal(),
		Inputs:        task.GetInputs(),
		AllowWrite:    task.GetAllowWrite(),
		Executor:      task.GetExecutor(),
		Oracles:       task.GetOracles(),
		ADRs:          task.GetAdrs(),
		Retries:       int(task.GetRetries()),
		Mode:          mode,
		Image:         task.GetImage(),
		OracleNetwork: task.GetOracleNetwork(),
	}
	filename, source, err := plan.SynthesizeSingleTask(spec)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	g, err := plan.Eval(filename, source, plan.DefaultEvalOptions())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "eval synthesized plan: %v", err)
	}
	return &cartv1.SynthesizePlanResponse{
		Filename: filename,
		Source:   source,
		Graph:    graphToProto(g),
		Preview:  g.Preview(),
	}, nil
}

func (s *Server) PreflightPlan(ctx context.Context, req *cartv1.PreflightPlanRequest) (*cartv1.PreflightPlanResponse, error) {
	if strings.TrimSpace(req.GetRepoDir()) == "" {
		return nil, status.Error(codes.InvalidArgument, "repo_dir is required")
	}
	filename := req.GetFilename()
	if filename == "" {
		filename = "plan.star"
	}
	g, err := plan.Eval(filename, req.GetSource(), plan.DefaultEvalOptions())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "eval plan: %v", err)
	}
	res, err := s.deps.Orchestrator.PreflightPlan(ctx, req.GetRepoDir(), g, req.GetIncludeDirty())
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	return preflightToProto(res), nil
}

func (s *Server) ApproveAndStartRun(ctx context.Context, req *cartv1.ApproveAndStartRunRequest) (*cartv1.ApproveAndStartRunResponse, error) {
	filename := req.GetFilename()
	if filename == "" {
		filename = "plan.star"
	}
	g, err := plan.Eval(filename, req.GetSource(), plan.DefaultEvalOptions())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "eval plan: %v", err)
	}
	if req.GetExpectedDigest() != "" && req.GetExpectedDigest() != g.Digest {
		return nil, status.Errorf(codes.FailedPrecondition, "plan digest mismatch: expected %s, got %s", req.GetExpectedDigest(), g.Digest)
	}
	runID, err := s.deps.Orchestrator.StartRun(ctx, req.GetRepoDir(), g, engine.StartOptions{
		IncludeDirty: req.GetIncludeDirty(),
		Revalidate:   req.GetRevalidate(),
	})
	if err != nil {
		if errors.Is(err, engine.ErrSandboxUnavailable) {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	return &cartv1.ApproveAndStartRunResponse{
		RunId:       runID,
		GraphDigest: g.Digest,
	}, nil
}

func (s *Server) GetRun(ctx context.Context, req *cartv1.GetRunRequest) (*cartv1.GetRunResponse, error) {
	rs, err := s.deps.Orchestrator.GetRunState(ctx, req.GetRunId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "%v", err)
	}
	return runStateToProto(rs), nil
}

func (s *Server) ListRuns(ctx context.Context, _ *cartv1.ListRunsRequest) (*cartv1.ListRunsResponse, error) {
	runs, err := s.deps.Orchestrator.ListRuns(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	out := make([]*cartv1.RunSummary, 0, len(runs))
	for _, r := range runs {
		out = append(out, &cartv1.RunSummary{
			RunId:       r.RunID,
			RepoDir:     r.RepoDir,
			GraphDigest: r.GraphDigest,
			Status:      runStatusToProto(r.Status),
			FinalBranch: r.FinalBranch,
			CreatedAt:   r.CreatedAt,
		})
	}
	return &cartv1.ListRunsResponse{Runs: out}, nil
}

func (s *Server) SubscribeRunEvents(req *cartv1.SubscribeRunEventsRequest, stream grpc.ServerStreamingServer[cartv1.RunEvent]) error {
	ch, unsub, err := s.deps.Store.SubscribeEvents(stream.Context(), req.GetRunId(), req.GetFromSeq())
	if err != nil {
		return status.Errorf(codes.Internal, "%v", err)
	}
	defer unsub()

	for {
		select {
		case <-stream.Context().Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			var decoded engine.Event
			_ = json.Unmarshal(ev.Payload, &decoded)
			if err := stream.Send(&cartv1.RunEvent{
				Seq:         ev.Seq,
				RunId:       ev.RunID,
				Type:        string(decoded.Type),
				Timestamp:   ev.Timestamp.UTC().Format(time.RFC3339Nano),
				PayloadJson: ev.Payload,
			}); err != nil {
				return err
			}
		}
	}
}

func (s *Server) GetBlob(_ context.Context, req *cartv1.GetBlobRequest) (*cartv1.GetBlobResponse, error) {
	data, err := s.deps.Store.Blobs().Get(req.GetSha256())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "%v", err)
	}
	return &cartv1.GetBlobResponse{Data: data}, nil
}

func (s *Server) Doctor(ctx context.Context, _ *cartv1.DoctorRequest) (*cartv1.DoctorResponse, error) {
	harnesses := s.deps.Config.SnapshotHarnesses()
	sandboxCfg := s.deps.Config.SandboxSnapshot()
	defaultImage := sandboxCfg.EffectiveDefaultImage()

	sbStatus := &cartv1.SandboxStatus{
		DefaultImage: defaultImage,
	}

	var (
		rt                runner.OCIRuntimeInfo
		imgInfo           *runner.ImageInfo
		unavailableReason string
	)

	if s.deps.OCIClient == nil {
		unavailableReason = "OCI container backend not configured"
		sbStatus.Detail = unavailableReason
	} else {
		rt = s.deps.OCIClient.DetectRuntime(ctx, sandboxCfg.Runtime)
		sbStatus.Runtime = rt.Kind
		sbStatus.Binary = rt.Binary
		sbStatus.Version = rt.Version
		sbStatus.Available = rt.Available
		sbStatus.Rootless = rt.Rootless
		sbStatus.Detail = strings.TrimSpace(rt.Detail)

		if !rt.Available {
			if sbStatus.Detail == "" {
				sbStatus.Detail = "no OCI runtime (podman or docker) available"
			}
			unavailableReason = sbStatus.Detail
		} else {
			// Doctor is strictly read-only: always inspect with pullPolicy="never".
			inspected, err := s.deps.OCIClient.InspectImage(ctx, rt, defaultImage, "never")
			switch {
			case err != nil:
				unavailableReason = err.Error()
				sbStatus.Detail = joinDetail(sbStatus.Detail, unavailableReason)
			case inspected == nil || strings.TrimSpace(inspected.Digest) == "":
				unavailableReason = fmt.Sprintf("sandbox image %q inspection returned no immutable digest", defaultImage)
				sbStatus.Detail = joinDetail(sbStatus.Detail, unavailableReason)
			case runner.IsRootImageUser(inspected.User):
				sbStatus.DefaultImageDigest = inspected.Digest
				sbStatus.Platform = inspected.Platform
				unavailableReason = fmt.Sprintf("sandbox image %q configures root user %q; isolated images must specify a non-root USER (e.g. USER 1000:1000)", defaultImage, inspected.User)
				sbStatus.Detail = joinDetail(sbStatus.Detail, unavailableReason)
			default:
				imgInfo = inspected
				sbStatus.DefaultImageReady = true
				sbStatus.DefaultImageDigest = inspected.Digest
				sbStatus.Platform = inspected.Platform
				if runner.IsRootlessDockerLinux(rt) {
					sbStatus.Detail = joinDetail(sbStatus.Detail, "warning: Linux rootless Docker maps container UID 1000 to a subordinate host UID; prefer rootless Podman (--userns=keep-id) or Docker Engine")
				}
			}
		}
	}

	var isoStatuses map[string]runner.ReadinessStatus
	if sbStatus.Available && sbStatus.DefaultImageReady && imgInfo != nil && len(harnesses) > 0 {
		probeSpecs := make([]runner.HarnessProbeSpec, 0, len(harnesses))
		for _, hcfg := range harnesses {
			containerBin := strings.TrimSpace(hcfg.ContainerBinary)
			if containerBin == "" {
				containerBin = hcfg.Name
			}
			probeSpecs = append(probeSpecs, runner.HarnessProbeSpec{
				Name:            hcfg.Name,
				ContainerBinary: containerBin,
			})
		}
		isoStatuses = s.deps.OCIClient.ProbeHarnessesInImage(ctx, rt, imgInfo, probeSpecs)
	}

	out := make([]*cartv1.HarnessStatus, 0, len(harnesses))
	for _, hcfg := range harnesses {
		st := runner.ReadinessStatus{Name: hcfg.Name, Binary: hcfg.Binary}
		if adapter, err := s.deps.Registry.Get(hcfg.Name); err == nil {
			st = adapter.CheckReady(ctx, hcfg.Binary)
		} else {
			st.Detail = err.Error()
		}

		profileDir := harnessProfileDir(s.deps.Config.StateDir, hcfg.Name)
		profileInit := isProfileInitialized(profileDir)

		var (
			isoInstalled bool
			isoReady     bool
			isoDetail    string
		)
		if sbStatus.Available && sbStatus.DefaultImageReady {
			if iso, ok := isoStatuses[hcfg.Name]; ok {
				isoInstalled = iso.Installed
				isoReady = iso.Ready
				isoDetail = iso.Detail
			} else {
				isoDetail = "harness probe produced no output"
			}
		} else {
			isoDetail = "sandbox unavailable: " + unavailableReason
		}

		out = append(out, &cartv1.HarnessStatus{
			Name:               hcfg.Name,
			Binary:             st.Binary,
			Installed:          st.Installed,
			Ready:              st.Ready,
			RiskAcked:          hcfg.RiskAcked,
			MaxConcurrency:     int32(hcfg.MaxConcurrency),
			Detail:             st.Detail,
			IsolatedInstalled:  isoInstalled,
			IsolatedReady:      isoReady,
			IsolatedDetail:     isoDetail,
			ProfileDir:         profileDir,
			ProfileInitialized: profileInit,
		})
	}
	return &cartv1.DoctorResponse{
		Harnesses: out,
		Sandbox:   sbStatus,
	}, nil
}

func (s *Server) AckHarnessRisk(_ context.Context, req *cartv1.AckHarnessRiskRequest) (*cartv1.AckHarnessRiskResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if err := s.deps.Config.AckRisk(req.GetHarness(), now); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if s.deps.ConfigPath != "" {
		if err := config.Save(s.deps.ConfigPath, s.deps.Config); err != nil {
			return nil, status.Errorf(codes.Internal, "save config: %v", err)
		}
	}
	return &cartv1.AckHarnessRiskResponse{
		Harness: req.GetHarness(),
		AckedAt: now.Format(time.RFC3339),
	}, nil
}

func (s *Server) HumanAction(ctx context.Context, req *cartv1.HumanActionRequest) (*cartv1.HumanActionResponse, error) {
	switch req.GetAction() {
	case cartv1.HumanActionKind_HUMAN_ACTION_KIND_APPROVE_GATE:
		if err := s.deps.Orchestrator.HandleHumanAction(ctx, req.GetRunId(), req.GetNodeId(), engine.HumanAction{
			Kind: engine.ActionApproveGate,
		}); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		return &cartv1.HumanActionResponse{Accepted: true, Detail: "gate approved"}, nil

	case cartv1.HumanActionKind_HUMAN_ACTION_KIND_RETRY_WITH_HINT:
		if err := s.deps.Orchestrator.HandleHumanAction(ctx, req.GetRunId(), req.GetNodeId(), engine.HumanAction{
			Kind: engine.ActionRetryWithHint,
			Hint: req.GetHint(),
		}); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		return &cartv1.HumanActionResponse{Accepted: true, Detail: "retry scheduled"}, nil

	case cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION:
		var wtDir string
		if prevSess := req.GetSessionId(); prevSess != "" {
			info, err := s.deps.PTYManager.GetInfo(prevSess)
			if err != nil {
				return nil, status.Errorf(codes.NotFound, "%v", err)
			}
			if info.Kind != ptymgr.KindPausedNodeShell {
				return nil, status.Errorf(codes.InvalidArgument, "PTY session %q has kind %q (expected %q)", prevSess, info.Kind, ptymgr.KindPausedNodeShell)
			}
			if info.RunID != req.GetRunId() || info.NodeID != req.GetNodeId() {
				return nil, status.Errorf(codes.InvalidArgument, "PTY session %q belongs to run=%q node=%q, not run=%q node=%q", prevSess, info.RunID, info.NodeID, req.GetRunId(), req.GetNodeId())
			}
			fi, statErr := os.Stat(info.Dir)
			if statErr != nil || !fi.IsDir() {
				return nil, status.Errorf(codes.FailedPrecondition, "preserved worktree %q for session %q is no longer available", info.Dir, prevSess)
			}
			wtDir = info.Dir
		} else {
			var err error
			wtDir, err = s.deps.Orchestrator.PreparePausedNodeWorktree(ctx, req.GetRunId(), req.GetNodeId())
			if err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
			}
		}
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindPausedNodeShell,
			Command: []string{shell},
			Dir:     wtDir,
			Env:     append(runner.BuildScrubbedEnv(nil), "TERM=xterm-256color"),
			RunID:   req.GetRunId(),
			NodeID:  req.GetNodeId(),
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.HumanActionResponse{Accepted: true, SessionId: sessID, Detail: wtDir}, nil

	case cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION:
		info, err := s.deps.PTYManager.GetInfo(req.GetSessionId())
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "%v", err)
		}
		if info.Kind != ptymgr.KindPausedNodeShell {
			return nil, status.Errorf(codes.InvalidArgument, "PTY session %q has kind %q (expected %q)", req.GetSessionId(), info.Kind, ptymgr.KindPausedNodeShell)
		}
		if err := s.deps.Orchestrator.CompletePausedNodeByHand(ctx, info.RunID, info.NodeID, info.Dir); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		return &cartv1.HumanActionResponse{Accepted: true, Detail: "human snapshot verified and accepted"}, nil

	case cartv1.HumanActionKind_HUMAN_ACTION_KIND_REJECT_TO_REPLAN:
		if err := s.deps.Orchestrator.HandleHumanAction(ctx, req.GetRunId(), req.GetNodeId(), engine.HumanAction{
			Kind: engine.ActionRejectToReplan,
		}); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		return &cartv1.HumanActionResponse{Accepted: true, Detail: "run stopped for replan"}, nil

	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported human action %v", req.GetAction())
	}
}

func (s *Server) StartPTY(ctx context.Context, req *cartv1.StartPTYRequest) (*cartv1.StartPTYResponse, error) {
	rows, cols := uint16(req.GetRows()), uint16(req.GetCols())
	switch req.GetKind() {
	case cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN:
		return s.startVendorLoginPTY(ctx, req, rows, cols)

	case cartv1.PTYKind_PTY_KIND_ANALYSIS:
		if err := rejectIsolatedPTYOptions(req); err != nil {
			return nil, err
		}
		adrSection, _, err := resolvePTYADRs(req.GetRepoDir(), req.GetAdrIds())
		if err != nil {
			return nil, err
		}
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		cmd := []string{shell}
		var envAllow []string
		if req.GetHarness() != "" {
			adapter, err := s.deps.Registry.Get(req.GetHarness())
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "%v", err)
			}
			bin := req.GetHarness()
			if hcfg, ok := s.deps.Config.HarnessSnapshot(req.GetHarness()); ok {
				if hcfg.Binary != "" {
					bin = hcfg.Binary
				}
				envAllow = hcfg.EnvAllowlist
			}
			specPath := strings.TrimSpace(req.GetSpecPath())
			if specPath == "" {
				specPath = plan.GenerateSpecPath(req.GetRepoDir(), req.GetPrompt(), time.Now())
			}
			analysisPrompt := plan.BuildAnalysisPromptWithADRs(specPath, req.GetPrompt(), adrSection)
			cmd = adapter.PlanCommand(bin, analysisPrompt)
		}
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindAnalysis,
			Command: cmd,
			Dir:     req.GetRepoDir(),
			Env:     append(runner.BuildScrubbedEnv(envAllow), "TERM=xterm-256color"),
			Rows:    rows,
			Cols:    cols,
			Harness: req.GetHarness(),
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.StartPTYResponse{SessionId: sessID}, nil

	case cartv1.PTYKind_PTY_KIND_PLANNING:
		if err := rejectIsolatedPTYOptions(req); err != nil {
			return nil, err
		}
		adrSection, selectedApprovedIDs, err := resolvePTYADRs(req.GetRepoDir(), req.GetAdrIds())
		if err != nil {
			return nil, err
		}
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		cmd := []string{shell}
		var envAllow []string
		if req.GetHarness() != "" {
			adapter, err := s.deps.Registry.Get(req.GetHarness())
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "%v", err)
			}
			bin := req.GetHarness()
			if hcfg, ok := s.deps.Config.HarnessSnapshot(req.GetHarness()); ok {
				if hcfg.Binary != "" {
					bin = hcfg.Binary
				}
				envAllow = hcfg.EnvAllowlist
			}
			harnesses := s.deps.Config.SnapshotHarnesses()
			names := make([]string, 0, len(harnesses))
			for _, h := range harnesses {
				names = append(names, h.Name)
			}
			plannerPrompt := plan.BuildPlannerPromptWithSpecAndADRs(req.GetPlanPath(), req.GetPrompt(), req.GetSpecPath(), adrSection, selectedApprovedIDs, names)
			cmd = adapter.PlanCommand(bin, plannerPrompt)
		}
		env := append(runner.BuildScrubbedEnv(envAllow), "TERM=xterm-256color")
		env = augmentPlanningEnv(env, s.activeUnixSocketPath(), s.siblingCartDir())
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindPlanning,
			Command: cmd,
			Dir:     req.GetRepoDir(),
			Env:     env,
			Rows:    rows,
			Cols:    cols,
			Harness: req.GetHarness(),
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.StartPTYResponse{SessionId: sessID}, nil

	case cartv1.PTYKind_PTY_KIND_ADR_PROPOSE:
		if err := rejectIsolatedPTYOptions(req); err != nil {
			return nil, err
		}
		adrPath := strings.TrimSpace(req.GetAdrPath())
		if adrPath != "" {
			if _, err := adr.ValidatePath(adrPath); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid adr_path: %v", err)
			}
		}
		adrSection, _, err := resolvePTYADRs(req.GetRepoDir(), req.GetAdrIds())
		if err != nil {
			return nil, err
		}
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		cmd := []string{shell}
		var envAllow []string
		if req.GetHarness() != "" {
			adapter, err := s.deps.Registry.Get(req.GetHarness())
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "%v", err)
			}
			bin := req.GetHarness()
			if hcfg, ok := s.deps.Config.HarnessSnapshot(req.GetHarness()); ok {
				if hcfg.Binary != "" {
					bin = hcfg.Binary
				}
				envAllow = hcfg.EnvAllowlist
			}
			if adrPath == "" {
				adrPath = adr.GeneratePath(req.GetRepoDir(), req.GetPrompt(), time.Now())
			}
			proposePrompt := plan.BuildADRProposePrompt(adrPath, req.GetPrompt(), adrSection)
			cmd = adapter.PlanCommand(bin, proposePrompt)
		}
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindADRPropose,
			Command: cmd,
			Dir:     req.GetRepoDir(),
			Env:     append(runner.BuildScrubbedEnv(envAllow), "TERM=xterm-256color"),
			Rows:    rows,
			Cols:    cols,
			Harness: req.GetHarness(),
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.StartPTYResponse{SessionId: sessID}, nil

	case cartv1.PTYKind_PTY_KIND_PAUSED_NODE_SHELL:
		if err := rejectIsolatedPTYOptions(req); err != nil {
			return nil, err
		}
		wtDir, err := s.deps.Orchestrator.PreparePausedNodeWorktree(ctx, req.GetRunId(), req.GetNodeId())
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindPausedNodeShell,
			Command: []string{shell},
			Dir:     wtDir,
			Env:     append(runner.BuildScrubbedEnv(nil), "TERM=xterm-256color"),
			Rows:    rows,
			Cols:    cols,
			RunID:   req.GetRunId(),
			NodeID:  req.GetNodeId(),
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.StartPTYResponse{SessionId: sessID}, nil

	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported PTY kind %v", req.GetKind())
	}
}

func rejectIsolatedPTYOptions(req *cartv1.StartPTYRequest) error {
	switch req.GetMode() {
	case cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED, cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED:
	case cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED:
		return status.Errorf(codes.InvalidArgument, "PTY kind %v does not support EXECUTION_MODE_ISOLATED", req.GetKind())
	default:
		return status.Errorf(codes.InvalidArgument, "unsupported execution mode %v", req.GetMode())
	}
	if req.GetImage() != "" {
		return status.Errorf(codes.InvalidArgument, "image is not supported for PTY kind %v", req.GetKind())
	}
	if len(req.GetForwardPorts()) > 0 {
		return status.Errorf(codes.InvalidArgument, "forward_ports is not supported for PTY kind %v", req.GetKind())
	}
	return nil
}

func (s *Server) startVendorLoginPTY(ctx context.Context, req *cartv1.StartPTYRequest, rows, cols uint16) (*cartv1.StartPTYResponse, error) {
	switch req.GetMode() {
	case cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED:
		if req.GetImage() != "" {
			return nil, status.Error(codes.InvalidArgument, "image cannot be set when mode is EXECUTION_MODE_UNISOLATED")
		}
		if len(req.GetForwardPorts()) > 0 {
			return nil, status.Error(codes.InvalidArgument, "forward_ports cannot be set when mode is EXECUTION_MODE_UNISOLATED")
		}
		adapter, err := s.deps.Registry.Get(req.GetHarness())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		bin := req.GetHarness()
		var envAllow []string
		if hcfg, ok := s.deps.Config.HarnessSnapshot(req.GetHarness()); ok {
			if hcfg.Binary != "" {
				bin = hcfg.Binary
			}
			envAllow = hcfg.EnvAllowlist
		}
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindVendorLogin,
			Command: adapter.LoginCommand(bin),
			Dir:     req.GetRepoDir(),
			Env:     append(runner.BuildScrubbedEnv(envAllow), "TERM=xterm-256color"),
			Rows:    rows,
			Cols:    cols,
			Harness: req.GetHarness(),
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.StartPTYResponse{SessionId: sessID}, nil

	case cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED, cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED:
		adapter, err := s.deps.Registry.Get(req.GetHarness())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		for _, p := range req.GetForwardPorts() {
			if p < 1024 || p > 65535 {
				return nil, status.Errorf(codes.InvalidArgument, "invalid forward port %d (expected 1024..65535)", p)
			}
		}
		if img := req.GetImage(); img != "" {
			if err := validateLoginImageRef(img); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "%v", err)
			}
		}
		if s.deps.OCIClient == nil {
			return nil, status.Error(codes.FailedPrecondition, "OCI container backend not configured (install podman or docker, or pass --unisolated for host login)")
		}

		sandboxCfg := s.deps.Config.SandboxSnapshot()
		rt := s.deps.OCIClient.DetectRuntime(ctx, sandboxCfg.Runtime)
		if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
			detail := strings.TrimSpace(rt.Detail)
			if detail == "" {
				detail = "no OCI runtime (podman or docker) available"
			}
			return nil, status.Errorf(codes.FailedPrecondition, "OCI runtime unavailable: %s (start podman/docker or pass --unisolated for host login)", detail)
		}

		imageRef := req.GetImage()
		if imageRef == "" {
			imageRef = sandboxCfg.ResolveImageForRepo(req.GetRepoDir())
		}
		imgInfo, err := s.deps.OCIClient.InspectImage(ctx, rt, imageRef, sandboxCfg.PullPolicy)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "sandbox image %q unavailable: %v", imageRef, err)
		}
		if imgInfo == nil || strings.TrimSpace(imgInfo.Digest) == "" {
			return nil, status.Errorf(codes.FailedPrecondition, "sandbox image %q inspection returned no immutable digest", imageRef)
		}
		if runner.IsRootImageUser(imgInfo.User) {
			return nil, status.Errorf(codes.FailedPrecondition, "sandbox image %q configures root user %q; isolated images must specify a non-root USER (e.g. USER 1000:1000)", imageRef, imgInfo.User)
		}

		profileDir := harnessProfileDir(s.deps.Config.StateDir, req.GetHarness())
		if err := os.MkdirAll(filepath.Dir(profileDir), 0o700); err != nil {
			return nil, status.Errorf(codes.Internal, "create profiles dir: %v", err)
		}
		if err := os.MkdirAll(profileDir, 0o700); err != nil {
			return nil, status.Errorf(codes.Internal, "create harness profile dir: %v", err)
		}
		_ = os.Chmod(profileDir, 0o700)

		containerBin := req.GetHarness()
		var envAllow []string
		if hcfg, ok := s.deps.Config.HarnessSnapshot(req.GetHarness()); ok {
			if strings.TrimSpace(hcfg.ContainerBinary) != "" {
				containerBin = strings.TrimSpace(hcfg.ContainerBinary)
			}
			envAllow = hcfg.EnvAllowlist
		}

		containerName := runner.GenerateContainerName("login", "", req.GetHarness(), 0)
		loginReq := runner.LoginContainerRequest{
			Image:          imgInfo.Digest,
			ProfileDir:     profileDir,
			Command:        adapter.LoginCommand(containerBin),
			ContainerName:  containerName,
			ForwardPorts:   req.GetForwardPorts(),
			DefaultPorts:   runner.DefaultLoginPorts(adapter),
			Env:            runner.BuildContainerEnv(envAllow, false),
			SELinuxRelabel: sandboxCfg.SELinuxRelabel,
			Labels: map[string]string{
				"cart.managed": "true",
				"cart.role":    "login",
				"cart.harness": req.GetHarness(),
			},
		}

		var loginArgs []string
		if lb, ok := s.deps.OCIClient.(loginArgsBuilder); ok {
			loginArgs, err = lb.BuildLoginArgs(rt, loginReq)
		} else {
			loginArgs, err = runner.BuildLoginArgs(rt, loginReq)
		}
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "build isolated login container args: %v", err)
		}

		ociClient := s.deps.OCIClient
		onExit := func() {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer rmCancel()
			_ = ociClient.ForceRemove(rmCtx, rt, containerName)
		}

		cmd := append([]string{rt.Binary}, loginArgs...)
		sessID, err := s.deps.PTYManager.StartSession(ctx, ptymgr.StartPTYRequest{
			Kind:    ptymgr.KindVendorLogin,
			Command: cmd,
			Env:     hostOCIEnv(),
			Rows:    rows,
			Cols:    cols,
			Harness: req.GetHarness(),
			OnExit:  onExit,
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &cartv1.StartPTYResponse{SessionId: sessID}, nil

	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported execution mode %v", req.GetMode())
	}
}

func (s *Server) AttachPTY(stream grpc.BidiStreamingServer[cartv1.PTYFrame, cartv1.PTYFrame]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	sessID := first.GetSessionId()
	if sessID == "" {
		return status.Error(codes.InvalidArgument, "first PTYFrame must set session_id")
	}
	if first.GetResize() != nil {
		_ = s.deps.PTYManager.Resize(sessID, uint16(first.GetResize().GetRows()), uint16(first.GetResize().GetCols()))
	}
	if len(first.GetData()) > 0 {
		_ = s.deps.PTYManager.WriteInput(sessID, first.GetData())
	}

	replay, live, detach, err := s.deps.PTYManager.Attach(sessID)
	if err != nil {
		return status.Errorf(codes.NotFound, "%v", err)
	}
	defer detach()

	if len(replay) > 0 {
		if err := stream.Send(&cartv1.PTYFrame{SessionId: sessID, Data: replay}); err != nil {
			return err
		}
	}

	// Read client stdin/resize frames concurrently.
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		for {
			frame, rerr := stream.Recv()
			if rerr == io.EOF || rerr != nil {
				return
			}
			if frame.GetResize() != nil {
				_ = s.deps.PTYManager.Resize(sessID, uint16(frame.GetResize().GetRows()), uint16(frame.GetResize().GetCols()))
			}
			if len(frame.GetData()) > 0 {
				_ = s.deps.PTYManager.WriteInput(sessID, frame.GetData())
			}
		}
	}()

	doneCh, _ := s.deps.PTYManager.Done(sessID)
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case chunk, ok := <-live:
			if !ok {
				code, _ := s.deps.PTYManager.Wait(sessID)
				return stream.Send(&cartv1.PTYFrame{
					SessionId: sessID,
					Exited:    true,
					ExitCode:  int32(code),
				})
			}
			if err := stream.Send(&cartv1.PTYFrame{SessionId: sessID, Data: chunk}); err != nil {
				return err
			}
		case <-doneCh:
			// Drain any remaining buffered chunks then send exit frame.
			for chunk := range live {
				_ = stream.Send(&cartv1.PTYFrame{SessionId: sessID, Data: chunk})
			}
			code, _ := s.deps.PTYManager.Wait(sessID)
			return stream.Send(&cartv1.PTYFrame{
				SessionId: sessID,
				Exited:    true,
				ExitCode:  int32(code),
			})
		}
	}
}

func (s *Server) CleanRun(ctx context.Context, req *cartv1.CleanRunRequest) (*cartv1.CleanRunResponse, error) {
	if err := s.deps.Orchestrator.CleanRun(ctx, req.GetRunId(), req.GetRepoDir()); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &cartv1.CleanRunResponse{Cleaned: true}, nil
}

func (s *Server) ListADRs(_ context.Context, req *cartv1.ListADRsRequest) (*cartv1.ListADRsResponse, error) {
	if strings.TrimSpace(req.GetRepoDir()) == "" {
		return nil, status.Error(codes.InvalidArgument, "repo_dir is required")
	}
	var (
		filterStatus adr.Status
		hasFilter    bool
	)
	if req.GetStatusFilter() != cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED {
		st, ok := adrStatusFromProto(req.GetStatusFilter())
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "unsupported status_filter %v", req.GetStatusFilter())
		}
		filterStatus = st
		hasFilter = true
	}

	idx, valErrs, err := adr.LoadDir(req.GetRepoDir())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	var matched []adr.ADR
	if hasFilter {
		matched = idx.ByStatus(filterStatus)
	} else {
		matched = idx.ADRs
	}
	adrs := make([]*cartv1.ADRInfo, 0, len(matched))
	for _, a := range matched {
		adrs = append(adrs, adrToProto(a))
	}
	return &cartv1.ListADRsResponse{
		Adrs:             adrs,
		ValidationErrors: adrValidationErrorsToProto(valErrs),
	}, nil
}

func (s *Server) GetADR(_ context.Context, req *cartv1.GetADRRequest) (*cartv1.GetADRResponse, error) {
	if strings.TrimSpace(req.GetRepoDir()) == "" {
		return nil, status.Error(codes.InvalidArgument, "repo_dir is required")
	}
	id, err := adr.NormalizeRef(req.GetId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}

	idx, valErrs, err := adr.LoadDir(req.GetRepoDir())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if a, ok := idx.ByID(id); ok {
		return &cartv1.GetADRResponse{
			Info:    adrToProto(a),
			Content: a.RawContent,
		}, nil
	}

	relPath := adr.PathForID(id)
	for _, ve := range valErrs {
		if ve.Path == relPath || ve.Path == adr.DefaultDir {
			return nil, status.Errorf(codes.FailedPrecondition, "%s", ve.Error())
		}
	}
	return nil, status.Errorf(codes.NotFound, "ADR %s not found", id)
}

func (s *Server) TransitionADR(_ context.Context, req *cartv1.TransitionADRRequest) (*cartv1.TransitionADRResponse, error) {
	if strings.TrimSpace(req.GetRepoDir()) == "" {
		return nil, status.Error(codes.InvalidArgument, "repo_dir is required")
	}
	var target adr.Status
	switch req.GetTargetStatus() {
	case cartv1.ADRStatus_ADR_STATUS_APPROVED:
		target = adr.StatusApproved
	case cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED:
		target = adr.StatusImplemented
	default:
		return nil, status.Errorf(codes.InvalidArgument, "target_status must be APPROVED or IMPLEMENTED (got %v)", req.GetTargetStatus())
	}

	res, err := adr.TransitionFile(req.GetRepoDir(), req.GetId(), target, time.Now().UTC(), req.GetCommit())
	if err != nil {
		switch {
		case errors.Is(err, adr.ErrInvalidRef):
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		case errors.Is(err, adr.ErrNotFound):
			return nil, status.Errorf(codes.NotFound, "%v", err)
		case errors.Is(err, adr.ErrInvalidTransition),
			errors.Is(err, adr.ErrInvalidADR),
			errors.Is(err, adr.ErrNotGitRepo),
			errors.Is(err, adr.ErrCommitFailed):
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		default:
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
	}
	return &cartv1.TransitionADRResponse{
		Info:      adrToProto(res.ADR),
		Committed: res.Committed,
		CommitSha: res.CommitSHA,
		Detail:    res.Detail,
	}, nil
}

func (s *Server) ValidateADRs(_ context.Context, req *cartv1.ValidateADRsRequest) (*cartv1.ValidateADRsResponse, error) {
	if strings.TrimSpace(req.GetRepoDir()) == "" {
		return nil, status.Error(codes.InvalidArgument, "repo_dir is required")
	}
	idx, valErrs, err := adr.LoadDir(req.GetRepoDir())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	adrs := make([]*cartv1.ADRInfo, 0, len(idx.ADRs))
	for _, a := range idx.ADRs {
		adrs = append(adrs, adrToProto(a))
	}
	return &cartv1.ValidateADRsResponse{
		Valid:  len(valErrs) == 0,
		Adrs:   adrs,
		Errors: adrValidationErrorsToProto(valErrs),
	}, nil
}

func resolvePTYADRs(repoDir string, adrIDs []string) (adrSection string, selectedApprovedIDs []string, err error) {
	if strings.TrimSpace(repoDir) == "" {
		if len(adrIDs) > 0 {
			return "", nil, status.Error(codes.InvalidArgument, "repo_dir is required when adr_ids are provided")
		}
		return "", nil, nil
	}
	idx, valErrs, loadErr := adr.LoadDir(repoDir)
	if loadErr != nil {
		return "", nil, status.Errorf(codes.Internal, "load ADRs: %v", loadErr)
	}
	if len(valErrs) > 0 {
		msgs := make([]string, 0, len(valErrs))
		for _, ve := range valErrs {
			msgs = append(msgs, ve.Error())
		}
		return "", nil, status.Errorf(codes.FailedPrecondition, "invalid ADRs under %s/: %s", adr.DefaultDir, strings.Join(msgs, "; "))
	}
	implemented, selectedApproved, _, resolveErr := adr.ResolveAccess(idx, adrIDs)
	if resolveErr != nil {
		return "", nil, status.Errorf(codes.FailedPrecondition, "%v", resolveErr)
	}
	if len(selectedApproved) > 0 {
		selectedApprovedIDs = make([]string, 0, len(selectedApproved))
		for _, a := range selectedApproved {
			selectedApprovedIDs = append(selectedApprovedIDs, a.ID)
		}
	}
	return adr.FormatPromptSection(implemented, selectedApproved), selectedApprovedIDs, nil
}

func harnessProfileDir(stateDir, harness string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", "..", "_")
	return filepath.Join(stateDir, "profiles", r.Replace(harness))
}

func isProfileInitialized(profileDir string) bool {
	entries, err := os.ReadDir(profileDir)
	return err == nil && len(entries) > 0
}

func joinDetail(a, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "; " + b
	}
}

func validateLoginImageRef(ref string) error {
	if strings.TrimSpace(ref) != ref || ref == "" {
		return fmt.Errorf("invalid image reference %q: leading/trailing whitespace not allowed", ref)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid image reference %q: must not start with '-'", ref)
	}
	if strings.ContainsAny(ref, " \t\r\n\x00;|&$`'\"\\()<>?*[]{}!~#") {
		return fmt.Errorf("invalid image reference %q: contains forbidden characters", ref)
	}
	return nil
}

func hostOCIEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw)+1)
	hasTerm := false
	for _, kv := range raw {
		if strings.HasPrefix(kv, "CART_BEARER_TOKEN=") {
			continue
		}
		if strings.HasPrefix(kv, "TERM=") {
			if !hasTerm {
				out = append(out, "TERM=xterm-256color")
				hasTerm = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !hasTerm {
		out = append(out, "TERM=xterm-256color")
	}
	return out
}

func runStateToProto(rs *engine.RunState) *cartv1.GetRunResponse {
	if rs == nil {
		return nil
	}
	nodes := make([]*cartv1.NodeState, 0, len(rs.Graph.Order))
	for _, id := range rs.Graph.Order {
		ns := rs.Nodes[id]
		nodes = append(nodes, &cartv1.NodeState{
			Id:                  ns.ID,
			Kind:                nodeKindToProto(ns.Kind),
			Status:              nodeStatusToProto(ns.Status),
			Attempt:             int32(ns.Attempt),
			RetriesLeft:         int32(ns.RetriesLeft),
			AcceptedSnapshotSha: ns.AcceptedSnapshotSHA,
			ExportedBranch:      ns.ExportedBranch,
			LastError:           ns.LastError,
			LastLogBlob:         ns.LastLogBlob,
			Executor:            ns.Executor,
			Mode:                executionModeToProto(ns.Mode),
			Image:               ns.Image,
			ResolvedImageDigest: ns.ResolvedImageDigest,
		})
	}
	return &cartv1.GetRunResponse{
		Summary: &cartv1.RunSummary{
			RunId:       rs.RunID,
			RepoDir:     rs.RepoDir,
			GraphDigest: rs.Graph.Digest,
			Status:      runStatusToProto(rs.Status),
			FinalBranch: rs.FinalBranch,
			CreatedAt:   rs.CreatedAt,
		},
		Graph: graphToProto(rs.Graph),
		Nodes: nodes,
	}
}

func preflightToProto(res *engine.PreflightResult) *cartv1.PreflightPlanResponse {
	if res == nil {
		return &cartv1.PreflightPlanResponse{}
	}
	return &cartv1.PreflightPlanResponse{
		GraphDigest:     res.GraphDigest,
		MissingInputs:   inputIssuesToProto(res.MissingInputs),
		DirtyInputs:     inputIssuesToProto(res.DirtyInputs),
		SandboxErrors:   sandboxIssuesToProto(res.SandboxErrors),
		SandboxWarnings: sandboxIssuesToProto(res.SandboxWarnings),
	}
}

func executionModeToProto(m plan.ExecutionMode) cartv1.ExecutionMode {
	switch m {
	case plan.ModeIsolated:
		return cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED
	case plan.ModeUnisolated:
		return cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED
	default:
		return cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
	}
}

func executionModeFromProto(m cartv1.ExecutionMode) (plan.ExecutionMode, error) {
	switch m {
	case cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED:
		return "", nil
	case cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED:
		return plan.ModeIsolated, nil
	case cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED:
		return plan.ModeUnisolated, nil
	default:
		return "", fmt.Errorf("unsupported execution mode %v", m)
	}
}

func sandboxIssuesToProto(issues []engine.SandboxIssue) []*cartv1.SandboxIssue {
	if len(issues) == 0 {
		return nil
	}
	out := make([]*cartv1.SandboxIssue, 0, len(issues))
	for _, iss := range issues {
		out = append(out, &cartv1.SandboxIssue{
			NodeId:  iss.NodeID,
			Kind:    sandboxIssueKindToProto(iss.Kind),
			Image:   iss.Image,
			Harness: iss.Harness,
			Detail:  iss.Detail,
		})
	}
	return out
}

func sandboxIssueKindToProto(k engine.SandboxIssueKind) cartv1.SandboxIssueKind {
	switch k {
	case engine.SandboxIssueRuntimeUnavailable:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE
	case engine.SandboxIssueImageMissing:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_MISSING
	case engine.SandboxIssueImageInvalid:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_INVALID
	case engine.SandboxIssueHarnessMissingInImage:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_HARNESS_MISSING_IN_IMAGE
	case engine.SandboxIssueHarnessUnacked:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_HARNESS_UNACKED
	case engine.SandboxIssueProfileUninitialized:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_PROFILE_UNINITIALIZED
	case engine.SandboxIssueRootlessDockerUIDWarning:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING
	default:
		return cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_UNSPECIFIED
	}
}

func graphToProto(g *plan.GraphIR) *cartv1.GraphIR {
	if g == nil {
		return nil
	}
	nodes := make([]*cartv1.NodeSpec, 0, len(g.Order))
	for _, id := range g.Order {
		n := g.Nodes[id]
		nodes = append(nodes, &cartv1.NodeSpec{
			Id:           n.ID,
			Kind:         nodeKindToProto(n.Kind),
			BaseId:       n.BaseID,
			ParentIds:    n.ParentIDs,
			CandidateIds: n.CandidateIDs,
			Goal:         n.Goal,
			Prompt:       n.Prompt,
			Inputs:       n.Inputs,
			Inspect:      n.Inspect,
			AllowWrite:   n.AllowWrite,
			Adrs:         n.ADRs,
			Executor:     n.Executor,
			Oracle:       oracleToProto(n.Oracle),
			Retries:      int32(n.Retries),
			Mode:         executionModeToProto(n.Mode),
			Image:        n.Image,
		})
	}
	return &cartv1.GraphIR{
		Digest:   g.Digest,
		RootId:   g.RootID,
		TargetId: g.TargetID,
		Order:    g.Order,
		Nodes:    nodes,
	}
}

func oracleToProto(o *plan.OracleSpec) *cartv1.OracleSpec {
	if o == nil {
		return nil
	}
	children := make([]*cartv1.OracleSpec, 0, len(o.Children))
	for i := range o.Children {
		c := o.Children[i]
		children = append(children, oracleToProto(&c))
	}
	return &cartv1.OracleSpec{
		Kind:      string(o.Kind),
		Command:   o.Command,
		Hermetic:  o.Hermetic,
		Network:   o.Network,
		EnvVars:   o.EnvVars,
		Toolchain: o.Toolchain,
		Children:  children,
	}
}

func nodeKindToProto(k plan.NodeKind) cartv1.NodeKind {
	switch k {
	case plan.KindNode:
		return cartv1.NodeKind_NODE_KIND_NODE
	case plan.KindJoin:
		return cartv1.NodeKind_NODE_KIND_JOIN
	case plan.KindMerge:
		return cartv1.NodeKind_NODE_KIND_MERGE
	case plan.KindGate:
		return cartv1.NodeKind_NODE_KIND_GATE
	default:
		return cartv1.NodeKind_NODE_KIND_UNSPECIFIED
	}
}

func nodeStatusToProto(s engine.NodeStatus) cartv1.NodeStatus {
	switch s {
	case engine.StatusPending:
		return cartv1.NodeStatus_NODE_STATUS_PENDING
	case engine.StatusRunning:
		return cartv1.NodeStatus_NODE_STATUS_RUNNING
	case engine.StatusVerifying:
		return cartv1.NodeStatus_NODE_STATUS_VERIFYING
	case engine.StatusRetrying:
		return cartv1.NodeStatus_NODE_STATUS_RETRYING
	case engine.StatusPassed:
		return cartv1.NodeStatus_NODE_STATUS_PASSED
	case engine.StatusAwaitingHuman:
		return cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN
	case engine.StatusPausedFailed:
		return cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED
	case engine.StatusPausedBlocked:
		return cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED
	case engine.StatusFailed:
		return cartv1.NodeStatus_NODE_STATUS_FAILED
	default:
		return cartv1.NodeStatus_NODE_STATUS_UNSPECIFIED
	}
}

func runStatusToProto(s engine.RunStatus) cartv1.RunStatus {
	switch s {
	case engine.RunRunning:
		return cartv1.RunStatus_RUN_STATUS_RUNNING
	case engine.RunPaused:
		return cartv1.RunStatus_RUN_STATUS_PAUSED
	case engine.RunCompleted:
		return cartv1.RunStatus_RUN_STATUS_COMPLETED
	case engine.RunStopped:
		return cartv1.RunStatus_RUN_STATUS_STOPPED
	case engine.RunFailed:
		return cartv1.RunStatus_RUN_STATUS_FAILED
	default:
		return cartv1.RunStatus_RUN_STATUS_UNSPECIFIED
	}
}

func inputIssuesToProto(issues []engine.InputIssue) []*cartv1.InputIssue {
	if len(issues) == 0 {
		return nil
	}
	out := make([]*cartv1.InputIssue, 0, len(issues))
	for _, iss := range issues {
		var matched []string
		if len(iss.MatchedPaths) > 0 {
			matched = append([]string(nil), iss.MatchedPaths...)
		}
		out = append(out, &cartv1.InputIssue{
			NodeId:       iss.NodeID,
			Pattern:      iss.Pattern,
			Kind:         inputIssueKindToProto(iss.Kind),
			Detail:       iss.Detail,
			MatchedPaths: matched,
		})
	}
	return out
}

func inputIssueKindToProto(k engine.InputIssueKind) cartv1.InputIssueKind {
	switch k {
	case engine.InputIssueAbsent:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_ABSENT
	case engine.InputIssueStaged:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_STAGED
	case engine.InputIssueUntracked:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_UNTRACKED
	case engine.InputIssueIgnored:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_IGNORED
	case engine.InputIssueDirectory:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_DIRECTORY
	case engine.InputIssueModified:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED
	default:
		return cartv1.InputIssueKind_INPUT_ISSUE_KIND_UNSPECIFIED
	}
}

func adrStatusToProto(s adr.Status) cartv1.ADRStatus {
	switch s {
	case adr.StatusProposed:
		return cartv1.ADRStatus_ADR_STATUS_PROPOSED
	case adr.StatusApproved:
		return cartv1.ADRStatus_ADR_STATUS_APPROVED
	case adr.StatusImplemented:
		return cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED
	default:
		return cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED
	}
}

func adrStatusFromProto(s cartv1.ADRStatus) (adr.Status, bool) {
	switch s {
	case cartv1.ADRStatus_ADR_STATUS_PROPOSED:
		return adr.StatusProposed, true
	case cartv1.ADRStatus_ADR_STATUS_APPROVED:
		return adr.StatusApproved, true
	case cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED:
		return adr.StatusImplemented, true
	default:
		return "", false
	}
}

func adrToProto(a adr.ADR) *cartv1.ADRInfo {
	return &cartv1.ADRInfo{
		Id:            a.ID,
		Path:          a.Path,
		Title:         a.Title,
		Status:        adrStatusToProto(a.Status),
		Date:          a.Date,
		ApprovedAt:    a.ApprovedAt,
		ImplementedAt: a.ImplementedAt,
	}
}

func adrValidationErrorsToProto(errs []adr.ValidationError) []*cartv1.ADRValidationError {
	if len(errs) == 0 {
		return nil
	}
	out := make([]*cartv1.ADRValidationError, 0, len(errs))
	for _, e := range errs {
		out = append(out, &cartv1.ADRValidationError{
			Path:    e.Path,
			Message: e.Message,
		})
	}
	return out
}
