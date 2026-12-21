package plan

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestSynthesizeSingleTaskCanonicalFormatAndRoundTrip(t *testing.T) {
	spec := SingleTaskSpec{
		Goal:       "  Fix parser edge case in cartd/internal/plan/glob.go  ",
		Inputs:     []string{"cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"},
		AllowWrite: []string{"cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"},
		Executor:   " claude ",
		Oracles:    []string{"  cd cartd && go test ./internal/plan/...  "},
		Retries:    1,
	}

	filename, src, err := SynthesizeSingleTask(spec)
	if err != nil {
		t.Fatalf("SynthesizeSingleTask failed: %v", err)
	}
	if filename != "synthesized-task.star" {
		t.Fatalf("expected filename %q, got %q", "synthesized-task.star", filename)
	}

	wantSrc := strings.Join([]string{
		`def plan(root):`,
		`    return node(`,
		`        id = "task",`,
		`        base = root,`,
		`        goal = "Fix parser edge case in cartd/internal/plan/glob.go",`,
		`        inputs = ["cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"],`,
		`        allow_write = ["cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"],`,
		`        adrs = [],`,
		`        executor = "claude",`,
		`        oracle = cmd("cd cartd && go test ./internal/plan/..."),`,
		`        retries = 1,`,
		`        mode = "isolated",`,
		`    )`,
		``,
	}, "\n")
	if string(src) != wantSrc {
		t.Fatalf("synthesized source mismatch:\n--- got ---\n%s\n--- want ---\n%s", string(src), wantSrc)
	}
	if strings.Contains(string(src), "image =") {
		t.Fatalf("expected image argument to be omitted when Image is empty, got:\n%s", string(src))
	}

	g, err := Eval(filename, src, DefaultEvalOptions())
	if err != nil {
		t.Fatalf("Eval failed on synthesized source: %v", err)
	}
	if g.TargetID != "task" {
		t.Fatalf("expected TargetID %q, got %q", "task", g.TargetID)
	}
	if !reflect.DeepEqual(g.Order, []string{"task"}) {
		t.Fatalf("expected Order [task], got %v", g.Order)
	}
	n := g.Nodes["task"]
	if n.Kind != KindNode || n.BaseID != RootSnapshotID {
		t.Fatalf("unexpected node kind/base: %+v", n)
	}
	if n.Goal != "Fix parser edge case in cartd/internal/plan/glob.go" {
		t.Fatalf("unexpected goal: %q", n.Goal)
	}
	if n.Executor != "claude" {
		t.Fatalf("unexpected executor: %q", n.Executor)
	}
	if n.Retries != 1 {
		t.Fatalf("expected retries=1, got %d", n.Retries)
	}
	if n.Mode != ModeIsolated {
		t.Fatalf("expected mode=%q, got %q", ModeIsolated, n.Mode)
	}
	if n.Image != "" {
		t.Fatalf("expected empty image, got %q", n.Image)
	}
	if !reflect.DeepEqual(n.Inputs, []string{"cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"}) {
		t.Fatalf("unexpected inputs: %v", n.Inputs)
	}
	if !reflect.DeepEqual(n.AllowWrite, []string{"cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"}) {
		t.Fatalf("unexpected allow_write: %v", n.AllowWrite)
	}
	if len(n.ADRs) != 0 {
		t.Fatalf("expected empty adrs, got %v", n.ADRs)
	}
	if n.Oracle == nil || n.Oracle.Kind != OracleCmd || n.Oracle.Command != "cd cartd && go test ./internal/plan/..." || n.Oracle.Network || n.Oracle.Hermetic {
		t.Fatalf("unexpected oracle: %+v", n.Oracle)
	}
}

func TestSynthesizeSingleTaskDeterminismAcrossPermutations(t *testing.T) {
	inputsA := []string{"./b/file.go", "a/file.go", "b/file.go", "c//d.go"}
	allowA := []string{"z/**", "./a/b.go", "a/b.go"}
	adrsA := []string{
		"docs/adr/2026-12-19-agent-isolated-run.md",
		"2026-12-18-host-agent-isolation",
		"2026-12-19-agent-isolated-run",
	}

	inputsB := []string{"c/d.go", "b/file.go", "./a/file.go"}
	allowB := []string{"a/b.go", "./z/**"}
	adrsB := []string{
		"docs/adr/2026-12-18-host-agent-isolation.md",
		"2026-12-19-agent-isolated-run",
	}

	origInputsA := append([]string(nil), inputsA...)
	origAllowA := append([]string(nil), allowA...)
	origADRsA := append([]string(nil), adrsA...)

	specA := SingleTaskSpec{
		Goal:       "Refactor handler",
		Inputs:     inputsA,
		AllowWrite: allowA,
		ADRs:       adrsA,
		Executor:   "mock",
		Oracles:    []string{"go test ./..."},
		Mode:       "", // defaults to ModeIsolated
	}
	specB := SingleTaskSpec{
		Goal:       "Refactor handler",
		Inputs:     inputsB,
		AllowWrite: allowB,
		ADRs:       adrsB,
		Executor:   "mock",
		Oracles:    []string{"go test ./..."},
		Mode:       ModeIsolated,
	}

	fileA, srcA, err := SynthesizeSingleTask(specA)
	if err != nil {
		t.Fatalf("SynthesizeSingleTask(specA) failed: %v", err)
	}
	fileB, srcB, err := SynthesizeSingleTask(specB)
	if err != nil {
		t.Fatalf("SynthesizeSingleTask(specB) failed: %v", err)
	}
	fileA2, srcA2, err := SynthesizeSingleTask(specA)
	if err != nil {
		t.Fatalf("repeated SynthesizeSingleTask(specA) failed: %v", err)
	}

	if fileA != fileB || fileA != fileA2 {
		t.Fatalf("filenames differ: %q vs %q vs %q", fileA, fileB, fileA2)
	}
	if !bytes.Equal(srcA, srcB) {
		t.Fatalf("sources differ across flag permutations:\n--- A ---\n%s\n--- B ---\n%s", string(srcA), string(srcB))
	}
	if !bytes.Equal(srcA, srcA2) {
		t.Fatalf("sources differ across repeated calls")
	}

	// Ensure caller slices were not mutated in place.
	if !reflect.DeepEqual(inputsA, origInputsA) || !reflect.DeepEqual(allowA, origAllowA) || !reflect.DeepEqual(adrsA, origADRsA) {
		t.Fatalf("SynthesizeSingleTask mutated caller slices")
	}

	gA, err := Eval(fileA, srcA, DefaultEvalOptions())
	if err != nil {
		t.Fatalf("Eval(srcA) failed: %v", err)
	}
	gB, err := Eval(fileB, srcB, DefaultEvalOptions())
	if err != nil {
		t.Fatalf("Eval(srcB) failed: %v", err)
	}
	if gA.Digest != gB.Digest {
		t.Fatalf("expected identical GraphIR.Digest across permutations, got %s vs %s", gA.Digest, gB.Digest)
	}

	n := gA.Nodes["task"]
	if !reflect.DeepEqual(n.Inputs, []string{"a/file.go", "b/file.go", "c/d.go"}) {
		t.Fatalf("unexpected normalized inputs: %v", n.Inputs)
	}
	if !reflect.DeepEqual(n.AllowWrite, []string{"a/b.go", "z/**"}) {
		t.Fatalf("unexpected normalized allow_write: %v", n.AllowWrite)
	}
	if !reflect.DeepEqual(n.ADRs, []string{"2026-12-18-host-agent-isolation", "2026-12-19-agent-isolated-run"}) {
		t.Fatalf("unexpected normalized adrs: %v", n.ADRs)
	}
}

func TestSynthesizeSingleTaskOraclesAndNetwork(t *testing.T) {
	t.Run("single oracle with network", func(t *testing.T) {
		filename, src, err := SynthesizeSingleTask(SingleTaskSpec{
			Goal:          "Fetch deps and test",
			Executor:      "claude",
			Oracles:       []string{"go test ./..."},
			OracleNetwork: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(string(src), `oracle = cmd("go test ./...", network = True),`) {
			t.Fatalf("expected single network cmd oracle, got:\n%s", string(src))
		}
		g, err := Eval(filename, src, DefaultEvalOptions())
		if err != nil {
			t.Fatalf("Eval failed: %v", err)
		}
		o := g.Nodes["task"].Oracle
		if o.Kind != OracleCmd || o.Command != "go test ./..." || !o.Network {
			t.Fatalf("unexpected evaluated oracle: %+v", o)
		}
	})

	t.Run("multiple oracles without network preserve order", func(t *testing.T) {
		filename, src, err := SynthesizeSingleTask(SingleTaskSpec{
			Goal:     "Vet then test then lint",
			Executor: "claude",
			Oracles:  []string{"go vet ./...", "go test ./...", "golangci-lint run"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantLine := `oracle = all_of(cmd("go vet ./..."), cmd("go test ./..."), cmd("golangci-lint run")),`
		if !strings.Contains(string(src), wantLine) {
			t.Fatalf("expected %s in source:\n%s", wantLine, string(src))
		}
		g, err := Eval(filename, src, DefaultEvalOptions())
		if err != nil {
			t.Fatalf("Eval failed: %v", err)
		}
		o := g.Nodes["task"].Oracle
		if o.Kind != OracleAllOf || len(o.Children) != 3 {
			t.Fatalf("unexpected oracle: %+v", o)
		}
		wantCmds := []string{"go vet ./...", "go test ./...", "golangci-lint run"}
		for i, want := range wantCmds {
			c := o.Children[i]
			if c.Kind != OracleCmd || c.Command != want || c.Network {
				t.Fatalf("child %d mismatch: got %+v, want cmd=%q network=false", i, c, want)
			}
		}
	})

	t.Run("multiple oracles with network", func(t *testing.T) {
		filename, src, err := SynthesizeSingleTask(SingleTaskSpec{
			Goal:          "Download and verify",
			Executor:      "agy",
			Oracles:       []string{"go mod download", "go test ./..."},
			OracleNetwork: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantLine := `oracle = all_of(cmd("go mod download", network = True), cmd("go test ./...", network = True)),`
		if !strings.Contains(string(src), wantLine) {
			t.Fatalf("expected %s in source:\n%s", wantLine, string(src))
		}
		g, err := Eval(filename, src, DefaultEvalOptions())
		if err != nil {
			t.Fatalf("Eval failed: %v", err)
		}
		o := g.Nodes["task"].Oracle
		if o.Kind != OracleAllOf || len(o.Children) != 2 {
			t.Fatalf("unexpected oracle: %+v", o)
		}
		for i, c := range o.Children {
			if c.Kind != OracleCmd || !c.Network {
				t.Fatalf("child %d expected network=true, got %+v", i, c)
			}
		}
	})
}

func TestSynthesizeSingleTaskModesAndImage(t *testing.T) {
	t.Run("isolated with custom image", func(t *testing.T) {
		digestImage := "ghcr.io/org/cart-sandbox:v1.2@sha256:" + strings.Repeat("a", 64)
		filename, src, err := SynthesizeSingleTask(SingleTaskSpec{
			Goal:     "Run with custom image",
			Executor: "claude",
			Oracles:  []string{"true"},
			Mode:     ModeIsolated,
			Image:    digestImage,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(string(src), `        image = "`+digestImage+`",`) {
			t.Fatalf("expected image line in source:\n%s", string(src))
		}
		g, err := Eval(filename, src, DefaultEvalOptions())
		if err != nil {
			t.Fatalf("Eval failed: %v", err)
		}
		n := g.Nodes["task"]
		if n.Mode != ModeIsolated || n.Image != digestImage {
			t.Fatalf("unexpected mode/image: mode=%q image=%q", n.Mode, n.Image)
		}
	})

	t.Run("unisolated mode emits mode=unisolated without image", func(t *testing.T) {
		filename, src, err := SynthesizeSingleTask(SingleTaskSpec{
			Goal:     "Quick local update",
			Executor: "mock",
			Oracles:  []string{"true"},
			Mode:     ModeUnisolated,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(string(src), `        mode = "unisolated",`) {
			t.Fatalf("expected mode = \"unisolated\" in source:\n%s", string(src))
		}
		if strings.Contains(string(src), "image =") {
			t.Fatalf("unexpected image field in unisolated source:\n%s", string(src))
		}
		g, err := Eval(filename, src, DefaultEvalOptions())
		if err != nil {
			t.Fatalf("Eval failed: %v", err)
		}
		n := g.Nodes["task"]
		if n.Mode != ModeUnisolated || n.Image != "" {
			t.Fatalf("unexpected mode/image: mode=%q image=%q", n.Mode, n.Image)
		}
		if !strings.Contains(g.Preview(), "mode=unisolated [HOST]") {
			t.Fatalf("expected [HOST] marker in preview, got:\n%s", g.Preview())
		}
	})
}

func TestSynthesizeSingleTaskEmptyAllowWriteReadOnly(t *testing.T) {
	fileNil, srcNil, err := SynthesizeSingleTask(SingleTaskSpec{
		Goal:       "Audit files without modifying anything",
		Inputs:     []string{"README.md"},
		AllowWrite: nil,
		Executor:   "claude",
		Oracles:    []string{"test -f README.md"},
	})
	if err != nil {
		t.Fatalf("SynthesizeSingleTask(nil allow_write) failed: %v", err)
	}
	_, srcEmpty, err := SynthesizeSingleTask(SingleTaskSpec{
		Goal:       "Audit files without modifying anything",
		Inputs:     []string{"README.md"},
		AllowWrite: []string{},
		Executor:   "claude",
		Oracles:    []string{"test -f README.md"},
	})
	if err != nil {
		t.Fatalf("SynthesizeSingleTask(empty allow_write) failed: %v", err)
	}
	if !bytes.Equal(srcNil, srcEmpty) {
		t.Fatalf("nil and empty AllowWrite produced different sources:\n--- nil ---\n%s\n--- empty ---\n%s", string(srcNil), string(srcEmpty))
	}
	if !strings.Contains(string(srcNil), "        allow_write = [],\n") {
		t.Fatalf("expected allow_write = [] in source:\n%s", string(srcNil))
	}
	g, err := Eval(fileNil, srcNil, DefaultEvalOptions())
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if len(g.Nodes["task"].AllowWrite) != 0 {
		t.Fatalf("expected empty AllowWrite after Eval, got %v", g.Nodes["task"].AllowWrite)
	}
}

func TestSynthesizeSingleTaskQuotingAndEscapingEdgeCases(t *testing.T) {
	cases := []struct {
		name     string
		goal     string
		executor string
		oracle   string
	}{
		{
			name:     "quotes backslashes and shell syntax",
			goal:     `Fix "quoted" & 'single' and triple """quotes""" with backslash \n \t \\ path`,
			executor: "custom-exec",
			oracle:   `grep -E "foo\\bar" 'file name.txt' | awk '{print $1}'`,
		},
		{
			name:     "multiline newlines crlf and tabs",
			goal:     "Line 1\nLine 2\r\n\tIndented line 3",
			executor: "claude",
			oracle:   "set -euo pipefail\ngo vet ./...\ngo test ./...",
		},
		{
			name:     "unicode printable and non-printable runes",
			goal:     "Support 日本語 🚀 “smart quotes” — nbsp:\u00a0 sep:\u2028\u2029 high:\U000e0001",
			executor: "agy",
			oracle:   "printf '%s' '✓ 日本語 🚀'",
		},
		{
			name:     "ascii control characters",
			goal:     "Bell\a Backspace\b Esc\x1b Del\x7f",
			executor: "mock",
			oracle:   "echo ok\t\v\f",
		},
		{
			name:     "starlark injection attempt stays strictly inside string",
			goal:     "innocent\", mode = \"unisolated\", goal = \"pwned\n)\ndef evil():\n    pass",
			executor: "mock",
			oracle:   `echo "hello"), mode = "unisolated"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filename, src, err := SynthesizeSingleTask(SingleTaskSpec{
				Goal:     tc.goal,
				Executor: tc.executor,
				Oracles:  []string{tc.oracle},
			})
			if err != nil {
				t.Fatalf("SynthesizeSingleTask failed: %v", err)
			}
			g, err := Eval(filename, src, DefaultEvalOptions())
			if err != nil {
				t.Fatalf("Eval failed: %v\nsource:\n%s", err, string(src))
			}
			n := g.Nodes["task"]
			if n.Mode != ModeIsolated {
				t.Fatalf("expected ModeIsolated (no injection), got %q", n.Mode)
			}
			if n.Goal != strings.TrimSpace(tc.goal) {
				t.Fatalf("goal did not round-trip:\ngot:  %q\nwant: %q", n.Goal, strings.TrimSpace(tc.goal))
			}
			if n.Executor != strings.TrimSpace(tc.executor) {
				t.Fatalf("executor did not round-trip: got %q, want %q", n.Executor, strings.TrimSpace(tc.executor))
			}
			if n.Oracle == nil || n.Oracle.Command != strings.TrimSpace(tc.oracle) {
				t.Fatalf("oracle command did not round-trip:\ngot:  %q\nwant: %q", n.Oracle.Command, strings.TrimSpace(tc.oracle))
			}
		})
	}
}

func TestSynthesizeSingleTaskRejections(t *testing.T) {
	validBase := func() SingleTaskSpec {
		return SingleTaskSpec{
			Goal:     "Valid goal",
			Executor: "claude",
			Oracles:  []string{"go test ./..."},
		}
	}

	cases := []struct {
		name    string
		mutate  func(*SingleTaskSpec)
		wantErr string
	}{
		{
			name:    "empty goal",
			mutate:  func(s *SingleTaskSpec) { s.Goal = "" },
			wantErr: "goal",
		},
		{
			name:    "whitespace goal",
			mutate:  func(s *SingleTaskSpec) { s.Goal = "   \t\n  " },
			wantErr: "goal",
		},
		{
			name:    "invalid utf8 goal",
			mutate:  func(s *SingleTaskSpec) { s.Goal = string([]byte{0xff, 0xfe}) },
			wantErr: "UTF-8",
		},
		{
			name:    "empty executor",
			mutate:  func(s *SingleTaskSpec) { s.Executor = "" },
			wantErr: "executor",
		},
		{
			name:    "whitespace executor",
			mutate:  func(s *SingleTaskSpec) { s.Executor = "  " },
			wantErr: "executor",
		},
		{
			name:    "invalid utf8 executor",
			mutate:  func(s *SingleTaskSpec) { s.Executor = string([]byte{0x80}) },
			wantErr: "UTF-8",
		},
		{
			name:    "nil oracles",
			mutate:  func(s *SingleTaskSpec) { s.Oracles = nil },
			wantErr: "oracle",
		},
		{
			name:    "empty oracles slice",
			mutate:  func(s *SingleTaskSpec) { s.Oracles = []string{} },
			wantErr: "oracle",
		},
		{
			name:    "single blank oracle",
			mutate:  func(s *SingleTaskSpec) { s.Oracles = []string{"   "} },
			wantErr: "oracle",
		},
		{
			name:    "one blank oracle among valid ones",
			mutate:  func(s *SingleTaskSpec) { s.Oracles = []string{"go vet ./...", "  "} },
			wantErr: "oracle",
		},
		{
			name:    "invalid utf8 oracle",
			mutate:  func(s *SingleTaskSpec) { s.Oracles = []string{"echo " + string([]byte{0xff})} },
			wantErr: "UTF-8",
		},
		{
			name:    "negative retries",
			mutate:  func(s *SingleTaskSpec) { s.Retries = -1 },
			wantErr: "retries",
		},
		{
			name:    "invalid mode",
			mutate:  func(s *SingleTaskSpec) { s.Mode = "host" },
			wantErr: "invalid mode",
		},
		{
			name:    "whitespace padded mode rejected",
			mutate:  func(s *SingleTaskSpec) { s.Mode = " isolated " },
			wantErr: "invalid mode",
		},
		{
			name: "image rejected with unisolated mode",
			mutate: func(s *SingleTaskSpec) {
				s.Mode = ModeUnisolated
				s.Image = "cart-sandbox:local"
			},
			wantErr: "cannot be set when mode=",
		},
		{
			name:    "image starting with dash",
			mutate:  func(s *SingleTaskSpec) { s.Image = "--privileged" },
			wantErr: "invalid image reference",
		},
		{
			name:    "image with whitespace",
			mutate:  func(s *SingleTaskSpec) { s.Image = " cart-sandbox:local " },
			wantErr: "invalid image reference",
		},
		{
			name:    "image with shell metacharacter",
			mutate:  func(s *SingleTaskSpec) { s.Image = "cart-sandbox:local;id" },
			wantErr: "invalid image reference",
		},
		{
			name: "oracle_network rejected with unisolated mode",
			mutate: func(s *SingleTaskSpec) {
				s.Mode = ModeUnisolated
				s.OracleNetwork = true
			},
			wantErr: "oracle_network",
		},
		{
			name:    "invalid input absolute path",
			mutate:  func(s *SingleTaskSpec) { s.Inputs = []string{"/etc/passwd"} },
			wantErr: "inputs",
		},
		{
			name:    "invalid input traversal",
			mutate:  func(s *SingleTaskSpec) { s.Inputs = []string{"../secret.txt"} },
			wantErr: "inputs",
		},
		{
			name:    "invalid input backslash",
			mutate:  func(s *SingleTaskSpec) { s.Inputs = []string{`a\b.go`} },
			wantErr: "inputs",
		},
		{
			name:    "invalid input utf8",
			mutate:  func(s *SingleTaskSpec) { s.Inputs = []string{string([]byte{0xff})} },
			wantErr: "UTF-8",
		},
		{
			name:    "invalid allow_write empty entry",
			mutate:  func(s *SingleTaskSpec) { s.AllowWrite = []string{""} },
			wantErr: "allow_write",
		},
		{
			name:    "invalid allow_write absolute path",
			mutate:  func(s *SingleTaskSpec) { s.AllowWrite = []string{"/tmp/out.txt"} },
			wantErr: "allow_write",
		},
		{
			name:    "invalid allow_write traversal",
			mutate:  func(s *SingleTaskSpec) { s.AllowWrite = []string{"a/../../b"} },
			wantErr: "allow_write",
		},
		{
			name:    "invalid adr ref",
			mutate:  func(s *SingleTaskSpec) { s.ADRs = []string{"not-an-adr"} },
			wantErr: "adrs",
		},
		{
			name:    "invalid adr readme path",
			mutate:  func(s *SingleTaskSpec) { s.ADRs = []string{"docs/adr/README.md"} },
			wantErr: "adrs",
		},
		{
			name:    "invalid adr traversal",
			mutate:  func(s *SingleTaskSpec) { s.ADRs = []string{"docs/adr/../2026-12-19-agent-isolated-run.md"} },
			wantErr: "adrs",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := validBase()
			tc.mutate(&spec)
			filename, src, err := SynthesizeSingleTask(spec)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil (filename=%q, src=%q)", tc.wantErr, filename, string(src))
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
			if filename != "" || src != nil {
				t.Fatalf("expected empty filename and nil source on error, got filename=%q len(src)=%d", filename, len(src))
			}
		})
	}
}
