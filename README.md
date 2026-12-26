<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/Cefiro-Labs/.github/main/profile/assets/mark-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="https://raw.githubusercontent.com/Cefiro-Labs/.github/main/profile/assets/mark-light.svg">
    <img src="https://raw.githubusercontent.com/Cefiro-Labs/.github/main/profile/assets/mark-light.svg" alt="Cefiro Labs logo" width="96" height="96">
  </picture>
  <br>Omni Infrastructure Provider for Proxmox
</h1>

<p align="center">
  Extended <a href="https://omni.siderolabs.com">Sidero Omni</a> infrastructure provider that provisions and manages Talos Linux VMs on Proxmox VE.
</p>

<p align="center">
  <a href="https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/actions/workflows/release-container.yaml"><img src="https://img.shields.io/github/actions/workflow/status/Cefiro-Labs/omni-infra-provider-proxmox/release-container.yaml?branch=main&style=flat&logo=githubactions&logoColor=white&label=CI" alt="CI"></a>
  <a href="https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/latest"><img src="https://img.shields.io/github/v/release/Cefiro-Labs/omni-infra-provider-proxmox?style=flat&logo=github&color=2563EB" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Cefiro-Labs/omni-infra-provider-proxmox?style=flat&color=0F766E" alt="License"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/Cefiro-Labs/omni-infra-provider-proxmox?style=flat&logo=go&logoColor=white&color=00ADD8" alt="Go version"></a>
  <img src="https://img.shields.io/badge/Proxmox%20VE-E57000?style=flat&logo=proxmox&logoColor=white" alt="Proxmox VE">
  <a href="https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/pkgs/container/omni-infra-provider-proxmox"><img src="https://img.shields.io/badge/GHCR-omni--infra--provider--proxmox-1D4ED8?style=flat&logo=docker&logoColor=white" alt="GHCR image"></a>
  <a href="deploy/helm/omni-infra-provider-proxmox"><img src="https://img.shields.io/badge/Helm-Chart-0F1689?style=flat&logo=helm&logoColor=white" alt="Helm Chart"></a>
</p>

<p align="center">
  <a href="#why-this-fork">Why this fork</a>
  ·
  <a href="#run-the-provider">Run</a>
  ·
  <a href="#create-a-machine-class">Machine Class</a>
  ·
  <a href="#operations">Operations</a>
  ·
  <a href="https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases/latest">Releases</a>
  ·
  <a href="#build-and-verify">Build</a>
  ·
  <a href="https://github.com/Cefiro-Labs">Cefiro Labs</a>
</p>

> [!NOTE]
> This is an extended community fork of [siderolabs/omni-infra-provider-proxmox](https://github.com/siderolabs/omni-infra-provider-proxmox), maintained by [Cefiro Labs](https://github.com/Cefiro-Labs). It is not affiliated with or supported by Sidero Labs.
>
> It tracks upstream and ports its changes (currently up to upstream v0.4.0), and adds a much larger VM configuration, a Machine Class form built from your cluster, and rollouts of class changes to existing machines.

An [Omni](https://omni.siderolabs.com) infrastructure provider that creates Talos Linux VMs on Proxmox VE from Omni Machine Classes, keeps them in line with their class, and deletes them when Omni no longer needs them.

## Why this fork

Upstream provisions a VM from the Talos ISO, with its storage chosen by a CEL expression and its network on DHCP.
Once a machine exists, changing its Machine Class only affects machines created afterwards.
This fork keeps that behaviour available and adds:

| Area | Upstream | This fork |
| --- | --- | --- |
| Machine Class form | Free-text fields and CEL storage expressions | Dropdowns filled from the cluster at startup: nodes, node groups, storages, bridges, SDN VNets, pools, templates, PCI/USB devices and mappings, security groups, CPU models |
| Changing a class | Only new machines get the change | Rollouts to existing VMs: `rolling` (zero downtime), `recreate`, `in-place` or `on-delete`, per class or per MachineSet |
| Provisioning | Talos ISO | Talos ISO or template clone (full or linked) |
| Networking | DHCP on bridges/VLANs | Static IPs, IP pools with persisted reservations, routes, DNS, bonds (including LACP), MTU, multiqueue, rate limits |
| Disks | Boot disk plus additional disks | Per-disk storage, bus and tuning, IOPS/MB/s limits, automatic Talos `UserVolumeConfig` mounts |
| Firmware | BIOS selection | UEFI with Secure Boot (signed ISO, keys enrolled on first boot), TPM, watchdog, RNG, serial console |
| Placement | Placement strategies | Plus node groups, node pinning, VMID ranges and storage checks on every candidate node |
| Availability | Proxmox HA | Plus HA node affinity and limits, ZFS storage replication, VM firewall and security groups, `Sys.Console` pre-check |
| Lifecycle safety | | VM identity (UUID) checks before updates and deletion, unmanaged devices preserved, full purge of VM disks on deletion |
| Images | | Multi-arch (`amd64`, `arm64`) images on `ghcr.io/cefiro-labs`, with `X.Y.Z`, `X.Y`, `X` and `latest` tags |

It is a drop-in replacement: the default provider ID is still `proxmox`, and Machine Classes written for upstream (`disk_size`, `storage_selector`, `network_bridge`, `additional_disks`, `additional_nics`, `pci_devices`, `usb_devices`, …) keep working.

Releases and upgrade notes are on the [releases page](https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/releases) and in [CHANGELOG.md](CHANGELOG.md).
Read the notes of 5.0.0 before upgrading from 4.x: it turns on rollouts by default.

## Run the provider

You need a Proxmox cluster, an Omni **infrastructure provider key**, and connectivity from the provider to both APIs.
Use a Proxmox API token or a username/password pair, with permission to manage the requested VMs, storage, pools, and optional HA resources.
See [Proxmox permissions](docs/proxmox-permissions.md) for the recommended role, the `pveum` commands to create it, and which privileges each feature needs.

Create `config.yaml`:

```yaml
proxmox:
  url: https://pve.example.com:8006/api2/json
  tokenID: provider@pve!omni
  tokenSecret: REPLACE_ME
  # Optional allocation range:
  minVMID: 5000
  maxVMID: 5999
  # Optional node groups:
  nodeGroups:
    rack-a: [pve1, pve2]
```

For password authentication, replace `tokenID` and `tokenSecret` with `username`, `password`, and `realm` (for example, `pam`).
Configure exactly one authentication method.
Certificate verification is enabled by default; `insecureSkipVerify: true` explicitly disables it for Proxmox.

Any connection setting the config file leaves empty is read from an environment variable, so secrets can stay out of the file.
A value set in the file takes precedence over the environment.
When the file already configures one authentication method, only that method is completed from the environment.
When the environment provides everything, `--config-file` can be omitted.
`nodeGroups`, `minVMID` and `maxVMID` are only read from the file.

| Config field         | Environment variable           |
| -------------------- | ------------------------------ |
| `url`                | `PROXMOX_URL`                  |
| `username`           | `PROXMOX_USERNAME`             |
| `password`           | `PROXMOX_PASSWORD`             |
| `realm`              | `PROXMOX_REALM`                |
| `tokenID`            | `PROXMOX_TOKEN_ID`             |
| `tokenSecret`        | `PROXMOX_TOKEN_SECRET`         |
| `insecureSkipVerify` | `PROXMOX_INSECURE_SKIP_VERIFY` |

Set `OMNI_ENDPOINT` and `OMNI_SERVICE_ACCOUNT_KEY` in your environment.
Despite its historical name, `OMNI_SERVICE_ACCOUNT_KEY` must contain an **infrastructure provider key**.

```sh
docker run -d --name omni-proxmox --restart unless-stopped \
  --mount type=bind,source="$(pwd)/config.yaml",target=/config.yaml,readonly \
  -e OMNI_ENDPOINT -e OMNI_SERVICE_ACCOUNT_KEY \
  ghcr.io/cefiro-labs/omni-infra-provider-proxmox:v5.2.2 \
  --config-file /config.yaml
```

Do not use `latest` to pin a production deployment.
To roll out Machine Class changes to existing VMs, also pass an Operator service account key; see [Rolling out Machine Class / MachineSet changes](#rolling-out-machine-class--machineset-changes).

Each release is published under several tags:

| Tag | Points to |
| --- | --- |
| `v5.2.2`, `5.2.2` | Exactly that release |
| `5.2` | The newest `5.2.x` patch release |
| `5` | The newest `5.x` release |
| `latest` | The newest stable release |
| `edge` | The newest build of `main` (not a release) |
| `main-<sha>` | One build of `main` |

Pin a full version in production; `5.2` picks up patch releases on the next pull.

To run the provider in Kubernetes, use the Helm chart in [deploy/helm/omni-infra-provider-proxmox](deploy/helm/omni-infra-provider-proxmox); see [Running in Kubernetes](docs/operations.md#running-in-kubernetes).

### Operations

The provider serves `/healthz`, `/readyz` and Prometheus `/metrics` on port `8081`, with a ready-made [Grafana dashboard and alert rules](deploy/observability).
A lease in Omni makes sure only one instance with the same `--id` works at a time; extra instances wait as hot standbys and take over within about 45 seconds.
Optional features, all off or report-only by default, are configured in the same `config.yaml`:

```yaml
capacity:
  mode: prefer              # warn (default) | prefer | enforce: free-memory check when placing VMs
cleanup:
  interval: 1h              # report unused Talos ISOs and orphan VMs
  deleteStaleISOs: false
  deleteOrphanVMs: false
autoReplace:
  interval: 1m              # restart stopped VMs, replace machines whose VM keeps failing or disappeared
security:
  allowedExtensions: [siderolabs/intel-ucode]
  verifyISOChecksums: true  # pin and verify the SHA-256 of every Talos ISO
deprovision:
  shutdownTimeout: 30s      # clean shutdown before a VM is deleted (on by default; 0s stops it at once)
```

Images are signed with cosign and ship an SBOM and provenance attestation.
See [Operating the provider](docs/operations.md) for every setting, the metrics, and how to verify an image.

## Create a Machine Class

In Omni, create an **Auto Provision** Machine Class and select the Proxmox provider.
For ordinary DHCP machines, the provider defaults to 2 cores, 4096 MB RAM, a 20 GB SCSI boot disk, and a VirtIO NIC on `vmbr0`.
You can leave Storage blank: the provider checks each candidate node for active VM disk and ISO storage before selecting it.
If you specify storage for a boot disk, additional disk or ISO, the same node must satisfy all selections.
Choose a network bridge that exists on the eligible nodes or constrain placement with a node/group.

The form uses flat fields so previously saved CPU, memory, boot disk and primary NIC values remain visible.
For a normal VM, use Boot Disk and Primary NIC. Additional Disks and Additional NICs append devices.
Grouped v4 YAML remains accepted by the provider, but the flat form cannot display values stored only inside those old groups; edit such manifests with `omnictl`.

```yaml
cores: 4
memory: 8192
disk_size: 40
storage: local-zfs
network_bridge: vmbr0
```

For YAML-only per-device tuning, `disks` and `nics` arrays replace the boot disk and primary NIC controls. These arrays are no longer shown in the form; edit classes that use them with `omnictl`:

```yaml
cores: 4
memory: 8192
disks:
  - storage: local-zfs
    size: 40
nics:
  - bridge: vmbr0
    vlan: 100
```

The first disk is the boot disk.
Later entries are data disks, assigned consecutive slots on their chosen bus (`scsi`, `virtio`, or `sata`).
Legacy fields such as `cores`, `memory`, `disk_size`, `storage_selector`, `network_bridge`, `additional_disks`, and `additional_nics` remain supported.
Field names use snake_case: `cores`, `disk_size`, and `storage_selector`, rather than `cpu`, `diskSize`, or `storageSelector`.
The provider ignores fields it does not know, and logs a warning naming them when it provisions a machine, so check its log after editing a class by hand.

For CLI usage, a Machine Class is an Omni resource:

```yaml
metadata:
  namespace: default
  type: MachineClasses.omni.sidero.dev
  id: proxmox-small
spec:
  auto_provision:
    provider_id: proxmox
    provider_data: |
      cores: 4
      memory: 8192
      disk_size: 40
      storage: local-zfs
      network_bridge: vmbr0
```

Apply it with `omnictl apply -f machine-class.yaml`, then select the class when configuring a cluster's machine sets.

## Destroying a cluster

When Omni tears down a MachineRequest, the provider shuts its VM down (or stops it if it is still running after 30 seconds, see [Deleting VMs](docs/operations.md#deleting-vms)), removes protection when needed, and asks Proxmox to delete it with `purge=1` and `destroy-unreferenced-disks=1`. This removes the VM's used/owned disks and matching unreferenced disks on enabled storages, and removes its references from backup/replication jobs and HA configuration. The provider waits for the deletion task to succeed before completing teardown; failed deletion stays pending for retry. The [Proxmox VM API](https://github.com/proxmox/qemu-server/blob/master/src/PVE/API2/Qemu.pm) requires `VM.Allocate` on `/vms/<vmid>` for deletion and `VM.PowerMgmt` to stop it.

The private `user-data-<vmid>.iso` needs the separate `Datastore.Allocate` privilege on its ISO storage (for example `/storage/local`), as specified by the [storage content API](https://github.com/proxmox/pve-storage/blob/master/src/PVE/API2/Storage/Content.pm). `Datastore.AllocateSpace` and `Datastore.AllocateTemplate` alone are insufficient. With privilege separation enabled, both the user and token must have the required privilege.

ISO cleanup is bounded to 30 seconds and cannot prevent VM/disk deletion. If it fails, the warning names the remaining volume, endpoint and permission. Only the attached private NoCloud ISO is targeted; shared Talos installation images and other VMs' images are preserved.
Versions before 4.1.9 could leave `user-data-<vmid>.iso` files behind; they are safe to delete once no VM with that VMID exists.

The provider does not change Proxmox ACLs: a deletion that fails for lack of permissions stays pending and is retried once the permission is granted.

## The Omni form and provider flags

Omni renders the Machine Class form from the schema the provider publishes. The notes below explain what that form can and cannot do.
The hosted Omni renderer generates its own layout and ignores provider-supplied tabs. It does not apply field defaults when opening the form, but does apply item-property defaults when adding an array item.
Boot Disk and Primary NIC have separate headings. Cores, Memory and Size use short labels; units and defaults are in their help text.
Every dropdown offers an empty first row to clear a selection; `auto` is no longer a visible option.
Workload profiles, network bonds, CEL storage expressions, complete-device overrides, VM Firewall Options, ZFS Storage Replication and Resource Affinity are no longer shown in the form. Existing YAML using these fields remains supported.
Storage is the only storage selector in the form. Choosing it takes precedence over a previously saved CEL rule; leaving it empty preserves that rule when one exists.
The current Omni renderer cannot collapse provider-defined sections.
Blank placement fields mean `auto`; omitted or zero CPU/RAM values use 2 cores and 4096 MiB. Saved nonzero values are displayed directly.
Because defaults are not applied on open, Start at Boot, Ballooning Device and VirtIO RNG look unchecked in a new form although they default to on. Leaving them untouched keeps them on; to turn one off, tick and untick it so the class saves `false`.
The editor also drops `0` from number fields, so `ha.max_restart: 0` and `ha.max_relocate: 0` must be set in YAML.
Numeric limits live in validation subschemas to avoid Omni 1.13.3 converting missing values to NaN/null on mount.
Adding an Additional Disk writes 20 into Size immediately. Existing disks with an omitted, null or zero size also use 20 GiB; a size is no longer required solely to accept that default.
Clone fields remain visible in both modes: the stock editor does not accept provider-defined visibility rules. Schema conditions validate a required template in clone mode, but cannot hide controls. Its variant selector replaces data when switching, so it is not used to hide saved settings.

Node choices come from the current `/nodes` inventory. Disk destinations require `enabled=1`, `active=1` and `images` in their per-node content list.
A `rootdir`-only storage supports containers, not VM disks, and is excluded. Stale references in config, HA or mappings do not create selectable nodes.
Dropdown choices are discovered and published once when the provider starts. Restart it to reflect topology changes; actual provisioning still checks current nodes and storage.
PCI Device and USB Device list named Resource Mappings plus physical devices discovered on current online nodes. Physical choices show `node/address (device name)`, with a vendor/product ID fallback when the API does not report a name. USB hubs and entries without a usable port are excluded; USB addresses use the bus and topology path, not the transient device number. Hardware is never preselected when adding a device.
Omni does not filter the visible choices when Target Node or Node Group changes. Conditional schema validation checks that the selected placement can provide every requested device on one common node; provisioning checks the current Proxmox API again.
Empty mapping lists can mean no mappings exist or the token cannot see them. Configure them in Proxmox Datacenter > Resource Mappings and grant the appropriate mapping permissions; see the [PCI API](https://github.com/proxmox/pve-manager/blob/master/PVE/API2/Cluster/Mapping/PCI.pm) and [USB API](https://github.com/proxmox/pve-manager/blob/master/PVE/API2/Cluster/Mapping/USB.pm). Restart the provider after changing the inventory or permissions.
Physical inventory requires `Sys.Audit` or `Sys.Modify` on `/` for [PCI](https://github.com/proxmox/pve-manager/blob/master/PVE/API2/Hardware/PCI.pm), and `Sys.Modify` on `/` for [USB](https://github.com/proxmox/pve-manager/blob/master/PVE/API2/Hardware/USB.pm). Inventory failures are logged per node and device type without hiding successfully discovered mappings or other device types.
Proxmox allows direct physical passthrough only with `root@pam` password authentication; API tokens must use a Resource Mapping, as enforced by its [VM permission checks](https://github.com/proxmox/qemu-server/blob/master/src/PVE/API2/Qemu.pm). The provider does not create mappings or change permissions automatically. Physical selections pin placement to their named node and are checked again before VM creation or updates; the schema also rejects combinations spanning different nodes.

The provider emits a metadata heartbeat every 30 seconds on its own `InfraProviderStatus`, which the editor already watches. This keeps otherwise idle browser connections active without changing the schema, rediscovering inventory, updating Machine Classes or touching VMs. The existing health heartbeat uses a separate resource that the editor does not watch. Set `--editor-keepalive-interval=0` to disable the new heartbeat.
Network outages, browser reloads and session expiry can still discard unsaved changes in hosted Omni, because the editor reloads the form when the watched class arrives again and the provider cannot see the browser's draft (`hack/test/omni-ui/machine-class-reconnect.spec.ts` reproduces it).
Save the class before reloading, or edit an exported manifest locally with `omnictl`; the provider never rewrites Machine Classes.

| Flag | Default | Purpose |
| --- | --- | --- |
| `--schema-mode` | `basic` | Compatibility flag; both values show the same form |
| `--schema-refresh-interval` | `0` | Accepted for old deployments; ignored. Schema is published only at startup |
| `--editor-keepalive-interval` | `30s` | Update a provider metadata timestamp to keep idle editor connections alive; `0` disables |
| `--machineset-sync-interval` | `30s` | How often existing VMs are compared with their MachineSet / Machine Class; `0` disables rollouts and in-place updates |
| `--machineset-update-strategy` | `rolling` | Default rollout strategy: `rolling`, `recreate`, `in-place` or `on-delete` |
| `--omni-rollout-service-account-key` | `OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY` | Omni service account key with the **Operator** role, required for rollouts (see below) |
| `--id` | `proxmox` | Infrastructure provider ID |
| `--config-file` | optional | Proxmox connection settings; empty settings are read from `PROXMOX_*` env vars |
| `--health-listen-address` | `:8081` (`HEALTH_LISTEN_ADDR`) | Address for `/healthz`, `/readyz` and `/metrics`; empty disables |
| `--singleton-enabled` | `true` (`PROVIDER_SINGLETON_ENABLED`) | Hold a lease so only one instance per provider ID works; others wait as standby |
| `--singleton-refresh-interval` | `15s` | Lease heartbeat interval |
| `--singleton-stale-after` | `45s` | Heartbeat age after which a standby takes over |

### Rolling out Machine Class / MachineSet changes

Omni copies the Machine Class provider data into the MachineSet's MachineRequestSet and creates **new** MachineRequests from it, but it never changes or replaces existing MachineRequests.
Replacing existing VMs after a Machine Class edit, or after switching a MachineSet to another class, is therefore done by this provider.

The infrastructure provider key cannot do it: Omni only lets it see MachineRequests and its own resources, so it cannot read MachineSets, Machine Classes or MachineRequestSets, nor scale a MachineSet.
Without a second key the provider cannot even see that a class changed, and existing VMs stay as they are (it logs an error explaining this).
Create an Omni service account with the Operator role and pass its key:

```sh
omnictl serviceaccount create proxmox-rollouts --role=Operator
export OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY=...   # add -e OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY to docker run
```

With `rolling` (the default) the provider raises the MachineSet count by `max_surge`, waits until each replacement has joined the cluster and is ready, then removes the outdated node from the MachineSet and restores the count; Omni then deletes the outdated MachineRequest and the provider deletes its VM.
With `recreate` the provider deletes outdated MachineRequests first and Omni immediately requests replacements; this causes downtime.
Control plane MachineSets always use create-before-destroy, because removing a single control plane node first would destroy etcd.
Rollouts temporarily change the MachineSet's machine count; a cluster template sync during a rollout may reset it.

Existing-VM reconciliation (`in-place`) compares the VM with the MachineRequestSet provider data, not with the MachineRequest, for the same reason.
The reconciler can apply supported host configuration changes and grow disks; CPU/memory changes can remain pending until a VM reboot.
Reducing a managed disk's requested size or changing its storage or storage selector is rejected before any VM change.
A rejected change leaves the VMs untouched and is logged once per change; it never replaces the machine unless `rollout.in_place_fallback: rolling` (or the `proxmox.omni.siderolabs.io/rollout-in-place-fallback` annotation) is set, in which case affected machines are replaced with a rolling replacement and their disks are deleted.
New disk slots can specify their own storage.
Guest networking, installation media/extensions, firmware, and Talos volume changes require reprovisioning and are rejected when an applied configuration snapshot is available.
The first observation of a legacy VM records a baseline without changing its hardware.
Review any requested device removal: reconciliation detaches secondary disks, NICs, PCI and USB devices only from slots declared in the previous applied configuration and removed from the new one.
Extra slots inherited from a template or added in Proxmox remain attached.
If a newly requested slot is already occupied, the provider stops before migrating the VM or changing any devices.
This also applies after a partial update if Proxmox attached a device but the provider never saved the new configuration.
Check the named slot and its volume ID or hardware identity in Proxmox.
Revert the conflicting request or arrange a vacant slot after preserving the existing device and its data; the provider will not assume ownership or delete it to retry.

### Autoscaling (experimental)

The `autoscaler` subcommand serves the Kubernetes Cluster Autoscaler external-gRPC API for one Omni cluster.
It grows worker MachineSets whose Machine Class carries the `proxmox.omni.siderolabs.io/autoscale-min` and `autoscale-max` annotations, after checking Proxmox free memory, and pauses a MachineSet while a rolling rollout holds it.
It is scale-up only and needs an Operator key; the provider itself is unchanged when the subcommand is not used.
See [docs/autoscaler.md](docs/autoscaler.md) and the Helm chart in [deploy/helm/omni-autoscaler](deploy/helm/omni-autoscaler).

## Advanced examples

The following snippets are **provider data**, not complete Machine Class manifests.

### Data disks and QoS

```yaml
scsihw: virtio-scsi-single
disks:
  - storage: local-lvm
    size: 40
  - storage: nvme-pool
    size: 500
    volume_name: ceph-data
    iops_read: 10000
    mbps_write: 500
    backup: false
    replicate: false
```

A data disk's `volume_name` creates a Talos `UserVolumeConfig` mounted at `/var/mnt/<name>`, matching that disk's serial.
Names use lowercase letters, digits and hyphens; names producing the same serial are rejected.
The volume is formatted as XFS; set `filesystem: ext4` next to `volume_name` for ext4. The filesystem of an existing machine cannot be changed, only that of new or replaced ones.
Set firmware, HA, disk tuning and Talos extensions explicitly. The QEMU guest-agent extension is always included.

### Longhorn nodes and pinned node addresses

```yaml
workload_profile: longhorn
disks:
  - storage: local-lvm
    size: 40
  - storage: nvme-pool
    size: 500
advertised_subnets: [10.10.0.0/24]
```

The `longhorn` profile applies the `storage-node` disk tuning, adds the `iscsi-tools` and `util-linux-tools` extensions, loads `iscsi_tcp`, and names the first data disk's Talos volume `longhorn`, mounted at `/var/mnt/longhorn`. It needs a data disk.
**Install Longhorn with `defaultSettings.defaultDataPath=/var/mnt/longhorn`.** On clusters created with Talos 1.13 or older the profile also binds that directory to Longhorn's default path, `/var/lib/longhorn`, but the Talos 1.14 config format has no equivalent: with the default path, replicas would be written to the system disk.
`advertised_subnets` makes the kubelet pick its node IP from these CIDRs and, on control planes, etcd advertise only addresses in them; use it when VMs have more than one network.

`advertised_subnets`, `dns_servers` and `dns_search_domains` are written in the config format of the Talos version **the cluster was created with**, because Talos 1.14 replaced these settings with separate documents and rejects the old ones.
The provider reads that version with the [Operator key](#rolling-out-machine-class--machineset-changes). Without the key it assumes the machine's own Talos version, which is wrong only for clusters created with 1.13 or older and upgraded since: there, set the key if you use `advertised_subnets` on control planes.

### Static addresses and pools

```yaml
nics:
  - bridge: vmbr0
    ip_pool: 10.10.100.50-10.10.100.99/24
    gateway4: 10.10.100.1
    mtu: 9000
```

Use a dedicated range excluding gateways, DHCP ranges, and manually assigned IPs.
Pool reservations are persisted in Omni before the VM starts and restored after a provider restart.
Overlapping pools share reservations within a provider process; separate provider IDs and external IPAM systems do not coordinate leases.
For DHCP reservations instead, note that a new VM's MAC addresses are derived from the provider ID, its machine request ID and the NIC's position (`02:...`), so provisioning retries do not change them. Set `mac_address` on a NIC to choose one, or `deterministic_mac: false` for addresses generated by Proxmox.
Subnet notation is also accepted, with a bounded candidate window; explicit ranges make the intended allocation limits clearer.

Global `dns_servers` and `dns_search_domains` are written to the NoCloud network config and also added as a Talos machine config patch (a `ResolverConfig` document, or `machine.network.nameservers` / `searchDomains` on clusters created with Talos 1.13 or older), because Talos prefers DHCP-provided resolvers over platform network config. The patch applies to every NIC, including DHCP ones; per-NIC and per-bond nameservers only reach the NoCloud config.

### HA, replication and hardware mappings

```yaml
ha:
  state: started
  resource_affinity: negative
  node_affinity_nodes: [pve1, pve2]
replication:
  enabled: true
  target_node: pve2
  schedule: '*/15'
pci_devices:
  - mapping: gpu-1
    pcie: true
    rombar: false
usb_devices:
  - mapping: zigbee-controller
    usb3: true
```

HA affinity rules require Proxmox VE 9+.
Registering HA resources requires the `Sys.Console` privilege on `/` (Proxmox checks it on `POST /cluster/ha/resources`); with privilege separation both the user and the token need it.
When a class enables HA, the provider checks this privilege before creating the VM and fails the request with a clear error instead of leaving a running VM without HA.
Storage replication requires suitable ZFS storage and another eligible node.
Provisioning requires one candidate node that provides every selected PCI/USB device or mapping.

### Secure Boot

Talos supports Secure Boot with a signed boot image and trusted keys in UEFI. It verifies the bootloader and operating system and can be combined with TPM-based disk encryption. Enabling TPM alone does not configure disk encryption.

For a new VM provisioned from ISO, set `bios: ovmf` and `secure_boot: true`. The provider requests the Secure Boot variant of the Talos NoCloud ISO and creates a persistent 4 MiB EFI disk with `pre-enrolled-keys=0`. This leaves the firmware in setup mode so the signed Talos ISO can automatically enroll its keys on first boot. Proxmox's pre-enrolled distribution/Microsoft keys do not trust Talos and cause `Access Denied — rejected probably by Secure Boot`. An unchecked Secure Boot option uses the regular ISO; the two variants have separate cache keys.

This fixes newly created EFI disks. Updating the provider or editing a Machine Class does not clear keys already stored in an existing EFI disk. For VMs that have **never booted or installed Talos**, recreate the failed machine through Omni after updating, or stop the VM and replace only its EFI disk with a fresh 4 MiB EFI disk on the same storage with **Pre-Enroll Keys unchecked**, keeping the signed Talos ISO and all OS/data disks. Changing only the `pre-enrolled-keys` flag on an existing volume does not erase its stored keys. Do not reset EFI/TPM state on an installed machine: its boot configuration or encrypted volumes may depend on it.

Clone mode preserves the template's firmware and enrolled keys, so the template must already be configured for Secure Boot. After boot, verify the actual guest state with `talosctl get securitystate` using the machine's connection credentials; the `pre-enrolled-keys` creation flag is not a report of the current guest Secure Boot state.

See the [Talos Secure Boot guide](https://docs.siderolabs.com/talos/v1.14/platform-specific-installations/bare-metal-platforms/secureboot) and [Talos Proxmox guide](https://docs.siderolabs.com/talos/v1.14/platform-specific-installations/virtualized-platforms/proxmox).

### Clone a template

```yaml
provisioning_mode: clone
template_vmid: '9000'
full_clone: true
disks:
  - storage: local-lvm
    size: 40
```

The template must already contain the intended Talos version, firmware, and extensions, and must support NoCloud configuration.
The configured boot bus must match the template.
Disk resizing grows the boot disk when needed; retries preserve existing disk volumes.
Linked clones (`full_clone: false`) inherit the template's disk storage. Leave the boot storage blank or select the template's storage; choose a full clone to copy the boot disk to a different destination.
If the template uses local storage, including for its EFI or TPM disk, provision the clone on the template's node.
Cloning to another node requires shared template volumes; a remote full clone also requires shared destination storage.
Selecting `iso` or clearing Provisioning Mode ignores saved template/clone settings without deleting them. For backward compatibility, YAML that omits `provisioning_mode` entirely and specifies `template_vmid` still clones. Changing the effective mode on an existing VM requires reprovisioning.

## Scheduling workloads on control planes

For Talos configurations using `KubeNodeConfig` (the default for new Talos 1.14+ configurations), add this Omni configuration patch to the control-plane machine set:

```yaml
apiVersion: v1alpha1
kind: KubeNodeConfig
taints:
  node-role.kubernetes.io/control-plane:
    $patch: delete
```

This removes the control-plane `NoSchedule` taint, allowing application pods to share those nodes with Kubernetes control-plane components. It does not force workloads onto them. Remove the old `cluster.allowSchedulingOnControlPlanes` setting from your patches when using this format: defining both causes `.cluster.allowSchedulingOnControlPlanes is already set in v1alpha1 config`. The provider does not set either option automatically. See the [Talos configuration guide](https://docs.siderolabs.com/talos/v1.14/deploy-and-manage-workloads/workloads-on-controlplane).

## Build and verify

Install the Go version required by `go.mod`, then run:

```sh
go test ./...
go test -race ./...
go vet ./...
go build -o ./_out/omni-infra-provider-proxmox ./cmd/omni-infra-provider-proxmox
```

Run a source build with the same environment variables and `--config-file config.yaml`.
Cross-compile using `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` or `GOARCH=arm64`.
The fork's container workflow now runs verification before publishing; main builds use `edge`, and stable release tags update the `X.Y`, `X` and `latest` aliases only when they are the newest version of that line (see `hack/ci/image-tags.sh`).

The full integration suite requires Linux 6.8+, `/dev/kvm`, privileged Docker 26+, and a staging image-factory token in `IMAGE_FACTORY_ENTERPRISE_STAGING_TOKEN`.
Run `sudo -E make run-integration-test` on a disposable test host.
See `hack/test/integration.sh` for the production-factory alternative and teardown behavior.

## Contributing

Issues and pull requests are welcome; see [AI_POLICY.md](AI_POLICY.md) for how AI-assisted contributions are handled.
Changes that also make sense upstream are best proposed to [siderolabs/omni-infra-provider-proxmox](https://github.com/siderolabs/omni-infra-provider-proxmox) as well.

## License

[Mozilla Public License 2.0](LICENSE), like upstream.
Some files contain code derived from [bearbinary/omni-infra-provider-truenas](https://github.com/bearbinary/omni-infra-provider-truenas) (MIT License, Copyright (c) Bear Binary); their headers say so.
