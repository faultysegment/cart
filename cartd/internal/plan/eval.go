package plan

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/faultysegment/cart/cartd/internal/adr"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

const RootSnapshotID = "root"

// EvalOptions bounds deterministic Starlark plan evaluation.
type EvalOptions struct {
	MaxSteps uint64
	MaxNodes int
}

// DefaultEvalOptions returns conservative resource limits for plan evaluation.
func DefaultEvalOptions() EvalOptions {
	return EvalOptions{
		MaxSteps: 1_000_000,
		MaxNodes: 256,
	}
}

type snapshotVal struct {
	id string
}

func (s *snapshotVal) String() string        { return fmt.Sprintf("snapshot(%q)", s.id) }
func (s *snapshotVal) Type() string          { return "snapshot" }
func (s *snapshotVal) Freeze()               {}
func (s *snapshotVal) Truth() starlark.Bool  { return starlark.True }
func (s *snapshotVal) Hash() (uint32, error) { return starlark.String(s.id).Hash() }

type oracleVal struct {
	spec OracleSpec
}

func (o *oracleVal) String() string        { return fmt.Sprintf("oracle(%s)", o.spec.Kind) }
func (o *oracleVal) Type() string          { return "oracle" }
func (o *oracleVal) Freeze()               {}
func (o *oracleVal) Truth() starlark.Bool  { return starlark.True }
func (o *oracleVal) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable type: oracle") }

type builder struct {
	opts      EvalOptions
	nodes     map[string]NodeIR
	created   []string
	joinCount int
}

func validateNodeID(id string) error {
	if id == "" || id == RootSnapshotID {
		return fmt.Errorf("invalid node id %q", id)
	}
	if strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") || strings.Contains(id, "//") {
		return fmt.Errorf("invalid node id %q: leading, trailing, or consecutive '/' not allowed", id)
	}
	if strings.Contains(id, "..") || strings.Contains(id, "@{") || strings.ContainsRune(id, '\\') {
		return fmt.Errorf("invalid node id %q: contains forbidden path/ref sequence", id)
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[", r) {
			return fmt.Errorf("invalid node id %q: contains forbidden character %q", id, r)
		}
	}
	for _, seg := range strings.Split(id, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("invalid node id %q: invalid ref segment %q", id, seg)
		}
	}
	return nil
}

func (b *builder) register(n NodeIR) (*snapshotVal, error) {
	if err := validateNodeID(n.ID); err != nil {
		return nil, err
	}
	if _, exists := b.nodes[n.ID]; exists {
		return nil, fmt.Errorf("duplicate node id %q", n.ID)
	}
	for existing := range b.nodes {
		if strings.HasPrefix(n.ID, existing+"/") || strings.HasPrefix(existing, n.ID+"/") {
			return nil, fmt.Errorf("node id %q collides with Git ref prefix of %q", n.ID, existing)
		}
	}
	if b.opts.MaxNodes > 0 && len(b.nodes)+1 > b.opts.MaxNodes {
		return nil, fmt.Errorf("plan exceeds maximum allowed node count (%d)", b.opts.MaxNodes)
	}
	b.nodes[n.ID] = n
	b.created = append(b.created, n.ID)
	return &snapshotVal{id: n.ID}, nil
}

type starlarkBacktraceError struct {
	err       error
	backtrace string
}

func (e *starlarkBacktraceError) Error() string {
	return e.backtrace
}

func (e *starlarkBacktraceError) Unwrap() error {
	return e.err
}

func formatStarlarkError(err error) error {
	var evalErr *starlark.EvalError
	if errors.As(err, &evalErr) {
		if bt := strings.TrimSpace(evalErr.Backtrace()); bt != "" {
			return &starlarkBacktraceError{err: err, backtrace: bt}
		}
	}
	return err
}

// Eval evaluates a pure Starlark plan file, runs all static graph checks, and returns a frozen GraphIR.
func Eval(filename string, src []byte, opts EvalOptions) (*GraphIR, error) {
	if opts.MaxSteps == 0 {
		opts.MaxSteps = DefaultEvalOptions().MaxSteps
	}
	if opts.MaxNodes == 0 {
		opts.MaxNodes = DefaultEvalOptions().MaxNodes
	}
	b := &builder{
		opts:  opts,
		nodes: make(map[string]NodeIR),
	}

	predeclared := starlark.StringDict{
		"node":     starlark.NewBuiltin("node", b.builtinNode),
		"join":     starlark.NewBuiltin("join", b.builtinJoin),
		"merge":    starlark.NewBuiltin("merge", b.builtinMerge),
		"gate":     starlark.NewBuiltin("gate", b.builtinGate),
		"cmd":      starlark.NewBuiltin("cmd", builtinCmd),
		"hermetic": starlark.NewBuiltin("hermetic", builtinHermetic),
		"all_of":   starlark.NewBuiltin("all_of", builtinAllOf),
	}

	fileOpts := &syntax.FileOptions{
		While:     false,
		Recursion: false,
	}
	thread := &starlark.Thread{Name: filename}
	thread.SetMaxExecutionSteps(opts.MaxSteps)

	globals, err := starlark.ExecFileOptions(fileOpts, thread, filename, src, predeclared)
	if err != nil {
		return nil, fmt.Errorf("starlark eval %s: %w", filename, formatStarlarkError(err))
	}
	planFn, ok := globals["plan"]
	if !ok {
		return nil, fmt.Errorf("plan file %s must define def plan(root)", filename)
	}
	root := &snapshotVal{id: RootSnapshotID}
	res, err := starlark.Call(thread, planFn, starlark.Tuple{root}, nil)
	if err != nil {
		return nil, fmt.Errorf("plan(root) failed: %w", formatStarlarkError(err))
	}
	target, ok := res.(*snapshotVal)
	if !ok {
		return nil, fmt.Errorf("plan(root) must return a snapshot, got %s", res.Type())
	}

	// Verify reachability and build deterministic topological order.
	reachable := make(map[string]bool)
	var order []string
	var visit func(id string) error
	visiting := make(map[string]bool)
	visit = func(id string) error {
		if id == RootSnapshotID || reachable[id] {
			return nil
		}
		if visiting[id] {
			return fmt.Errorf("cycle detected at node %q", id)
		}
		n, ok := b.nodes[id]
		if !ok {
			return fmt.Errorf("unknown snapshot reference %q", id)
		}
		visiting[id] = true
		for _, dep := range n.AllDependencies() {
			if err := visit(dep); err != nil {
				return err
			}
		}
		visiting[id] = false
		reachable[id] = true
		order = append(order, id)
		return nil
	}
	if err := visit(target.id); err != nil {
		return nil, err
	}

	// Reject any constructed nodes unreachable from target (no silent dead steps).
	for _, id := range b.created {
		if !reachable[id] {
			return nil, fmt.Errorf("unreachable node %q is not connected to returned target %q", id, target.id)
		}
	}

	// Statically validate every join node's LCA and pairwise disjoint allow_write scopes.
	for _, id := range order {
		n := b.nodes[id]
		if n.Kind != KindJoin {
			continue
		}
		lca, err := b.validateJoin(n)
		if err != nil {
			return nil, err
		}
		n.LCAID = lca
		b.nodes[id] = n
	}

	g := &GraphIR{
		RootID:   RootSnapshotID,
		TargetID: target.id,
		Order:    order,
		Nodes:    b.nodes,
	}
	digest, err := g.ComputeDigest()
	if err != nil {
		return nil, err
	}
	g.Digest = digest
	return g, nil
}

func (b *builder) validateJoin(joinNode NodeIR) (string, error) {
	if len(joinNode.ParentIDs) < 2 {
		return "", fmt.Errorf("join %q requires at least 2 parent snapshots", joinNode.ID)
	}
	// Compute ancestor sets for every branch to find the nearest common ancestor.
	ancSets := make([]map[string]int, len(joinNode.ParentIDs))
	for i, pid := range joinNode.ParentIDs {
		ancSets[i] = b.ancestorsWithDepth(pid)
	}
	bestLCA := ""
	bestMaxDepth := int(^uint(0) >> 1)
	for cand, d0 := range ancSets[0] {
		common := true
		maxD := d0
		for i := 1; i < len(ancSets); i++ {
			di, ok := ancSets[i][cand]
			if !ok {
				common = false
				break
			}
			if di > maxD {
				maxD = di
			}
		}
		if common && (maxD < bestMaxDepth || (maxD == bestMaxDepth && cand < bestLCA)) {
			bestMaxDepth = maxD
			bestLCA = cand
		}
	}
	if bestLCA == "" {
		return "", fmt.Errorf("join %q branches do not share a common ancestor", joinNode.ID)
	}

	// Collect cumulative allow_write scopes on each branch strictly after bestLCA.
	branchWrites := make([][]string, len(joinNode.ParentIDs))
	for i, pid := range joinNode.ParentIDs {
		branchWrites[i] = b.collectWritesSince(pid, bestLCA)
	}
	for i := 0; i < len(branchWrites); i++ {
		for j := i + 1; j < len(branchWrites); j++ {
			for _, pa := range branchWrites[i] {
				for _, pb := range branchWrites[j] {
					if PatternsMayOverlap(pa, pb) {
						return "", fmt.Errorf(
							"join %q has overlapping allow_write scopes between branch %q (%q) and branch %q (%q); narrow allow_write, sequence the steps, or use merge()",
							joinNode.ID, joinNode.ParentIDs[i], pa, joinNode.ParentIDs[j], pb,
						)
					}
				}
			}
		}
	}
	return bestLCA, nil
}

func (b *builder) ancestorsWithDepth(start string) map[string]int {
	dist := map[string]int{start: 0}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == RootSnapshotID {
			continue
		}
		n := b.nodes[cur]
		for _, dep := range n.AllDependencies() {
			if d, seen := dist[dep]; !seen || dist[cur]+1 < d {
				dist[dep] = dist[cur] + 1
				queue = append(queue, dep)
			}
		}
	}
	return dist
}

func (b *builder) collectWritesSince(tip, stopAt string) []string {
	visited := make(map[string]bool)
	var writes []string
	var walk func(id string)
	walk = func(id string) {
		if id == stopAt || id == RootSnapshotID || visited[id] {
			return
		}
		visited[id] = true
		n := b.nodes[id]
		writes = append(writes, n.AllowWrite...)
		for _, dep := range n.AllDependencies() {
			walk(dep)
		}
	}
	walk(tip)
	sort.Strings(writes)
	return writes
}

func (b *builder) builtinNode(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		id        string
		base      *snapshotVal
		goal      string
		inputsVal starlark.Value
		writeVal  starlark.Value
		adrsVal   starlark.Value
		executor  string
		oracleV   *oracleVal
		retries   int
		modeStr   string
		image     string
	)
	if err := starlark.UnpackArgs("node", args, kwargs,
		"id", &id,
		"base", &base,
		"goal", &goal,
		"inputs?", &inputsVal,
		"allow_write", &writeVal,
		"executor", &executor,
		"oracle", &oracleV,
		"retries?", &retries,
		"adrs?", &adrsVal,
		"mode?", &modeStr,
		"image?", &image,
	); err != nil {
		return nil, err
	}
	if goal == "" {
		return nil, fmt.Errorf("node %q requires a non-empty goal", id)
	}
	if executor == "" {
		return nil, fmt.Errorf("node %q requires a non-empty executor", id)
	}
	if retries < 0 {
		return nil, fmt.Errorf("node %q retries must be >= 0, got %d", id, retries)
	}
	mode, err := parseExecutionMode("node", id, modeStr)
	if err != nil {
		return nil, err
	}
	if err := validateNodeImage("node", id, mode, image); err != nil {
		return nil, err
	}
	inputs, err := unpackPatterns("inputs", inputsVal)
	if err != nil {
		return nil, fmt.Errorf("node %q: %w", id, err)
	}
	allowWrite, err := unpackPatterns("allow_write", writeVal)
	if err != nil {
		return nil, fmt.Errorf("node %q: %w", id, err)
	}
	adrs, err := unpackADRs(adrsVal)
	if err != nil {
		return nil, fmt.Errorf("node %q: %w", id, err)
	}
	specCopy := oracleV.spec
	return b.register(NodeIR{
		ID:         id,
		Kind:       KindNode,
		BaseID:     base.id,
		Goal:       goal,
		Inputs:     inputs,
		AllowWrite: allowWrite,
		ADRs:       adrs,
		Executor:   executor,
		Oracle:     &specCopy,
		Retries:    retries,
		Mode:       mode,
		Image:      image,
	})
}

func (b *builder) builtinJoin(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var customID string
	for _, kv := range kwargs {
		k, ok := kv[0].(starlark.String)
		if !ok || string(k) != "id" {
			return nil, fmt.Errorf("join only accepts optional keyword argument 'id'")
		}
		v, ok := kv[1].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("join id must be a string")
		}
		customID = string(v)
	}
	var items []starlark.Value
	if len(args) == 1 {
		switch seq := args[0].(type) {
		case *starlark.List:
			items = make([]starlark.Value, seq.Len())
			for i := 0; i < seq.Len(); i++ {
				items[i] = seq.Index(i)
			}
		case starlark.Tuple:
			items = []starlark.Value(seq)
		default:
			items = []starlark.Value(args)
		}
	} else {
		items = []starlark.Value(args)
	}
	if len(items) < 2 {
		return nil, fmt.Errorf("join requires at least 2 snapshot arguments")
	}
	parents := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, a := range items {
		sv, ok := a.(*snapshotVal)
		if !ok {
			return nil, fmt.Errorf("join arguments must be snapshots (or a single list/tuple of snapshots), got %s", a.Type())
		}
		if seen[sv.id] {
			return nil, fmt.Errorf("join received duplicate snapshot %q", sv.id)
		}
		seen[sv.id] = true
		parents = append(parents, sv.id)
	}
	b.joinCount++
	id := customID
	if id == "" {
		id = fmt.Sprintf("join-%d", b.joinCount)
	}
	return b.register(NodeIR{
		ID:        id,
		Kind:      KindJoin,
		ParentIDs: parents,
	})
}

func (b *builder) builtinMerge(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		id            string
		base          *snapshotVal
		candidatesVal starlark.Value
		goal          string
		inputsVal     starlark.Value
		writeVal      starlark.Value
		adrsVal       starlark.Value
		executor      string
		oracleV       *oracleVal
		retries       int
		modeStr       string
		image         string
	)
	if err := starlark.UnpackArgs("merge", args, kwargs,
		"id", &id,
		"base", &base,
		"candidates", &candidatesVal,
		"goal", &goal,
		"inputs?", &inputsVal,
		"allow_write", &writeVal,
		"executor", &executor,
		"oracle", &oracleV,
		"retries?", &retries,
		"adrs?", &adrsVal,
		"mode?", &modeStr,
		"image?", &image,
	); err != nil {
		return nil, err
	}
	if goal == "" {
		return nil, fmt.Errorf("merge %q requires a non-empty goal", id)
	}
	if executor == "" {
		return nil, fmt.Errorf("merge %q requires a non-empty executor", id)
	}
	if retries < 0 {
		return nil, fmt.Errorf("merge %q retries must be >= 0, got %d", id, retries)
	}
	mode, err := parseExecutionMode("merge", id, modeStr)
	if err != nil {
		return nil, err
	}
	if err := validateNodeImage("merge", id, mode, image); err != nil {
		return nil, err
	}
	candIDs, err := unpackSnapshots(candidatesVal)
	if err != nil {
		return nil, fmt.Errorf("merge %q candidates: %w", id, err)
	}
	if len(candIDs) < 2 {
		return nil, fmt.Errorf("merge %q requires at least 2 candidate snapshots", id)
	}
	inputs, err := unpackPatterns("inputs", inputsVal)
	if err != nil {
		return nil, fmt.Errorf("merge %q: %w", id, err)
	}
	allowWrite, err := unpackPatterns("allow_write", writeVal)
	if err != nil {
		return nil, fmt.Errorf("merge %q: %w", id, err)
	}
	adrs, err := unpackADRs(adrsVal)
	if err != nil {
		return nil, fmt.Errorf("merge %q: %w", id, err)
	}
	specCopy := oracleV.spec
	return b.register(NodeIR{
		ID:           id,
		Kind:         KindMerge,
		BaseID:       base.id,
		CandidateIDs: candIDs,
		Goal:         goal,
		Inputs:       inputs,
		AllowWrite:   allowWrite,
		ADRs:         adrs,
		Executor:     executor,
		Oracle:       &specCopy,
		Retries:      retries,
		Mode:         mode,
		Image:        image,
	})
}

func (b *builder) builtinGate(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		id         string
		base       *snapshotVal
		prompt     string
		inspectVal starlark.Value
	)
	if err := starlark.UnpackArgs("gate", args, kwargs,
		"id", &id,
		"base", &base,
		"prompt", &prompt,
		"inspect?", &inspectVal,
	); err != nil {
		return nil, err
	}
	if prompt == "" {
		return nil, fmt.Errorf("gate %q requires a non-empty prompt", id)
	}
	inspect, err := unpackPatterns("inspect", inspectVal)
	if err != nil {
		return nil, fmt.Errorf("gate %q: %w", id, err)
	}
	return b.register(NodeIR{
		ID:      id,
		Kind:    KindGate,
		BaseID:  base.id,
		Prompt:  prompt,
		Inspect: inspect,
	})
}

func builtinCmd(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		command string
		network bool
	)
	if err := starlark.UnpackArgs("cmd", args, kwargs,
		"command", &command,
		"network?", &network,
	); err != nil {
		return nil, err
	}
	if command == "" {
		return nil, fmt.Errorf("cmd() requires a non-empty command string")
	}
	return &oracleVal{
		spec: OracleSpec{
			Kind:     OracleCmd,
			Command:  command,
			Hermetic: false, // safe-by-default: non-hermetic unless wrapped in hermetic()
			Network:  network,
		},
	}, nil
}

func builtinHermetic(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		inner        *oracleVal
		envVarsVal   starlark.Value
		toolchainVal starlark.Value
	)
	if err := starlark.UnpackArgs("hermetic", args, kwargs,
		"oracle", &inner,
		"env_vars?", &envVarsVal,
		"toolchain?", &toolchainVal,
	); err != nil {
		return nil, err
	}
	envVars, err := unpackStringList("env_vars", envVarsVal)
	if err != nil {
		return nil, err
	}
	toolchain, err := unpackStringList("toolchain", toolchainVal)
	if err != nil {
		return nil, err
	}
	spec, err := markHermetic(inner.spec, envVars, toolchain)
	if err != nil {
		return nil, err
	}
	return &oracleVal{spec: spec}, nil
}

func markHermetic(s OracleSpec, envVars, toolchain []string) (OracleSpec, error) {
	if s.Network {
		return OracleSpec{}, fmt.Errorf("hermetic() cannot wrap a network-enabled cmd(..., network=True) oracle")
	}
	s.Hermetic = true
	if len(envVars) > 0 {
		s.EnvVars = append([]string(nil), envVars...)
		sort.Strings(s.EnvVars)
	}
	if len(toolchain) > 0 {
		s.Toolchain = append([]string(nil), toolchain...)
		sort.Strings(s.Toolchain)
	}
	if len(s.Children) > 0 {
		children := make([]OracleSpec, len(s.Children))
		for i, c := range s.Children {
			marked, err := markHermetic(c, envVars, toolchain)
			if err != nil {
				return OracleSpec{}, err
			}
			children[i] = marked
		}
		s.Children = children
	}
	return s, nil
}

func builtinAllOf(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(kwargs) > 0 {
		return nil, fmt.Errorf("all_of does not accept keyword arguments")
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("all_of requires at least one oracle")
	}
	children := make([]OracleSpec, 0, len(args))
	allHermetic := true
	for _, a := range args {
		ov, ok := a.(*oracleVal)
		if !ok {
			return nil, fmt.Errorf("all_of arguments must be oracles, got %s", a.Type())
		}
		if !ov.spec.Hermetic {
			allHermetic = false
		}
		children = append(children, ov.spec)
	}
	return &oracleVal{
		spec: OracleSpec{
			Kind:     OracleAllOf,
			Hermetic: allHermetic,
			Children: children,
		},
	}, nil
}

func unpackPatterns(field string, v starlark.Value) ([]string, error) {
	raw, err := unpackStringList(field, v)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := NormalizePattern(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		out = append(out, norm)
	}
	return out, nil
}

func unpackADRs(v starlark.Value) ([]string, error) {
	raw, err := unpackStringList("adrs", v)
	if err != nil {
		return nil, err
	}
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

func unpackStringList(field string, v starlark.Value) ([]string, error) {
	if v == nil || v == starlark.None {
		return nil, nil
	}
	iter, ok := v.(starlark.Iterable)
	if !ok {
		return nil, fmt.Errorf("%s must be a list of strings, got %s", field, v.Type())
	}
	it := iter.Iterate()
	defer it.Done()
	var item starlark.Value
	var out []string
	for it.Next(&item) {
		s, ok := item.(starlark.String)
		if !ok {
			return nil, fmt.Errorf("%s elements must be strings, got %s", field, item.Type())
		}
		out = append(out, string(s))
	}
	return out, nil
}

func unpackSnapshots(v starlark.Value) ([]string, error) {
	iter, ok := v.(starlark.Iterable)
	if !ok {
		return nil, fmt.Errorf("must be a list of snapshots, got %s", v.Type())
	}
	it := iter.Iterate()
	defer it.Done()
	var item starlark.Value
	var out []string
	for it.Next(&item) {
		sv, ok := item.(*snapshotVal)
		if !ok {
			return nil, fmt.Errorf("elements must be snapshots, got %s", item.Type())
		}
		out = append(out, sv.id)
	}
	return out, nil
}

var (
	ociDomainLabelRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
	ociPathCompRe    = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*$`)
	ociTagRe         = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	ociDigestRe      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func parseExecutionMode(kind, id, raw string) (ExecutionMode, error) {
	switch ExecutionMode(raw) {
	case "", ModeIsolated:
		return ModeIsolated, nil
	case ModeUnisolated:
		return ModeUnisolated, nil
	default:
		return "", fmt.Errorf("%s %q: invalid mode %q (expected %q or %q)", kind, id, raw, ModeIsolated, ModeUnisolated)
	}
}

func validateNodeImage(kind, id string, mode ExecutionMode, image string) error {
	if image == "" {
		return nil
	}
	if mode == ModeUnisolated {
		return fmt.Errorf("%s %q: image %q cannot be set when mode=%q", kind, id, image, ModeUnisolated)
	}
	if err := validateImageRef(image); err != nil {
		return fmt.Errorf("%s %q: %w", kind, id, err)
	}
	return nil
}

// validateImageRef validates an OCI image reference of the form
// [registry/][namespace/]name[:tag][@sha256:<64-hex>], rejecting whitespace,
// control characters, NUL bytes, shell metacharacters, and leading '-'.
func validateImageRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("invalid image reference %q: must be non-empty", ref)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid image reference %q: must not start with '-'", ref)
	}
	for _, r := range ref {
		if r == 0 || r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return fmt.Errorf("invalid image reference %q: contains control character", ref)
		}
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid image reference %q: contains whitespace", ref)
		}
		if strings.ContainsRune(";|&$`'\"\\()<>?*[]{}!~#", r) {
			return fmt.Errorf("invalid image reference %q: contains forbidden shell character %q", ref, r)
		}
	}

	nameAndTag := ref
	if before, digest, hasDigest := strings.Cut(ref, "@"); hasDigest {
		if !ociDigestRe.MatchString(digest) {
			return fmt.Errorf("invalid image reference %q: invalid digest %q (expected sha256:<64-hex>)", ref, digest)
		}
		nameAndTag = before
	}
	if nameAndTag == "" {
		return fmt.Errorf("invalid image reference %q: missing image name", ref)
	}

	namePart := nameAndTag
	lastSlash := strings.LastIndex(nameAndTag, "/")
	lastColon := strings.LastIndex(nameAndTag, ":")
	if lastColon > lastSlash {
		tag := nameAndTag[lastColon+1:]
		if !ociTagRe.MatchString(tag) {
			return fmt.Errorf("invalid image reference %q: invalid tag %q", ref, tag)
		}
		namePart = nameAndTag[:lastColon]
	}
	if namePart == "" || strings.HasPrefix(namePart, "/") || strings.HasSuffix(namePart, "/") || strings.Contains(namePart, "//") {
		return fmt.Errorf("invalid image reference %q: invalid repository name %q", ref, namePart)
	}

	segments := strings.Split(namePart, "/")
	pathSegments := segments
	if len(segments) > 1 && (strings.Contains(segments[0], ".") || strings.Contains(segments[0], ":") || segments[0] == "localhost") {
		if err := validateOCIRegistry(segments[0]); err != nil {
			return fmt.Errorf("invalid image reference %q: %w", ref, err)
		}
		pathSegments = segments[1:]
	}
	if len(pathSegments) == 0 {
		return fmt.Errorf("invalid image reference %q: missing repository path", ref)
	}
	for _, seg := range pathSegments {
		if !ociPathCompRe.MatchString(seg) {
			return fmt.Errorf("invalid image reference %q: invalid repository segment %q", ref, seg)
		}
	}
	return nil
}

func validateOCIRegistry(reg string) error {
	host, port, hasPort := strings.Cut(reg, ":")
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return fmt.Errorf("invalid registry host %q", host)
	}
	for _, label := range strings.Split(host, ".") {
		if !ociDomainLabelRe.MatchString(label) {
			return fmt.Errorf("invalid registry host %q", host)
		}
	}
	if hasPort {
		if port == "" {
			return fmt.Errorf("invalid registry port in %q", reg)
		}
		for _, r := range port {
			if r < '0' || r > '9' {
				return fmt.Errorf("invalid registry port %q", port)
			}
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("invalid registry port %q", port)
		}
	}
	return nil
}
