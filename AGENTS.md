# AGENTS.md

Canonical shared guidance for coding assistants (Claude Code, Codex, etc.) working on this repository.
`CLAUDE.md` imports this file; maintain shared instructions here rather than keeping copies in both entrypoints.

## What this is

Extended community fork of [siderolabs/omni-infra-provider-proxmox](https://github.com/siderolabs/omni-infra-provider-proxmox), maintained by Cefiro Labs under the Mozilla Public License 2.0. It provisions and reconciles Talos Linux VMs on Proxmox VE from Sidero Omni Machine Classes while staying drop-in compatible with upstream Machine Classes (default provider ID `proxmox`).

## Layout

| Path | Responsibility |
|---|---|
| `cmd/omni-infra-provider-proxmox/` | Entry point, CLI flags, startup wiring |
| `internal/pkg/config/` | `config.yaml` + `PROXMOX_*` environment loading |
| `internal/pkg/provider/` | Provisioning, deprovisioning, rollouts, live updates, IP pools, HA, capacity, cleanup, auto-replace, Secure Boot, Omni form schema |
| `internal/pkg/provider/resources/` | COSI resources backed by protobuf (`api/`) |
| `internal/pkg/singleton/` | Distributed Omni lease ensuring one active instance per `--id` |
| `internal/pkg/autoscaler/` | Experimental Kubernetes Cluster Autoscaler bridge |
| `internal/pkg/observability/` | `/healthz`, `/readyz` and Prometheus `/metrics` (`:8081`) |
| `deploy/helm/` | Helm chart for Kubernetes deployments |
| `deploy/observability/` | Grafana dashboard and Prometheus alert rules |
| `docs/` | Permissions (`proxmox-permissions.md`), operations (`operations.md`), autoscaler (`autoscaler.md`) |

## Guardrails

- **Drop-in compatibility:** keep upstream Machine Class fields (`disk_size`, `storage_selector`, `network_bridge`, `additional_disks`, `additional_nics`, `pci_devices`, `usb_devices`, etc.) working.
- **Lifecycle safety:** never bypass VM identity (UUID) checks before updates or deletion, preserve unmanaged Proxmox devices, and never skip disk purge safety checks.
- **Commit policy (`.conform.yaml` & `AI_POLICY.md`):** use Conventional Commits (`docs:`, `chore:`, `perf:`, `refactor:`, `style:`, `test:`, `release:`, etc.) with a lowercase imperative header (≤ 89 chars, no trailing period), a non-empty commit body, DCO sign-off (`git commit -s`), and MPL-2.0 license headers on new `.go` files. Work on a branch and open a pull request against `main`.
- **Secrets:** never commit Proxmox tokens, Omni keys, `.secrets.yaml` plaintext, or real cluster credentials.

## Commands

```sh
go test ./...                                                      # unit tests
go test -race ./...                                                # race detector
go vet ./...                                                       # static checks
go build -o ./_out/omni-infra-provider-proxmox ./cmd/omni-infra-provider-proxmox
make lint                                                          # golangci-lint, gofumpt, govulncheck, markdownlint
```

Integration tests (`sudo -E make run-integration-test`) require a disposable Linux 6.8+ host with `/dev/kvm`, privileged Docker 26+, and `IMAGE_FACTORY_ENTERPRISE_STAGING_TOKEN`.

## How much to check

- Run the tests for what you changed once while working, and run `go test -race ./...` and `go vet ./...` (plus `make lint` when tooling is available) once on the finished tree. Don't benchmark, compare old and new, or re-run passing tests unless asked.
- Check as much as you need to for hard-to-reproduce bugs or risky changes. Risky here means: VM provisioning/deprovisioning (`provision.go`, `deprovision.go`), rollouts and live updates (`rolling_replace.go`, `reconcile_update.go`, `live_update.go`), IP allocations (`ip_allocations.go`), HA/replication (`ha/`), Secure Boot, singleton lease (`internal/pkg/singleton/`), and Proxmox API mutations.
- For performance work, measure first, fix the biggest bottleneck, keep a change only if it is clearly faster with all tests passing, and report before/after numbers.
- When working from screenshots, logs, Proxmox API docs or multiple specs, compare sources directly and call out anything that does not match up.
- Do independent thinking: check findings or objections from other agents, bots, audits or reviews against the code before acting, and don't stop work over an objection that doesn't hold. Keep key rules in this file rather than relying on another agent to relay them.
- Do what was asked. When requirements change midway, keep untouched parts and existing pass criteria intact unless explicitly changed. List other work you notice at the end and leave it alone.
- Before starting a non-trivial task, state in a sentence or two what you plan to do. Give a short update when starting a major part of the work, changing plan, or running something slow (race suite, container build, integration tests). At the end, call out what is still weak or what you could not check — always distinguish unit/mocked verification from a live Proxmox VE + Omni cluster.
