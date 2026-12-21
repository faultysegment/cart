package plan

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/faultysegment/cart/cartd/internal/adr"
	"go.starlark.net/syntax"
)

const (
	// SynthesizedTaskFilename is the canonical filename emitted for synthesized single-task plans.
	SynthesizedTaskFilename = "synthesized-task.star"

	// SynthesizedTaskNodeID is the fixed canonical node ID for synthesized single-task plans.
	SynthesizedTaskNodeID = "task"
)

// SingleTaskSpec describes a single-node autonomous run synthesized into plan.star.
type SingleTaskSpec struct {
	Goal          string
	Inputs        []string
	AllowWrite    []string
	Executor      string
	Oracles       []string
	ADRs          []string
	Retries       int
	Mode          ExecutionMode // empty defaults to ModeIsolated
	Image         string
	OracleNetwork bool
}

// SynthesizeSingleTask deterministically renders a canonical single-node Starlark plan
// and verifies that the emitted source round-trips cleanly through Eval.
func SynthesizeSingleTask(spec SingleTaskSpec) (filename string, source []byte, err error) {
	goal := strings.TrimSpace(spec.Goal)
	if goal == "" {
		return "", nil, fmt.Errorf("goal must be non-empty")
	}
	if !utf8.ValidString(goal) {
		return "", nil, fmt.Errorf("goal contains invalid UTF-8")
	}

	executor := strings.TrimSpace(spec.Executor)
	if executor == "" {
		return "", nil, fmt.Errorf("executor must be non-empty")
	}
	if !utf8.ValidString(executor) {
		return "", nil, fmt.Errorf("executor contains invalid UTF-8")
	}

	if len(spec.Oracles) == 0 {
		return "", nil, fmt.Errorf("at least one oracle command is required")
	}
	oracles := make([]string, 0, len(spec.Oracles))
	for i, raw := range spec.Oracles {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return "", nil, fmt.Errorf("oracle %d must be non-empty", i)
		}
		if !utf8.ValidString(trimmed) {
			return "", nil, fmt.Errorf("oracle %d contains invalid UTF-8", i)
		}
		oracles = append(oracles, trimmed)
	}

	if spec.Retries < 0 {
		return "", nil, fmt.Errorf("retries must be >= 0, got %d", spec.Retries)
	}

	mode, err := parseExecutionMode("node", SynthesizedTaskNodeID, string(spec.Mode))
	if err != nil {
		return "", nil, err
	}

	if err := validateNodeImage("node", SynthesizedTaskNodeID, mode, spec.Image); err != nil {
		return "", nil, err
	}

	if spec.OracleNetwork && mode == ModeUnisolated {
		return "", nil, fmt.Errorf("node %q: oracle_network cannot be set when mode=%q", SynthesizedTaskNodeID, ModeUnisolated)
	}

	inputs, err := normalizeCanonicalPatterns("inputs", spec.Inputs)
	if err != nil {
		return "", nil, err
	}

	allowWrite, err := normalizeCanonicalPatterns("allow_write", spec.AllowWrite)
	if err != nil {
		return "", nil, err
	}

	adrs, err := normalizeCanonicalADRs(spec.ADRs)
	if err != nil {
		return "", nil, err
	}

	var b strings.Builder
	b.WriteString("def plan(root):\n")
	b.WriteString("    return node(\n")
	fmt.Fprintf(&b, "        id = %s,\n", quoteStarlarkString(SynthesizedTaskNodeID))
	b.WriteString("        base = root,\n")
	fmt.Fprintf(&b, "        goal = %s,\n", quoteStarlarkString(goal))
	fmt.Fprintf(&b, "        inputs = %s,\n", formatStarlarkStringList(inputs))
	fmt.Fprintf(&b, "        allow_write = %s,\n", formatStarlarkStringList(allowWrite))
	fmt.Fprintf(&b, "        adrs = %s,\n", formatStarlarkStringList(adrs))
	fmt.Fprintf(&b, "        executor = %s,\n", quoteStarlarkString(executor))
	fmt.Fprintf(&b, "        oracle = %s,\n", formatOracleExpr(oracles, spec.OracleNetwork))
	fmt.Fprintf(&b, "        retries = %d,\n", spec.Retries)
	fmt.Fprintf(&b, "        mode = %s,\n", quoteStarlarkString(string(mode)))
	if spec.Image != "" {
		fmt.Fprintf(&b, "        image = %s,\n", quoteStarlarkString(spec.Image))
	}
	b.WriteString("    )\n")

	filename = SynthesizedTaskFilename
	source = []byte(b.String())

	if _, err := Eval(filename, source, DefaultEvalOptions()); err != nil {
		return "", nil, fmt.Errorf("verify synthesized plan: %w", err)
	}

	return filename, source, nil
}

func normalizeCanonicalPatterns(field string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if !utf8.ValidString(p) {
			return nil, fmt.Errorf("%s: pattern contains invalid UTF-8", field)
		}
		norm, err := NormalizePattern(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeCanonicalADRs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		id, err := adr.NormalizeRef(r)
		if err != nil {
			return nil, fmt.Errorf("adrs: %w", err)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func quoteStarlarkString(s string) string {
	return syntax.Quote(s, false)
}

func formatStarlarkStringList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quoteStarlarkString(item))
	}
	b.WriteByte(']')
	return b.String()
}

func formatOracleExpr(oracles []string, network bool) string {
	formatCmd := func(command string) string {
		if network {
			return fmt.Sprintf("cmd(%s, network = True)", quoteStarlarkString(command))
		}
		return fmt.Sprintf("cmd(%s)", quoteStarlarkString(command))
	}
	if len(oracles) == 1 {
		return formatCmd(oracles[0])
	}
	var b strings.Builder
	b.WriteString("all_of(")
	for i, o := range oracles {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(formatCmd(o))
	}
	b.WriteByte(')')
	return b.String()
}
