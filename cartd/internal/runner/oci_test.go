package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func newFakeCLIOciClient() *CLIOciClient {
	return &CLIOciClient{
		lookPath: func(file string) (string, error) {
			return "", errors.New("not found")
		},
		runCmd: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
			return nil, nil, errors.New("unexpected command")
		},
		getenv:         func(string) string { return "" },
		goos:           "linux",
		getuid:         func() int { return 1001 },
		getgid:         func() int { return 1002 },
		selinuxEnforce: func() bool { return false },
		removeAll:      os.RemoveAll,
	}
}

func TestDetectRuntimePrecedenceAndFailClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("auto prefers podman over docker", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.lookPath = func(file string) (string, error) {
			if file == "podman" || file == "docker" {
				return "/usr/bin/" + file, nil
			}
			return "", errors.New("missing")
		}
		var probed []string
		c.runCmd = func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			probed = append(probed, filepath.Base(name))
			if filepath.Base(name) == "podman" {
				return []byte(`{"host":{"security":{"rootless":true}},"version":{"Version":"5.2.1"}}`), nil, nil
			}
			return []byte(`{"ServerVersion":"27.1.0","SecurityOptions":[]}`), nil, nil
		}

		rt := c.DetectRuntime(ctx, "auto")
		if !rt.Available || rt.Kind != "podman" || rt.Binary != "/usr/bin/podman" || rt.Version != "5.2.1" || !rt.Rootless {
			t.Fatalf("unexpected podman runtime info: %+v", rt)
		}
		if !reflect.DeepEqual(probed, []string{"podman"}) {
			t.Fatalf("expected podman-only probe when healthy, got %v", probed)
		}
	})

	t.Run("auto falls back to docker when podman fails", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.lookPath = func(file string) (string, error) {
			return "/usr/bin/" + file, nil
		}
		c.runCmd = func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			if filepath.Base(name) == "podman" {
				return nil, []byte("cannot connect to podman machine"), errors.New("exit 125")
			}
			return []byte(`{"ServerVersion":"27.3.1","SecurityOptions":["name=seccomp,profile=builtin","name=rootless"]}`), nil, nil
		}

		rt := c.DetectRuntime(ctx, "")
		if !rt.Available || rt.Kind != "docker" || rt.Version != "27.3.1" || !rt.Rootless {
			t.Fatalf("expected docker rootless fallback, got %+v", rt)
		}
	})

	t.Run("explicit podman fails closed without falling back to docker", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.lookPath = func(file string) (string, error) {
			if file == "docker" {
				return "/usr/bin/docker", nil
			}
			return "", errors.New("not found")
		}
		c.runCmd = func(_ context.Context, name string, _ ...string) ([]byte, []byte, error) {
			t.Fatalf("docker must not be probed when podman is explicitly requested (called %s)", name)
			return nil, nil, nil
		}

		rt := c.DetectRuntime(ctx, "podman")
		if rt.Available {
			t.Fatalf("expected unavailable runtime, got %+v", rt)
		}
		if !strings.Contains(rt.Detail, "podman") {
			t.Fatalf("expected podman diagnostic in detail, got %q", rt.Detail)
		}
	})

	t.Run("explicit docker fails closed when daemon stopped", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.lookPath = func(file string) (string, error) {
			return "/usr/bin/" + file, nil
		}
		c.runCmd = func(_ context.Context, name string, _ ...string) ([]byte, []byte, error) {
			if filepath.Base(name) == "podman" {
				t.Fatal("podman must not be probed when docker is explicitly requested")
			}
			return []byte(`{"ServerErrors":["Cannot connect to the Docker daemon"]}`), nil, nil
		}

		rt := c.DetectRuntime(ctx, "docker")
		if rt.Available {
			t.Fatalf("expected unavailable runtime when Docker ServerErrors present, got %+v", rt)
		}
		if !strings.Contains(rt.Detail, "Cannot connect to the Docker daemon") {
			t.Fatalf("unexpected detail: %q", rt.Detail)
		}
	})

	t.Run("CART_SANDBOX_RUNTIME env overrides config preference", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.getenv = func(k string) string {
			if k == "CART_SANDBOX_RUNTIME" {
				return "docker"
			}
			return ""
		}
		c.lookPath = func(file string) (string, error) {
			return "/usr/bin/" + file, nil
		}
		c.runCmd = func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			if filepath.Base(name) != "docker" {
				t.Fatalf("expected docker due to CART_SANDBOX_RUNTIME, got %s", name)
			}
			if len(args) > 0 && args[0] == "version" {
				return []byte("27.4.0\n"), nil, nil
			}
			return []byte(`{"ServerVersion":"","SecurityOptions":["seccomp"]}`), nil, nil
		}

		rt := c.DetectRuntime(ctx, "podman")
		if !rt.Available || rt.Kind != "docker" || rt.Version != "27.4.0" || rt.Rootless {
			t.Fatalf("expected docker via CART_SANDBOX_RUNTIME with fallback version, got %+v", rt)
		}
	})

	t.Run("invalid preference fails closed", func(t *testing.T) {
		c := newFakeCLIOciClient()
		rt := c.DetectRuntime(ctx, "containerd")
		if rt.Available || !strings.Contains(rt.Detail, "invalid sandbox runtime preference") {
			t.Fatalf("expected invalid preference error, got %+v", rt)
		}
	})
}

func TestInspectImagePullPoliciesAndMetadata(t *testing.T) {
	ctx := context.Background()
	rt := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "5.1.0", Available: true, Rootless: true}
	validHex := strings.Repeat("a", 64)

	t.Run("local inspect extracts normalized sha256 digest platform and user", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if !reflect.DeepEqual(args, []string{"image", "inspect", "cart-sandbox:local"}) {
				t.Fatalf("unexpected inspect args: %v", args)
			}
			return []byte(`[{"Id":"` + validHex + `","Os":"Linux","Architecture":"AMD64","Config":{"User":"1000:1000"}}]`), nil, nil
		}

		info, err := c.InspectImage(ctx, rt, "cart-sandbox:local", "never")
		if err != nil {
			t.Fatalf("InspectImage failed: %v", err)
		}
		if info.Digest != "sha256:"+validHex || info.Platform != "linux/amd64" || info.User != "1000:1000" || info.Ref != "cart-sandbox:local" {
			t.Fatalf("unexpected ImageInfo: %+v", info)
		}
	})

	t.Run("pull_policy never fails closed without pulling", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if len(args) > 0 && args[0] == "pull" {
				t.Fatal("pull must not be called when pull_policy=never")
			}
			return nil, []byte("no such image"), errors.New("exit 125")
		}

		_, err := c.InspectImage(ctx, rt, "cart-sandbox:local", "")
		if err == nil || !strings.Contains(err.Error(), "pull_policy=never") || !strings.Contains(err.Error(), "podman build") {
			t.Fatalf("expected actionable missing-image error, got %v", err)
		}
	})

	t.Run("pull_policy missing pulls then re-inspects", func(t *testing.T) {
		c := newFakeCLIOciClient()
		calls := 0
		var pulled bool
		c.runCmd = func(cmdCtx context.Context, _ string, args ...string) ([]byte, []byte, error) {
			calls++
			if len(args) > 0 && args[0] == "pull" {
				pulled = true
				if _, hasDeadline := cmdCtx.Deadline(); !hasDeadline {
					t.Fatal("expected pull command context to have bounded timeout")
				}
				return []byte("pulled"), nil, nil
			}
			if !pulled {
				return nil, []byte("not found locally"), errors.New("exit 1")
			}
			return []byte(`[{"Id":"sha256:` + validHex + `","Os":"linux","Architecture":"arm64","Config":{"User":"cart"}}]`), nil, nil
		}

		info, err := c.InspectImage(ctx, rt, "ghcr.io/example/cart:v1", "missing")
		if err != nil {
			t.Fatalf("InspectImage missing policy failed: %v", err)
		}
		if !pulled || calls != 3 || info.Digest != "sha256:"+validHex || info.Platform != "linux/arm64" || info.User != "cart" {
			t.Fatalf("unexpected pull/inspect flow: pulled=%v calls=%d info=%+v", pulled, calls, info)
		}
	})

	t.Run("pull_policy always is rejected", func(t *testing.T) {
		c := newFakeCLIOciClient()
		_, err := c.InspectImage(ctx, rt, "cart-sandbox:local", "always")
		if err == nil || !strings.Contains(err.Error(), "always") {
			t.Fatalf("expected pull_policy=always rejection, got %v", err)
		}
	})

	t.Run("leading dash image ref rejected", func(t *testing.T) {
		c := newFakeCLIOciClient()
		_, err := c.InspectImage(ctx, rt, "--privileged", "never")
		if err == nil {
			t.Fatal("expected flag-like image ref to fail")
		}
	})
}

func TestIsRootImageUser(t *testing.T) {
	rootCases := []string{"", " ", "0", "root", "ROOT", "0:0", "0:1000", "root:root", "root:1000", " 0 : 1000 ", ":1000"}
	for _, tc := range rootCases {
		if !IsRootImageUser(tc) {
			t.Errorf("IsRootImageUser(%q) = false, want true", tc)
		}
	}
	nonRootCases := []string{"1000", "1000:1000", "1000:0", "cart", "cart:cart", "nobody", "rootuser"}
	for _, tc := range nonRootCases {
		if IsRootImageUser(tc) {
			t.Errorf("IsRootImageUser(%q) = true, want false", tc)
		}
	}
}

func TestProbeHarnessesInImageSingleBatchedContainer(t *testing.T) {
	ctx := context.Background()
	rt := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Available: true, Rootless: true}
	img := &ImageInfo{Ref: "cart-sandbox:local", Digest: "sha256:" + strings.Repeat("b", 64), Platform: "linux/amd64", User: "1000:1000"}

	c := newFakeCLIOciClient()
	invocations := 0
	var capturedArgs []string
	c.runCmd = func(_ context.Context, bin string, args ...string) ([]byte, []byte, error) {
		invocations++
		capturedArgs = append([]string(nil), args...)
		out := strings.Join([]string{
			"CART_PROBE\tagy\tREADY\t/usr/local/bin/agy\tagy 1.2.3",
			"CART_PROBE\tclaude\tMISSING\tclaude\tbinary not found in image PATH",
			"CART_PROBE\tbroken\tINSTALLED\t/usr/bin/broken\texit 2: bad config",
			"CART_PROBE\tmock\tREADY\t/bin/sh\tbuilt-in deterministic test harness (container sh)",
		}, "\n") + "\n"
		return []byte(out), nil, nil
	}

	res := c.ProbeHarnessesInImage(ctx, rt, img, []HarnessProbeSpec{
		{Name: "agy", ContainerBinary: "agy"},
		{Name: "claude", ContainerBinary: "claude"},
		{Name: "broken", ContainerBinary: "broken"},
		{Name: "mock", ContainerBinary: "mock"},
	})

	if invocations != 1 {
		t.Fatalf("expected single batched container invocation, got %d", invocations)
	}
	for _, flag := range []string{"run", "--rm", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--entrypoint=", img.Digest} {
		if !slices.Contains(capturedArgs, flag) {
			t.Fatalf("missing required probe flag %q in args %v", flag, capturedArgs)
		}
	}
	// Verify mock spec probed "sh" with built-in mock marker "1".
	foundMockTriplet := false
	for i := 0; i+2 < len(capturedArgs); i++ {
		if capturedArgs[i] == "mock" && capturedArgs[i+1] == "sh" && capturedArgs[i+2] == "1" {
			foundMockTriplet = true
			break
		}
	}
	if !foundMockTriplet {
		t.Fatalf("expected mock probe to inspect sh, got args: %v", capturedArgs)
	}

	if !res["agy"].Installed || !res["agy"].Ready || res["agy"].Detail != "agy 1.2.3" {
		t.Fatalf("unexpected agy readiness: %+v", res["agy"])
	}
	if res["claude"].Installed || res["claude"].Ready {
		t.Fatalf("unexpected claude readiness: %+v", res["claude"])
	}
	if !res["broken"].Installed || res["broken"].Ready {
		t.Fatalf("unexpected broken readiness: %+v", res["broken"])
	}
	if !res["mock"].Installed || !res["mock"].Ready || !strings.Contains(res["mock"].Detail, "container sh") {
		t.Fatalf("unexpected mock readiness: %+v", res["mock"])
	}
}

func TestBuildRunArgsHardeningEnvAndCrossPlatformUID(t *testing.T) {
	digest := "sha256:" + strings.Repeat("c", 64)

	t.Run("executor container hardening flags mounts and scrubbed env", func(t *testing.T) {
		c := newFakeCLIOciClient()
		rt := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "5.2.0", Available: true, Rootless: true}

		req := ProcessRequest{
			Command: []string{"claude", "-p", "fix bug"},
			Env: []string{
				"PATH=/host/evil/bin",
				"HOME=/home/alice",
				"XDG_CONFIG_HOME=/home/alice/.config",
				"XDG_RUNTIME_DIR=/run/user/1000",
				"CART_BEARER_TOKEN=super-secret",
				"CART_SOCKET=/run/user/1000/cart/cartd.sock",
				"CUSTOM_ALLOW=ok-value",
				"CART_MOCK_CMD=echo hi",
			},
			Sandbox: &SandboxSpec{
				Image:       digest,
				WorkDir:     "/workspace",
				NetworkMode: "default",
				MemoryLimit: "4g",
				CPULimit:    "2",
				PIDsLimit:   512,
				TmpfsSize:   "512m",
				Mounts: []SandboxMount{
					{HostPath: "/tmp/attempt/ws", ContainerPath: "/workspace", ReadOnly: false},
					{HostPath: "/tmp/attempt/cands", ContainerPath: "/candidates", ReadOnly: true},
					{HostPath: "/tmp/state/profiles/claude", ContainerPath: "/home/cart", ReadOnly: false},
				},
				ContainerName: "cart-exec-run1-n1-1-abcd",
				Labels: map[string]string{
					"cart.managed": "false", // must be overridden to true
					"cart.run_id":  "run1",
					"cart.node_id": "n1",
					"cart.role":    "executor",
				},
			},
		}

		args, err := c.BuildRunArgs(rt, req)
		if err != nil {
			t.Fatalf("BuildRunArgs failed: %v", err)
		}

		required := []string{
			"run",
			"--rm",
			"--read-only",
			"--cap-drop=ALL",
			"--security-opt=no-new-privileges",
			"--pids-limit=512",
			"--memory=4g",
			"--cpus=2",
			"--userns=keep-id:uid=1000,gid=1000",
			"--init",
			"--entrypoint=",
			digest,
		}
		for _, want := range required {
			if !slices.Contains(args, want) {
				t.Fatalf("missing flag %q in %v", want, args)
			}
		}
		assertArgPair(t, args, "--name", "cart-exec-run1-n1-1-abcd")
		assertArgPair(t, args, "--user", "1000:1000")
		assertArgPair(t, args, "--workdir", "/workspace")
		assertArgPair(t, args, "--tmpfs", "/tmp:rw,nosuid,nodev,size=512m")
		assertArgPair(t, args, "--tmpfs", "/run:rw,nosuid,nodev,noexec,size=64m")
		assertArgPair(t, args, "--mount", "type=bind,src=/tmp/attempt/ws,dst=/workspace")
		assertArgPair(t, args, "--mount", "type=bind,src=/tmp/attempt/cands,dst=/candidates,readonly")
		assertArgPair(t, args, "--mount", "type=bind,src=/tmp/state/profiles/claude,dst=/home/cart")
		assertArgPair(t, args, "--label", "cart.managed=true")
		assertArgPair(t, args, "--label", "cart.role=executor")
		assertArgPair(t, args, "-e", "HOME=/home/cart")
		assertArgPair(t, args, "-e", "XDG_CONFIG_HOME=/home/cart/.config")
		assertArgPair(t, args, "-e", "XDG_CACHE_HOME=/home/cart/.cache")
		assertArgPair(t, args, "-e", "TMPDIR=/tmp")
		assertArgPair(t, args, "-e", "GIT_TERMINAL_PROMPT=0")
		assertArgPair(t, args, "-e", "CUSTOM_ALLOW=ok-value")
		assertArgPair(t, args, "-e", "CART_MOCK_CMD=echo hi")

		if slices.Contains(args, "--network=none") {
			t.Fatalf("executor default network should not include --network=none: %v", args)
		}
		joined := strings.Join(args, " ")
		for _, forbidden := range []string{"/host/evil/bin", "/home/alice", "super-secret", "cartd.sock", "XDG_RUNTIME_DIR"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("forbidden host env value %q leaked into container args: %v", forbidden, args)
			}
		}
		// Command must follow image directly as argv elements.
		tail := args[len(args)-4:]
		if !reflect.DeepEqual(tail, []string{digest, "claude", "-p", "fix bug"}) {
			t.Fatalf("unexpected trailing image + command args: %v", tail)
		}
	})

	t.Run("oracle container enforces --network=none ephemeral home and forbids profile mount", func(t *testing.T) {
		c := newFakeCLIOciClient()
		rt := OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true, Rootless: false}

		req := ProcessRequest{
			Command: []string{"sh", "-c", "go test ./..."},
			Sandbox: &SandboxSpec{
				Image:         digest,
				NetworkMode:   "none",
				EphemeralHome: true,
				Mounts: []SandboxMount{
					{HostPath: "/tmp/oracle/ws", ContainerPath: "/workspace", ReadOnly: false},
				},
				ContainerName: "cart-oracle-1",
			},
		}

		args, err := c.BuildRunArgs(rt, req)
		if err != nil {
			t.Fatalf("BuildRunArgs oracle failed: %v", err)
		}
		if !slices.Contains(args, "--network=none") {
			t.Fatalf("oracle container missing --network=none: %v", args)
		}
		assertArgPair(t, args, "--tmpfs", "/home/cart:rw,nosuid,nodev,size=128m")
		assertArgPair(t, args, "-e", "XDG_CACHE_HOME=/tmp/.cart-cache")
		assertArgPair(t, args, "-e", "GOCACHE=/tmp/go-build")
		assertArgPair(t, args, "--user", "1001:1002")

		// Reject bind-mounting /home/cart when EphemeralHome is true.
		req.Sandbox.Mounts = append(req.Sandbox.Mounts, SandboxMount{HostPath: "/tmp/profiles/claude", ContainerPath: "/home/cart"})
		if _, err := c.BuildRunArgs(rt, req); err == nil {
			t.Fatal("expected error when bind-mounting /home/cart with EphemeralHome=true")
		}
	})

	t.Run("cross-platform UID/GID mapping matrix", func(t *testing.T) {
		cases := []struct {
			name       string
			goos       string
			uid, gid   int
			rt         OCIRuntimeInfo
			wantUserNS string
			wantUser   string
		}{
			{
				name:       "linux rootless podman >= 4.3",
				goos:       "linux",
				uid:        1005,
				gid:        1005,
				rt:         OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "4.3.0", Available: true, Rootless: true},
				wantUserNS: "--userns=keep-id:uid=1000,gid=1000",
				wantUser:   "1000:1000",
			},
			{
				name:       "linux rootless podman < 4.3 fallback",
				goos:       "linux",
				uid:        1005,
				gid:        1006,
				rt:         OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "4.2.1", Available: true, Rootless: true},
				wantUserNS: "--userns=keep-id",
				wantUser:   "1005:1006",
			},
			{
				name:     "linux rootful docker non-zero host uid",
				goos:     "linux",
				uid:      1005,
				gid:      1006,
				rt:       OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true, Rootless: false},
				wantUser: "1005:1006",
			},
			{
				name:     "linux rootful docker host uid 0 forced non-root",
				goos:     "linux",
				uid:      0,
				gid:      0,
				rt:       OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true, Rootless: false},
				wantUser: "1000:1000",
			},
			{
				name:     "linux rootless docker",
				goos:     "linux",
				uid:      1005,
				gid:      1006,
				rt:       OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true, Rootless: true},
				wantUser: "1000:1000",
			},
			{
				name:     "darwin podman machine",
				goos:     "darwin",
				uid:      501,
				gid:      20,
				rt:       OCIRuntimeInfo{Kind: "podman", Binary: "/opt/homebrew/bin/podman", Version: "5.2.0", Available: true, Rootless: true},
				wantUser: "1000:1000",
			},
			{
				name:     "windows docker desktop",
				goos:     "windows",
				uid:      -1,
				gid:      -1,
				rt:       OCIRuntimeInfo{Kind: "docker", Binary: "docker.exe", Version: "27.0.0", Available: true, Rootless: false},
				wantUser: "1000:1000",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := newFakeCLIOciClient()
				c.goos = tc.goos
				c.getuid = func() int { return tc.uid }
				c.getgid = func() int { return tc.gid }

				args, err := c.BuildRunArgs(tc.rt, ProcessRequest{
					Command: []string{"true"},
					Sandbox: &SandboxSpec{Image: digest, ContainerName: "cart-uid-test"},
				})
				if err != nil {
					t.Fatalf("BuildRunArgs failed: %v", err)
				}
				assertArgPair(t, args, "--user", tc.wantUser)
				if tc.wantUserNS != "" {
					if !slices.Contains(args, tc.wantUserNS) {
						t.Fatalf("missing expected %q in %v", tc.wantUserNS, args)
					}
				} else {
					for _, a := range args {
						if strings.HasPrefix(a, "--userns=") {
							t.Fatalf("unexpected --userns flag %q in %v", a, args)
						}
					}
				}
			})
		}
	})

	t.Run("SELinux relabeling on podman and docker", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.selinuxEnforce = func() bool { return true }
		mounts := []SandboxMount{
			{HostPath: "/tmp/ws", ContainerPath: "/workspace", ReadOnly: false},
			{HostPath: "/tmp/cands", ContainerPath: "/candidates", ReadOnly: true},
			{HostPath: "/tmp/prof", ContainerPath: "/home/cart", ReadOnly: false},
		}

		// Podman with auto + SELinux enforcing.
		podmanRT := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "5.0.0", Available: true, Rootless: true}
		pArgs, err := c.BuildRunArgs(podmanRT, ProcessRequest{
			Command: []string{"true"},
			Sandbox: &SandboxSpec{Image: digest, Mounts: mounts, SELinuxRelabel: "auto", ContainerName: "c1"},
		})
		if err != nil {
			t.Fatalf("podman SELinux BuildRunArgs failed: %v", err)
		}
		assertArgPair(t, pArgs, "--mount", "type=bind,src=/tmp/ws,dst=/workspace,relabel=private")
		assertArgPair(t, pArgs, "--mount", "type=bind,src=/tmp/cands,dst=/candidates,readonly,relabel=shared")
		assertArgPair(t, pArgs, "--mount", "type=bind,src=/tmp/prof,dst=/home/cart,relabel=shared")

		// Docker with auto + SELinux enforcing uses -v ...:Z / :z.
		dockerRT := OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true, Rootless: false}
		dArgs, err := c.BuildRunArgs(dockerRT, ProcessRequest{
			Command: []string{"true"},
			Sandbox: &SandboxSpec{Image: digest, Mounts: mounts, SELinuxRelabel: "auto", ContainerName: "c2"},
		})
		if err != nil {
			t.Fatalf("docker SELinux BuildRunArgs failed: %v", err)
		}
		assertArgPair(t, dArgs, "-v", "/tmp/ws:/workspace:Z")
		assertArgPair(t, dArgs, "-v", "/tmp/cands:/candidates:ro,z")
		assertArgPair(t, dArgs, "-v", "/tmp/prof:/home/cart:z")

		// Explicit none disables relabeling even when enforcing.
		noneArgs, err := c.BuildRunArgs(podmanRT, ProcessRequest{
			Command: []string{"true"},
			Sandbox: &SandboxSpec{Image: digest, Mounts: mounts[:1], SELinuxRelabel: "none", ContainerName: "c3"},
		})
		if err != nil {
			t.Fatalf("SELinux none BuildRunArgs failed: %v", err)
		}
		assertArgPair(t, noneArgs, "--mount", "type=bind,src=/tmp/ws,dst=/workspace")
	})

	t.Run("rejects unsupported network mode", func(t *testing.T) {
		c := newFakeCLIOciClient()
		rt := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Available: true}
		_, err := c.BuildRunArgs(rt, ProcessRequest{
			Command: []string{"true"},
			Sandbox: &SandboxSpec{Image: digest, NetworkMode: "host"},
		})
		if err == nil {
			t.Fatal("expected BuildRunArgs to reject NetworkMode=host")
		}
	})
}

func TestBuildLoginArgsCrossPlatformPortForwarding(t *testing.T) {
	digest := "sha256:" + strings.Repeat("d", 64)
	rt := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "5.2.0", Available: true, Rootless: true}

	t.Run("linux default uses --network=host and mounts only profile", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.goos = "linux"
		args, err := c.BuildLoginArgs(rt, LoginContainerRequest{
			Image:         digest,
			ProfileDir:    "/tmp/state/profiles/claude",
			Command:       []string{"claude", "auth", "login"},
			ContainerName: "cart-login-1234",
		})
		if err != nil {
			t.Fatalf("BuildLoginArgs failed: %v", err)
		}
		for _, want := range []string{"run", "--rm", "-it", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--init", "--network=host", "--entrypoint="} {
			if !slices.Contains(args, want) {
				t.Fatalf("missing flag %q in %v", want, args)
			}
		}
		assertArgPair(t, args, "--mount", "type=bind,src=/tmp/state/profiles/claude,dst=/home/cart")
		assertArgPair(t, args, "--workdir", "/home/cart")
		assertArgPair(t, args, "-e", "TERM=xterm-256color")
		assertArgPair(t, args, "--label", "cart.managed=true")
		assertArgPair(t, args, "--label", "cart.role=login")
	})

	t.Run("explicit ForwardPorts uses loopback -p instead of --network=host", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.goos = "linux"
		args, err := c.BuildLoginArgs(rt, LoginContainerRequest{
			Image:        digest,
			ProfileDir:   "/tmp/state/profiles/agy",
			Command:      []string{"agy"},
			ForwardPorts: []uint32{8085, 8085, 9090},
		})
		if err != nil {
			t.Fatalf("BuildLoginArgs with ForwardPorts failed: %v", err)
		}
		if slices.Contains(args, "--network=host") {
			t.Fatalf("must not pass --network=host when explicit ForwardPorts are set: %v", args)
		}
		assertArgPair(t, args, "-p", "127.0.0.1:8085:8085")
		assertArgPair(t, args, "-p", "127.0.0.1:9090:9090")
	})

	t.Run("darwin uses DefaultPorts and never --network=host", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.goos = "darwin"
		args, err := c.BuildLoginArgs(rt, LoginContainerRequest{
			Image:        digest,
			ProfileDir:   "/tmp/state/profiles/claude",
			Command:      []string{"claude", "auth", "login"},
			DefaultPorts: []uint32{54321},
		})
		if err != nil {
			t.Fatalf("BuildLoginArgs darwin failed: %v", err)
		}
		if slices.Contains(args, "--network=host") {
			t.Fatalf("darwin login must not pass --network=host: %v", args)
		}
		assertArgPair(t, args, "-p", "127.0.0.1:54321:54321")
	})

	t.Run("rejects privileged or out-of-range ports", func(t *testing.T) {
		c := newFakeCLIOciClient()
		if _, err := c.BuildLoginArgs(rt, LoginContainerRequest{
			Image:        digest,
			ProfileDir:   "/tmp/p",
			Command:      []string{"agy"},
			ForwardPorts: []uint32{80},
		}); err == nil {
			t.Fatal("expected error for port < 1024")
		}
		if _, err := c.BuildLoginArgs(rt, LoginContainerRequest{
			Image:        digest,
			ProfileDir:   "/tmp/p",
			Command:      []string{"agy"},
			ForwardPorts: []uint32{70000},
		}); err == nil {
			t.Fatal("expected error for port > 65535")
		}
	})
}

func TestForceRemoveStaleCleanupAndRootlessDockerFallback(t *testing.T) {
	ctx := context.Background()
	rt := OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true, Rootless: true}

	t.Run("ForceRemove is idempotent on missing container", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if !reflect.DeepEqual(args, []string{"rm", "-f", "cart-old-1"}) {
				t.Fatalf("unexpected ForceRemove args: %v", args)
			}
			return nil, []byte("Error response from daemon: No such container: cart-old-1"), errors.New("exit 1")
		}
		if err := c.ForceRemove(ctx, rt, "cart-old-1"); err != nil {
			t.Fatalf("expected nil on already-removed container, got %v", err)
		}
	})

	t.Run("CleanupStaleContainers lists managed containers and force removes them", func(t *testing.T) {
		c := newFakeCLIOciClient()
		var removed []string
		c.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if args[0] == "ps" {
				if !slices.Contains(args, "label=cart.managed=true") || !slices.Contains(args, "label=cart.run_id=run-9") {
					t.Fatalf("missing expected label filters: %v", args)
				}
				return []byte("cart-exec-run9-a\ncart-oracle-run9-a\n"), nil, nil
			}
			if args[0] == "rm" && args[1] == "-f" {
				removed = append(removed, args[2])
				return nil, nil, nil
			}
			return nil, nil, errors.New("unexpected command")
		}

		got, err := c.CleanupStaleContainers(ctx, rt, map[string]string{"cart.run_id": "run-9"})
		if err != nil {
			t.Fatalf("CleanupStaleContainers failed: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"cart-exec-run9-a", "cart-oracle-run9-a"}) || !reflect.DeepEqual(removed, got) {
			t.Fatalf("unexpected removed list: got=%v removed=%v", got, removed)
		}
	})

	t.Run("RemoveDirWithRootlessFallback invokes ephemeral cleanup container on EACCES", func(t *testing.T) {
		c := newFakeCLIOciClient()
		c.goos = "linux"
		attempts := 0
		c.removeAll = func(dir string) error {
			attempts++
			if attempts == 1 {
				return &os.PathError{Op: "remove", Path: dir, Err: syscall.EACCES}
			}
			return nil
		}
		var cleanupArgs []string
		c.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			cleanupArgs = append([]string(nil), args...)
			return nil, nil, nil
		}

		img := "sha256:" + strings.Repeat("e", 64)
		if err := c.RemoveDirWithRootlessFallback(ctx, rt, img, "/tmp/cart/attempt-1"); err != nil {
			t.Fatalf("RemoveDirWithRootlessFallback failed: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 removeAll attempts (initial EACCES + retry), got %d", attempts)
		}
		for _, want := range []string{"run", "--rm", "--network=none", "--read-only", "--cap-drop=ALL", "--user", "1000:1000", "--entrypoint=", img} {
			if !slices.Contains(cleanupArgs, want) {
				t.Fatalf("missing expected cleanup flag %q in %v", want, cleanupArgs)
			}
		}
	})
}

func assertArgPair(t *testing.T, args []string, flag, val string) {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return
		}
	}
	t.Fatalf("expected arg pair (%q, %q) in %v", flag, val, args)
}
