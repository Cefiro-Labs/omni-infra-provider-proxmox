# Proxmox permissions

The provider talks to the Proxmox API as a regular user (for example `omni@pve`), usually through an API token. This page lists the privileges it needs, why each one is needed, and which ones you can leave out if you do not use a feature.

Every entry was checked against the Proxmox API permission checks (`qemu-server`, `pve-storage`, `pve-manager`, `pve-ha-manager`, `pve-network`) for Proxmox VE 8 and 9.

## Recommended role

Create one role and grant it on `/` with propagation. Several privileges (`Sys.Console`, `Sys.Modify`, `Sys.Audit`) are only checked on `/`, so a narrower path would not work for them.

```sh
pveum role add OmniProvider -privs "\
Datastore.Allocate,Datastore.AllocateSpace,Datastore.AllocateTemplate,Datastore.Audit,\
Mapping.Audit,Mapping.Use,\
Pool.Allocate,Pool.Audit,\
SDN.Audit,SDN.Use,\
Sys.Audit,Sys.Console,Sys.Modify,\
VM.Allocate,VM.Audit,VM.Clone,VM.Migrate,VM.PowerMgmt,VM.Replicate,\
VM.Config.CDROM,VM.Config.CPU,VM.Config.Disk,VM.Config.HWType,VM.Config.Memory,VM.Config.Network,VM.Config.Options"

pveum user add omni@pve
pveum aclmod / -user omni@pve -role OmniProvider

# API token with privilege separation: the token needs its own ACL, and the
# effective privileges are the intersection of the user's and the token's.
pveum user token add omni@pve provider --privsep 1
pveum aclmod / -token 'omni@pve!provider' -role OmniProvider
```

To align an existing role with this list, replace its privileges (without `--append`, `role modify` replaces the whole list):

```sh
pveum role modify <role> -privs "<same list as above>"
```

## What each privilege is for

### Always needed

| Privilege | Used for |
| --- | --- |
| `VM.Allocate` | Create VMs (`POST /nodes/{node}/qemu`), and delete them with `purge=1` and `destroy-unreferenced-disks=1`. |
| `VM.Audit` | Read VM config/status, list cluster resources, read existing firewall rules. |
| `VM.PowerMgmt` | Start and stop VMs. |
| `VM.Config.CPU` | `cores`, `sockets`, `cpu`, `cpulimit`, `cpuunits`, `numa`. |
| `VM.Config.Memory` | `memory`, `balloon`. |
| `VM.Config.Disk` | System and data disks, `efidisk0`, `tpmstate0`, `boot`, disk resize and unlink. |
| `VM.Config.CDROM` | Attach the Talos ISO and the private NoCloud `user-data-<vmid>.iso` as CD-ROMs. |
| `VM.Config.Network` | `netN` interfaces, VM firewall options and rules. |
| `VM.Config.HWType` | `machine`, `scsihw`, `vga`, `smbios1`, `serial0`, `rng0`, `watchdog`, and PCI/USB devices. |
| `VM.Config.Options` | `name`, `description`, `tags`, `agent`, `onboot`, `bios`, `protection`, `startup`. |
| `Datastore.Audit` | List storages and their content (ISO lookup). |
| `Datastore.AllocateSpace` | Allocate VM disks on the target storages. |
| `Datastore.AllocateTemplate` | Download the Talos ISO (`download-url`) and upload the NoCloud ISO (`upload`). |
| `Datastore.Allocate` | Delete the private NoCloud ISO when a VM is destroyed. Without it the VM is still deleted, but the ISO is left behind. |
| `Sys.Audit` | Node status and network list, HA groups/rules, PCI inventory, custom CPU models; also required, together with `Sys.Modify`, by `download-url`. |
| `Sys.Modify` | `download-url` (Proxmox requires `Sys.Audit` + `Sys.Modify` on `/`, or `Sys.AccessNetwork` on the node), the `startup` option (set by default by the `control-plane` workload profile through `startup_order`), and the USB inventory (`/nodes/{node}/hardware/usb`). |
| `SDN.Use` | Attach NICs to any bridge or VNet. Proxmox checks it even for plain Linux bridges (`/sdn/zones/localnetwork/<bridge>`). |

### Needed per feature

| Privilege | Feature | Without it |
| --- | --- | --- |
| `Sys.Console` | HA (`ha.enabled`): create/update/delete HA resources and HA rules. | The provider refuses to create VMs of classes that enable HA. |
| `VM.Clone` | Cloning from a template (`template`). | Template clones fail. |
| `VM.Migrate` | Moving a VM when its `node`/`node_group` changes, and HA moves. | Those updates fail. |
| `VM.Replicate` | ZFS storage replication (`replication`). | Replication jobs cannot be created or removed. |
| `Pool.Audit`, `Pool.Allocate` | Proxmox pools (`pool`, `auto_create_pool`): list, create, add VMs, clean up empty pools. | Pool assignment fails. |
| `Mapping.Use` | Use PCI/USB resource mappings (and custom CPU models) in VM config. | Mapped devices cannot be attached. |
| `Mapping.Audit` | List mappings for the form. `Mapping.Use` already makes them visible, so this one is optional. | Nothing, if `Mapping.Use` is granted. |
| `SDN.Audit` | List SDN zones and VNets for the form, and resolve `node_group: sdn-<zone>`. | Zones/VNets are missing from the form and `sdn-<zone>` node groups do not resolve. |

`Sys.AccessNetwork` on `/nodes/<node>` can replace `Sys.Modify` for `download-url` only. `Sys.Modify` on `/` is still needed for `startup` and USB inventory, so the recommended role keeps it.

## Not needed

The provider never calls the APIs these privileges protect. You can remove them:

| Privilege | Why it is not needed |
| --- | --- |
| `VM.Backup` | No backups or restores. `purge=1` removes the VM from backup jobs without checking it. |
| `VM.Snapshot`, `VM.Snapshot.Rollback` | No snapshots. Template clones are full clones. |
| `VM.Console` | No VNC/serial console access. HA needs `Sys.Console`, which is a different privilege. |
| `VM.GuestAgent.*` (`Audit`, `FileRead`, `FileWrite`, `FileSystemMgmt`, `Unrestricted`) | The provider only enables the agent in the VM config (`agent`, covered by `VM.Config.Options`); it never sends agent commands. |
| `VM.Config.Cloudinit` | The NoCloud data is a regular ISO attached as a CD-ROM; the provider does not set `cicustom`, `ipconfigN` or other cloud-init options. |

## Limitations

- `hugepages` can only be set by `root@pam`: Proxmox rejects it for any other user, whatever the role (`only root can set 'hugepages' config`). Leave `hugepages` empty when the provider uses a regular user or token.
- Direct PCI/USB passthrough (by node and address, without a resource mapping) is also restricted to `root@pam`. Use resource mappings with `Mapping.Use`.
- If the datacenter restricts guest tags (`user-tag-access` other than `free`), setting tags needs `Sys.Modify` on `/`, which the recommended role already includes.
