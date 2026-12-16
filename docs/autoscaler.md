# Autoscaler (experimental)

> **Status: experimental. Scale-up only.**
> Annotation keys, flags and the chart may change between minor releases until the feature is promoted.
> Adapted from the autoscaler of [bearbinary/omni-infra-provider-truenas](https://github.com/bearbinary/omni-infra-provider-truenas) (MIT).

The provider binary has an `autoscaler` subcommand that implements the
[Cluster Autoscaler external-gRPC cloud provider](https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/cloudprovider/externalgrpc/README.md).
Run next to the upstream `cluster-autoscaler`, it turns pending-pod pressure into a higher machine count on Omni worker MachineSets.
Omni then creates MachineRequests and the provider creates the VMs, exactly as when you scale a MachineSet by hand.

Running the provider without the subcommand is unchanged.

## What it does

- Grows worker MachineSets whose MachineClass opts in with annotations, within the annotated min and max.
- Checks Proxmox free memory before each scale-up (the capacity gate) and refuses, or only warns, when the new VMs would not fit.
- Pauses a MachineSet while the provider is doing a rolling replacement of it (see [Rollouts](#interaction-with-rollouts)).

## What it does not do

- **Scale down.** The sidecar runs with `--scale-down-enabled=false`, and the gRPC server also refuses the scale-down calls.
- **Control planes.** MachineSets with the control-plane role are never node groups.
- **Scale from zero.** Cluster Autoscaler needs an existing node of the group as a template, so keep at least one machine (`autoscale-min` of 1 or more).
- **Several clusters per deployment.** Run one autoscaler per Omni cluster.
- **MachineSets with `size: unlimited`** or manual (non auto-provision) MachineClasses.
- **Keep cluster templates in charge of the size.** `omnictl cluster template sync` sets each MachineSet back to the size in the template, undoing scale-ups; manage autoscaled MachineSets without re-syncing their size, or raise it in the template too.

## Opt in a MachineClass

Add the annotations to an auto-provision MachineClass of this provider.
A class without both `autoscale-min` and `autoscale-max` is ignored.

| Annotation | Required | Default | Meaning |
| --- | --- | --- | --- |
| `proxmox.omni.siderolabs.io/autoscale-min` | yes | | Node group minimum, integer ≥ 0. |
| `proxmox.omni.siderolabs.io/autoscale-max` | yes | | Node group maximum, integer ≥ min. |
| `proxmox.omni.siderolabs.io/autoscale-capacity-gate` | no | `hard` | `hard` refuses a scale-up that fails the memory check, `soft` logs a warning and scales up anyway. |
| `proxmox.omni.siderolabs.io/autoscale-min-free-memory-gib` | no | `8` | Free memory, summed over the measured nodes, that must remain after the new VMs. `0` disables the memory check. |
| `proxmox.omni.siderolabs.io/autoscale-node-group` | no | | Measure capacity only on this node group from the provider config file (`proxmox.nodeGroups`). |
| `proxmox.omni.siderolabs.io/autoscale-nodes` | no | | Measure capacity only on these Proxmox nodes, comma-separated. Exclusive with `autoscale-node-group`. |

A MachineClass with invalid annotations or `provider_data` is skipped with a warning; the other node groups keep scaling.

```sh
omnictl get machineclasses proxmox-workers -o yaml > mc.yaml
# under metadata.annotations add:
#   proxmox.omni.siderolabs.io/autoscale-min: "2"
#   proxmox.omni.siderolabs.io/autoscale-max: "8"
omnictl apply -f mc.yaml
```

## Capacity gate

Before each scale-up the autoscaler reads `/nodes` from Proxmox and takes the free memory (`maxmem - mem`) of the online nodes.
The memory of one VM is the class's `memory` (4096 MiB when unset), read from `provider_data` the same way the provider reads it.

The scale-up is allowed when both hold:

1. every new VM fits on a single node, since a VM cannot span nodes;
2. the free memory of those nodes minus the new VMs stays at or above `autoscale-min-free-memory-gib`.

The nodes measured are, in order: `autoscale-nodes`, `autoscale-node-group`, the class's own `node`, the class's `node_group` when it is defined in the config file, else every online node.
A `node_group` that comes from Proxmox HA groups or SDN zones is not resolved by the autoscaler; set `autoscale-node-group` or `autoscale-nodes` to measure the right nodes.

If Proxmox cannot be queried, the scale-up is refused in both `hard` and `soft` mode.
`--capacity-gate=false` turns the gate off for the whole deployment, so the autoscaler then needs no Proxmox access.

This is a guard against queuing VMs Proxmox cannot start, not a reservation: placement is still decided by the provider when it provisions each VM.

## Interaction with rollouts

During a `rolling` rollout the provider raises a MachineSet's machine count above its target and stores the target in the `proxmox.omni.siderolabs.io/rolling-replace-target-size` annotation.
When the rollout finishes it sets the count back to that target.
A scale-up made in the meantime would be undone, so while the annotation is present the autoscaler reports the group with min = max = current size and refuses to grow it.
It checks again inside the update itself, so a rollout that starts after discovery is honored too.

## Deploy

Deploy into the workload cluster, one release per Omni cluster.

1. Create an Omni service account with the **Operator** role. The autoscaler reads MachineSets, MachineClasses, MachineSetNodes and ClusterMachineIdentities, and updates MachineSets; the infrastructure provider key cannot.

   ```sh
   omnictl serviceaccount create --role=Operator omni-autoscaler
   ```

2. For the capacity gate, use a Proxmox token that can read node status (`Sys.Audit`, see [Proxmox permissions](proxmox-permissions.md)). The provider's token works.

3. Install the chart:

   ```sh
   helm install omni-autoscaler deploy/helm/omni-autoscaler \
     --namespace kube-system \
     --set cluster.name=talos-home \
     --set omni.endpoint=https://example.omni.siderolabs.io \
     --set omni.serviceAccountKey="$OMNI_OPERATOR_KEY" \
     --set proxmox.url=https://pve.example.com:8006/api2/json \
     --set proxmox.tokenID='omni@pve!autoscaler' \
     --set proxmox.tokenSecret="$PROXMOX_TOKEN_SECRET"
   ```

   `omni.existingSecret` (key `OMNI_AUTOSCALER_SERVICE_ACCOUNT_KEY`) and `proxmox.existingSecret` (key `config.yaml`, a provider config file) keep secrets out of the values.

4. Bind the upstream cluster-autoscaler ClusterRole to the chart's ServiceAccount.
   The chart does not create RBAC; use the role from the
   [cluster-autoscaler chart](https://github.com/kubernetes/autoscaler/tree/master/charts/cluster-autoscaler) or your own.

The pod runs the provider image with the `autoscaler` subcommand, listening on `127.0.0.1:8086`, and the cluster-autoscaler sidecar dialing it over localhost.
Keep `replicas: 1`: writes use optimistic concurrency, so a second replica cannot corrupt a MachineSet, but it only adds API traffic.

## Flags

| Flag | Environment | Default |
| --- | --- | --- |
| `--cluster` | `OMNI_CLUSTER_NAME` | required |
| `--omni-api-endpoint` | `OMNI_ENDPOINT` | required |
| `--omni-service-account-key` | `OMNI_AUTOSCALER_SERVICE_ACCOUNT_KEY`, then `OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY` | required, Operator role |
| `--listen-address` | `AUTOSCALER_LISTEN_ADDRESS` | `:8086` |
| `--provider-id` | | `proxmox`; the provider's `--id` |
| `--config-file` | `PROXMOX_*` | provider config file, for the capacity gate |
| `--capacity-gate` | | `true` |
| `--insecure-skip-verify` | | `false`, for Omni |

## How Kubernetes nodes are matched

Cluster Autoscaler asks which node group a Kubernetes node belongs to.
The autoscaler finds the Omni ClusterMachineIdentity with that node name and the MachineSet of its machine.
It reports a group's instances by the `spec.providerID` Cluster Autoscaler sent for its nodes; nodes without a providerID are left out rather than reported under an ID that would never match, which would make Cluster Autoscaler count them as failed scale-ups.

## Troubleshooting

- `kubectl logs deploy/omni-autoscaler -c autoscaler` shows skipped MachineSets with the reason (`classification failed`).
- `capacity gate denied` lists the measured nodes and why; lower the reserve, narrow or widen the nodes, or use `soft`.
- `rolling replacement in progress` means a provider rollout holds the MachineSet; scaling resumes when it finishes.
- `PermissionDenied` from Omni means the key does not have the Operator role.
