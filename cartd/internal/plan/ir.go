package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// NodeKind classifies nodes in the frozen Execution Graph.
type NodeKind string

const (
	KindNode  NodeKind = "node"
	KindJoin  NodeKind = "join"
	KindMerge NodeKind = "merge"
	KindGate  NodeKind = "gate"
)

// ExecutionMode classifies where a node/merge Executor and its Oracle run.
type ExecutionMode string

const (
	ModeIsolated   ExecutionMode = "isolated"
	ModeUnisolated ExecutionMode = "unisolated"
)

// IsValid reports whether m is an explicit, supported execution mode ("isolated" or "unisolated").
func (m ExecutionMode) IsValid() bool {
	return m == ModeIsolated || m == ModeUnisolated
}

// OracleKind classifies declarative Oracle checks.
type OracleKind string

const (
	OracleCmd   OracleKind = "cmd"
	OracleAllOf OracleKind = "all_of"
)

// OracleSpec describes an external verification check attached to a Node or Merge.
type OracleSpec struct {
	Kind      OracleKind   `json:"kind"`
	Command   string       `json:"command,omitempty"`
	Hermetic  bool         `json:"hermetic,omitempty"`
	Network   bool         `json:"network,omitempty"`
	EnvVars   []string     `json:"env_vars,omitempty"`
	Toolchain []string     `json:"toolchain,omitempty"`
	Children  []OracleSpec `json:"children,omitempty"`
}

// NodeIR is the canonical, immutable representation of one Execution Graph step.
type NodeIR struct {
	ID           string        `json:"id"`
	Kind         NodeKind      `json:"kind"`
	BaseID       string        `json:"base_id,omitempty"`
	ParentIDs    []string      `json:"parent_ids,omitempty"`
	CandidateIDs []string      `json:"candidate_ids,omitempty"`
	LCAID        string        `json:"lca_id,omitempty"`
	Goal         string        `json:"goal,omitempty"`
	Prompt       string        `json:"prompt,omitempty"`
	Inputs       []string      `json:"inputs,omitempty"`
	Inspect      []string      `json:"inspect,omitempty"`
	AllowWrite   []string      `json:"allow_write,omitempty"`
	ADRs         []string      `json:"adrs,omitempty"`
	Executor     string        `json:"executor,omitempty"`
	Oracle       *OracleSpec   `json:"oracle,omitempty"`
	Retries      int           `json:"retries,omitempty"`
	Mode         ExecutionMode `json:"mode,omitempty"`
	Image        string        `json:"image,omitempty"`
}

// GraphIR is the frozen, topologically ordered Execution Graph produced by evaluating a Plan.
type GraphIR struct {
	Digest   string            `json:"digest"`
	RootID   string            `json:"root_id"`
	TargetID string            `json:"target_id"`
	Order    []string          `json:"order"`
	Nodes    map[string]NodeIR `json:"nodes"`
}

type canonicalGraph struct {
	RootID   string   `json:"root_id"`
	TargetID string   `json:"target_id"`
	Order    []string `json:"order"`
	Nodes    []NodeIR `json:"nodes"`
}

// ComputeDigest hashes the canonical ordered GraphIR deterministically.
func (g *GraphIR) ComputeDigest() (string, error) {
	ordered := make([]NodeIR, 0, len(g.Order))
	for _, id := range g.Order {
		ordered = append(ordered, g.Nodes[id])
	}
	cg := canonicalGraph{
		RootID:   g.RootID,
		TargetID: g.TargetID,
		Order:    g.Order,
		Nodes:    ordered,
	}
	raw, err := json.Marshal(cg)
	if err != nil {
		return "", fmt.Errorf("marshal canonical graph: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ValidateExecutionModes verifies that every executable node and merge in the
// graph specifies an explicit, supported execution mode ("isolated" or "unisolated").
// Join and gate nodes are unaffected.
func (g *GraphIR) ValidateExecutionModes() error {
	if g == nil {
		return fmt.Errorf("execution mode validation failed: graph is nil")
	}
	var bad []string
	for _, id := range g.Order {
		n := g.Nodes[id]
		if n.Kind != KindNode && n.Kind != KindMerge {
			continue
		}
		if !n.Mode.IsValid() {
			nodeID := n.ID
			if nodeID == "" {
				nodeID = id
			}
			bad = append(bad, fmt.Sprintf("%s (mode=%q)", nodeID, n.Mode))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf(
			"execution mode validation failed: node(s) [%s] have unspecified or invalid execution mode (expected %q or %q)",
			strings.Join(bad, ", "),
			ModeIsolated,
			ModeUnisolated,
		)
	}
	return nil
}

// Preview renders a human-readable summary of the Execution Graph for review before freezing.
func (g *GraphIR) Preview() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Graph Digest: %s\n", g.Digest)
	fmt.Fprintf(&b, "Target: %s (%d nodes)\n", g.TargetID, len(g.Order))
	for _, id := range g.Order {
		n := g.Nodes[id]
		deps := n.AllDependencies()
		switch n.Kind {
		case KindNode:
			modeMeta := formatNodeModePreview(n)
			if len(n.ADRs) > 0 {
				fmt.Fprintf(&b, "  [node]  %s (after: %s) %s executor=%s retries=%d allow_write=%v adrs=%v\n",
					n.ID, strings.Join(deps, ","), modeMeta, n.Executor, n.Retries, n.AllowWrite, n.ADRs)
			} else {
				fmt.Fprintf(&b, "  [node]  %s (after: %s) %s executor=%s retries=%d allow_write=%v\n",
					n.ID, strings.Join(deps, ","), modeMeta, n.Executor, n.Retries, n.AllowWrite)
			}
		case KindJoin:
			fmt.Fprintf(&b, "  [join]  %s (parents: %s, lca: %s)\n",
				n.ID, strings.Join(n.ParentIDs, ","), n.LCAID)
		case KindMerge:
			modeMeta := formatNodeModePreview(n)
			if len(n.ADRs) > 0 {
				fmt.Fprintf(&b, "  [merge] %s (base: %s, candidates: %s) %s executor=%s retries=%d allow_write=%v adrs=%v\n",
					n.ID, n.BaseID, strings.Join(n.CandidateIDs, ","), modeMeta, n.Executor, n.Retries, n.AllowWrite, n.ADRs)
			} else {
				fmt.Fprintf(&b, "  [merge] %s (base: %s, candidates: %s) %s executor=%s retries=%d allow_write=%v\n",
					n.ID, n.BaseID, strings.Join(n.CandidateIDs, ","), modeMeta, n.Executor, n.Retries, n.AllowWrite)
			}
		case KindGate:
			fmt.Fprintf(&b, "  [gate]  %s (base: %s) prompt=%q\n",
				n.ID, n.BaseID, n.Prompt)
		}
	}
	return b.String()
}

func formatNodeModePreview(n NodeIR) string {
	var b strings.Builder
	switch n.Mode {
	case ModeIsolated:
		b.WriteString("mode=isolated")
	case ModeUnisolated:
		b.WriteString("mode=unisolated [HOST]")
		return b.String()
	case "":
		b.WriteString("mode=unspecified")
	default:
		b.WriteString("mode=")
		b.WriteString(string(n.Mode))
	}
	if n.Image != "" {
		b.WriteString(" image=")
		b.WriteString(n.Image)
	}
	return b.String()
}

// AllDependencies returns the deduplicated list of upstream Snapshot IDs (including RootID).
func (n NodeIR) AllDependencies() []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(n.BaseID)
	for _, p := range n.ParentIDs {
		add(p)
	}
	for _, c := range n.CandidateIDs {
		add(c)
	}
	return out
}
