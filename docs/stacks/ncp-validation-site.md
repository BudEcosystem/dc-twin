# A DSX site for NCP validation — 2026-12-11

What a twin site needs so that NVIDIA's AI Cloud Validation suite
([`dsx-ai-factory/ai-cloud-validation`](https://github.com/dsx-ai-factory/ai-cloud-validation))
can run against a DSX OS site that GPU Foundry installs. It covers every suite except k8s and slurm.
It also gives the order in which to set that site up. Each phase ends at a gate: the suite rows
that should pass before the next phase starts.

Read on 2026-12-11 from this repository at `f73e212` and from ai-cloud-validation at `5deb274`;
phase 3 was re-read against ai-cloud-validation `b1cbcf3` (release 1.1.0).
Paths under `isvctl/` and `isvtest/` are the suite's. It was checked against Foundry's own analysis
of the same site, *The DSX twin site for NCP validation* (Foundry's `T1`–`T9` and steps 0–10 are
cited by those names).

## Scope

| In | Out |
|---|---|
| The suites in `isvctl/configs/suites/`: bare_metal, vm, network, security, storage, observability, control-plane, iam and image-registry | The k8s and slurm suites |
| x86 HGX servers with BlueField-3s, under KVM | — |
| GB300 NVL72, as its own track ([below](#the-gb300-track)), for the rows only a rack has | — |

**Rows a twin cannot pass,** whatever it builds: they run CUDA kernels or measure real silicon
([non-goals](../spec/01-overview.md#non-goals)).
- GPU stress, NCCL, training and NIM: BMAAS09–12, VMAAS12.
- The Launch Kit's bandwidth rows (SDN29: `ib_write_bw`, GPUDirect DMA-BUF), and any non-zero
  storage throughput or IOPS minimum (HSS02-01/02).

**Rows in the plan with no check yet.** VMAAS08-01 (vEGM), VMAAS11-01, VMAAS13-01 and VMAAS14-01
are approved in `docs/test-plan.yaml`, but `vm.yaml` at `5deb274` has no check for any of them.

**A Kubernetes cluster is still needed,** although the k8s suite is out. Some in-scope rows run in
one:
- storage: the CSI rows (K8S23-02 to 09, HSS03-08), and the mount, locking, coherency, listing and
  POSIX rows (HSS11-01/04, HSS14-02, HSS17-01/02, HSS07-02, DIR02-02);
- network: the IMEX ComputeDomain rows (SDN17-02, SDN18-02, SDN19-02) and the Launch Kit (SDN29).

## How the suite judges a site

Each suite is a contract. A provider's step scripts print JSON, and most checks read only that JSON
(`tests.<name>.passed`, counts, states, timings). Those rows pass on any site whose provider tells
the truth about it. The rest run commands on the machine over SSH (`nvidia-smi`, `lspci`, `ibstat`,
`ping`, `cloud-init status`) or in a Kubernetes cluster, so the twin's machines must answer them as
hardware would.

The suite has a NICo provider (`isvctl/configs/providers/nico/`) for bare_metal, network,
observability and control-plane. It covers ingestion, DPU health, governance, health, InfiniBand
keys, sanitisation, attestation, break-fix, VPCs and subnets. It leaves out the SSH lifecycle steps
and IMEX. The suite has storage overlays for VAST and Weka (`providers/vast/`, `providers/weka/`).
Foundry's harness (`test/ncp/foundry`) supplies the rest.

## Who supplies what

| Part | Whose |
|---|---|
| Machines, BMCs, DPUs, switches, cabling, the InfiniBand fabric and its UFM, NMX-C, storage systems, the link to NVIDIA's POP, the facility | The twin |
| The routes between the twin and the site cluster | The twin attaches them; Foundry's site values name the addresses |
| The site cluster (kind in a KVM guest on pnap) | Foundry |
| Everything in the dsx site type (OpenBao, Temporal, NICo at `02b92f18`, RMS, DPF, the DSX Exchange broker, Kea, the DSX adapter, `foundry-site`), installed by `foundryctl site install --type=dsx` | Foundry |
| The tenant-facing services: IAM, OIDC, MFA, KMS, audit logs, access keys, tenants, the image registry, the SDN API, telemetry delivery | Foundry |
| The harness | Foundry |

The twin runs no NICo of its own here. `compat/nico/run.sh` is not on this path.

## What the site needs

Each table gives the need, the rows that test it, and where this repository stands at `f73e212`.
**Missing** means nothing on `main` does it.

### Machines and GPUs (bare_metal, vm)

| Need | Rows | Twin |
|---|---|---|
| **Three x86 servers, each with a BlueField-3**: organisation A's bare-metal machine, A's DPU hypervisor for VMs, and organisation B's machine for isolation. A fourth lets two-machine checks run without a VM | every suite | `oem-supermicro/sys-821ge-tnhr-bf3` in `generic/hgx-8gpu`; `supermicro-nico-dpu` has one |
| **8 GPUs per bare-metal host**, seen by `nvidia-smi` and `lspci -d 10de:` (`expected_gpus: 8`, six times in `bare_metal.yaml`) | BMAAS08-01, the PCI bus check | The model has 8 GPUs per server. **Built** (D92, D93): each GPU a `dctwin-gpu` PCI function with the product's IDs (H100 SXM5 `10de:2330`) at the model's address and NUMA node, from the twin's patched QEMU; a tenant image with `scripts/gpu-overlay` (Mokka 0.5.0, NVIDIA's `nvidia-smi`, a stand-in `nvidia` driver) answers with the model's UUIDs and serials. Verified under KVM (`TestGPUGuestUnderKVM`). The distribution's QEMU presents none; NICo's scout image needs the layer too |
| **NVLink between them**: `nvidia-smi nvlink -s` with no inactive link, and `nvidia-smi topo -m` | BMAAS06-01 (NVLink) | Scale-up per server is modelled; the HGX baseboard's NVSwitch chips are not devices. Mokka in the GPU layer answers both (D93): no inactive link, `NV18` in `topo -m` |
| GPU driver, CUDA and container runtime visible in the host | driver info, container runtime | Driver version from Mokka's `nvidia-smi` (D93). **Missing:** the container toolkit (`docker --gpus`) and `nvcc`, which the driver check wants |
| **One GPU in a VM**, with vCPU pinning, PCI and NUMA topology | VMAAS06-01, VMAAS07-01, VMAAS09-01 | **Missing** |
| A node's NVLink domain id from the API; non-NVLink nodes skip | NET02-02 | One scale-up domain per server in the model |

### Lifecycle, boot and console (bare_metal, vm, image-registry)

| Need | Rows | Twin |
|---|---|---|
| Stop, start, reboot and power-cycle through Redfish `ComputerSystem.Reset`, with `PowerState` read back, and identifiers that do not change | CNP01-05 to 08, CNP08-01/02 | Done: [handler.go:335](../../internal/adapter/redfish/handler.go) maps every reset type; QEMU powers down and resets over QMP |
| Reinstall, and boot from a custom image or install configuration: PXE from NICo, a boot order written through Redfish, NICo's imager writing the disk | CNP08-02, BOOT01-03/04 (BOOT01-05 is the vm suite's) | Shown in Foundry's M14 drills, not with the twin's own NICo harness (which places only an instance whose iPXE script exits): Debian 13 through NICo's `qcow-imager` on twin Supermicro servers. They ran at 24 GB per machine; the minimum was never measured ([phase 3](#phase-3--launch-lifecycle-and-images-both)) |
| **Each switch-management gateway on one switch**: the leaves, spine and core lease through their rack's management switch; the rack management switches through the OOB aggregation switch | day 0 of every switch | **Built** ([D97](../spec/11-decisions.md)): the rack switch keeps its rack's `10.30.<n>.0/24`; the aggregation switch serves the rack switches on `Vlan1255`, `10.30.255.0/24`, relayed to Kea. `plan.json`'s `managementNetworks` names each segment's `gatewaySwitch` and `switches` |
| **A leaf's session toward each BlueField, limited to its loopbacks**: eBGP unnumbered on each leaf port toward a BlueField, with a prefix limit | NICo's leaf prerequisite; the DPU leaves `WaitingForNetworkConfig` | **Built** ([D98](../spec/11-decisions.md)): NVUE takes `address-family ipv4-unicast prefix-limits inbound maximum`, rendered to FRR's `maximum-prefix`; the HBN side is NICo's |
| **The site's prefixes behind each service port**: the spine routes the site cluster's pool to dsx-site and announces it, so the leaves reach PXE at `10.95.0.0/24`; dsx-site reaches NICo's admin network | hosts leave `WaitingForDiscovery` | **Built** ([D99](../spec/11-decisions.md)): `plan.json`'s service interfaces give `peerAddress` and `routes`; the example's dsx-site routes `10.180.0.0/16` to the spine |
| **NICo's host cleanup on each data NVMe drive**: format, delete-ns, create-ns over TNVMCAP, attach-ns | hosts leave `HostInitializing` cleanup | **Built** (S-15): needs `spec.adapters.vm.qemu` set to `scripts/qemu/build.sh`'s QEMU; distribution QEMU answers `delete-ns` with Invalid Command Opcode. Sanitize and drive security are not modelled |
| **Each BMC's certificate verifies by its address**: the site reads every server and DPU BMC over Redfish at its DHCP lease, trusting the estate CA | Redfish reads with certificate verification on | **Built** ([D100](../spec/11-decisions.md)): the certificate's SANs carry the address the client dialed (the lease), reissued when it moves |
| **Each BlueField boots from the site's NICo**: DHCP on its `oob0` behind its BMC's port on the rack's BMC VLAN, NICo's DPU image from carbide-pxe, then NICo's own `forge-dpu-agent` | DPU enrolment, every row past it | **Built** ([D95](../spec/11-decisions.md)): the estate enables `nico-dpu-agent` (D58, D71); on the tap substrate the Arm shares its BMC's switch port raw, so the rack's management switch relays its DHCP to NICo. NICo must name its API and PXE service by IPv4 address: the stand-in has no resolver The BlueField-3 stays on the HGX's standby power while its host is off (D103), so the agent heartbeats and HBN keeps its BGP to the leaf through a host power-off; it goes off only with the host's input power |
| **Metadata service** at 169.254.169.254 in each tenant VRF, served by the DPU's agent | `BmCloudInitCheck`, `VmCloudInitCheck` | **Built** ([D87](../spec/11-decisions.md)): NICo's agent runs with `--enable-metadata-service`; the substrate puts the address on each VPC's VRF and sends :80 to the agent's :7777. Unit and namespace tests pass; not yet run with a tenant's cloud-init. Retire the metadata part of Foundry's `m14-dpu-standin.sh` once it is |
| iPXE boot of a tenant's script, with artifacts over HTTP | the image checks | iPXE works; needs an artifact host reachable from the provisioning network |
| **Serial console** for NICo's `ssh-console`, kept for at least 30 days, and a tenant's login to it | CNP06-01/02/03, CNP09-02 | IPMI SOL (D105, [sol.go](../../internal/adapter/ipmi/sol.go)) on each BMC's address at 623, bridged to a `vm` host's serial console; a `model` host's console prints nothing. Keeping 30 days of it is ssh-console's, not the twin's |

### Fabrics and tenant networking (bare_metal, network)

| Need | Rows | Twin |
|---|---|---|
| A data fabric Foundry's fabric import enrols (no machine held at FX-08): each DPU's uplinks to an NVUE leaf and spine | every row past enrolment | `clos-2tier` on `generic/nvue-frr`, one leaf per rack and one spine. Not yet enrolled through Foundry |
| **The DPU enforces each VPC**: its overlay with BGP up, a VRF per VPC, isolation between VPCs and tenants, default deny across segments | BMAAS05-01, `BmDpuNetworkCheck`, SDN04-02, SEC30-01/02, SEC11-01 | HBN over FRR, configured by NICo's own DPU agent; the kernel's VRFs enforce each VPC (D71) |
| **5-tuple filtering and security groups** at workload, node, subnet and service scope, with port security, taking effect within 10 s | SEC15-01, SDN02-05 to 10, SEC30-03 | A rule's destination prefix and a spoofed source are among Foundry's 18.2 items: **missing** |
| VPC and security group CRUD; subnets; DHCP and IPAM; BYOIP including `7.0.0.0/8`; stable private and egress IPs; a floating IP moved within 10 s; localized DNS; VPC peering; L3 routing between storage hosts | SDN01-01 to 04, SDN02-01 to 04, IPAM01-01, IPAM02-01, NET03-01, SDN11-01, DMS05-01, SDN05-01, SDN06-01, SDN07-01, SDN08-01 | NICo's and Foundry's API, carried out by the DPUs and the fabric. Each must be shown on the twin's fabric |
| **At least two availability zones and four subnets** | `SubnetMultiAzCheck` | **Decided: two halls in one estate**, one zone each ([decisions](#decisions)) |
| SDN logs: hardware faults, latency and performance, filter audit | SDN09-01/02/03 | From the twin's events and the switches' logs, through Foundry. Not checked |
| **Each switch reboots and takes a firmware update, and keeps its identifier** | CNP08-05 | NVUE's `@reboot` and the system image actions of Cumulus's optimized upgrade (`@fetch`, `@install`, `@boot-next`, `GET action/<id>`, `nv action … system image`) are served ([image.go](../../internal/nos/nvue/image.go), D89): the reboot boots the new release with configuration, serial, MACs and hostname kept. The suite's test is still `pending` upstream; the REST parameter names are the twin's |
| **The backend fabric per node, as leaf, spine and core switch ids** | NET01-01 | `clos-3tier` is an alias of `clos-2tier` ([compile.go:40](../../internal/compile/compile.go)): **no core tier** |
| An OOB network whose relay points at NICo's DHCP in the site cluster | ingestion | `oob-flat` with `nos: none` and the twin-run NICo's DHCP. Needs the relay to point at the site cluster, as `dsx-day0` points it at its `nico-dhcp` slot |
| **InfiniBand under UFM**: a P_Key per tenant that is not the default 0x7FFF, and an M_Key, read through `/app/smconf` | SDN04-04, SDN04-05 | The profile has 8 IB ports per server (`nic-{0..7}`) and UFM serves `/app/smconf` ([http.go:119](../../internal/adapter/ufm/http.go)), and [dsx-ncp-hgx.yaml](../../examples/estates/dsx-ncp-hgx.yaml) has the `backend-ib` fabric UFM manages. A `vm` host shows its HCAs to `ibstat` (D106); there is no RDMA data path |
| **`ibstat` in the host**: an `mlx5_*` CA with an Active port. The check skips only when `ibstat` is missing | BMAAS06-01 (IB) | Each IB port of a `vm` host is a ConnectX PCI function ([hca.go](../../internal/adapter/vm/hca.go), D106); in an image with the twin's layer a stand-in `mlx5_core` registers it as `mlx5_<n>`, Active with the SM's LID when its cable is up. No data path: `ibv_devices` lists nothing |
| **Internet egress from a tenant machine** (`ping 8.8.8.8`) | BMAAS06-01 (Ethernet) | An attach with `egress: true` ([egress_linux.go](../../internal/adapter/netsim/tap/egress_linux.go), D91): slirp4netns from the host's namespace (`egressFrom: /proc/1/ns/net`; the twin's own has no internet on pnap), NAT in `dsx-egress` on spine-1's eth61 (Foundry's day 0 configures service ports on the spine, not the core), which plan.json lists with `0.0.0.0/0` behind it (D99). Ping needs the substrate's root (it has it); the site's day 0 must redistribute that default into the underlay, and NICo must accept exactly `0.0.0.0/0` into the VPC. A BlueField's default VRF pings 8.8.8.8 through leaf, spine and egress (2026-12-13); a tenant VPC needs NICo's leak |
| The Launch Kit (`l8k`) and NVIDIA's Network Operator on each fabric, Ethernet and InfiniBand: ICMP and RDMA ping | SDN29-01 to 05 | Needs a Kubernetes cluster and RDMA devices in the guests; the bandwidth rows cannot pass |
| An NMX-C endpoint even with no NVLink domain, because the dsx type needs `foundry-dsx-nmxc` | the install | NMX-C is served per NVLink switch tray; HGX has none. **Check** whether an empty endpoint exists |

### Security (security, bare_metal)

| Need | Rows | Twin |
|---|---|---|
| **A dedicated BMC network** reached only through a bastion; a tenant's probe to a BMC's Redfish or IPMI (623) fails | SEC12-01/02/03 | The OOB fabric is its own network. The bastion is a declared attach. Tenant VRFs must be shown not to reach it |
| **Redfish over TLS only, with IPMI disabled** | CNP10-01 | Redfish listens on TLS 1.2 or later only ([redfish.go:171](../../internal/adapter/redfish/redfish.go)). `ManagerNetworkProtocol` takes a PATCH of `IPMI.ProtocolEnabled` (and SSH, HTTP), as NICo's lockdown sends it, and iDRAC's `IPMILan.1.Enable`; the `ipmi` adapter stops answering on the BMC's IPMI port and the setting outlives a BMC reset (D88) |
| NICo's lockdown for this vendor; `AccountService`; a BMC certificate | (NICo's ingestion) | `AccountService` works with the twin's own NICo; lockdown not checked |
| **The BlueField in zero-trust mode**: `mlxprivhost` reports RESTRICTED from the host, and management probes run as root on the host are denied | SEC47-01, SEC47-02 | The BlueField is at `model`, with no ConnectX for the host to probe: **missing** |
| **A MACsec-protected link to NVIDIA's POP** that is up, has evidence no older than an hour, and fails closed | SEC18-01, SEC18-02 | **Missing**: nothing in the twin models MACsec or a POP link |
| No TLS 1.1 or older on any endpoint; mTLS north-south and east-west; API endpoints not reachable from the internet | SEC13-01/02, SEC14-01 | The twin's endpoints are probed too: Redfish is TLS 1.2 or later; the rest must be checked |
| The enforcement point declared (the DPU) | SEC16-01 | Foundry's declaration |
| MFA, certificate rotation, KMS and customer-managed keys, service-account credentials, OIDC, short-lived credentials, least privilege, audit logs | SEC01, SEC03, SEC04, SEC06 to SEC09 | Foundry |
| Capacity reservations; a topology block of at least two resources allocated as one | CAP04-01, CAP04-02 | Foundry, over the twin's racks and fabrics |
| **Sanitisation**: NVMe sanitise, memory overwrite (MOR), TPM clear, BIOS recommit, a GPU memory scrub; a lifecycle that goes in use → sanitising → available | SEC21-02/04/05/06, STG02-01 | swtpm with persisted state; the Redfish Storage `Sanitize` operation is served ([storage.go](../../internal/adapter/redfish/storage.go)). MOR, and sanitise on QEMU's NVMe, not checked |
| **Attestation**: UEFI Secure Boot on, with keys enrolled and switched through Redfish; TPM PCRs against golden values; a fresh nonce-based attestation; SPDM for GPUs and NICs through Redfish `ComponentIntegrity` | CNP09-02, SEC22-01 | The `SecureBoot` resource is served but doesn't reach the firmware: machines boot with Secure Boot off. swtpm works. `ComponentIntegrity`: **missing** |

### Storage (storage, control-plane, bare_metal)

| Need | Rows | Twin |
|---|---|---|
| **Block volumes** on a bare-metal host: create, snapshot and restore, resize, persist across a restart | DATASVC02-01, DATASVC03-01, DATASVC04-01 | NVMe/TCP from a `vm` storage system, and a BlueField's emulated NVMe written through to its volume (`TestVMDPUEmulatedVolume`) |
| **Home directories over NFS 4.1 or later**, with per-UID, per-GID and per-directory quotas and usage accounting | DIR01-01/02, DIR02-01 | A `vm` storage system serves a real NFSv4.1 mount (`TestVMStorageSystem`); quotas through Swordfish |
| **A parallel high-speed filesystem**: provisioning, several filesystems, live expansion, quotas, root squash, `flock`, a changelog audit, a non-disruptive upgrade | HSS01-01, HSS05-01, HSS07-01, HSS09-01, HSS10-01, HSS12-01, HSS13-01, HSS14-01, HSS15-01 | The VAST VMS dialect passes VAST's CSI driver under csi-sanity (`compat/storage-vast`). Changelog, root squash and upgrade not checked. No Weka |
| **RDMA memory protection** (lkey and rkey enforced) | HSS06-01 | **Missing**: no RDMA data path |
| **Multipath to at least two storage servers**, with failover | HSS18-01 | Two storage nodes run in `TestVMStorageSystem`; multipath and failover not checked |
| Throughput and IOPS at the provisioned minimum | HSS02-01, HSS02-02 | Only with the minimums at 0, their default |
| S3 object CRUD | DATASVC01-01 | The `vm` storage system serves S3 (SigV4) |
| Static storage-node IPs; failure domains recorded per host; out-of-band failure detection from BMC sensors | `StableStorageNodeIpCheck`, `FailureDomainObservabilityCheck`, `OobFailureDetectionCheck` | Racks, power and switches are failure domains in the model; BMC sensors are served |
| The CSI driver and the in-cluster rows | K8S23-02 to 09, HSS03-08, HSS11-01/04, HSS14-02, HSS17-01/02, HSS07-02, DIR02-02 | A Kubernetes cluster on the site's machines ([scope](#scope)); `csi-driver-nfs` has provisioned against the twin |

### Observability (observability)

| Need | Rows | Twin |
|---|---|---|
| Telemetry delivered within 600 s | OBS05-01 | Foundry's delivery, from the twin's sources |
| Network telemetry: north-south, east-west, management, host NIC; VPC flow logs | OBS06-01, OBS07-01, OBS08-01, OBS10-01, OBS19-01 | SNMP and the metrics adapter's exporters; the switches' counters. Flow logs: **missing** |
| Host syslog | OBS18-01 | From the tenant OS |
| **BMC SEL**; **BMC GPU telemetry** | OBS17-01, TELEM04-01, BFX03-03 | The SEL is served through Redfish and IPMI, and records faults, power transitions and resets, in Supermicro's `Log1` on an HGX host (D110); each GPU has temperature and power sensors through Redfish (D109) |
| Storage capacity and performance | TELEM05-01, TELEM06-01 | The storage exporter (`compat/storage-swordfish`, promtool clean) |
| GPU NVLink port metrics; Fabric Manager logs | TELEM07-01, OBS11-01 | From Mokka in the host: **missing** |
| **UFM event logs** (`/app/logs/history_events`); subnet manager logs | OBS13-01, OBS12-01 | UFM serves `app/logs/history_events` and `app/logs/{Event,SM,UFM}` ([logs.go](../../internal/adapter/ufm/logs.go), D90), filled from the fabric's port changes, the SM's start and P_Key changes. Event numbers and message texts are modelled, not captured |
| Switch logs: general, syslog, kernel | OBS14-01, OBS15-01, OBS16-01 | `nvue-frr` switches run rsyslog; their collection not checked |
| NVSwitch fabric telemetry; switch NVLink port metrics | OBS09-01, TELEM08-01 | HGX has no NVSwitch tray. **Waits for GB300** |

### Break-fix (bare_metal)

| Need | Rows | Twin |
|---|---|---|
| Serial numbers of chassis, baseboard, CPU, GPU and NICs | BFX03-01 | Served by the BMCs |
| BMC kernel logs; a node and a rack returned to maintenance; maintenance, retirement and repair records; a host replacement | BFX01 to 06 | Through NICo, from BMC data the twin supplies. Not checked |
| **NVSwitch tray firmware**, `min_trays: 1` | BFX03-02 | HGX has no NVSwitch tray. **Waits for GB300** |

### Reach between the twin and the site cluster

| Need | Twin |
|---|---|
| **Routed both ways.** Out from the site cluster: BMCs (Redfish over HTTPS, IPMI), the switches' SSH and NVUE, UFM, NMX-C, the storage systems' APIs. In from the twin: relays, machines and DPUs to the site's MetalLB pool for NICo's API, DHCP, PXE, DNS and NTP. A CONNECT proxy (`siteGateway`) cannot carry DHCP or TFTP | An attach already has `routes` (sent through the switch) and `serves` (routed to it and carried over BGP) ([schema.go:185](../../internal/schema/schema.go)). What's missing is an attach into the kind guest |
| **The harness's reach**: a host on the fabric's edge prefix, routed to tenant VPC prefixes, with SSH to a machine's address. It is also the bastion for SEC12-03 | Done by hand in the DPU drill (`ip route replace 10.200.0.0/16 via 10.91.0.1 …`). Should be a declared attach |

### Enrolment inputs

| Need | Twin |
|---|---|
| The BMCs accept NICo's site-wide root credential, then its password rotation through `AccountService` | Works with the twin's own NICo. Check with Foundry's pin |
| **`expected-machines.json`** | Written only when the estate lists a stack ([twin.go:389](../../internal/twin/twin.go)). Foundry's estate has `stacks: []`, so **none is written** |
| **`cabling.csv` names each BlueField apart** | `Hostname()` is `<rack>-<device>` ([plan.go:196](../../internal/adapter/netsim/tap/plan.go)), and every server's BlueField is `bf3-0`, so a rack's BlueFields share a name (`b01-bf3-0`). **Bug** |

### Memory on pnap

| What | GB |
|---|---|
| Site guest: kind with the dsx type | 40 |
| Three machines at 24 GB (NICo's imager, as Foundry ran it; the minimum is to be measured in phase 3) | 72 |
| The twin's engine, switches and HBN | ≈ 10 |
| Two storage nodes at `vm` | ≈ 4 |
| **In all** | **≈ 126** |

That is over the 100 GB lent. A DPU hypervisor's nested guests, and a Kubernetes cluster on the
site's machines, need more again.

**Decided (2026-12-11): the smallest footprint, within the 100 GB.** The tenant image is made as
small as it can be, since NICo's imager holds the whole image in RAM and a machine's memory tracks
it. Every other part is sized to its minimum too: the site guest, the storage nodes, and each
machine's memory once its image's size is known. The budget is not raised.

## The order

```
0 twin fixes + estate ─┐
1 site cluster ────────┴─► 2 enrolment ─► 3 lifecycle ─► 4 harness reach ─► 5 tenant networking ─► 6 GPU layer ─► 7 storage ─► 8 security ─► 9 vm suite ─► 10 observability + break-fix
                                          GB300 track, from 2 onwards ──────────────────────────────────────────────────────────────────────────────────────────────────►
```

Phases 0 and 1 run together, and the twin's building for 6, 7 and 8 can start then too, since it
touches different code. Phase 2's rows need only APIs, so they prove that the twin and Foundry fit
before any guest work. Every in-host check runs over SSH, so everything after 4 depends on it.
Tenant networking comes before the GPU layer because isolation and security groups need two
tenants' machines on the fabric, and storage and security rows build on both.

### Phase 0 — Twin fixes and the estate (twin)

1. Name each BlueField apart in `cabling.csv` and the NetBox export, with its parent server in the name.
2. Write `expected-machines.json` when the estate lists no stack.
3. The estate `hgx-dsx-site.yaml`, from `supermicro-nico-dpu`:
   - three `sys-821ge-tnhr-bf3` servers at `vm`, each BlueField at `model` with HBN; room for a fourth;
   - the data fabric on `nvue-frr`, with a **core tier** above its spines;
   - the OOB relay pointed at NICo's DHCP in the site cluster;
   - a rail fabric over the servers' IB ports, and a UFM appliance in the network rack, as `dsx-day0-gb300`;
   - a storage system with two storage nodes at `vm` (NFS, NVMe/TCP, S3), and the VAST dialect;
   - **two halls, one availability zone each**, with the servers split between them and at least
     four subnets across the two, and the data fabric spanning both halls;
   - `stacks: []`.
4. A `clos-3tier` template with a core tier, in place of the alias.
5. NMX-C with no NVLink domain: check, and add an empty endpoint if there is none.
6. Attaches: one into the kind guest (`routes` to the BMC, switch-management, UFM, NMX-C and storage
   networks; `serves` the MetalLB pool), and one for the harness, which is also the BMC bastion (the
   edge prefix, tenant VPC routes, internet egress).

**Gate:** `dctwin up` brings up the three servers, with a unique name for each BlueField, an
expected-machines file, a UFM, a storage system and three switch tiers. The site cluster reaches a
BMC, and a relayed DHCP request reaches the MetalLB pool.

### Phase 1 — The site cluster (Foundry)

7. The site guest on pnap: kind in KVM, as `hack/lab/m15-site-guest.sh` made it.
8. Fit the site within pnap's 100 GB, as decided ([decisions](#decisions)): the smallest tenant
   image, and each part sized to its minimum.
9. Foundry's own blockers: a NICo admin identity to write the site-wide BMC root credential;
   MetalLB's pool rendered from the site's values; the centre's sync skipping, and naming, a switch
   with no serial or MAC instead of failing the site.
10. `foundryctl site install --type=dsx`, with the `foundry-dsx-ufm` and `foundry-dsx-nmxc` Secrets
    pointing at the twin.

**Gate:** every component of the dsx type is Ready, and NICo's API answers. The control-plane rows
(CP03 to CP10) and the iam rows (IAM01 to 03) can run here, since they need only Foundry's API.

### Phase 2 — Enrolment (both)

11. The BMCs take NICo's site root credential and its rotation, with Foundry's pin.
12. Foundry's fabric import over the twin's switches, with no machine held at FX-08.
13. DPU health from NICo's `forge-dpu-agent`, built at the commit Foundry pins.

**Gate (API-only rows, no SSH):** `HardwareIngestionCheck`; BMAAS05-01 and `BmDpuNetworkCheck`;
governance, fleet and discovery; host health and its aggregation; SDN04-04 and SDN04-05; BFX03-01;
NET01-01 and NET02-02.

### Phase 3 — Launch, lifecycle and images (both)

**How the suite judges this phase.** Every lifecycle and image row is a step-output check: a
provider step script does the operation and prints JSON, and the check asserts on that JSON
(`isvtest/src/isvtest/validations/instance.py`). The script decides how to do it: NICo's API,
Redfish, or SSH into the host.

**At `b1cbcf3` the NICo provider has none of these steps.**
`isvctl/configs/providers/nico/config/bare_metal.yaml` lists only inventory, health and break-fix
steps. It has no `launch_instance`, `verify_tags`, `verify_image`, `stop_instance`,
`start_instance`, `reboot_instance`, `power_cycle_instance`, `reinstall_instance`, `teardown` or
`verify_teardown`, and there is no NICo `image-registry.yaml` at all. Each row below therefore
resolves to `step_not_configured` and is **skipped, not failed**. Its only settings are
`NICO_ORGANIZATION`, `NICO_SITE_ID`, `NICO_API_BASE`, `NICO_INSTANCE_ID` and auth. There is no
image, iPXE script, user-data, SSH key or machine selection. A phase 3 that the suite counts
needs those step scripts written. Who writes them is an [open decision](#open-decisions).

**Validations run after each suite phase, not after each step**
(`isvctl/src/isvctl/orchestrator/loop.py`). The order follows the AWS reference config:
- setup: `launch_instance`
- test: `verify_tags` → `verify_image` → stop → start → reboot → power cycle → `describe_instance`
  → reinstall
- teardown

A host's SSH must therefore work from launch onwards and after every lifecycle step. The start,
reboot and power-cycle scripts SSH in themselves to report `ssh_ready` and uptime.

#### The rows

| Row | Asserts | Needs | Owner |
|---|---|---|---|
| CNP01-01 | `launch_instance`: an `instance_id`, `state == running` | NICo API | Provider script |
| CNP05-01 | `verify_tags`: tags include `Name` and `CreatedBy` | NICo API | Provider script |
| BOOT01-03 | `verify_image`: `image_id`, `image_name`, running | NICo API | Provider script |
| CNP01-07 | `stop_instance`: `state == stopped` | NICo API; Redfish power through NICo | Provider script; twin's reset |
| CNP01-08 | `start_instance`: running and `ssh_ready` | SSH | Provider script; phase 4's reach |
| CNP01-05 | `reboot_instance`: `ssh_ready`, `uptime_seconds` ≤ 600, `reboot_confirmed` | SSH | Provider script; phase 4's reach |
| CNP01-06 | `power_cycle_instance`: `power_was_off`, `ssh_ready`, `recovery_seconds` ≤ 900 | Redfish power; SSH | Provider script; twin's reset; phase 4's reach |
| CNP08-01 / CNP08-02 | the `instance_id` is unchanged after reboot / after reinstall | the reboot and reinstall steps | Provider script |
| CNP01-03 | `teardown` and `verify_teardown` succeed | NICo API | Provider script |
| BOOT02-01 | `cloud-init status` is done, and the metadata URL answers 200/301 | SSH; metadata service | Phase 4 (the twin's DPU metadata service) |
| BMAAS03-01 | `echo`, `uname`, `/proc/uptime`; `/etc/os-release` is **ubuntu** | SSH, after launch and after every lifecycle step | Phase 4 |
| BMAAS08-01 | `nvidia-smi` shows 8 GPUs, after every lifecycle step | SSH; the GPU layer | Phase 6 |
| BOOT01-01 | `upload_image`: `image_id`, `storage_bucket`, `disk_ids` | an image service | Provider script; Foundry's image server |
| BOOT03-02 | `crud_image`: get, list, create and delete | an image service | Provider script |
| BOOT01-02 | `crud_install_config`: an install configuration's CRUD (the plan's example: an iPXE config "like Carbide") | NICo API | Provider script |
| BOOT01-04 | `install_config_bm`: a machine launched from that configuration, running | NICo API; iPXE | Provider script |

The first draft of this gate had two wrong rows:
- **CNP04-01** is not a check. CNP04 is only a requirement id on CNP01-02 and CNP01-10, and
  CNP01-02 has no check either.
- **BOOT01-05** needs `vm` and belongs to phase 9.

No row asserts the PXE boot order or BIOS boot settings: they are only how NICo gets there.
`IMG01-01` and `IMG02-01` (an NVIDIA-ready ISO and iPXE config) are approved in the plan, with no
check yet.

#### The steps

14. **The tenant image (decision).** It must be **Ubuntu**, because BMAAS03-01 hard-codes
    `expected_os: ubuntu`. That rules out the Debian 13 image of Foundry's M14 drills. There are
    two candidates:
    - Foundry's approved `ubuntu-24.04`, built and Secure Boot-signed in M14 (record
      `m14-image-guest-2026-10-28`). It serves phase 8 as well.
    - Canonical's `ubuntu-24.04-server-cloudimg-amd64`: 0.58 GB as qcow2, 3.5 GiB virtual.

    Either way it is qcow2 for NICo's `qcow-imager`, so image-registry's default (a vmdk URL,
    `image_url` and `image_format`) is overridden. The GPU layer (Mokka, `nvidia-smi`) is added
    to it in phase 6. The image has to be small because each machine's memory follows it
    (step 15).
15. **Each machine's memory (twin, measured).**
    - NICo's imager runs from RAM and holds the image it writes. Foundry's M14 D65 ran it at
      24 GB per machine (`VM_MEMORY_MB=24576`) without finding the minimum.
    - Measure it: boot the imager with step 14's image at 4, 6 and 8 GB on one HGX server, and
      take the smallest that writes and boots. With a 0.6 GB image, 6 GB would put the three
      machines at 18 GB rather than 72.
    - **Twin change, built (D85):** `adapters.vm.memoryMB` sized every `vm` guest alike, so
      raising it for the imager raised the storage nodes too. A fidelity override now takes its
      own `memoryMB` and `cpus`. The estate gives `a01/server-*` and `b01/server-*` 6 GB and 4
      vCPUs as a first guess, and `s01/node-*` keep 2 GB. Once measured, the servers' override
      takes the imager's size.
    - Also check the boot disk: each machine's disk must hold the image's virtual size.
16. **The provider's step scripts (Foundry, or upstream).** They are the NICo provider's
    `bare_metal` steps listed above and an `image-registry` config. Each emits the fields in the
    table:
    - Launch, tags, stop, start, teardown, and the install configurations go through NICo's
      instance and image APIs.
    - Reboot and power cycle go through NICo's power actions, which reach the twin's Redfish.
    - `ssh_ready`, `uptime_seconds` and `recovery_seconds` come over SSH from the harness
      namespace, using the key the launch injected.

    The settings they need and that the provider lacks: the image, the install configuration
    (iPXE), the SSH key, the machine or instance type, and user-data.
17. **Where images come from.**
    - NICo's PXE serves the imager. The imager fetches the image over HTTP from the site's image
      server, which is Foundry's (in M14, `10.90.0.17:28190`, which tenants reach by design).
    - On this site that server is in the site cluster's pool, `10.95.0.0/24`. The provisioning
      network already routes there through `dsx-site` (phase 0's attaches).
    - `upload_image` must report a `storage_bucket`, so the image service is Foundry's or NICo's,
      not the twin's.
    - An iPXE install configuration fetches its artifacts from the same server.

**On the twin's side,** everything else in this phase is already served:
- `ComputerSystem.Reset` with every reset type ([handler.go:335](../../internal/adapter/redfish/handler.go)), over QMP;
- `Boot` with `BootSourceOverrideTarget`, `BootOrder` and `HttpBootUri`, and the UEFI NVRAM's
  boot options read back;
- `VirtualMedia` (CD1, `InsertMedia`).

What remains is to measure, on this loaded host:
- a reboot back to SSH within 600 s;
- a power cycle back to SSH within 900 s;
- a reinstall end to end.

**Gate,** in three parts, because a part can pass only once its reach exists:
- **3a, once the step scripts exist (API only):** CNP01-01, CNP05-01, BOOT01-03, CNP01-07,
  CNP01-03; BOOT01-01, BOOT03-02, BOOT01-02, BOOT01-04. A machine is installed, tagged, stopped and
  torn down, and an image and an install configuration are uploaded and used.
- **3b, with phase 4's SSH reach and metadata service:** CNP01-08, CNP01-05, CNP01-06, CNP08-01,
  CNP08-02, BOOT02-01, and BMAAS03-01 after every lifecycle step.
- **3c, with phase 6's GPU layer:** BMAAS08-01 after every lifecycle step.

Since the suite runs launch-to-teardown in one go, 3b and 3c are judged on the run that follows
phases 4 and 6. Phase 3 alone is proven by running the step scripts by hand, or the suite with
the SSH checks excluded.

### Phase 4 — Harness reach and the tenant OS (twin)

18. The metadata service at 169.254.169.254 in each tenant VRF, moved from Foundry's stand-in into
    the twin's DPU. Built (D87); left to run with a tenant's cloud-init.
19. iPXE OS boot, with an artifact host reachable from the provisioning network.
20. SSH from the harness through phase 0's harness attach.

**Gate:** phase 3's part 3b (BMAAS03-01 after every lifecycle operation, BOOT02-01, and the
`ssh_ready` of start, reboot and power cycle); CPU info; host software.

### Phase 5 — Tenant networking (both)

21. VPCs, subnets and security groups through Foundry's API, carried out on each DPU's HBN: two
    organisations' machines, isolated.
22. 5-tuple rules, the four security-group scopes and port security on the DPU, taking effect
    within 10 s.
23. BYOIP (`7.0.0.0/8`), stable private and egress IPs, a floating IP moved within 10 s, localized
    DNS, peering, and L3 between storage hosts.
24. Internet egress for tenant machines.
25. Switch reboot and firmware update through NVUE, keeping each switch's identifier.

**Gate:** the network suite's SDN01, SDN02, SDN04-02, SDN05 to SDN09, SDN11, IPAM01/02, NET03-01,
DMS05-01, SEC15-01, SEC30-01/02/03, CNP08-05; BMAAS06-01 (Ethernet). IMEX and SDN29 wait.

### Phase 6 — The GPU layer (twin)

26. **Built (D92):** each modelled NVIDIA GPU is a `dctwin-gpu` PCIe function (QEMU patch `0002`,
    from `scripts/qemu/build.sh`) with the product's IDs, a GPU's BAR shape and a DSN, at the model's
    address (`18:00.0` … `88:00.0`), GPUs 0–3 on NUMA node 0 and 4–7 on node 1. `lspci -d 10de:`
    lists 8, and with the layer's stand-in driver scout counts 8. Needs the patched QEMU.
27. **Built (D93):** the twin hands the guest its GPUs through fw_cfg; a tenant image with
    `scripts/gpu-overlay` (Mokka 0.5.0, NVIDIA's `nvidia-smi`, a `dcgmi` stand-in, a Fabric Manager
    log, a stand-in `nvidia.ko`) answers BMAAS08-01, the PCI bus check, `nvlink -s`, `topo -m`, the
    driver version and scout's query. Verified under KVM. Open: scout's image needs the layer;
    whether scout accepts `[N/A]` in its `platform.*` columns; the container toolkit and `nvcc`; a
    fault reaches the guest at its next power-on; Secure Boot refuses the unsigned stub driver.
28. IB in the host, as decided ([open decisions](#open-decisions)).

**Gate:** BMAAS08-01 after every lifecycle operation; the PCI bus check; BMAAS06-01 (NVLink, IB);
driver info. The container runtime check may pass too, since it only runs `nvidia-smi` in a
container.

### Phase 7 — Storage (both)

29. Block volumes on a bare-metal host from the storage system or the BlueField's emulated NVMe.
30. Home directories over NFS with quotas and accounting.
31. The parallel filesystem through the VAST overlay: several filesystems, live expansion, root
    squash, `flock`, changelog audit, a non-disruptive upgrade.
32. Multipath to both storage nodes, with failover.
33. The Kubernetes cluster the in-cluster rows need ([open decisions](#open-decisions)), then the CSI
    driver.

**Gate:** DATASVC01 to 04, DIR01-01/02, DIR02-01, HSS01, HSS05, HSS07, HSS09, HSS10, HSS12 to HSS15,
HSS18; then the CSI and in-cluster rows. HSS06-01 (RDMA) stays open.

### Phase 8 — Security (twin, with Foundry for the services)

34. BMC posture: `ManagerNetworkProtocol` settable, so NICo's lockdown turns IPMI off; the bastion;
    tenant VRFs shown not to reach the OOB network.
35. Sanitisation: NVMe sanitise on QEMU's NVMe, MOR through OVMF, TPM clear on swtpm, a GPU scrub
    record.
36. Attestation: OVMF with Secure Boot on and keys enrolled, switched through Redfish; swtpm's event
    log; `ComponentIntegrity` for the GPUs and NICs.
37. Serial console: IPMI SOL or SSH to the BMC, for NICo's `ssh-console`, kept for at least 30 days.
38. The BlueField in zero-trust mode, answering `mlxprivhost` and denying the host's management
    probes.
39. A link to NVIDIA's POP with MACsec state that can fail closed.
40. Foundry's services: MFA, certificate rotation, KMS, OIDC, service accounts, least privilege,
    audit logs, mTLS, capacity reservations.

**Gate:** the security suite (SEC01 to SEC18, SEC47, CAP04, CNP10-01); SEC21-02/04/05/06, STG02-01,
SEC22-01, CNP09-02; CNP06-01/02; component key access.

### Phase 9 — The vm suite (twin)

41. The DPU hypervisor: the eight items of Foundry's 18.2 plan.
42. A GPU function passed into the VM, with Mokka in the guest.
43. Console RBAC and virtual device hardening.
44. A VM booted from a custom image.

**Gate:** CNP01-09 to 17; VMAAS01-01, VMAAS05-01, VMAAS06-01, VMAAS07-01, VMAAS09-01; CNP06-03;
BOOT01-05.

### Phase 10 — Observability and break-fix (both)

45. UFM's event log and the subnet manager's log.
46. VPC flow logs; switch logs collected; telemetry delivered within 600 s.
47. BMC kernel logs, and a node or rack returned to maintenance, through NICo.

**Gate:** the observability suite except OBS09-01 and TELEM08-01; BFX01 to 06 except BFX03-02.

## The GB300 track

If the NCP runs GB300 NVL72, the sign-off runs there. The twin work behind M14's GB300 rack is on no
branch, so it is a rebuild, and it starts from phase 2 rather than after phase 10:
- the lighter trays, and the twin's RMS and NVUE as NICo's backends;
- the `dsx-ready-mixed` estates;
- the arm64 GPU layer and an arm64 tenant image;
- at least two trays at `vm`, so that CNP01-04's group of two can be reached;
- each tray's BlueField in the mode the NCP's design uses.

**Rows only a rack has:**
- CNP01-04, placement in an NVLink domain;
- the IMEX rows, which need at least two members of one NVLink domain: SDN17-01, SDN18-01,
  SDN19-01, SDN20-01, SDN21-01, and, in a Kubernetes cluster, SDN17-02, SDN18-02, SDN19-02;
- BFX03-02 (NVSwitch tray firmware), OBS09-01 (NVSwitch fabric telemetry) and TELEM08-01 (switch
  NVLink ports).

**Rows it runs again:** phases 3 to 8 on arm64: power through the tray's BMC, NICo's aarch64 iPXE
and imager, Grace's memory overwrite, the GB300 GPU scrub, another vendor's BMC posture and console,
arm64 Secure Boot keys, and SPDM for GB300's GPUs and ConnectX-8s. A tray has 4 GPUs, so
`expected_gpus` is overridden to 4. Under TCG on x86 a tray is slow: M14 measured 53 minutes to
accept, about 18 to answer and 42 to reclaim.

## Decisions

Made on 2026-12-11.

| Question | Decided | Used in |
|---|---|---|
| pnap's memory (≈ 126 GB against 100) | **The smallest footprint, within 100 GB**: the smallest tenant image, and every part sized to its minimum. The budget is not raised | Phase 1 |
| What an availability zone is on the twin (two needed, with four subnets) | **Two halls in one estate**, one zone each | Phase 0 |

## Open decisions

| Decision | Options | Needed by |
|---|---|---|
| The tenant image | Foundry's approved `ubuntu-24.04` (Secure Boot-signed, serves phase 8 too); or Canonical's cloud image (0.58 GB). It must be Ubuntu (BMAAS03-01) | Phase 3 |
| Who writes the NICo provider's lifecycle and image-registry step scripts (none exist at `b1cbcf3`) | Foundry, in its own provider config; upstream in ai-cloud-validation; or both, Foundry first | Phase 3 |
| The Kubernetes cluster for the in-scope rows that need one | A tenant cluster on the site's machines, which needs more memory; or a cluster beside the site, mounting its storage | Phase 7 |
| The POP link | A modelled link with MACsec state on the border; or a real MACsec pair (`ip macsec`) between two network namespaces | Phase 8 |
