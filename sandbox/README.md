# `cart` OCI Sandbox Image

This directory contains the default, self-contained `Containerfile` used by `cart`'s **`isolated` execution mode** (`mode="isolated"`).

`cart` adopts a **local-build-first** policy with zero external OCI registry prerequisite: build `cart-sandbox:local` once on your workstation (or layer your own custom image on top of it) and configure `cartd` to use it.

## What Is Included

[`Containerfile`](Containerfile) starts from `debian:bookworm-slim` (glibc-based Linux supporting `linux/amd64` and `linux/arm64`) and provides:

- **Minimal baseline tools:** `ca-certificates`, `git`, `curl`, `bash`, `coreutils`, `findutils`, `grep`, `sed`, `diffutils`, `patch`, `ripgrep`, `jq`, `tar`, `gzip`, `xz-utils`.
- **Optional language toolchains:** Node.js LTS (`INSTALL_NODE_MAJOR="22"` by default) and Go (`INSTALL_GO_VERSION=""` by default), downloaded with SHA-256 verification.
- **Non-root execution layout:** Non-root group and user `cart` (`1000:1000`, `HOME=/home/cart`, shell `/bin/bash`), pre-created `/workspace` and `/home/cart/{.config,.local/share,.local/state,.cache}` (`0755`, owned by `1000:1000`), `WORKDIR /workspace`, `USER 1000:1000`, `ENV HOME=/home/cart`, and cleared `ENTRYPOINT []` so `cartd` commands execute directly.

Vendor CLIs are intentionally **not** baked into the default image so `cart` never bundles proprietary vendor binaries or interferes with vendor licensing.

---

## Building `cart-sandbox:local`

Run from the repository root with either **Podman** (recommended, rootless) or **Docker**:

```bash
# Podman (recommended)
podman build -t cart-sandbox:local -f sandbox/Containerfile sandbox/

# Docker
docker build -t cart-sandbox:local -f sandbox/Containerfile sandbox/
```

The build automatically detects the target architecture (`linux/amd64` or `linux/arm64`).

### Optional Build Arguments

| Build Arg | Default | Purpose |
| --- | --- | --- |
| `INSTALL_NODE_MAJOR` | `"22"` | Major Node.js LTS version to install from official `nodejs.org` release tarballs (`node`, `npm`, `npx`). Set to `""` to omit Node.js. |
| `INSTALL_GO_VERSION` | `""` | Exact Go release version to install from `go.dev/dl/` into `/usr/local/go` (for example `"1.27.0"` when dogfooding `cart` itself). Leave empty to omit Go. |

Examples:

```bash
# Build with Go 1.27.0 and Node.js 22 (Podman)
podman build \
  --build-arg INSTALL_GO_VERSION=1.27.0 \
  --build-arg INSTALL_NODE_MAJOR=22 \
  -t cart-sandbox:local \
  -f sandbox/Containerfile sandbox/

# Build with Go 1.27.0 and Node.js 22 (Docker)
docker build \
  --build-arg INSTALL_GO_VERSION=1.27.0 \
  --build-arg INSTALL_NODE_MAJOR=22 \
  -t cart-sandbox:local \
  -f sandbox/Containerfile sandbox/

# Build a minimal baseline image without Node.js or Go
podman build \
  --build-arg INSTALL_NODE_MAJOR="" \
  -t cart-sandbox:local \
  -f sandbox/Containerfile sandbox/
```

---

## Layering Vendor CLIs and Project Toolchains

To run external coding agents (such as `claude`, `agy`, or custom harnesses) or project-specific build tools in `isolated` mode, create a downstream `Containerfile` layered on `FROM cart-sandbox:local`:

```dockerfile
FROM cart-sandbox:local

# Switch to root only while installing OS packages or global CLI tools.
USER root

# Example: install an npm-distributed vendor CLI globally into /usr/local/bin.
RUN npm install -g @anthropic-ai/claude-code \
    && npm cache clean --force

# Example: install additional project-specific tools (e.g., python3, make, protobuf).
# RUN apt-get update \
#     && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends make python3 \
#     && rm -rf /var/lib/apt/lists/*

# IMPORTANT: switch back to the non-root user.
# cartd refuses to run isolated images whose configured USER is empty or root (0).
USER 1000:1000
```

Build your layered image locally:

```bash
# Podman
podman build -t cart-sandbox-claude:local -f Containerfile.claude .

# Docker
docker build -t cart-sandbox-claude:local -f Containerfile.claude .
```

After building and configuring your image, authenticate each vendor CLI inside its dedicated `cart`-managed isolated profile (`<state_dir>/profiles/<harness>/`, completely separate from host `$HOME`) and verify readiness:

```bash
cart ack claude
cart login claude
cart doctor
```

---

## Configuring Sandbox Images in `~/.config/cart/config.json`

For every `isolated` node, `cartd` resolves the OCI image reference in strict precedence order:

1. Per-node `image="..."` in `plan.star` (or `--image <ref>` on single-task `cart run`).
2. Per-repository override `sandbox.repo_images["<abs_repo_dir>"]` in `~/.config/cart/config.json`.
3. Global default `sandbox.default_image` in `~/.config/cart/config.json`.
4. Built-in fallback `"cart-sandbox:local"`.

Image overrides live strictly in the human-managed host `~/.config/cart/config.json` (never auto-loaded from untrusted repository files). At run start, `cartd` resolves each image reference to its immutable `sha256:...` digest and pins that digest across all executor attempts, retries, and external Oracle containers.

Example `~/.config/cart/config.json` snippet:

```json
{
  "sandbox": {
    "runtime": "auto",
    "default_image": "cart-sandbox-claude:local",
    "repo_images": {
      "/home/alice/src/cart": "cart-sandbox-go:local",
      "/home/alice/src/web-app": "cart-sandbox-node:local"
    },
    "pull_policy": "never",
    "memory_limit": "4g",
    "cpu_limit": "2",
    "pids_limit": 512,
    "tmpfs_size": "512m",
    "selinux_relabel": "auto",
    "exec_timeout_sec": 900,
    "oracle_timeout_sec": 300
  },
  "harnesses": {
    "claude": {
      "name": "claude",
      "binary": "claude",
      "container_binary": "claude",
      "max_concurrency": 2,
      "risk_acked": true
    }
  }
}
```

Key settings:

- `sandbox.runtime`: `"auto"` (prefers `podman`, falls back to `docker`), `"podman"`, or `"docker"`.
- `sandbox.default_image`: Global default OCI image tag used whenever neither `plan.star` nor `sandbox.repo_images` specifies one.
- `sandbox.repo_images`: Map of absolute host repository paths to repository-specific OCI image references.
- `sandbox.pull_policy`: `"never"` (default — inspect local images only and fail closed if absent) or `"missing"` (pull automatically when not present locally).
- `harnesses.<name>.container_binary`: Binary name or path inside the container image (defaults to the harness name; never inherits host absolute paths).
