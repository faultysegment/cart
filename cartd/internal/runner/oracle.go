package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/store"
)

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

// Evaluate executes spec in workDir. Bare cmd() specs are non-hermetic by default and
// NEVER read from or write to CART_EFFECT_CACHE; hermetic() specs memoize using
// sha256(cmd + snapshotTreeSHA + os/arch + declared env_vars + toolchain probes).
func (o *OracleExecutor) Evaluate(
	ctx context.Context,
	workDir string,
	snapshotTreeSHA string,
	spec plan.OracleSpec,
	revalidate bool,
) (*OracleOutcome, error) {
	switch spec.Kind {
	case plan.OracleAllOf:
		var combinedOut strings.Builder
		allCacheHit := len(spec.Children) > 0
		for _, child := range spec.Children {
			res, err := o.Evaluate(ctx, workDir, snapshotTreeSHA, child, revalidate)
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
		return o.evalCmd(ctx, workDir, snapshotTreeSHA, spec, revalidate)

	default:
		return nil, fmt.Errorf("unsupported oracle kind %q", spec.Kind)
	}
}

func (o *OracleExecutor) evalCmd(
	ctx context.Context,
	workDir string,
	snapshotTreeSHA string,
	spec plan.OracleSpec,
	revalidate bool,
) (*OracleOutcome, error) {
	var effectKey string
	if spec.Hermetic {
		key, err := o.computeEffectKey(ctx, workDir, snapshotTreeSHA, spec)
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

	res, err := o.runner.Run(ctx, ProcessRequest{
		Command: []string{"sh", "-c", spec.Command},
		Dir:     workDir,
		Env:     BuildScrubbedEnv(spec.EnvVars),
		Timeout: o.timeout,
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("run oracle %q: %w", spec.Command, err)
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
		outcome.Summary = FormatOracleFailure(spec.Command, res.ExitCode, res.Output, "", o.summaryMaxByte)
	}

	// Only write to CART_EFFECT_CACHE when explicitly opted into hermetic() and not canceled/errored.
	if spec.Hermetic && effectKey != "" && o.store != nil && ctx.Err() == nil {
		if raw, mErr := json.Marshal(outcome); mErr == nil {
			_ = o.store.PutEffectCache(ctx, effectKey, raw)
		}
	}
	return outcome, nil
}

func (o *OracleExecutor) computeEffectKey(ctx context.Context, workDir, snapshotTreeSHA string, spec plan.OracleSpec) (string, error) {
	type keyInput struct {
		Command         string            `json:"command"`
		SnapshotTreeSHA string            `json:"snapshot_tree_sha"`
		Platform        string            `json:"platform"`
		Env             map[string]string `json:"env,omitempty"`
		Toolchain       map[string]string `json:"toolchain,omitempty"`
	}
	ki := keyInput{
		Command:         spec.Command,
		SnapshotTreeSHA: snapshotTreeSHA,
		Platform:        runtime.GOOS + "/" + runtime.GOARCH,
	}
	if len(spec.EnvVars) > 0 {
		ki.Env = make(map[string]string, len(spec.EnvVars))
		vars := append([]string(nil), spec.EnvVars...)
		sort.Strings(vars)
		for _, k := range vars {
			ki.Env[k] = os.Getenv(k)
		}
	}
	if len(spec.Toolchain) > 0 {
		ki.Toolchain = make(map[string]string, len(spec.Toolchain))
		probes := append([]string(nil), spec.Toolchain...)
		sort.Strings(probes)
		for _, probe := range probes {
			res, err := o.runner.Run(ctx, ProcessRequest{
				Command: []string{"sh", "-c", probe},
				Dir:     workDir,
				Env:     BuildScrubbedEnv(spec.EnvVars),
				Timeout: 10 * time.Second,
			})
			if err != nil {
				return "", fmt.Errorf("toolchain probe %q: %w", probe, err)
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
