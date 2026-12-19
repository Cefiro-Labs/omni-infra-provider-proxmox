# Operating the provider

This page covers health checks, metrics, running more than one instance, and the optional
capacity, cleanup, recovery and supply-chain features. Every optional feature is off or
report-only by default, so upgrading changes nothing until you enable it.

Several of these features started from the design of
[bearbinary/omni-infra-provider-truenas](https://github.com/bearbinary/omni-infra-provider-truenas)
(MIT License); the files derived from its code say so in their headers.

## Health and metrics

The provider serves three endpoints on `--health-listen-address` (default `:8081`, env `HEALTH_LISTEN_ADDR`; empty disables them):

| Path | Meaning |
| --- | --- |
| `/healthz` | Liveness: always `200` while the process serves HTTP. Use it for restart probes. |
| `/readyz` | Readiness: `200` when the Proxmox API answers and this instance holds the singleton lease; `503` otherwise, and `503 starting` before the first check. The result comes from a background check every 5 s, so probes never hit Proxmox. Error details are logged, never returned. |
| `/metrics` | Prometheus metrics, prefixed `omni_proxmox_`. |

The endpoints have no authentication. Expose the port only to your monitoring network.
If the port is busy the provider logs the error and keeps provisioning.

Main metrics:

| Metric | Labels | Meaning |
| --- | --- | --- |
| `omni_proxmox_provider_info` | `version`, `provider_id` | Always 1 |
| `omni_proxmox_singleton_lease_held` | | 1 when this instance is active, 0 while standby |
| `omni_proxmox_provision_step_duration_seconds` | `step`, `result` (`ok`, `retry`, `error`) | Duration of each provision step run |
| `omni_proxmox_provision_errors_total` | `step`, `category` | Failures, by cause: `host_oom`, `capacity`, `permission`, `connection`, `timeout`, `config_invalid`, `image`, `storage`, `unknown` |
| `omni_proxmox_deprovisions_total`, `..._deprovision_duration_seconds` | `result` | VM deletions |
| `omni_proxmox_proxmox_api_requests_total`, `..._request_duration_seconds` | `method`, `code` | Every Proxmox API call (`code="error"` when no answer arrived) |
| `omni_proxmox_capacity_rejections_total` | `action` (`warn`, `reject`) | Placements where no node had enough free memory |
| `omni_proxmox_cleanup_candidates`, `omni_proxmox_cleanup_deleted_total` | `kind` (`iso`, `vm`) | Leftovers found and deleted |
| `omni_proxmox_auto_replacements_total` | `reason` (`stopped`, `missing`) | Machines replaced automatically |
| `omni_proxmox_health_check_failures_total` | | Failed readiness checks |

[`deploy/observability`](../deploy/observability) contains a Grafana dashboard
(`grafana-dashboard.json`, pick the Prometheus data source and the scrape job on import) and Prometheus
alert rules (`alerts.yaml`, which expect the scrape job to be named `omni-proxmox-provider`).

```sh
docker run ... -p 8081:8081 ghcr.io/cefiro-labs/omni-infra-provider-proxmox:<version> --config-file /config.yaml
```

## Running more than one instance

Two providers with the same `--id` would both provision the same MachineRequests and create
duplicate VMs. The provider therefore holds a lease in Omni: annotations on its own
`InfraProviderStatus` record the owning instance, a heartbeat and a fencing epoch.

- The first instance takes the lease and works. Others start, serve `/healthz`, report not ready and
  wait as standby (`omni_proxmox_singleton_lease_held 0`).
- The active instance renews the heartbeat every `--singleton-refresh-interval` (15 s). If it stops,
  a standby takes over once the heartbeat is older than `--singleton-stale-after` (45 s, at least
  twice the refresh interval).
- An instance that loses the lease (another took it, or Omni was unreachable for three refreshes)
  stops all its work and exits with an error, so your supervisor restarts it as a standby.
- On a clean shutdown the lease is released, so a standby takes over immediately.

`--singleton-enabled=false` (env `PROVIDER_SINGLETON_ENABLED=false`) turns this off; only do it when
you are sure a single instance runs.

## Running in Kubernetes

The chart in [`deploy/helm/omni-infra-provider-proxmox`](../deploy/helm/omni-infra-provider-proxmox) runs the provider as a Deployment.
Do not deploy it into a cluster that this same provider provisions: if that cluster breaks, nothing is left to repair it.

```sh
kubectl create namespace omni-proxmox
kubectl -n omni-proxmox create secret generic omni-key \
  --from-literal=OMNI_SERVICE_ACCOUNT_KEY=... --from-literal=OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY=...
kubectl -n omni-proxmox create secret generic proxmox-token \
  --from-literal=PROXMOX_TOKEN_ID='omni@pve!provider' --from-literal=PROXMOX_TOKEN_SECRET=...
helm install omni-proxmox deploy/helm/omni-infra-provider-proxmox -n omni-proxmox \
  --set omni.endpoint=https://<account>.omni.siderolabs.io \
  --set omni.existingSecret=omni-key --set proxmox.existingSecret=proxmox-token \
  --set config.proxmox.url=https://pve.example.com:8006/api2/json
```

- Everything under `config` becomes the provider's `config.yaml`. It is stored in a ConfigMap, so the
  chart refuses Proxmox passwords and token secrets there.
- Upgrades stop the old pod before starting the new one: a new instance is not ready until the old
  one releases the lease. With `replicas: 2` the second pod is a standby and shows as not ready.
- The pod needs no Kubernetes permissions; it only connects to Omni and Proxmox.

## Memory capacity

When the provider picks a node, it compares the VM's memory with each node's free memory, minus
memory reserved by VMs it is creating at that moment. Configure it in the config file:

```yaml
capacity:
  mode: warn                # warn (default) | prefer | enforce
  memoryOvercommitRatio: 0  # 0 disables; e.g. 1.5 = configured memory of running VMs + new VM <= 1.5 x RAM
```

- `warn` logs when the chosen node looks short of memory and counts it in
  `capacity_rejections_total{action="warn"}`; placement does not change.
- `prefer` skips nodes without room while another node has enough; if none has, it places as before.
- `enforce` refuses to place the VM and retries later, with a message naming the memory requested.
  A node pinned in the Machine Class is checked too.

When Proxmox cannot start a VM because the host is out of memory, the provisioning error names the
node, the VM and the memory it requested instead of the raw QEMU error.

## Deleting VMs

```yaml
deprovision:
  shutdownTimeout: 30s      # default; 0s stops the VM at once, otherwise between 1s and 10m
```

Before deleting a VM, the provider asks the guest to shut down, so that it can stop its pods and
unmount its volumes. If it is still running after `shutdownTimeout`, or cannot be asked at all, the VM
is stopped as if unplugged and deleted as usual: a hanging guest delays the deletion, it never blocks
it. This also applies to rolling replacements and to orphan VMs deleted by the cleanup.

## Cleanup of leftovers

```yaml
cleanup:
  interval: 1h              # 0 (default) disables; minimum 1m
  orphanGracePeriod: 30m
  isoMinAge: 24h
  deleteStaleISOs: false    # report only until enabled
  deleteOrphanVMs: false    # report only until enabled
```

Each pass first reads every MachineRequest and Machine of this provider from Omni; if anything
cannot be read, the pass does nothing.

- **Stale ISOs**: Talos ISOs the provider downloaded (named `<sha256>.iso`) on ISO storages of online
  nodes, that no VM config references, that no machine records, that were not used in the last 6 hours
  and that are older than `isoMinAge`. Other ISOs are never touched.
- **Orphan VMs**: VMs tagged `omni-provider.<provider id>` (added to every VM created from this
  version on) whose name matches no MachineRequest or Machine and whose VMID no machine records, for
  longer than `orphanGracePeriod`. Templates and VMs without the tag are never touched, so VMs created
  by earlier versions are never deleted. Deletion removes protection, shuts the VM down and purges it with
  its unreferenced disks.

Found items appear in `omni_proxmox_cleanup_candidates` and the log. Run report-only for a while,
review what it finds, then enable the delete flags. Each deletion checks the live state again first.

## Recovery of broken machines

```yaml
autoReplace:
  interval: 1m              # 0 (default) disables; minimum 10s
  maxRecoveries: 3          # starts before a replacement; negative = never replace
```

For every provisioned machine whose VM should be running:

- A VM seen stopped on two consecutive checks is started again, after checking it is still the same
  VM (VMID, node and SMBIOS UUID). After `maxRecoveries` starts without it staying up, the machine is replaced.
- A VM that disappeared from Proxmox is replaced after the same number of checks.
- Replacement removes the node from its MachineSet, like a rolling rollout, at most one machine per
  MachineSet per pass, and never while another machine of the set is not running. It needs the Operator
  key (`OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY`); without it the provider only starts stopped VMs and logs.
- Machines managed by Proxmox HA, on offline nodes, in a transitional state, or being changed by a
  rollout are skipped. A failure counter is forgotten after 15 minutes of steady running.

## Supply chain

```yaml
security:
  allowedExtensions:          # empty (default) allows every extension
    - siderolabs/intel-ucode
    - siderolabs/nvidia-*     # a trailing * matches by prefix
  verifyISOChecksums: false
```

- `allowedExtensions` rejects Machine Classes whose `talos_extensions` list anything else, before any
  VM is created. Extensions the provider adds itself (the QEMU guest agent and those of workload
  profiles) are always allowed.
- `verifyISOChecksums` downloads each new Talos ISO once to compute its SHA-256 (trust on first use),
  records it on the machine (`proxmox.omni.siderolabs.io/boot-iso-sha256`) so it survives restarts, and
  has Proxmox verify every later download of that ISO against it. Provisioning waits while the first
  hash is computed.

Container images are signed with [cosign](https://github.com/sigstore/cosign) keyless signing and
carry an SBOM and SLSA provenance attestation. Verify an image before deploying it:

```sh
cosign verify ghcr.io/cefiro-labs/omni-infra-provider-proxmox:<version> \
  --certificate-identity-regexp '^https://github.com/Cefiro-Labs/omni-infra-provider-proxmox/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
docker buildx imagetools inspect ghcr.io/cefiro-labs/omni-infra-provider-proxmox:<version> --format '{{ json .SBOM }}'
```

## VM tags

Every VM created from this version on carries the tag `omni-provider.<provider id>` (for the default
ID, `omni-provider.proxmox`) besides the tags of its Machine Class. Cleanup uses it to recognise VMs it
owns. Do not add it to VMs the provider did not create.
