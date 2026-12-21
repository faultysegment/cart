package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultSandboxWorkDir     = "/workspace"
	defaultSandboxMemoryLimit = "4g"
	defaultSandboxCPULimit    = "2"
	defaultSandboxPIDsLimit   = 512
	defaultSandboxTmpfsSize   = "512m"
	defaultSandboxSELinux     = "auto"

	runtimeProbeTimeout   = 5 * time.Second
	imageInspectTimeout   = 10 * time.Second
	imagePullTimeout      = 5 * time.Minute
	harnessProbeTimeout   = 10 * time.Second
	forceRemoveTimeout    = 5 * time.Second
	listContainersTimeout = 10 * time.Second
	cleanupContainerTime  = 15 * time.Second
)

// OCIRuntimeInfo describes a discovered local OCI container runtime.
type OCIRuntimeInfo struct {
	Kind      string // "podman" or "docker"
	Binary    string // Absolute path to CLI binary
	Version   string // Parsed runtime version
	Available bool
	Rootless  bool
	Detail    string
}

// ImageInfo holds immutable metadata inspected from a local OCI image.
type ImageInfo struct {
	Ref      string // Requested image reference (e.g. "cart-sandbox:local")
	Digest   string // Immutable sha256:... image ID or repo digest
	Platform string // "<os>/<arch>", e.g. "linux/amd64"
	User     string // Configured image USER (to verify non-root)
}

// HarnessProbeSpec identifies one harness binary to probe inside a sandbox image.
type HarnessProbeSpec struct {
	Name            string // Harness name ("agy", "claude", "mock", or custom)
	ContainerBinary string // Binary name/path inside container (empty/"mock" for mock probes "sh")
}

// OCIClient abstracts OCI CLI probing, image inspection, container execution, and cleanup
// so unit and e2e tests can inject fake runtimes without requiring a live container daemon.
type OCIClient interface {
	DetectRuntime(ctx context.Context, preference string) OCIRuntimeInfo
	InspectImage(ctx context.Context, rt OCIRuntimeInfo, ref string, pullPolicy string) (*ImageInfo, error)
	ProbeHarnessesInImage(ctx context.Context, rt OCIRuntimeInfo, img *ImageInfo, specs []HarnessProbeSpec) map[string]ReadinessStatus
	BuildRunArgs(rt OCIRuntimeInfo, req ProcessRequest) ([]string, error)
	ForceRemove(ctx context.Context, rt OCIRuntimeInfo, containerName string) error
}

// LoginContainerRequest configures an interactive isolated vendor login container (`cart login --isolated`).
type LoginContainerRequest struct {
	Image          string            // Pinned immutable digest (or ref)
	ProfileDir     string            // Host <state_dir>/profiles/<harness> mounted at /home/cart
	Command        []string          // Unmodified vendor CLI login command
	ContainerName  string            // Unique container name for guaranteed cleanup
	ForwardPorts   []uint32          // Optional explicit --port callback ports (1024..65535)
	DefaultPorts   []uint32          // Optional fixed ports from adapter.DefaultLoginPorts() on macOS/Windows
	Env            []string          // Optional allowlisted env vars
	SELinuxRelabel string            // "auto", "none", "shared", or "private"
	Labels         map[string]string // Additional container labels (cart.managed=true and cart.role=login always set)
}

// CLIOciClient drives local `podman` or `docker` strictly via pure-Go `os/exec` subprocesses.
type CLIOciClient struct {
	lookPath       func(file string) (string, error)
	runCmd         func(ctx context.Context, name string, args ...string) (stdout []byte, stderr []byte, err error)
	getenv         func(string) string
	goos           string
	getuid         func() int
	getgid         func() int
	selinuxEnforce func() bool
	removeAll      func(string) error
}

// NewCLIOciClient returns a pure-Go OCIClient backed by the host `podman` or `docker` CLI.
func NewCLIOciClient() *CLIOciClient {
	return &CLIOciClient{
		lookPath:       exec.LookPath,
		runCmd:         defaultRunOCICmd,
		getenv:         os.Getenv,
		goos:           runtime.GOOS,
		getuid:         os.Getuid,
		getgid:         os.Getgid,
		selinuxEnforce: defaultSELinuxEnforcing,
		removeAll:      os.RemoveAll,
	}
}

func defaultRunOCICmd(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func defaultSELinuxEnforcing() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	raw, err := os.ReadFile("/sys/fs/selinux/enforce")
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(raw)) == "1"
}

// IsRootImageUser reports whether an OCI image Config.User value represents UID 0 / root
// (empty, "0", "root", or prefixes "0:" / "root:" / ":...").
func IsRootImageUser(user string) bool {
	u := strings.ToLower(strings.TrimSpace(user))
	if u == "" || u == "0" || u == "root" {
		return true
	}
	userPart := strings.SplitN(u, ":", 2)[0]
	userPart = strings.TrimSpace(userPart)
	return userPart == "" || userPart == "0" || userPart == "root"
}

// IsRootlessDockerLinux reports whether rt is Linux rootless Docker, which maps container
// UID 1000 to a subordinate host UID and requires cleanup fallback / doctor warning.
func IsRootlessDockerLinux(rt OCIRuntimeInfo) bool {
	return runtime.GOOS == "linux" && rt.Available && rt.Kind == "docker" && rt.Rootless
}

// isRootlessDocker returns whether rt is rootless Docker on this client's target OS.
func (c *CLIOciClient) isRootlessDocker(rt OCIRuntimeInfo) bool {
	return c.goos == "linux" && rt.Available && rt.Kind == "docker" && rt.Rootless
}

// DetectRuntime probes for a local OCI runtime (`podman` or `docker`).
// Precedence: CART_SANDBOX_RUNTIME env var > preference > "auto".
// Under "auto", podman is preferred over docker; explicit "podman" or "docker" fails closed.
func (c *CLIOciClient) DetectRuntime(ctx context.Context, preference string) OCIRuntimeInfo {
	pref := strings.TrimSpace(preference)
	if envPref := strings.TrimSpace(c.getenv("CART_SANDBOX_RUNTIME")); envPref != "" {
		pref = envPref
	}
	pref = strings.ToLower(pref)
	if pref == "" {
		pref = "auto"
	}

	var candidates []string
	switch pref {
	case "auto":
		candidates = []string{"podman", "docker"}
	case "podman":
		candidates = []string{"podman"}
	case "docker":
		candidates = []string{"docker"}
	default:
		return OCIRuntimeInfo{
			Available: false,
			Detail:    fmt.Sprintf("invalid sandbox runtime preference %q (expected \"auto\", \"podman\", or \"docker\")", pref),
		}
	}

	var failures []string
	for _, kind := range candidates {
		info, failReason := c.probeCandidate(ctx, kind)
		if info.Available {
			return info
		}
		failures = append(failures, fmt.Sprintf("%s: %s", kind, failReason))
	}

	return OCIRuntimeInfo{
		Available: false,
		Detail:    fmt.Sprintf("no OCI runtime available (%s)", strings.Join(failures, "; ")),
	}
}

type podmanInfoJSON struct {
	Host struct {
		Security struct {
			Rootless bool `json:"rootless"`
		} `json:"security"`
		RemoteSocket struct {
			Exists bool `json:"exists"`
		} `json:"remoteSocket"`
	} `json:"host"`
	Version struct {
		Version      string `json:"Version"`
		VersionLower string `json:"version"`
	} `json:"version"`
}

type dockerInfoJSON struct {
	ServerVersion   string   `json:"ServerVersion"`
	SecurityOptions []string `json:"SecurityOptions"`
	OperatingSystem string   `json:"OperatingSystem"`
	OSType          string   `json:"OSType"`
	ServerErrors    []string `json:"ServerErrors"`
}

func (c *CLIOciClient) probeCandidate(ctx context.Context, kind string) (OCIRuntimeInfo, string) {
	bin, err := c.lookPath(kind)
	if err != nil {
		return OCIRuntimeInfo{}, "not found in PATH"
	}

	pctx, cancel := context.WithTimeout(ctx, runtimeProbeTimeout)
	defer cancel()

	stdout, stderr, err := c.runCmd(pctx, bin, "info", "--format", "json")
	if err != nil {
		reason := condenseDiagnostic(stderr, stdout, err)
		return OCIRuntimeInfo{}, reason
	}

	var (
		version  string
		rootless bool
	)
	switch kind {
	case "podman":
		var parsed podmanInfoJSON
		if err := json.Unmarshal(bytes.TrimSpace(stdout), &parsed); err != nil {
			return OCIRuntimeInfo{}, fmt.Sprintf("parse podman info json: %v", err)
		}
		rootless = parsed.Host.Security.Rootless
		version = strings.TrimSpace(parsed.Version.Version)
		if version == "" {
			version = strings.TrimSpace(parsed.Version.VersionLower)
		}
	case "docker":
		var parsed dockerInfoJSON
		if err := json.Unmarshal(bytes.TrimSpace(stdout), &parsed); err != nil {
			return OCIRuntimeInfo{}, fmt.Sprintf("parse docker info json: %v", err)
		}
		if len(parsed.ServerErrors) > 0 && strings.TrimSpace(parsed.ServerVersion) == "" {
			return OCIRuntimeInfo{}, strings.Join(parsed.ServerErrors, "; ")
		}
		version = strings.TrimSpace(parsed.ServerVersion)
		for _, opt := range parsed.SecurityOptions {
			low := strings.ToLower(strings.TrimSpace(opt))
			if low == "rootless" || strings.Contains(low, "name=rootless") {
				rootless = true
				break
			}
		}
	default:
		return OCIRuntimeInfo{}, fmt.Sprintf("unsupported runtime %q", kind)
	}

	if version == "" {
		vctx, vcancel := context.WithTimeout(ctx, runtimeProbeTimeout)
		defer vcancel()
		vout, _, verr := c.runCmd(vctx, bin, "version", "--format", "{{.Client.Version}}")
		if verr == nil {
			version = strings.TrimSpace(string(vout))
		}
	}

	modeLabel := "rootful"
	if rootless {
		modeLabel = "rootless"
	}
	detail := fmt.Sprintf("%s %s (%s)", kind, version, modeLabel)
	if version == "" {
		detail = fmt.Sprintf("%s (%s)", kind, modeLabel)
	}

	return OCIRuntimeInfo{
		Kind:      kind,
		Binary:    bin,
		Version:   version,
		Available: true,
		Rootless:  rootless,
		Detail:    detail,
	}, ""
}

// InspectImage inspects ref locally (pullPolicy="never" default) or pulls on miss
// (pullPolicy="missing", 5-minute timeout), rejecting pullPolicy="always".
// Returns the immutable sha256:... digest, os/arch platform, and configured Config.User.
func (c *CLIOciClient) InspectImage(ctx context.Context, rt OCIRuntimeInfo, ref string, pullPolicy string) (*ImageInfo, error) {
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		return nil, fmt.Errorf("OCI runtime unavailable: %s", rt.Detail)
	}
	trimmedRef := strings.TrimSpace(ref)
	if trimmedRef == "" {
		return nil, errors.New("empty image reference")
	}
	if strings.HasPrefix(trimmedRef, "-") || strings.ContainsAny(trimmedRef, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid image reference %q", ref)
	}

	policy := strings.ToLower(strings.TrimSpace(pullPolicy))
	if policy == "" {
		policy = "never"
	}
	switch policy {
	case "never", "missing":
	case "always":
		return nil, errors.New(`sandbox pull_policy "always" is unsupported (use "never" or "missing")`)
	default:
		return nil, fmt.Errorf("invalid sandbox pull_policy %q (expected \"never\" or \"missing\")", pullPolicy)
	}

	info, err := c.inspectLocalImage(ctx, rt, trimmedRef)
	if err == nil {
		return info, nil
	}
	if policy == "never" {
		return nil, fmt.Errorf("sandbox image %q not found locally (pull_policy=never): %w; build with `%s build -t %s -f sandbox/Containerfile sandbox/` or pull it first", trimmedRef, err, rt.Kind, trimmedRef)
	}

	// pullPolicy == "missing": attempt pull bounded by 5-minute timeout, then re-inspect.
	pctx, pcancel := context.WithTimeout(ctx, imagePullTimeout)
	defer pcancel()
	pullOut, pullErrOut, pullErr := c.runCmd(pctx, rt.Binary, "pull", trimmedRef)
	if pullErr != nil {
		return nil, fmt.Errorf("pull sandbox image %q: %s", trimmedRef, condenseDiagnostic(pullErrOut, pullOut, pullErr))
	}

	info, err = c.inspectLocalImage(ctx, rt, trimmedRef)
	if err != nil {
		return nil, fmt.Errorf("inspect pulled sandbox image %q: %w", trimmedRef, err)
	}
	return info, nil
}

type ociImageInspectJSON struct {
	ID           string   `json:"Id"`
	Digest       string   `json:"Digest"`
	RepoDigests  []string `json:"RepoDigests"`
	Os           string   `json:"Os"`
	Architecture string   `json:"Architecture"`
	Config       struct {
		User string `json:"User"`
	} `json:"Config"`
}

func (c *CLIOciClient) inspectLocalImage(ctx context.Context, rt OCIRuntimeInfo, ref string) (*ImageInfo, error) {
	ictx, cancel := context.WithTimeout(ctx, imageInspectTimeout)
	defer cancel()

	stdout, stderr, err := c.runCmd(ictx, rt.Binary, "image", "inspect", ref)
	if err != nil {
		return nil, errors.New(condenseDiagnostic(stderr, stdout, err))
	}

	raw := bytes.TrimSpace(stdout)
	if len(raw) == 0 {
		return nil, errors.New("empty image inspect output")
	}

	var parsed ociImageInspectJSON
	if raw[0] == '[' {
		var list []ociImageInspectJSON
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("parse image inspect json: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("image inspect returned empty array")
		}
		parsed = list[0]
	} else {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse image inspect json: %w", err)
		}
	}

	digest := extractImageDigest(parsed)
	if digest == "" {
		return nil, fmt.Errorf("could not extract immutable sha256 digest for image %q", ref)
	}

	platform := ""
	osName := strings.ToLower(strings.TrimSpace(parsed.Os))
	archName := strings.ToLower(strings.TrimSpace(parsed.Architecture))
	if osName != "" && archName != "" {
		platform = osName + "/" + archName
	}

	return &ImageInfo{
		Ref:      ref,
		Digest:   digest,
		Platform: platform,
		User:     strings.TrimSpace(parsed.Config.User),
	}, nil
}

func extractImageDigest(img ociImageInspectJSON) string {
	if d := normalizeSHA256Digest(img.ID); d != "" {
		return d
	}
	if d := normalizeSHA256Digest(img.Digest); d != "" {
		return d
	}
	for _, rd := range img.RepoDigests {
		if idx := strings.Index(rd, "@"); idx >= 0 {
			if d := normalizeSHA256Digest(rd[idx+1:]); d != "" {
				return d
			}
		}
	}
	return ""
}

func normalizeSHA256Digest(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) != 64 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return ""
		}
	}
	return "sha256:" + s
}

const batchedHarnessProbeScript = `while [ "$#" -ge 3 ]; do
  name="$1"
  bin="$2"
  is_mock="$3"
  shift 3
  resolved=$(command -v -- "$bin" 2>/dev/null || true)
  if [ -n "$resolved" ]; then
    if [ "$is_mock" = "1" ]; then
      printf 'CART_PROBE\t%s\tREADY\t%s\tbuilt-in deterministic test harness (container sh)\n' "$name" "$resolved"
    else
      if out=$("$resolved" --version 2>&1); then
        ver=$(printf '%s\n' "$out" | head -n 1 | tr '\r\t' '  ')
        printf 'CART_PROBE\t%s\tREADY\t%s\t%s\n' "$name" "$resolved" "$ver"
      else
        rc=$?
        ver=$(printf '%s\n' "$out" | head -n 1 | tr '\r\t' '  ')
        printf 'CART_PROBE\t%s\tINSTALLED\t%s\texit %d: %s\n' "$name" "$resolved" "$rc" "$ver"
      fi
    fi
  else
    printf 'CART_PROBE\t%s\tMISSING\t%s\tbinary not found in image PATH\n' "$name" "$bin"
  fi
done`

// ProbeHarnessesInImage probes all configured harnesses inside a single batched, hardened,
// network-disabled container invocation (`--rm --network=none --read-only --cap-drop=ALL --entrypoint=""`).
func (c *CLIOciClient) ProbeHarnessesInImage(ctx context.Context, rt OCIRuntimeInfo, img *ImageInfo, specs []HarnessProbeSpec) map[string]ReadinessStatus {
	out := make(map[string]ReadinessStatus, len(specs))
	if len(specs) == 0 {
		return out
	}
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		reason := "sandbox unavailable: " + rt.Detail
		for _, s := range specs {
			out[s.Name] = ReadinessStatus{Name: s.Name, Binary: s.ContainerBinary, Detail: reason}
		}
		return out
	}
	imageRef := ""
	if img != nil {
		imageRef = strings.TrimSpace(img.Digest)
		if imageRef == "" {
			imageRef = strings.TrimSpace(img.Ref)
		}
	}
	if imageRef == "" || strings.HasPrefix(imageRef, "-") {
		for _, s := range specs {
			out[s.Name] = ReadinessStatus{Name: s.Name, Binary: s.ContainerBinary, Detail: "sandbox unavailable: image not resolved"}
		}
		return out
	}

	args := []string{
		"run",
		"--rm",
		"--network=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--label", "cart.managed=true",
		"--label", "cart.role=probe",
		"--entrypoint=",
		imageRef,
		"sh", "-c", batchedHarnessProbeScript, "cart-probe",
	}

	for _, s := range specs {
		probeBin := strings.TrimSpace(s.ContainerBinary)
		isBuiltinMock := "0"
		if s.Name == "mock" && (probeBin == "" || probeBin == "mock") {
			probeBin = "sh"
			isBuiltinMock = "1"
		} else if probeBin == "" {
			probeBin = s.Name
		}
		args = append(args, s.Name, probeBin, isBuiltinMock)
	}

	pctx, cancel := context.WithTimeout(ctx, harnessProbeTimeout)
	defer cancel()

	stdout, stderr, err := c.runCmd(pctx, rt.Binary, args...)
	if err != nil {
		diag := condenseDiagnostic(stderr, stdout, err)
		for _, s := range specs {
			out[s.Name] = ReadinessStatus{
				Name:   s.Name,
				Binary: s.ContainerBinary,
				Detail: fmt.Sprintf("probe container failed: %s", diag),
			}
		}
		return out
	}

	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, "CART_PROBE\t") {
			continue
		}
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) < 5 {
			continue
		}
		name, state, bin, detail := parts[1], parts[2], parts[3], strings.TrimSpace(parts[4])
		switch state {
		case "READY":
			out[name] = ReadinessStatus{
				Name:      name,
				Binary:    bin,
				Installed: true,
				Ready:     true,
				Detail:    detail,
			}
		case "INSTALLED":
			out[name] = ReadinessStatus{
				Name:      name,
				Binary:    bin,
				Installed: true,
				Ready:     false,
				Detail:    detail,
			}
		default:
			out[name] = ReadinessStatus{
				Name:      name,
				Binary:    bin,
				Installed: false,
				Ready:     false,
				Detail:    detail,
			}
		}
	}

	for _, s := range specs {
		if _, ok := out[s.Name]; !ok {
			out[s.Name] = ReadinessStatus{
				Name:   s.Name,
				Binary: s.ContainerBinary,
				Detail: "harness probe produced no output",
			}
		}
	}
	return out
}

// BuildContainerEnv constructs a deterministic container-safe environment slice containing
// mandatory container home/XDG/tmp defaults plus any explicitly allowlisted host variables
// (strictly excluding host PATH, HOME, XDG_*, TMPDIR, GIT_TERMINAL_PROMPT, CART_BEARER_TOKEN,
// and CART_SOCKET).
func BuildContainerEnv(allowlist []string, ephemeralHome bool) []string {
	envMap := baseContainerEnvMap(ephemeralHome)
	for _, k := range allowlist {
		k = strings.TrimSpace(k)
		if k == "" || isBlockedContainerEnvKey(k) {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	return sortedEnvSlice(envMap)
}

func baseContainerEnvMap(ephemeralHome bool) map[string]string {
	cacheHome := "/home/cart/.cache"
	if ephemeralHome {
		cacheHome = "/tmp/.cart-cache"
	}
	m := map[string]string{
		"HOME":                "/home/cart",
		"XDG_CONFIG_HOME":     "/home/cart/.config",
		"XDG_DATA_HOME":       "/home/cart/.local/share",
		"XDG_STATE_HOME":      "/home/cart/.local/state",
		"XDG_CACHE_HOME":      cacheHome,
		"TMPDIR":              "/tmp",
		"GIT_TERMINAL_PROMPT": "0",
	}
	if ephemeralHome {
		m["GOCACHE"] = "/tmp/go-build"
	}
	return m
}

func isBlockedContainerEnvKey(k string) bool {
	if k == "" || strings.ContainsAny(k, "=\x00") {
		return true
	}
	switch k {
	case "PATH", "HOME", "TMPDIR", "GIT_TERMINAL_PROMPT", "CART_BEARER_TOKEN", "CART_SOCKET":
		return true
	}
	return strings.HasPrefix(k, "XDG_")
}

func mergeContainerEnv(reqEnv []string, ephemeralHome bool, defaultTerm string) []string {
	envMap := baseContainerEnvMap(ephemeralHome)
	if defaultTerm != "" {
		envMap["TERM"] = defaultTerm
	}
	for _, entry := range reqEnv {
		idx := strings.IndexByte(entry, '=')
		if idx <= 0 {
			continue
		}
		k := entry[:idx]
		v := entry[idx+1:]
		if isBlockedContainerEnvKey(k) {
			continue
		}
		envMap[k] = v
	}
	return sortedEnvSlice(envMap)
}

func sortedEnvSlice(envMap map[string]string) []string {
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

// BuildRunArgs constructs the hardened `<runtime> run ...` argument slice for req.
func (c *CLIOciClient) BuildRunArgs(rt OCIRuntimeInfo, req ProcessRequest) ([]string, error) {
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		return nil, fmt.Errorf("OCI runtime unavailable: %s", rt.Detail)
	}
	if req.Sandbox == nil {
		return nil, errors.New("missing SandboxSpec for container execution")
	}
	spec := req.Sandbox
	img := strings.TrimSpace(spec.Image)
	if img == "" {
		return nil, errors.New("empty sandbox image")
	}
	if strings.HasPrefix(img, "-") || strings.ContainsAny(img, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid sandbox image %q", spec.Image)
	}
	if len(req.Command) == 0 {
		return nil, errors.New("empty command")
	}

	netMode := strings.ToLower(strings.TrimSpace(spec.NetworkMode))
	if netMode == "" {
		netMode = "default"
	}
	if netMode != "none" && netMode != "default" {
		return nil, fmt.Errorf("unsupported sandbox network mode %q (expected \"none\" or \"default\")", spec.NetworkMode)
	}

	workDir := strings.TrimSpace(spec.WorkDir)
	if workDir == "" {
		workDir = defaultSandboxWorkDir
	}
	if !strings.HasPrefix(workDir, "/") {
		return nil, fmt.Errorf("sandbox workdir %q must be an absolute container path", workDir)
	}

	pidsLimit := spec.PIDsLimit
	if pidsLimit <= 0 {
		pidsLimit = defaultSandboxPIDsLimit
	}
	memLimit := strings.TrimSpace(spec.MemoryLimit)
	if memLimit == "" {
		memLimit = defaultSandboxMemoryLimit
	}
	cpuLimit := strings.TrimSpace(spec.CPULimit)
	if cpuLimit == "" {
		cpuLimit = defaultSandboxCPULimit
	}
	tmpfsSize := strings.TrimSpace(spec.TmpfsSize)
	if tmpfsSize == "" {
		tmpfsSize = defaultSandboxTmpfsSize
	}

	relabelCfg, err := normalizeSELinuxRelabel(spec.SELinuxRelabel)
	if err != nil {
		return nil, err
	}

	containerName := strings.TrimSpace(spec.ContainerName)
	if containerName == "" {
		containerName = GenerateContainerName("run", spec.Labels["cart.run_id"], spec.Labels["cart.node_id"], 0)
	}
	if strings.HasPrefix(containerName, "-") || strings.ContainsAny(containerName, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid container name %q", containerName)
	}

	args := []string{
		"run",
		"--rm",
		"--name", containerName,
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=" + strconv.Itoa(pidsLimit),
		"--memory=" + memLimit,
		"--cpus=" + cpuLimit,
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=" + tmpfsSize,
		"--tmpfs", "/run:rw,nosuid,nodev,noexec,size=64m",
	}
	if spec.EphemeralHome {
		args = append(args, "--tmpfs", "/home/cart:rw,nosuid,nodev,size=128m")
	}

	args = append(args, c.buildUserArgs(rt)...)

	if netMode == "none" {
		args = append(args, "--network=none")
	}

	args = append(args, "--workdir", workDir)

	for _, m := range spec.Mounts {
		if strings.TrimSpace(m.HostPath) == "" || strings.TrimSpace(m.ContainerPath) == "" {
			return nil, fmt.Errorf("invalid sandbox mount %+v: host and container paths are required", m)
		}
		if !strings.HasPrefix(m.ContainerPath, "/") {
			return nil, fmt.Errorf("invalid sandbox mount container path %q: must be absolute", m.ContainerPath)
		}
		if spec.EphemeralHome && filepath.Clean(m.ContainerPath) == "/home/cart" {
			return nil, errors.New("refusing to bind-mount /home/cart when EphemeralHome is enabled")
		}
		mountArgs := c.buildMountArgs(rt, m, workDir, relabelCfg)
		args = append(args, mountArgs...)
	}

	envEntries := mergeContainerEnv(req.Env, spec.EphemeralHome, "")
	for _, kv := range envEntries {
		args = append(args, "-e", kv)
	}

	args = append(args, buildLabelArgs(spec.Labels, "")...)
	args = append(args, "--init", "--entrypoint=", img)
	args = append(args, req.Command...)
	return args, nil
}

// BuildLoginArgs builds hardened interactive `<runtime> run --rm -it ...` arguments for
// `cart login --isolated <harness>`, mounting only the harness profile directory at /home/cart.
func BuildLoginArgs(rt OCIRuntimeInfo, req LoginContainerRequest) ([]string, error) {
	return NewCLIOciClient().BuildLoginArgs(rt, req)
}

// BuildLoginArgs builds hardened interactive `<runtime> run --rm -it ...` arguments for
// `cart login --isolated <harness>`.
func (c *CLIOciClient) BuildLoginArgs(rt OCIRuntimeInfo, req LoginContainerRequest) ([]string, error) {
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		return nil, fmt.Errorf("OCI runtime unavailable: %s", rt.Detail)
	}
	img := strings.TrimSpace(req.Image)
	if img == "" {
		return nil, errors.New("empty login container image")
	}
	if strings.HasPrefix(img, "-") || strings.ContainsAny(img, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid login container image %q", req.Image)
	}
	profileDir := strings.TrimSpace(req.ProfileDir)
	if profileDir == "" {
		return nil, errors.New("empty harness profile directory")
	}
	if len(req.Command) == 0 {
		return nil, errors.New("empty login command")
	}

	relabelCfg, err := normalizeSELinuxRelabel(req.SELinuxRelabel)
	if err != nil {
		return nil, err
	}

	for _, p := range req.ForwardPorts {
		if p < 1024 || p > 65535 {
			return nil, fmt.Errorf("invalid forward port %d (expected 1024..65535)", p)
		}
	}
	for _, p := range req.DefaultPorts {
		if p < 1024 || p > 65535 {
			return nil, fmt.Errorf("invalid default login port %d (expected 1024..65535)", p)
		}
	}

	containerName := strings.TrimSpace(req.ContainerName)
	if containerName == "" {
		containerName = GenerateContainerName("login", "", "", 0)
	}
	if strings.HasPrefix(containerName, "-") || strings.ContainsAny(containerName, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid container name %q", containerName)
	}

	args := []string{
		"run",
		"--rm",
		"-it",
		"--name", containerName,
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--init",
	}

	args = append(args, c.buildUserArgs(rt)...)
	args = append(args,
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=256m",
		"--tmpfs", "/run:rw,nosuid,nodev,noexec,size=64m",
	)

	// Mount ONLY the isolated harness profile directory at /home/cart (never /workspace or host $HOME).
	profileMount := SandboxMount{
		HostPath:      profileDir,
		ContainerPath: "/home/cart",
		ReadOnly:      false,
	}
	// Pass workDir="/workspace" so auto SELinux treats /home/cart as shared rather than private.
	args = append(args, c.buildMountArgs(rt, profileMount, defaultSandboxWorkDir, relabelCfg)...)
	args = append(args, "--workdir", "/home/cart")

	// Localhost OAuth callback port handling (login containers ONLY).
	switch {
	case len(req.ForwardPorts) > 0:
		for _, p := range dedupePorts(req.ForwardPorts) {
			args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", p, p))
		}
	case c.goos == "linux":
		args = append(args, "--network=host")
	default:
		for _, p := range dedupePorts(req.DefaultPorts) {
			args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", p, p))
		}
	}

	envEntries := mergeContainerEnv(req.Env, false, "xterm-256color")
	for _, kv := range envEntries {
		args = append(args, "-e", kv)
	}

	args = append(args, buildLabelArgs(req.Labels, "login")...)
	args = append(args, "--entrypoint=", img)
	args = append(args, req.Command...)
	return args, nil
}

// ForceRemove forcibly stops and removes a named container (`<runtime> rm -f <name>`).
// Missing/already-removed containers are treated as nil for idempotent cleanup.
func (c *CLIOciClient) ForceRemove(ctx context.Context, rt OCIRuntimeInfo, containerName string) error {
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		return fmt.Errorf("OCI runtime unavailable: %s", rt.Detail)
	}
	name := strings.TrimSpace(containerName)
	if name == "" {
		return errors.New("empty container name")
	}
	if strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00") {
		return fmt.Errorf("invalid container name %q", containerName)
	}

	rmCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		rmCtx, cancel = context.WithTimeout(ctx, forceRemoveTimeout)
		defer cancel()
	}

	stdout, stderr, err := c.runCmd(rmCtx, rt.Binary, "rm", "-f", name)
	if err == nil {
		return nil
	}
	diag := strings.ToLower(condenseDiagnostic(stderr, stdout, err))
	if strings.Contains(diag, "no such container") ||
		strings.Contains(diag, "not found") ||
		strings.Contains(diag, "already in progress") {
		return nil
	}
	return fmt.Errorf("force remove container %q: %s", name, condenseDiagnostic(stderr, stdout, err))
}

// ListManagedContainers returns container names carrying label cart.managed=true plus any
// extra exact key=value labelFilters.
func (c *CLIOciClient) ListManagedContainers(ctx context.Context, rt OCIRuntimeInfo, labelFilters map[string]string) ([]string, error) {
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		return nil, fmt.Errorf("OCI runtime unavailable: %s", rt.Detail)
	}

	lctx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		lctx, cancel = context.WithTimeout(ctx, listContainersTimeout)
		defer cancel()
	}

	args := []string{"ps", "-a", "--filter", "label=cart.managed=true"}
	if len(labelFilters) > 0 {
		keys := make([]string, 0, len(labelFilters))
		for k := range labelFilters {
			if k == "" || k == "cart.managed" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--filter", fmt.Sprintf("label=%s=%s", k, labelFilters[k]))
		}
	}
	args = append(args, "--format", "{{.Names}}")

	stdout, stderr, err := c.runCmd(lctx, rt.Binary, args...)
	if err != nil {
		return nil, fmt.Errorf("list managed containers: %s", condenseDiagnostic(stderr, stdout, err))
	}

	var names []string
	seen := make(map[string]struct{})
	for _, line := range strings.Split(string(stdout), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names, nil
}

// CleanupStaleContainers force-removes all containers matching label cart.managed=true
// plus optional labelFilters, returning the names successfully removed.
func (c *CLIOciClient) CleanupStaleContainers(ctx context.Context, rt OCIRuntimeInfo, labelFilters map[string]string) ([]string, error) {
	names, err := c.ListManagedContainers(ctx, rt, labelFilters)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, name := range names {
		if rmErr := c.ForceRemove(ctx, rt, name); rmErr != nil {
			errs = append(errs, rmErr)
			continue
		}
		removed = append(removed, name)
	}
	return removed, errors.Join(errs...)
}

// RemoveDirWithRootlessFallback deletes dir on the host. Under Linux rootless Docker,
// if os.RemoveAll hits a permission error due to subordinate UID ownership created by
// container UID 1000, it runs a minimal ephemeral `--rm --network=none` container as
// UID 1000:1000 to clear dir contents and then retries host removal.
func (c *CLIOciClient) RemoveDirWithRootlessFallback(ctx context.Context, rt OCIRuntimeInfo, image string, dir string) error {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." || cleanDir == "/" {
		return fmt.Errorf("refusing to remove unsafe directory %q", dir)
	}

	err := c.removeAll(cleanDir)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	if !c.isRootlessDocker(rt) || !isPermissionError(err) {
		return err
	}

	img := strings.TrimSpace(image)
	if img == "" || strings.HasPrefix(img, "-") {
		return fmt.Errorf("remove %q failed (%w) and no valid cleanup image provided", cleanDir, err)
	}

	cctx, cancel := context.WithTimeout(ctx, cleanupContainerTime)
	defer cancel()

	args := []string{
		"run",
		"--rm",
		"--network=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--user", "1000:1000",
		"--mount", fmt.Sprintf("type=bind,src=%s,dst=/cleanup", cleanDir),
		"--label", "cart.managed=true",
		"--label", "cart.role=cleanup",
		"--entrypoint=",
		img,
		"sh", "-c", "chmod -R u+rwx /cleanup 2>/dev/null || true; find /cleanup -mindepth 1 -delete",
	}
	stdout, stderr, runErr := c.runCmd(cctx, rt.Binary, args...)
	if runErr != nil {
		return fmt.Errorf("remove %q failed (%w); rootless cleanup container failed: %s", cleanDir, err, condenseDiagnostic(stderr, stdout, runErr))
	}

	if retryErr := c.removeAll(cleanDir); retryErr != nil && !os.IsNotExist(retryErr) {
		return retryErr
	}
	return nil
}

// buildUserArgs implements the Section 6.2 cross-platform non-root UID/GID mapping matrix.
func (c *CLIOciClient) buildUserArgs(rt OCIRuntimeInfo) []string {
	if c.goos != "linux" {
		// macOS (Podman Machine, Docker Desktop, OrbStack, Colima) and Windows (WSL2)
		// translate bind mounts across the VM bridge using the image's non-root 1000:1000 user.
		return []string{"--user", "1000:1000"}
	}

	hostUID := c.getuid()
	hostGID := c.getgid()

	switch {
	case rt.Kind == "podman" && rt.Rootless:
		if podmanSupportsKeepIDTarget(rt.Version) {
			return []string{"--userns=keep-id:uid=1000,gid=1000", "--user", "1000:1000"}
		}
		if hostUID > 0 {
			return []string{"--userns=keep-id", "--user", fmt.Sprintf("%d:%d", hostUID, hostGID)}
		}
		return []string{"--userns=keep-id", "--user", "1000:1000"}

	case rt.Kind == "docker" && rt.Rootless:
		return []string{"--user", "1000:1000"}

	default:
		// Linux rootful Podman or rootful Docker: run strictly non-root as hostUID:hostGID
		// (or 1000:1000 if cartd itself somehow runs as UID 0).
		if hostUID > 0 {
			return []string{"--user", fmt.Sprintf("%d:%d", hostUID, hostGID)}
		}
		return []string{"--user", "1000:1000"}
	}
}

// podmanSupportsKeepIDTarget reports whether Podman version >= 4.3, which supports
// `--userns=keep-id:uid=1000,gid=1000`.
func podmanSupportsKeepIDTarget(version string) bool {
	v := strings.TrimSpace(version)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return false
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return false
	}
	major, ok1 := parseLeadingInt(parts[0])
	minor, ok2 := parseLeadingInt(parts[1])
	if !ok1 || !ok2 {
		return false
	}
	return major > 4 || (major == 4 && minor >= 3)
}

func parseLeadingInt(s string) (int, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, false
	}
	return n, true
}

func normalizeSELinuxRelabel(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		mode = defaultSandboxSELinux
	}
	switch mode {
	case "auto", "none", "shared", "private":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid sandbox.selinux_relabel %q (expected \"auto\", \"none\", \"shared\", or \"private\")", raw)
	}
}

func (c *CLIOciClient) resolveSELinuxMountOption(m SandboxMount, workDir string, cfgMode string) string {
	if c.goos != "linux" || cfgMode == "none" {
		return ""
	}
	switch cfgMode {
	case "private":
		return "private"
	case "shared":
		return "shared"
	case "auto":
		if !c.selinuxEnforce() {
			return ""
		}
		// Per Section 6.2: private for per-attempt /workspace; shared for read-only
		// /candidates and per-harness profile mounts.
		if !m.ReadOnly && filepath.Clean(m.ContainerPath) == filepath.Clean(workDir) {
			return "private"
		}
		return "shared"
	default:
		return ""
	}
}

func (c *CLIOciClient) buildMountArgs(rt OCIRuntimeInfo, m SandboxMount, workDir string, selinuxCfg string) []string {
	hostPath := m.HostPath
	if c.goos == "windows" {
		hostPath = filepath.ToSlash(hostPath)
	}
	relabel := c.resolveSELinuxMountOption(m, workDir, selinuxCfg)

	if relabel != "" && rt.Kind == "docker" {
		// Docker CLI `--mount` does not accept `relabel=`; use `-v host:ctr:[ro,]<Z|z>` on SELinux Linux hosts.
		opts := make([]string, 0, 2)
		if m.ReadOnly {
			opts = append(opts, "ro")
		}
		if relabel == "private" {
			opts = append(opts, "Z")
		} else {
			opts = append(opts, "z")
		}
		return []string{"-v", fmt.Sprintf("%s:%s:%s", hostPath, m.ContainerPath, strings.Join(opts, ","))}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "type=bind,src=%s,dst=%s", hostPath, m.ContainerPath)
	if m.ReadOnly {
		b.WriteString(",readonly")
	}
	if relabel != "" {
		b.WriteString(",relabel=")
		b.WriteString(relabel)
	}
	return []string{"--mount", b.String()}
}

func buildLabelArgs(labels map[string]string, defaultRole string) []string {
	merged := make(map[string]string, len(labels)+2)
	for k, v := range labels {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		merged[k] = v
	}
	merged["cart.managed"] = "true"
	if defaultRole != "" && merged["cart.role"] == "" {
		merged["cart.role"] = defaultRole
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	args := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		args = append(args, "--label", k+"="+merged[k])
	}
	return args
}

// GenerateContainerName produces a valid, unique OCI container name for cart-managed containers.
func GenerateContainerName(role, runID, nodeID string, attempt int) string {
	role = sanitizeContainerToken(role, 10)
	if role == "" {
		role = "run"
	}
	parts := []string{"cart", role}
	if r := sanitizeContainerToken(runID, 12); r != "" {
		parts = append(parts, r)
	}
	if n := sanitizeContainerToken(nodeID, 16); n != "" {
		parts = append(parts, n)
	}
	if attempt > 0 {
		parts = append(parts, strconv.Itoa(attempt))
	}
	parts = append(parts, randomHex(4))
	name := strings.Join(parts, "-")
	if len(name) > 63 {
		name = name[:63]
		name = strings.TrimRight(name, "-_.")
	}
	return name
}

func sanitizeContainerToken(raw string, maxLen int) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.ToLower(strings.Trim(b.String(), "-_"))
	if maxLen > 0 && len(s) > maxLen {
		s = strings.TrimRight(s[:maxLen], "-_")
	}
	return s
}

func randomHex(byteCount int) string {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano()&0xffffffff, 16)
	}
	return hex.EncodeToString(buf)
}

func dedupePorts(ports []uint32) []uint32 {
	seen := make(map[uint32]struct{}, len(ports))
	out := make([]uint32, 0, len(ports))
	for _, p := range ports {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func condenseDiagnostic(stderr, stdout []byte, err error) string {
	msg := strings.TrimSpace(string(stderr))
	if msg == "" {
		msg = strings.TrimSpace(string(stdout))
	}
	if msg == "" && err != nil {
		msg = err.Error()
	}
	msg = strings.ReplaceAll(msg, "\r\n", "\n")
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		first := strings.TrimSpace(msg[:idx])
		if first != "" {
			msg = first
		}
	}
	if len(msg) > 240 {
		msg = msg[:240] + "..."
	}
	return msg
}

func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}
