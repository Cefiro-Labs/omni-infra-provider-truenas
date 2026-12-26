# AGENTS.md

Canonical shared guidance for coding assistants (Claude Code, Codex, etc.) working on this repository.
`CLAUDE.md` imports this file; keep shared engineering rules here rather than maintaining separate copies.

For end-user deployment walkthroughs and operator setup steps, see [`AGENT.md`](AGENT.md).

## Project Overview

`omni-infra-provider-truenas` is a TrueNAS SCALE infrastructure provider for Sidero Labs Omni, maintained as a fork by Cefiro Labs of [bearbinary/omni-infra-provider-truenas](https://github.com/bearbinary/omni-infra-provider-truenas) (MIT License). The Go module path remains `github.com/bearbinary/omni-infra-provider-truenas` so changes can be exchanged with upstream. It provisions and manages Talos Linux VMs on TrueNAS SCALE via JSON-RPC 2.0 over WebSocket.

**Requires TrueNAS SCALE 25.04+ (Fangtooth).** The legacy REST v2.0 API and implicit Unix socket authentication are not supported.

## Prerequisites

- **Go 1.27.5+**
- **golangci-lint v2+** — must be built with the same major Go version (`brew upgrade golangci-lint` if you hit `unsupported version`).
- **betterleaks** — secret scanner, runs as a pre-push git hook and in CI (`brew install betterleaks`; config `.betterleaks.toml`, baseline `.betterleaks-baseline.json`).

Fastest path to a working env: `make dev-setup` (drives [jarvy](https://jarvy.dev) via `jarvy.toml`; `make dev-diff` previews, `make dev-doctor` diagnoses).

## Build & Test Commands

```bash
make build                      # Build binary to _out/
CASSETTE_MAX_AGE_DAYS=400 make test  # Run all unit tests (see docs/testing.md)
make test-v                     # Verbose tests
make test-stress                # Stress/concurrency tests (run in CI)
make test-integration           # Integration tests (requires TRUENAS_TEST_HOST + TRUENAS_TEST_API_KEY)
make lint                       # Run golangci-lint (requires v2+)
make lint-concurrency           # Concurrency linter (run in CI)
make scan                       # Scan for secrets with betterleaks (run in CI)
make image                      # Build Docker image
make generate                   # Regenerate protobuf from api/specs/specs.proto (CI fails if stale)
```

## How Much to Check

- Run the tests for what you changed once while working, and run `CASSETTE_MAX_AGE_DAYS=400 make test`, `make lint`, `make lint-concurrency`, and `make scan` once on the finished tree (plus `make test-stress` for concurrency/lifecycle changes). Don't benchmark, compare old and new, or re-run passing tests unless asked.
- Check as much as you need to for hard-to-reproduce bugs or risky changes. Risky here means: VM/zvol creation or deletion (`internal/provisioner/`, `internal/client/`), static IP pool allocations, GPU/PCI/USB passthrough, singleton lease handling (`internal/singleton/`), Talos config patches, and release/soak gates.
- For performance work, measure first, fix the biggest bottleneck, keep a change only if it is clearly faster with all tests passing, and report before/after numbers.
- When working from screenshots, logs, TrueNAS API schemas or multiple docs, compare sources directly and call out anything that does not match up.
- Do independent thinking: verify findings or objections from other agents, bots, audits or reviews against the code before acting, and don't stop work over an objection that doesn't hold. Keep key rules in this file rather than relying on another agent to relay them.
- Do what was asked. When requirements change midway, keep untouched parts and existing pass criteria intact unless explicitly changed. List other work you notice at the end and leave it alone.
- Before starting a non-trivial task, state in a sentence or two what you plan to do. Give a short update when starting a major part of the work, changing plan, or running something slow (Docker builds, integration or soak tests). At the end, call out what is still weak or what you could not check — always distinguish simulated TrueNAS tests from real hardware.

## Architecture

Uses the standard Omni VM provider pattern with `infra.NewProvider()` + `provision.Step`:

- **Entry point**: `cmd/omni-infra-provider-truenas/main.go` — env var config, builds the Omni client, acquires the singleton lease, registers via `infra.NewProvider()` with health check.
- **TrueNAS JSON-RPC client**: `internal/client/` — WebSocket (`wss://<host>/websocket`) JSON-RPC 2.0 with API key auth. VM CRUD, device attachment, storage operations.
- **Provisioner**: `internal/provisioner/` — 5 provision steps (`createSchematic`, `uploadISO`, `allocateIPs`, `createVM`, `healthCheck`) + `Deprovision()`.
- **Singleton lease**: `internal/singleton/` — distributed lease on `infra.ProviderStatus` annotations. Fail-fast on conflict; stale-heartbeat takeover after `PROVIDER_SINGLETON_STALE_AFTER` (default 45s). SDK has no built-in leader election.
- **COSI resources**: `internal/resources/machine.go` — Machine typed resource backed by protobuf `api/specs/specs.proto`.
- **Provider metadata**: `internal/resources/meta/meta.go` — `ProviderID = "truenas"`.

### Key SDK Packages

- `github.com/siderolabs/omni/client/pkg/infra` — Provider registration and lifecycle
- `github.com/siderolabs/omni/client/pkg/infra/provision` — Provision step framework
- `github.com/cosi-project/runtime` — COSI resource types

### Provision Flow

1. `createSchematic` — Generate Talos Image Factory schematic with `qemu-guest-agent` extension.
2. `uploadISO` — Download Talos nocloud ISO from Image Factory, upload to TrueNAS (SHA-256 dedup via `singleflight`).
3. `allocateIPs` — Reserve a static address from each `ip_pool` and store it on the Machine resource (separate step because Omni persists the resource when a step finishes).
4. `createVM` — Create zvol, VM, attach CDROM+DISK+NIC and host devices, emit config patches, start VM, poll for `RUNNING`.
5. `healthCheck` — Verify VM still exists on TrueNAS; reset state for re-provision if deleted externally.

### Configuration

All via environment variables (`.env` loaded automatically). Required in all deployments: `OMNI_ENDPOINT`, `OMNI_SERVICE_ACCOUNT_KEY`, `TRUENAS_HOST`, `TRUENAS_API_KEY`. Common defaults: `DEFAULT_POOL`, `DEFAULT_NETWORK_INTERFACE`. See `.env.example`.

## Documentation Map

- **`README.md`** — Project overview, badges, quick start, configuration reference, usage guide
- **`AGENT.md`** — Step-by-step setup guide for AI assistants walking users through deployment
- **`CONTRIBUTING.md`** — How to contribute
- **`SECURITY.md`** — Vulnerability disclosure policy
- **`CHANGELOG.md`** — Curated release history
- **`llms.txt`** — Structured plaintext for AI/LLM discoverability
- **`docs/architecture.md`** — Architecture with Mermaid diagrams
- **`docs/troubleshooting.md`** — Common startup, provisioning and debugging issues
- **`docs/testing.md`** — Unit, integration and E2E test setup
- **`docs/storage.md`** — Longhorn and NFS auto-storage
- **`docs/sizing.md`** — Control plane sizing, etcd fsync and ZFS/SLOG considerations
- **`docs/cni.md`** — Flannel, Cilium and Calico setup on Talos
- **`docs/networking.md`**, **`docs/static-ips.md`**, **`docs/passthrough.md`**, **`docs/node-rotation.md`**, **`docs/autoscaler.md`** — Networking, device passthrough and experimental subcommands
- **`docs/getting-started.md`** — Beginner tutorial from NAS to running Kubernetes cluster
- **`docs/upgrading.md`** — Version upgrade guide and breaking changes
- **`docs/release-testing.md`** — Pre-release validation and soak process (**required reading before promoting any pre-release to stable**)

## Release Process & Contribution Model

- Work on a branch and open pull requests against `main`; do not push directly to `main`. Problems that also exist upstream are best reported there. See [`CONTRIBUTING.md`](CONTRIBUTING.md).
- Releases are driven by `.github/workflows/release.yaml` on tag push:
  - **Stable** (`vX.Y.Z`): published as Latest release and tagged `:latest` and `:X.Y` in GHCR.
  - **Pre-release** (`vX.Y.Z-rc.N` / `-beta.N` / `-alpha.N`): marked prerelease and does not displace `:latest` or `:X.Y`.
  - Both require a matching `## [vX.Y.Z…]` entry in `CHANGELOG.md`, a signed tag once `.github/allowed_signers` lists a key, and explicit per-version push authorization from the user.
- This fork is **not** in the TrueNAS apps catalog (`truenas/apps`), which applies only to the upstream project.
