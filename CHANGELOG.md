## [Omni Infra Provider Proxmox 5.2.2](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v5.2.2) (2026-12-19)

Security update of Go and its network libraries. Nothing else changes, and no configuration changes are required to upgrade from 5.2.1.

### Security

- Built with Go 1.27.5 instead of 1.27.4, and `golang.org/x/net` v0.64.0 instead of v0.63.0. This fixes six known vulnerabilities in code the provider uses: [GO-2026-7037](https://pkg.go.dev/vuln/GO-2026-7037), [GO-2026-7038](https://pkg.go.dev/vuln/GO-2026-7038), [GO-2026-7039](https://pkg.go.dev/vuln/GO-2026-7039), [GO-2026-7049](https://pkg.go.dev/vuln/GO-2026-7049), [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051) and [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052). `govulncheck` reports none after the update.

## [Omni Infra Provider Proxmox 5.2.1](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v5.2.1) (2026-12-19)

Fixes `advertised_subnets`, the `longhorn` profile and global DNS settings on clusters created with Talos 1.14 or newer, and adds a Helm chart for the provider, clean VM shutdown, predictable MAC addresses and ext4 data volumes. No configuration changes are required to upgrade from 5.2.0.

### Upgrade notes

- **Machines already created on a Talos 1.14+ cluster** with `advertised_subnets`, `dns_servers`, `dns_search_domains` or the `longhorn` profile keep the config patch of the version that created them, which Talos rejects. Upgrading does not rewrite it: replace those machines.
- **Longhorn on clusters created with Talos 1.14 or newer** must be installed with `defaultSettings.defaultDataPath=/var/mnt/longhorn`. That config format has no equivalent of the kubelet mount the profile used to map Longhorn's default path to the data disk. The provider logs a warning when it applies.
- VMs are now asked to shut down before they are deleted, which can delay each deletion by up to 30 seconds. `deprovision.shutdownTimeout: 0s` restores the immediate stop.
- New VMs get MAC addresses derived from their machine request (`02:...`) instead of random ones. Existing VMs keep theirs; `deterministic_mac: false` in the Machine Class restores the old behaviour.

### Features

- Helm chart for the provider in `deploy/helm/omni-infra-provider-proxmox`.
- Clean guest shutdown before a VM is deleted, with a fallback to a hard stop (`deprovision.shutdownTimeout`).
- MAC addresses that stay the same when provisioning a machine is retried (`deterministic_mac`).
- `filesystem: ext4` (or `xfs`, the default) for data disks with a `volume_name`.
- A warning in the log that names the Machine Class fields the provider does not know, such as misspelled ones, which are ignored.

### Fixes

- `advertised_subnets`, the `longhorn` workload profile and `dns_servers` / `dns_search_domains` produced machine config that Talos rejects on clusters created with Talos 1.14 or newer ("already set in v1alpha1 config"), so the configuration of those machines could not be applied. The provider now writes the format of the Talos version the cluster was created with. It reads that version with the Operator key; without the key it assumes the machine's own Talos version, which is only wrong for clusters created with 1.13 or older and upgraded since.

The Helm chart is adapted from bearbinary/omni-infra-provider-truenas (MIT License).

## [Omni Infra Provider Proxmox 5.2.0](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v5.2.0) (2026-12-16)

Adds health checks and metrics, a singleton lease, capacity checks, cleanup, automatic recovery, supply-chain checks and an experimental autoscaler, and fixes scaling a machine pool down. No configuration changes are required to upgrade from 5.1.0: every new feature is off, report-only or permissive by default.

### Upgrade notes

- New VMs get an extra Proxmox tag, `omni-provider.<provider id>`, which identifies VMs this provider owns. Existing VMs keep their tags.
- The provider now listens on `:8081` for `/healthz`, `/readyz` and `/metrics`. Set `--health-listen-address ""` to turn it off.
- Only one instance per provider ID works at a time. A second instance now waits as standby instead of provisioning in parallel; `--singleton-enabled=false` restores the old behaviour.

### Features

- Health, readiness and Prometheus metrics endpoints, with a Grafana dashboard and alert rules in `deploy/observability`.
- Singleton lease in Omni with automatic standby takeover.
- Free-memory check when placing VMs (`capacity.mode`: `warn`, `prefer`, `enforce`; optional `memoryOvercommitRatio`), and a clear error when a node is out of memory to start a VM.
- Periodic report, and optional deletion, of unused Talos ISOs and orphan VMs (`cleanup`).
- Automatic restart of stopped VMs and replacement of machines whose VM keeps failing or disappeared (`autoReplace`).
- `advertised_subnets` provider data pins the kubelet node IP and, on control planes, etcd advertised addresses.
- `longhorn` workload profile.
- Talos extension allowlist and ISO SHA-256 pinning (`security`); container images are now signed with cosign and ship an SBOM and provenance.
- Experimental `autoscaler` subcommand implementing the Cluster Autoscaler external-gRPC API (scale-up only), with a Helm chart. See `docs/autoscaler.md`.

Several of these features are adapted from bearbinary/omni-infra-provider-truenas (MIT License).

### Fixes

- Scaling a machine pool down (for example to 0) no longer gets undone when a rolling replacement had left its `rolling-replace-target-size` annotation on the MachineSet: the provider used to set the count back to the rollout's size, so the machines were never removed. A size change made by someone else now ends the rollout and is kept. The provider also records the count it set (`rolling-replace-expected-size`) to tell the two apart.
- No rollout strategy replaces machines while Omni is scaling the set down; `recreate` could previously delete MachineRequests of nodes Omni was still draining.

## [Omni Infra Provider Proxmox 5.1.0](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v5.1.0) (2026-12-01)

Ports upstream v0.4.0 and the configuration change that followed it. No configuration changes are required to upgrade from 5.0.0.

### Features

- Read Proxmox connection settings that the config file leaves empty from `PROXMOX_URL`, `PROXMOX_USERNAME`, `PROXMOX_PASSWORD`, `PROXMOX_REALM`, `PROXMOX_TOKEN_ID`, `PROXMOX_TOKEN_SECRET` and `PROXMOX_INSECURE_SKIP_VERIFY`. `--config-file` is optional when the environment provides everything.
- Values in the file take precedence. When the file already picks an authentication method, only that method is completed from the environment. `nodeGroups`, `minVMID` and `maxVMID` are only read from the file; unknown fields are still rejected.

### Dependencies

- Omni client v1.14.1, Talos machinery v1.15.0-beta.1, Go 1.27.4.

## [Omni Infra Provider Proxmox 5.0.0](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v5.0.0) (2026-12-01)

### Upgrade notes

- Rollouts are on by default: `--machineset-sync-interval` now defaults to `30s` (was `0`) and `--machineset-update-strategy` to `rolling`, which replaces outdated VMs and deletes their disks. Use `--machineset-update-strategy on-delete` to keep the 4.1.x behaviour (class changes only reach new machines), `in-place` to keep the opt-in live updates of 4.1.x, or `--machineset-sync-interval 0` to turn reconciliation off.
- Rollouts need an Omni service account with the Operator role (`omnictl serviceaccount create proxmox-rollouts --role=Operator`), passed as `OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY` or `--omni-rollout-service-account-key`. The infrastructure provider key cannot read MachineSets, Machine Classes or MachineRequestSets; without the second key the provider logs a warning and leaves existing VMs untouched.
- Classes that enable HA need `Sys.Console` on `/` for the Proxmox user, and for the token when privilege separation is enabled.
- Global `dns_servers` / `dns_search_domains` now override DHCP-provided resolvers on new and replaced machines.

### Features

- Roll out Machine Class and MachineSet changes to existing VMs with the `rolling`, `recreate`, `in-place` or `on-delete` strategy. Configure it per class in the new Node Rollout section (`rollout.strategy`, `max_surge`, `max_unavailable`, `wait_for_ready`, `in_place_fallback`) or per MachineSet with `proxmox.omni.siderolabs.io/rollout-*` annotations.
- Rolling replacement waits until the replacement has joined the cluster and is Ready before removing the outdated machine. Control plane MachineSets always create replacements first. Editing only rollout settings does not replace machines.
- Apply global `dns_servers` / `dns_search_domains` as a Talos machine config patch as well, so they take effect on DHCP interfaces.

### Fixes

- Detect Machine Class / MachineSet changes from the MachineRequestSet, since Omni never rewrites existing MachineRequests. In-place updates apply that data instead of the stale request data.
- The `in-place` strategy no longer replaces machines when a change cannot be applied to a running VM (for example shrinking a disk). The VMs are left untouched and the rejection is logged once per change. Set `rollout.in_place_fallback: rolling` (or the `proxmox.omni.siderolabs.io/rollout-in-place-fallback` annotation) to replace them instead.
- Check `Sys.Console` on `/` before creating a VM whose class enables HA, so a missing privilege fails the request before any VM exists instead of leaving a running VM retrying HA registration.
- Serialize updates and teardown of the same machine and release a reserved VMID when VM creation fails.
- Explain in the form help that Start at Boot, Ballooning Device and VirtIO RNG show unchecked while defaulting to on, and that `0` for HA restart/relocate limits must be set in YAML.

## [Omni Infra Provider Proxmox 4.1.11](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.11)

- Verify the VM identity before starting, updating or destroying it. Check that creation has finished and the VMID is free before completing teardown of an absent VM.
- Preserve unmanaged devices during updates. Reject slot collisions, disk shrink requests and changes to the storage of existing disks before applying VM changes.
- Check disk and ISO storage on each candidate node, including automatic placement. Keep track of the storage holding the installation ISO across retries and provider restarts.
- Check template volume locality before choosing a target for a clone. Reserve IPs for all interfaces together so a failed request does not occupy another VM's address.
- Fix linked clones, reject ambiguous template names and report invalid hardware settings instead of silently ignoring them. Keep generated Omni credentials out of integration script traces.
- Upgrade note: an old VM without a verifiable UUID or an interrupted clone from an earlier release may need manual identity verification.

## [Omni Infra Provider Proxmox 4.1.10](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.10)

- Fix Secure Boot VMs stopping at the firmware's `Access Denied` screen: create the EFI disk without Proxmox's pre-enrolled keys, allowing the signed Talos ISO to enroll its own keys on first boot.
- Keep Secure Boot media selection and separate signed/unsigned ISO cache keys. Exercise SDK media resolution, Proxmox download requests and VM creation with a boot disk and an additional disk.
- Explain Secure Boot, template inheritance and recovery of never-booted VMs in the field help and documentation. Existing EFI/TPM state is not reset automatically.

## [Omni Infra Provider Proxmox 4.1.9](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.9)

- Unblock VM destruction when a token can delete VMs but lacks `Datastore.Allocate` to remove the private NoCloud ISO. Perform bounded ISO cleanup separately and report any remaining ISO without blocking VM/disk deletion.
- Delete VMs with `purge=1` and `destroy-unreferenced-disks=1`, including all VM-owned disks on enabled storages and associated configuration references. Let Proxmox purge replication jobs as part of deletion.
- Preserve shared installation media and other VMs' images. Add operation/VM context to deletion errors and retain the request and machine state when deletion fails or returns no task.
- Reproduce the ISO permission failure, verify disk-deletion parameters, and exercise failed deletion and successful retries through the Omni SDK controller. Document the separate VM and ISO cleanup permissions.

## [Omni Infra Provider Proxmox 4.1.8](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.8)

- Fix provisioning failing at `recordProviderData` after the VM has started: store applied configuration in the provider's Machine spec, since Omni rejects multiline YAML in annotations.
- Use the same storage for existing-machine adoption and live updates, preserve the resource owner when writing state, and retain reads of legacy annotations for update validation.
- Verify recovery from the failed provisioning checkpoint through the Omni SDK controller without creating or restarting VMs. Cover Omni metadata validation, long configurations, explicit false values, protobuf persistence and live-update state writes.
- Retain the editor keepalive and PCI/USB discovery from previous releases; no Omni changes are required.

## [Omni Infra Provider Proxmox 4.1.7](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.7)

- Emit a provider metadata heartbeat every 30 seconds to mitigate idle browser connection closures that reset unsaved Machine Class edits in hosted Omni.
- Keep the schema and inventory fixed; the heartbeat does not write Machine Classes or modify VMs. Add `--editor-keepalive-interval`, with `0` to disable.
- Bound heartbeat requests, retry after errors, stop cleanly, and avoid creating incomplete or resurrecting deleted provider statuses.
- Reproduce draft loss on a real connection closure and in the full original Omni editor. Verify repeated metadata events preserve unsaved CPU/disk changes, focus and the existing controls.
- Document the remaining limitation: real outages, manual reloads and session expiry still require draft protection in Omni itself.

## [Omni Infra Provider Proxmox 4.1.6](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.6)

- Populate PCI/USB selectors from per-node hardware inventory as well as cluster Resource Mappings; display device names, nodes and addresses.
- Use stable USB port paths and exclude hubs and incomplete entries. Preserve named mappings when physical inventory is unavailable.
- Support node-bound physical passthrough with host options; validate placement, duplicates, live inventory and target-node compatibility before applying changes.
- Remove Resource Affinity from the form while retaining existing YAML data.
- Verify device discovery through simulated Proxmox APIs and selection, clearing and remounting with the original Omni renderer. Document inventory permissions and Proxmox's root-only direct-passthrough restriction.

## [Omni Infra Provider Proxmox 4.1.5](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.5)

- Initialize each new Additional Disk with a 20 GiB size in stock Omni; accept omitted, null and zero sizes as the same backend default.
- Respect explicitly selected ISO or cleared provisioning mode when a template remains saved; preserve implicit cloning for legacy YAML with no mode.
- Require a template in clone mode during schema validation and reject changes to the effective mode during live updates.
- Verify adding/editing multiple disks and switching provisioning modes with the original Omni renderer. Document that conditional field visibility remains unsupported.

## [Omni Infra Provider Proxmox 4.1.4](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.4)

- Replace visible CEL storage expressions with the Storage selector; retain compatibility with saved YAML.
- Remove complete disk/NIC overrides, VM Firewall Options and Storage Replication from the form.
- Shorten Cores, Memory and Size labels; keep units and defaults in field help.
- Offer PCI/USB mappings associated with current nodes, show node availability in help, and avoid preselecting hardware.
- Validate target node, node group and common-host compatibility for all selected mappings; stock Omni still shows a global list of choices.
- Report mapping API errors and reject mappings associated only with removed nodes.
- Add reproducible synthetic-cluster tests using the original Omni renderer.

## [Omni Infra Provider Proxmox 4.1.3](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.3)

- Remove workload profiles, network bonds and "legacy format" labels from the form; retain compatibility with previously saved YAML.
- Add an empty first option to dropdowns so selections can be cleared and saved as an empty string. Remove visible `auto` options.
- Add Boot Disk and Primary NIC headings while preserving their original flat data fields.
- Organize advanced VM settings under separate headings without hiding saved configuration.
- Remove periodic schema publication. Dropdown topology is discovered once at startup; the previous refresh flag is accepted but ignored.
- Filter cleared list entries before applying HA rules, node affinity and security groups.
- Stop requiring a CEL expression for additional disks when direct or inherited storage selection is used.
- Verify the original Omni 1.13.3 renderer without patches. Document the independent watch-reconnection draft reset and unsupported collapsible sections.

## [Omni Infra Provider Proxmox 4.1.2](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.2)

- Restore flat Machine Class fields, existing boot disk/primary NIC controls and all advanced options in unmodified Omni.
- Avoid Omni 1.13.3 writing NaN/null for absent numeric fields; keep numeric limits in validation subschemas.
- Explain every workload profile and the meaning of blank/default fields.
- Build node choices only from current node inventory; discard obsolete mapping/group/storage references.
- Offer VM disk storage only when enabled, active and `images`-capable; reject container-only, inactive and disabled targets at provisioning time too.
- Preserve the last complete schema when node/storage discovery fails.
- Document hosted Omni limitations: provider schemas cannot add tabs, preselect ignored defaults or preserve browser drafts across page reloads.

## [Omni Infra Provider Proxmox 4.1.1](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/tree/v4.1.1) (2026-11-16)

### Usability

- Add a basic four-section Omni form and an optional advanced form with `--schema-mode advanced`.
- Preserve schema field order, validate connection settings early, and correct configuration examples.

### Reliability

- Persist IP allocations in Omni and check every VMID candidate before allocation.
- Preserve existing disks during clone retries and restrict Talos volume selectors to their intended disk.
- Normalize HA configuration, support explicit false values, and clear VM protection during provider teardown.
- Preserve administrator-owned firewall and replication rules, and retain the Cloud-Init cleanup tag.
- Disable live VM updates by default and reject unsupported updates instead of recording false success.

### Verification and publishing

- Add 23 regression and validation tests.
- Run tests with the race detector, static analysis, and both Linux architecture builds before publishing containers.
- Publish main builds as `edge`; stable version tags update `latest`.

## [Omni Infra Provider Proxmox 4.1.0](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v4.1.0) (2026-11-16)

- Group the Machine Class form into 10 Proxmox-style sections (General, OS & Provisioning, System & Hardware, CPU & Memory, Disks, Network, HA, Replication, Firewall, Passthrough). The grouped YAML is flattened by the provider, so flat classes keep working.
- Show the boot disk and data disks as one disk list.
- Stop `got null, want integer` warnings on optional number fields and use explicit `auto` / `none` dropdown options.
- Superseded: 4.1.1 to 4.1.5 went back to flat fields for compatibility with unmodified Omni. Grouped YAML is still accepted.

## [Omni Infra Provider Proxmox 4.0.0](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/tag/v4.0.0) (2026-11-16)

First release of this fork, based on upstream v0.3.0.

- Fill the Machine Class form with choices discovered from the Proxmox cluster: nodes, node groups, storages, bridges, SDN VNets, pools, PCI/USB mappings, templates, security groups, HA groups and rules, CPU models.
- Add node groups (`nodeGroups`) and VMID ranges (`minVMID` / `maxVMID`, `min_vmid` / `max_vmid`), template cloning, full hardware and firmware settings, a `disks` list with IOPS/MB/s limits and Talos volume mounts, NICs with static IPs, IP pools and bonds, HA rules, ZFS replication and VM firewall options.
- Apply Machine Class changes to existing VMs every 30 seconds (`--machineset-sync-interval`).
- Give up and delete a VM that fails to start 5 times, report the error of failed Proxmox tasks, and report provider health to Omni.
- Publish multi-arch images to `ghcr.io/cefiro-labs/omni-infra-provider-proxmox`.

# Upstream releases

The releases below were made by Sidero Labs before this fork. Upstream changes after them are listed in the fork release that ported them.

## [Omni Infra Provider Proxmox 0.3.0](https://github.com/siderolabs/omni-infra-provider-proxmox/releases/tag/v0.3.0) (2026-09-16)

Welcome to the v0.3.0 release of Omni Infra Provider Proxmox!



Please try out the release binaries and report any issues at
https://github.com/siderolabs/omni-infra-provider-proxmox/issues.

### Installation Media Through Omni

Previously, the provider built the image factory URL itself. This only worked as long as the downloads stayed anonymous.

Omni now resolves the installation media and returns a URL which the Proxmox node can download on its own. This way, an image factory that authenticates its downloads works as well.

The ISO is stored under a name which stays the same when the credentials are rotated, so rotating them does not leave an unused ISO behind on the node.


### USB Device Passthrough

Machines can now be provisioned with USB devices passed through from the Proxmox node. The devices are declared as Proxmox resource mappings.

Each device is assigned to a fixed USB slot, and can optionally use the USB 3 controller.


### Contributors

* Utku Ozdemir
* Artem Chernyshev
* Mitch Ross
* Oguz Kilcan

### Changes
<details><summary>5 commits</summary>
<p>

* [`fec0866`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/fec0866db8c8a2ef44886ff991d2d0c793c54e4c) test: run the integration tests against the enterprise image factory
* [`2276ac7`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/2276ac77fa817f40fab5d4201a6fefd9c3d8e6d4) chore: rekres
* [`7cefedd`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/7cefeddbf2145bc400e3b529e6d5dfe08c27194a) feat: resolve the ISO through Omni's installation media API
* [`d5ac04d`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/d5ac04dd8367bcc155e86fe1c1264f7e98281b79) feat: add USB device passthrough
* [`8b085a2`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/8b085a264265303f6d5605c719320380987aebe4) fix: improve checks for nodes removed bypassing the infra provider
</p>
</details>

### Dependency Changes

* **github.com/luthermonson/go-proxmox**         v0.7.1 -> v0.8.1
* **github.com/planetscale/vtprotobuf**          ba97887b0a25 -> 8ae5a48058df
* **github.com/siderolabs/omni/client**          582730ce940c -> b1341200b16d
* **github.com/siderolabs/talos/pkg/machinery**  v1.14.0-alpha.2 -> 322de8bf2974
* **github.com/stretchr/testify**                v1.11.1 -> v1.12.1
* **go.yaml.in/yaml/v4**                         v4.0.0-rc.6 -> 643e93b9c9be
* **google.golang.org/protobuf**                 f2248ac996af -> v1.36.12

Previous release can be found at [v0.2.0](https://github.com/siderolabs/omni-infra-provider-proxmox/releases/tag/v0.2.0)

## [Omni Infra Provider Proxmox 0.2.0](https://github.com/siderolabs/omni-infra-provider-proxmox/releases/tag/v0.2.0) (2026-07-23)

Welcome to the v0.2.0 release of Omni Infra Provider Proxmox!



Please try out the release binaries and report any issues at
https://github.com/siderolabs/omni-infra-provider-proxmox/issues.

### Firmware Display Options

Added options to control how machine firmware is displayed.


### Bug Fixes and Improvements

- Fixed the scheduler failing to release its reservation on deprovision.
- Fixed node selection clumping onto a single node and causing OOM on non-exclusive Proxmox clusters.
- Fixed ISO images not being re-downloaded when a prior download task failed.
- Various dependency updates, including go-proxmox.


### Proxmox HA Support

Machines can now be registered with Proxmox HA, with the provider managing HA resources and resource-affinity rules for provisioning and teardown, including tolerating Proxmox rejecting an infeasible affinity rule.


### Node Placement Strategies

Added configurable placement strategies for node selection when provisioning machines across a Proxmox cluster, declared as an enum in the provider schema.


### Add Versioning Support

The infra provider will now report its version to Omni.


### Contributors

* netshad0w
* Adrian Popescu
* Artem Chernyshev
* Edward Sammut Alessi
* Mitch Ross

### Changes
<details><summary>17 commits</summary>
<p>

* [`9510c5a`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/9510c5a55f9c24684ca9023720912c422e88949c) feat: rekres and add versioning
* [`fd21629`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/fd21629a87da0af2657613b137301c374d7c87d7) feat: add firmware display options
* [`1c6b3bf`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/1c6b3bfd0380b7cbacd25fe744c07803b4c253b8) feat: declare placement_strategy in provider schema as enum
* [`220dc87`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/220dc87bb08ba06b21622e4ad8df931cecdd0ee6) fix: defer placement_strategy parse and clamp memory math
* [`a1c1814`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/a1c1814a49cd0a2162ddfb0bd33f97a4a9d15a16) feat: add placement strategies for node selection
* [`1eadd18`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/1eadd18836e464d6db08903b13bdb5a2982dffca) fix: tolerate proxmox rejecting an infeasible resource-affinity rule
* [`92255ee`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/92255ee180ffc0eb52650327fad89a678053a360) refactor: drop redundant ha config validation
* [`e1b0959`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/e1b09594879deb15e2b213aa0afa1f377579f78e) test: add an HA-mode proxmox integration test pipeline
* [`6dcb57a`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/6dcb57af5b678908388461a81e8106dd64710878) feat: provision and tear down proxmox HA from the machine class
* [`559cf90`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/559cf9040fa3e53f8c8c2acf01f0e19a72214188) feat: add proxmox HA resource and affinity-rule manager
* [`3ce2684`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/3ce2684788bc802b429eaa5cdd22549e8163d74d) feat: add ha_registered field to the machine spec
* [`87a3a80`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/87a3a80393e9d82d98fd631b98f24fc67324b860) chore: bump go-proxmox to v0.7.1
* [`8bcce21`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/8bcce21731897b3dca78eba5962fc750cd42c0a3) fix: release scheduler reservation on deprovision
* [`346b9ec`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/346b9ec0922a586fba240573b2ea736544513f81) test: extract repeated node names and presize picked slice
* [`22bb362`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/22bb362286435bb4b1c0c9792141b9b4686fcf30) fix: stop clumping one node into OOM on non-exclusive pmx clusters
* [`4929213`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/4929213743fab2d6a9d72274f8f72381aac35284) fix: re-download the ISO image if detected that the task is failed
* [`ade698e`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/ade698e58055963b3892b67d5ff2ff4b6bd74fda) feat: bump dependencies
</p>
</details>

### Dependency Changes

* **github.com/cosi-project/runtime**            v1.14.1 -> v1.16.2
* **github.com/google/cel-go**                   v0.28.0 -> v0.28.1
* **github.com/luthermonson/go-proxmox**         v0.4.1 -> v0.7.1
* **github.com/siderolabs/omni/client**          v1.6.5 -> 582730ce940c
* **github.com/siderolabs/talos/pkg/machinery**  v1.13.0-beta.1 -> v1.14.0-alpha.2
* **go.uber.org/zap**                            v1.27.1 -> v1.28.0
* **go.yaml.in/yaml/v4**                         v4.0.0-rc.4 -> v4.0.0-rc.6

Previous release can be found at [v0.1.0](https://github.com/siderolabs/omni-infra-provider-proxmox/releases/tag/v0.1.0)

## [Omni Proxmox Infra Provider 0.1.0](https://github.com/siderolabs/omni-infra-provider-proxmox/releases/tag/v0.1.0) (2026-05-22)

Welcome to the v0.1.0 release of Omni Proxmox Infra Provider!



Please try out the release binaries and report any issues at
https://github.com/siderolabs/omni-infra-provider-proxmox/issues.

### Contributors

* Artem Chernyshev
* Arnold Mendez
* Brent
* CppBunny
* Mitch Ross
* Moritz Renker
* Tyler Ault
* netshad0w

### Changes
<details><summary>22 commits</summary>
<p>

* [`8e3dd5d`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/8e3dd5dabf7be48368a939b6b81fe0e7dad707ef) feat: configurable firewall on primary NIC via network_firewall
* [`eec4f31`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/eec4f319dcd3474729b2fba2524a145bf4080c79) feat: skip offline nodes during provisioning to prevent API errors
* [`23ace4a`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/23ace4a451567fda34b61de98eba1b3bfe93f680) feat: support vm tags and pool in machine class config
* [`144fd6c`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/144fd6c859825a33ae9ba125dffda12335418295) fix: deduplicate ISO uploads
* [`a4187e1`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/a4187e1e697d543e0dd194969d72fa6b64f14c36) test: add integration tests
* [`f5a527c`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/f5a527c2a86347907342847331f58e7968b1defb) chore: bump deps
* [`eb6f533`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/eb6f533257cbec905963bad6a80df6d83325ca6f) feat: add support for pcie mdev
* [`0d9fd58`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/0d9fd58da9ec9de75506938c755a03f4ade28ee8) feat: make provider automatically distribute VMs across nodes
* [`559954c`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/559954c759bd5b2cf319bcc0ac8c974bdb6621bb) feat: use nocloud images instead of metal
* [`e3a4a2f`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/e3a4a2f29c58f5d04845761c39fef5160b8a09cc) feat: build multiarch docker image for the provider
* [`fb8e4b2`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/fb8e4b28ef1a89d14822222cb40c1ace30e2e170) feat: honor node field in providerdata
* [`7058f00`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/7058f00a1daca77f0abc7e5e239a4e6993bdb8b1) feat: add advanced vm options
* [`5056bf8`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/5056bf8225d1e8e10cf89ecc1d8bb33d9573bd34) feat: install `qemu-guest-agent` on each machine created by provider
* [`f1daa55`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/f1daa556c693e258d3fd22da67fd0ac5810919e4) fix: use unique patch name for the hostname patches
* [`e7248ed`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/e7248ed49a700628b3120cc155039227eb118d49) chore: use machine request id as a hostname for the created nodes
* [`755fa1d`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/755fa1d1ca2ab0b45c4a5aa5eb959891d8058faf) fix: ignore not found machines during deprovisioning
* [`c71a31b`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/c71a31bff1c3406d45f9c9656c49a6d193d6aa41) feat(networking): allow customization of VM networking
* [`7e393fd`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/7e393fd1026f494976256e95eca0c005d73ecdb8) fix: bump Omni client library
* [`8cd7603`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/8cd76037d3484d732d03f83e86d88e99165a627a) fix: make `storage_selector` required
* [`b663c40`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/b663c40c207ecaeb4fee8f136c864f664710b682) docs: extend readme with reqs, docker compose, and setup helpers
* [`410ed22`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/410ed2289e2621eafc69d7c2a68ce14739ffc118) chore: rekres, bump deps
* [`da2f853`](https://github.com/siderolabs/omni-infra-provider-proxmox/commit/da2f8535996ce2db716ca414dda48bab9ffd243e) initial commit
</p>
</details>

### Dependency Changes

This release has no dependency changes

