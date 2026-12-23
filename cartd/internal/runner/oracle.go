package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/store"
)

// OracleExecContext binds execution mode and resolved OCI image metadata for Oracle evaluation.
type OracleExecContext struct {
	Mode        plan.ExecutionMode // ModeIsolated or ModeUnisolated
	Runner      Runner             // ContainerRunner (isolated) or LocalSubprocessRunner (unisolated)
	ImageDigest string             // Pinned immutable sha256:... digest when ModeIsolated
	Platform    string             // Container image os/arch (e.g. "linux/amd64") when ModeIsolated; runtime.GOOS/GOARCH when ModeUnisolated
	SandboxCfg  config.SandboxConfig
	RunID       string
	NodeID      string
}

// OracleOutcome records the verification result of an external Oracle check.
type OracleOutcome struct {
	Passed      bool   `json:"passed"`
	ExitCode    int    `json:"exit_code"`
	EffectKey   string `json:"effect_key,omitempty"`
	CacheHit    bool   `json:"cache_hit"`
	OutputBlob  string `json:"output_blob,omitempty"`
	Summary     string `json:"summary,omitempty"`
	Command     string `json:"command,omitempty"`
	Hermetic    bool   `json:"hermetic"`
}

// OracleExecutor runs Plan-declared external Oracle checks against clean candidate worktrees.
type OracleExecutor struct {
	runner         Runner
	store          *store.Store
	timeout        time.Duration
	summaryMaxByte int
}

// NewOracleExecutor creates an OracleExecutor backed by r and s.
func NewOracleExecutor(r Runner, s *store.Store) *OracleExecutor {
	return &OracleExecutor{
		runner:         r,
		store:          s,
		timeout:        5 * time.Minute,
		summaryMaxByte: DefaultSummaryMaxBytes,
	}
}

// Evaluate executes spec in workDir using unisolated host execution. Bare cmd() specs are
// non-hermetic by default and NEVER read from or write to CART_EFFECT_CACHE; hermetic() specs
// memoize using sha256(mode + image_digest + cmd + snapshotTreeSHA + platform + declared env_vars + toolchain probes).
func (o *OracleExecutor) Evaluate(
	ctx context.Context,
	workDir string,
	snapshotTreeSHA string,
	spec plan.OracleSpec,
	revalidate bool,
) (*OracleOutcome, error) {
	return o.EvaluateWithContext(ctx, OracleExecContext{
		Mode:     plan.ModeUnisolated,
		Runner:   o.runner,
		Platform: runtime.GOOS + "/" + runtime.GOARCH,
	}, workDir, snapshotTreeSHA, spec, revalidate)
}

// EvaluateWithContext executes spec in workDir according to execCtx (either inside fresh OCI
// containers in ModeIsolated or directly on the host in ModeUnisolated).
func (o *OracleExecutor) EvaluateWithContext(
	ctx context.Context,
	execCtx OracleExecContext,
	workDir string,
	snapshotTreeSHA string,
	spec plan.OracleSpec,
	revalidate bool,
) (*OracleOutcome, error) {
	switch spec.Kind {
	case plan.OracleAllOf:
		normCtx, err := o.normalizeExecContext(execCtx)
		if err != nil {
			return nil, err
		}
		var combinedOut strings.Builder
		allCacheHit := len(spec.Children) > 0
		for _, child := range spec.Children {
			res, err := o.EvaluateWithContext(ctx, normCtx, workDir, snapshotTreeSHA, child, revalidate)
			if err != nil {
				return nil, err
			}
			if !res.CacheHit {
				allCacheHit = false
			}
			if !res.Passed {
				return res, nil
			}
			if res.Command != "" {
				fmt.Fprintf(&combinedOut, "PASS: %s\n", res.Command)
			}
		}
		blobSHA := ""
		if o.store != nil {
			if sha, err := o.store.Blobs().Put([]byte(combinedOut.String())); err == nil {
				blobSHA = sha
			}
		}
		return &OracleOutcome{
			Passed:     true,
			ExitCode:   0,
			CacheHit:   allCacheHit,
			OutputBlob: blobSHA,
			Hermetic:   spec.Hermetic,
		}, nil

	case plan.OracleCmd:
		return o.evalCmd(ctx, execCtx, workDir, snapshotTreeSHA, spec, revalidate)

	default:
		return nil, fmt.Errorf("unsupported oracle kind %q", spec.Kind)
	}
}

func (o *OracleExecutor) normalizeExecContext(execCtx OracleExecContext) (OracleExecContext, error) {
	mode := execCtx.Mode
	norm := execCtx
	norm.Mode = mode

	switch mode {
	case plan.ModeIsolated:
		if norm.Runner == nil {
			return OracleExecContext{}, errors.New("isolated oracle requires non-nil Runner")
		}
		norm.ImageDigest = strings.TrimSpace(norm.ImageDigest)
		if norm.ImageDigest == "" {
			return OracleExecContext{}, errors.New("isolated oracle requires non-empty ImageDigest")
		}
		norm.Platform = strings.TrimSpace(norm.Platform)
		return norm, nil

	case plan.ModeUnisolated:
		if norm.Runner == nil {
			norm.Runner = o.runner
		}
		if norm.Runner == nil {
			return OracleExecContext{}, errors.New("unisolated oracle requires non-nil Runner")
		}
		norm.ImageDigest = ""
		norm.Platform = strings.TrimSpace(norm.Platform)
		if norm.Platform == "" {
			norm.Platform = runtime.GOOS + "/" + runtime.GOARCH
		}
		return norm, nil

	default:
		return OracleExecContext{}, fmt.Errorf("unsupported oracle execution mode %q (expected %q or %q)", mode, plan.ModeIsolated, plan.ModeUnisolated)
	}
}

func buildOracleSandboxSpec(execCtx OracleExecContext, workDir string, readOnlyWorkDir bool, networkMode string, role string) *SandboxSpec {
	def := config.DefaultSandboxConfig()
	memLimit := strings.TrimSpace(execCtx.SandboxCfg.MemoryLimit)
	if memLimit == "" {
		memLimit = def.MemoryLimit
	}
	cpuLimit := strings.TrimSpace(execCtx.SandboxCfg.CPULimit)
	if cpuLimit == "" {
		cpuLimit = def.CPULimit
	}
	pidsLimit := execCtx.SandboxCfg.PIDsLimit
	if pidsLimit <= 0 {
		pidsLimit = def.PIDsLimit
	}
	tmpfsSize := strings.TrimSpace(execCtx.SandboxCfg.TmpfsSize)
	if tmpfsSize == "" {
		tmpfsSize = def.TmpfsSize
	}
	selinuxRelabel := strings.TrimSpace(execCtx.SandboxCfg.SELinuxRelabel)
	if selinuxRelabel == "" {
		selinuxRelabel = def.SELinuxRelabel
	}

	var mounts []SandboxMount
	if strings.TrimSpace(workDir) != "" {
		mounts = []SandboxMount{
			{
				HostPath:      workDir,
				ContainerPath: defaultSandboxWorkDir,
				ReadOnly:      readOnlyWorkDir,
			},
		}
	}

	labels := map[string]string{
		"cart.managed": "true",
		"cart.role":    role,
	}
	if strings.TrimSpace(execCtx.RunID) != "" {
		labels["cart.run_id"] = execCtx.RunID
	}
	if strings.TrimSpace(execCtx.NodeID) != "" {
		labels["cart.node_id"] = execCtx.NodeID
	}

	return &SandboxSpec{
		Image:          execCtx.ImageDigest,
		WorkDir:        defaultSandboxWorkDir,
		Mounts:         mounts,
		EphemeralHome:  true,
		NetworkMode:    networkMode,
		MemoryLimit:    memLimit,
		CPULimit:       cpuLimit,
		PIDsLimit:      pidsLimit,
		TmpfsSize:      tmpfsSize,
		SELinuxRelabel: selinuxRelabel,
		ContainerName:  GenerateContainerName(role, execCtx.RunID, execCtx.NodeID, 0),
		Labels:         labels,
	}
}

func (o *OracleExecutor) evalCmd(
	ctx context.Context,
	execCtx OracleExecContext,
	workDir string,
	snapshotTreeSHA string,
	spec plan.OracleSpec,
	revalidate bool,
) (*OracleOutcome, error) {
	if spec.Hermetic && spec.Network {
		return nil, fmt.Errorf("hermetic oracle %q cannot enable network access", spec.Command)
	}

	normCtx, err := o.normalizeExecContext(execCtx)
	if err != nil {
		return nil, err
	}

	var effectKey string
	if spec.Hermetic {
		key, err := o.computeEffectKey(ctx, normCtx, workDir, snapshotTreeSHA, spec)
		if err != nil {
			return nil, fmt.Errorf("compute hermetic effect key: %w", err)
		}
		effectKey = key
		if !revalidate && o.store != nil {
			if cachedBytes, ok, err := o.store.GetEffectCache(ctx, effectKey); err == nil && ok {
				var cached OracleOutcome
				if err := json.Unmarshal(cachedBytes, &cached); err == nil {
					cached.CacheHit = true
					return &cached, nil
				}
			}
		}
	}

	var req ProcessRequest
	if normCtx.Mode == plan.ModeIsolated {
		networkMode := "none"
		if spec.Network {
			networkMode = "default"
		}
		timeout := o.timeout
		if normCtx.SandboxCfg.OracleTimeoutSec > 0 {
			timeout = time.Duration(normCtx.SandboxCfg.OracleTimeoutSec) * time.Second
		}
		req = ProcessRequest{
			Command: []string{"sh", "-c", spec.Command},
			Env:     BuildContainerEnv(spec.EnvVars, true),
			Timeout: timeout,
			Sandbox: buildOracleSandboxSpec(normCtx, workDir, false, networkMode, "oracle"),
		}
	} else {
		req = ProcessRequest{
			Command: []string{"sh", "-c", spec.Command},
			Dir:     workDir,
			Env:     BuildScrubbedEnv(spec.EnvVars),
			Timeout: o.timeout,
		}
	}

	res, err := normCtx.Runner.Run(ctx, req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("run oracle %q: %w", spec.Command, err)
	}
	if res == nil {
		return nil, fmt.Errorf("run oracle %q: empty process result", spec.Command)
	}
	passed := res.ExitCode == 0

	var blobSHA string
	if o.store != nil {
		sha, putErr := o.store.Blobs().Put(res.Output)
		if putErr != nil {
			return nil, fmt.Errorf("store oracle output blob: %w", putErr)
		}
		blobSHA = sha
	}

	outcome := &OracleOutcome{
		Passed:     passed,
		ExitCode:   res.ExitCode,
		EffectKey:  effectKey,
		CacheHit:   false,
		OutputBlob: blobSHA,
		Command:    spec.Command,
		Hermetic:   spec.Hermetic,
	}
	if !passed {
		if normCtx.Mode == plan.ModeIsolated {
			outcome.Summary = FormatContainerFailure(spec.Command, res.ExitCode, false, res.Output, "", o.summaryMaxByte)
		} else {
			outcome.Summary = FormatOracleFailure(spec.Command, res.ExitCode, res.Output, "", o.summaryMaxByte)
		}
	}

	// Only write to CART_EFFECT_CACHE when explicitly opted into hermetic() and not canceled/errored.
	if spec.Hermetic && effectKey != "" && o.store != nil && ctx.Err() == nil {
		if raw, mErr := json.Marshal(outcome); mErr == nil {
			_ = o.store.PutEffectCache(ctx, effectKey, raw)
		}
	}
	return outcome, nil
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			m[entry[:idx]] = entry[idx+1:]
		}
	}
	return m
}

func (o *OracleExecutor) computeEffectKey(
	ctx context.Context,
	execCtx OracleExecContext,
	workDir string,
	snapshotTreeSHA string,
	spec plan.OracleSpec,
) (string, error) {
	type keyInput struct {
		Mode            plan.ExecutionMode `json:"mode"`
		ImageDigest     string             `json:"image_digest,omitempty"`
		Command         string             `json:"command"`
		SnapshotTreeSHA string             `json:"snapshot_tree_sha"`
		Platform        string             `json:"platform"`
		Env             map[string]string  `json:"env,omitempty"`
		Toolchain       map[string]string  `json:"toolchain,omitempty"`
	}
	ki := keyInput{
		Mode:            execCtx.Mode,
		ImageDigest:     execCtx.ImageDigest,
		Command:         spec.Command,
		SnapshotTreeSHA: snapshotTreeSHA,
		Platform:        execCtx.Platform,
	}

	var containerEnv []string
	if execCtx.Mode == plan.ModeIsolated {
		containerEnv = BuildContainerEnv(spec.EnvVars, true)
	}

	if len(spec.EnvVars) > 0 {
		ki.Env = make(map[string]string, len(spec.EnvVars))
		vars := append([]string(nil), spec.EnvVars...)
		sort.Strings(vars)
		if execCtx.Mode == plan.ModeIsolated {
			envMap := envSliceToMap(containerEnv)
			for _, k := range vars {
				ki.Env[k] = envMap[k]
			}
		} else {
			for _, k := range vars {
				ki.Env[k] = os.Getenv(k)
			}
		}
	}
	if len(spec.Toolchain) > 0 {
		ki.Toolchain = make(map[string]string, len(spec.Toolchain))
		probes := append([]string(nil), spec.Toolchain...)
		sort.Strings(probes)
		for _, probe := range probes {
			var probeReq ProcessRequest
			if execCtx.Mode == plan.ModeIsolated {
				probeReq = ProcessRequest{
					Command: []string{"sh", "-c", probe},
					Env:     containerEnv,
					Timeout: 10 * time.Second,
					Sandbox: buildOracleSandboxSpec(execCtx, workDir, true, "none", "oracle-probe"),
				}
			} else {
				probeReq = ProcessRequest{
					Command: []string{"sh", "-c", probe},
					Dir:     workDir,
					Env:     BuildScrubbedEnv(spec.EnvVars),
					Timeout: 10 * time.Second,
				}
			}
			res, err := execCtx.Runner.Run(ctx, probeReq)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if err != nil {
				return "", fmt.Errorf("toolchain probe %q: %w", probe, err)
			}
			if res == nil {
				return "", fmt.Errorf("toolchain probe %q: empty process result", probe)
			}
			ki.Toolchain[probe] = strings.TrimSpace(string(res.Output))
		}
	}
	raw, err := json.Marshal(ki)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
