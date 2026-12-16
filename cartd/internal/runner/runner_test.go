package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/store"
)

func TestOracleNonHermeticDefaultNeverCaches(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	counterFile := filepath.Join(t.TempDir(), "count.txt")
	spec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "echo x >> " + counterFile,
		Hermetic: false,
	}

	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	o1, err := oe.Evaluate(ctx, workDir, "tree-sha-1", spec, false)
	if err != nil || !o1.Passed || o1.CacheHit {
		t.Fatalf("first non-hermetic run unexpected: %+v err=%v", o1, err)
	}
	o2, err := oe.Evaluate(ctx, workDir, "tree-sha-1", spec, false)
	if err != nil || !o2.Passed || o2.CacheHit {
		t.Fatalf("second non-hermetic run must NOT hit cache: %+v err=%v", o2, err)
	}
	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected non-hermetic oracle to run twice, got %d executions", len(lines))
	}
}

func TestOracleHermeticCachesAndInvalidatesOnEnvChange(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	counterFile := filepath.Join(t.TempDir(), "hcount.txt")
	t.Setenv("CART_TEST_VAR", "v1")

	spec := plan.OracleSpec{
		Kind:      plan.OracleCmd,
		Command:   "echo h >> " + counterFile,
		Hermetic:  true,
		EnvVars:   []string{"CART_TEST_VAR"},
		Toolchain: []string{"echo tool-1.0"},
	}

	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	o1, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, false)
	if err != nil || !o1.Passed || o1.CacheHit {
		t.Fatalf("first hermetic run unexpected: %+v err=%v", o1, err)
	}
	o2, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, false)
	if err != nil || !o2.Passed || !o2.CacheHit {
		t.Fatalf("second identical hermetic run must hit cache: %+v err=%v", o2, err)
	}

	// Changing declared env var must miss cache.
	t.Setenv("CART_TEST_VAR", "v2")
	o3, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, false)
	if err != nil || !o3.Passed || o3.CacheHit {
		t.Fatalf("env change must invalidate hermetic cache: %+v err=%v", o3, err)
	}

	// revalidate=true must bypass cache even with same env/tree.
	o4, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, true)
	if err != nil || !o4.Passed || o4.CacheHit {
		t.Fatalf("revalidate=true must bypass cache: %+v err=%v", o4, err)
	}

	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 actual executions (miss, hit, env-miss, revalidate), got %d", len(lines))
	}
}

func TestFailureSummaryRespectsByteBudget(t *testing.T) {
	big := strings.Repeat("FAIL: line of test output\n", 3000)
	summary := FormatOracleFailure("go test ./...", 1, []byte(big), "check nil pointer", 4096)
	if len(summary) > 4096 {
		t.Fatalf("summary exceeded budget: %d > 4096", len(summary))
	}
	if !strings.Contains(summary, "go test ./...") || !strings.Contains(summary, "exit code: 1") || !strings.Contains(summary, "check nil pointer") {
		t.Fatalf("summary missing required metadata: %q", summary)
	}
	bsum := FormatBoundaryFailure([]string{"path \"README.md\" outside allow_write"}, 4096)
	if !strings.Contains(bsum, "README.md") {
		t.Fatalf("boundary summary missing violation: %q", bsum)
	}
}

func TestHarnessAdaptersCommandShapes(t *testing.T) {
	reg := DefaultRegistry()
	agy, err := reg.Get("agy")
	if err != nil {
		t.Fatal(err)
	}
	if cmd := agy.LoginCommand("agy"); len(cmd) != 1 || cmd[0] != "agy" {
		t.Fatalf("unexpected agy login cmd: %v", cmd)
	}
	if cmd := agy.BuildExecCommand("agy", "do x", "/tmp/w"); len(cmd) < 5 || cmd[0] != "agy" || cmd[1] != "-p" || cmd[3] != "--sandbox" || cmd[4] != "--dangerously-skip-permissions" {
		t.Fatalf("unexpected agy exec cmd: %v", cmd)
	}
	if cmd := agy.PlanCommand("agy", "make plan"); len(cmd) != 3 || cmd[0] != "agy" || cmd[1] != "-i" || cmd[2] != "make plan" {
		t.Fatalf("unexpected agy plan cmd: %v", cmd)
	}
	if cmd := agy.PlanCommand("agy", ""); len(cmd) != 1 || cmd[0] != "agy" {
		t.Fatalf("unexpected agy empty plan cmd: %v", cmd)
	}

	claude, err := reg.Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	if cmd := claude.LoginCommand("claude"); len(cmd) != 3 || cmd[0] != "claude" || cmd[1] != "auth" || cmd[2] != "login" {
		t.Fatalf("unexpected claude login cmd: %v", cmd)
	}
	if cmd := claude.BuildExecCommand("claude", "do y", "/tmp/w"); len(cmd) < 5 || cmd[0] != "claude" || cmd[1] != "-p" || cmd[3] != "--permission-mode" || cmd[4] != "acceptEdits" {
		t.Fatalf("unexpected claude exec cmd: %v", cmd)
	}
	if cmd := claude.PlanCommand("claude", "make plan"); len(cmd) != 2 || cmd[0] != "claude" || cmd[1] != "make plan" {
		t.Fatalf("unexpected claude plan cmd: %v", cmd)
	}
	if cmd := claude.PlanCommand("claude", ""); len(cmd) != 1 || cmd[0] != "claude" {
		t.Fatalf("unexpected claude empty plan cmd: %v", cmd)
	}

	// Verify LocalSubprocessRunner streams output and enforces timeout.
	r := NewLocalSubprocessRunner()
	var streamed strings.Builder
	res, err := r.Run(context.Background(), ProcessRequest{
		Command:  []string{"sh", "-c", "printf 'streamed-ok'"},
		Dir:      t.TempDir(),
		Timeout:  5 * time.Second,
		OnOutput: func(b []byte) { streamed.Write(b) },
	})
	if err != nil || res.ExitCode != 0 || streamed.String() != "streamed-ok" {
		t.Fatalf("unexpected LocalSubprocessRunner result: res=%+v streamed=%q err=%v", res, streamed.String(), err)
	}
}

func TestOracleCanceledHermeticDoesNotPoisonCache(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	spec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "sleep 2 && echo ok",
		Hermetic: true,
	}
	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)

	cctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if _, err := oe.Evaluate(cctx, workDir, "tree-cancel", spec, false); err == nil {
		t.Fatal("expected canceled oracle to return context error")
	}

	// Next non-canceled run on same tree must NOT see a cached failure!
	fastSpec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "sleep 2 && echo ok",
		Hermetic: true,
	}
	okCtx, okCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer okCancel()
	out, err := oe.Evaluate(okCtx, workDir, "tree-cancel", fastSpec, false)
	if err != nil || !out.Passed || out.CacheHit {
		t.Fatalf("expected fresh passing run after canceled run, got out=%+v err=%v", out, err)
	}
}

func TestScrubbedEnvStripsDaemonSecretsAndHonorsAllowlist(t *testing.T) {
	t.Setenv("CART_BEARER_TOKEN", "top-secret-daemon-token")
	t.Setenv("CUSTOM_ALLOWED_KEY", "allowed-value")
	t.Setenv("UNRELATED_SECRET_KEY", "do-not-leak")

	env := BuildScrubbedEnv([]string{"CUSTOM_ALLOWED_KEY"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "top-secret-daemon-token") {
		t.Fatal("daemon CART_BEARER_TOKEN leaked into scrubbed env")
	}
	if strings.Contains(joined, "do-not-leak") {
		t.Fatal("unrelated secret env var leaked into scrubbed env")
	}
	if !strings.Contains(joined, "CUSTOM_ALLOWED_KEY=allowed-value") {
		t.Fatal("explicitly allowlisted env var missing from scrubbed env")
	}
}
