package engine

import (
	"time"

	"github.com/faultysegment/cart/cartd/internal/plan"
)

type NodeStatus string

const (
	StatusPending       NodeStatus = "pending"
	StatusRunning       NodeStatus = "running"
	StatusVerifying     NodeStatus = "verifying"
	StatusRetrying      NodeStatus = "retrying"
	StatusPassed        NodeStatus = "passed"
	StatusAwaitingHuman NodeStatus = "awaiting_human"
	StatusPausedFailed  NodeStatus = "paused_failed"
	StatusPausedBlocked NodeStatus = "paused_blocked"
	StatusFailed        NodeStatus = "failed"
)

type RunStatus string

const (
	RunRunning   RunStatus = "running"
	RunPaused    RunStatus = "paused"
	RunCompleted RunStatus = "completed"
	RunStopped   RunStatus = "stopped"
	RunFailed    RunStatus = "failed"
)

type EventType string

const (
	EventPlanFrozen        EventType = "PlanFrozen"
	EventAttemptStarted    EventType = "AttemptStarted"
	EventAttemptBlocked    EventType = "AttemptBlocked"
	EventCandidateCaptured EventType = "CandidateCaptured"
	EventBoundaryChecked   EventType = "BoundaryChecked"
	EventOracleChecked     EventType = "OracleChecked"
	EventNodeAccepted      EventType = "NodeAccepted"
	EventHumanActed        EventType = "HumanActed"
	EventRunFinished       EventType = "RunFinished"
)

type HumanActionKind string

const (
	ActionApproveGate             HumanActionKind = "approve_gate"
	ActionRetryWithHint           HumanActionKind = "retry_with_hint"
	ActionStartPTYIntervention    HumanActionKind = "start_pty_intervention"
	ActionCompletePTYIntervention HumanActionKind = "complete_pty_intervention"
	ActionRejectToReplan          HumanActionKind = "reject_to_replan"
)

type HumanAction struct {
	Kind      HumanActionKind `json:"kind"`
	Hint      string          `json:"hint,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
}

// Event is a durable domain event persisted in CART_EVENTS.
type Event struct {
	Type              EventType          `json:"type"`
	RunID             string             `json:"run_id,omitempty"`
	RepoDir           string             `json:"repo_dir,omitempty"`
	Graph             *plan.GraphIR      `json:"graph,omitempty"`
	RootCommitSHA     string             `json:"root_commit_sha,omitempty"`
	RootTreeSHA       string             `json:"root_tree_sha,omitempty"`
	Revalidate        bool               `json:"revalidate,omitempty"`
	SandboxRuntime    string             `json:"sandbox_runtime,omitempty"`
	DefaultImage      string             `json:"default_image,omitempty"`
	ResolvedImages    map[string]string  `json:"resolved_images,omitempty"`
	ResolvedPlatforms map[string]string  `json:"resolved_platforms,omitempty"`
	NodeID            string             `json:"node_id,omitempty"`
	Attempt           int                `json:"attempt,omitempty"`
	Executor          string             `json:"executor,omitempty"`
	Mode              plan.ExecutionMode `json:"mode,omitempty"`
	ImageDigest       string             `json:"image_digest,omitempty"`
	SnapshotSHA       string             `json:"snapshot_sha,omitempty"`
	CommitSHA         string             `json:"commit_sha,omitempty"`
	Branch            string             `json:"branch,omitempty"`
	Author            string             `json:"author,omitempty"`
	Passed            bool               `json:"passed,omitempty"`
	CacheHit          bool               `json:"cache_hit,omitempty"`
	Summary           string             `json:"summary,omitempty"`
	LogBlob           string             `json:"log_blob,omitempty"`
	Action            HumanActionKind    `json:"action,omitempty"`
	Hint              string             `json:"hint,omitempty"`
	FinalStatus       RunStatus          `json:"final_status,omitempty"`
	Timestamp         time.Time          `json:"timestamp,omitempty"`
}

// NodeRuntimeState tracks the live state of one node inside RunState.
type NodeRuntimeState struct {
	ID                  string             `json:"id"`
	Kind                plan.NodeKind      `json:"kind"`
	Status              NodeStatus         `json:"status"`
	Attempt             int                `json:"attempt"`
	RetriesLeft         int                `json:"retries_left"`
	AcceptedSnapshotSHA string             `json:"accepted_snapshot_sha,omitempty"`
	AcceptedCommitSHA   string             `json:"accepted_commit_sha,omitempty"`
	ExportedBranch      string             `json:"exported_branch,omitempty"`
	LastError           string             `json:"last_error,omitempty"`
	LastLogBlob         string             `json:"last_log_blob,omitempty"`
	Executor            string             `json:"executor,omitempty"`
	Mode                plan.ExecutionMode `json:"mode,omitempty"`
	Image               string             `json:"image,omitempty"`
	ResolvedImageDigest string             `json:"resolved_image_digest,omitempty"`
}

// RunState is the pure left-fold projection of a Run's CART_EVENTS stream.
type RunState struct {
	RunID             string                      `json:"run_id"`
	RepoDir           string                      `json:"repo_dir"`
	Graph             *plan.GraphIR               `json:"graph"`
	RootCommitSHA     string                      `json:"root_commit_sha"`
	RootTreeSHA       string                      `json:"root_tree_sha"`
	Revalidate        bool                        `json:"revalidate"`
	SandboxRuntime    string                      `json:"sandbox_runtime,omitempty"`
	DefaultImage      string                      `json:"default_image,omitempty"`
	ResolvedImages    map[string]string           `json:"resolved_images,omitempty"`
	ResolvedPlatforms map[string]string           `json:"resolved_platforms,omitempty"`
	Status            RunStatus                   `json:"status"`
	FinalBranch       string                      `json:"final_branch,omitempty"`
	CreatedAt         string                      `json:"created_at,omitempty"`
	Nodes             map[string]NodeRuntimeState `json:"nodes"`
}

// ResolvedImageFor returns the effective image reference, immutable OCI digest,
// and OCI platform for an isolated node or merge. It returns empty strings for
// non-isolated, join, and gate nodes.
func (rs RunState) ResolvedImageFor(n plan.NodeIR) (effectiveRef, digest, platform string) {
	if n.Kind == plan.KindJoin || n.Kind == plan.KindGate || n.Mode != plan.ModeIsolated {
		return "", "", ""
	}
	effectiveRef = n.Image
	if effectiveRef == "" {
		effectiveRef = rs.DefaultImage
	}
	if effectiveRef == "" {
		return "", "", ""
	}
	digest = rs.ResolvedImages[effectiveRef]
	if digest != "" {
		platform = rs.ResolvedPlatforms[digest]
	}
	return effectiveRef, digest, platform
}

// RunSummary is the compact metadata persisted in CART_RUNS for listing & recovery.
type RunSummary struct {
	RunID       string    `json:"run_id"`
	RepoDir     string    `json:"repo_dir"`
	GraphDigest string    `json:"graph_digest"`
	Status      RunStatus `json:"status"`
	FinalBranch string    `json:"final_branch,omitempty"`
	CreatedAt   string    `json:"created_at"`
}

type CommandKind string

const (
	CmdRunExecutor CommandKind = "run_executor"
	CmdRunJoin     CommandKind = "run_join"
	CmdAcceptGate  CommandKind = "accept_gate"
)

// Command is an impure side-effect emitted by the pure Reduce function.
type Command struct {
	Kind           CommandKind `json:"kind"`
	RunID          string      `json:"run_id"`
	NodeID         string      `json:"node_id"`
	Attempt        int         `json:"attempt,omitempty"`
	Executor       string      `json:"executor,omitempty"`
	FailureSummary string      `json:"failure_summary,omitempty"`
	HumanHint      string      `json:"human_hint,omitempty"`
}

// StartOptions configures how a Run is started.
type StartOptions struct {
	IncludeDirty bool
	Revalidate   bool
}
