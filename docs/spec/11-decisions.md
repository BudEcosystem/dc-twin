# 11 — Decisions and open questions

Each decision states why it was made and what would reverse it. A changed decision becomes a new
decision that names the one it supersedes. D19–D32 come from the
[review of 2026-10-18](../reviews/2026-10-18-spec-review.md).

## Decisions

### D1 — The estate file is the only input
Everything that runs is derived from the estate file and the packs it pins. **Why:** a twin
configured by hand drifts from its description, and then no two runs test the same datacenter.
**Reversed if:** never wholesale. Run-time acts (faults, power, cables) go through the control
API and the event log, not into the file.

### D2 — One model, many projections
Adapters hold no device state of their own; every interface renders the same model. **Why:**
consistency across interfaces is the twin's whole value over a set of mocks. **Reversed if:** an
interface is found that cannot be expressed as a projection. In that case it runs as an
*unsynchronised* adapter and the fidelity report prints it. **Narrowed by D19:** state that the
substrate owns is observed into the model, not projected from it.

### D3 — Emulate devices, never the software under test
The twin pretends to be hardware, never a component of the stack. Impersonating a stack's agent
is a labelled scale mode that never counts as a conformance pass. **Why:** a test that replaces
part of the stack tests the replacement. **Reversed if:** never for conformance runs. **Clarified
by D24.**

### D4 — Switches run real network operating systems
BGP, EVPN, LLDP and DHCP relay come from a real NOS in containerlab; SONiC-VS is the default
because it is freely available. **Why:** routing protocols are too subtle to emulate faithfully,
and real images exist. **Reversed if:** a stack needs a NOS no runnable image exists for. Then
that NOS's management API is emulated and labelled (NVOS, [Q11](#q11)). **Narrowed by D21:** a
model switch is a fidelity level below this.

### D5 — Accelerators in booted hosts run the vendor's real management library over a shim
For NVIDIA that is Mokka under the real NVML; AMD and Intel follow the same rule ([Q7](#q7)).
**Why:** the real operator, DCGM-class daemons, device plugins and exporters then run
unmodified, which a fake operator would defeat. **Reversed if:** no shim is achievable for a
vendor. Then that vendor's in-host layer is `model`-only and its stack definition says so.

### D6 — Vendor-neutral core; vendors are packs; data first
The engine knows protocols, not vendors. Hardware arrives as profiles, formats, dialects and
catalogues; code only through named extension points. **Why:** AMD, Intel and every OEM must be
addable without touching the engine. **Reversed if:** never wholesale. A needed extension point
is added to the core as its own change.

### D7 — The core owns its Redfish engine; upstream mocks are oracles
The core serves captured mockups through its own engine, with model-bound dynamic resources and
dialect hooks. NICo's `bmc-mock` and sushy-tools are references and conformance oracles, not the
engine. **Why:**
- *State:* both hold their own state, which D2 forbids.
- *Neutrality:* `bmc-mock` is shaped by one consumer.
- *Coverage:* sushy-tools has no DPU, BIOS or AccountService support, and identifies itself as
  `Sushy`, which NICo treats as a special case.

**Reversed if:** [Q2](#q2) finds that `bmc-mock` or a successor can be driven from external state
and covers the vendors needed. Then wrap it rather than build. **Q2 must close before M0's Redfish
work starts.** Refined by D25.

### D8 — A userspace network stack hosts `model` endpoints
One process presents thousands of BMCs and hosts, each with its own MAC, DHCP lease, ARP and TCP.
**Why:** a kernel network namespace per endpoint does not scale to a hall, and endpoints must
really DHCP through the stack's relay. **Reversed if:** measurements show a kernel-per-endpoint
approach is cheap enough at the target scale. **Superseded in part by D20:** not one TAP for all of
them.

### D9 — Two clocks; anything real forces the wall clock
`virtual` only when every device is `model` and every adapter is model-driven. **Why:** a VM's
boot and a NOS's BGP timers cannot be time-warped. **Superseded by D22**, which adds the stack.

### D10 — The twin's control plane is unreachable from the software under test
Control API, event log, scenario runner and the in-host vsock channel are on no twin network.
**Why:** a stack that can read the twin can pass by reading the answer. **Reversed if:** never.
**Mechanism:** [15](15-security.md).

### D11 — No result without its fidelity report
Every result prints what the run used that the twin does not model, every stub, every
impersonated agent, every unsynchronised adapter, every piece of substrate-owned state, and every
twin incident. **Why:** a pass that hides its conditions is worse than no test. **Reversed if:**
never.

### D12 — Go for the core and in-tree packs
**Why:** it is the language of Kubernetes, containerlab, most bare-metal tooling and most likely
contributors; it handles concurrent protocol servers well, and it builds to a single static
binary. **Reversed if:** a core component has a materially better implementation elsewhere. That
component then runs behind D15's sidecar interface rather than prompting a rewrite.

### D13 — The twin redistributes no vendor binaries or images
Stack definitions pin versions and say where to obtain anything not redistributable (UFM, NOS
images under restrictive licences, closed components). Captured mockups are scrubbed before they
are committed, and every captured or derived asset names its licence in `pack.yaml`
([Q10](#q10)). **Why:** the repository is public and Apache-2.0. **Reversed if:** never; vendor
permission changes what may be obtained, not what is committed.

### D14 — Rack formats and counts are data and parameters
NVL72, NVL36x2, Helios and 8-GPU racks are formats with declared parameter ranges, not code
paths. **Why:** families ship in several layouts (NVIDIA's partition guide lists NVL36x2 with 9
or 18 compute trays per rack), and vendors will add more. **Reversed if:** a format has behaviour
data cannot express. That behaviour becomes a pack hook, and the format stays data.

### D15 — Out-of-tree packs extend through sidecars
In-tree packs are compiled in. Out-of-tree packs implement the same extension points as sidecar
processes over a documented gRPC interface whose contract is batched snapshots per tick plus the
committed-event stream. **Why:** a vendor or user can add hardware without forking or rebuilding
the twin. **Reversed if:** sidecar latency proves too high for a high-frequency projection. That
pack then moves in-tree.

### D16 — The console is a client of the control API and nothing else
Every console action has a CLI and API equivalent; the console holds no logic the API lacks, and
calls only published operations. **Why:** a capability only the console has cannot be scripted,
tested or used in CI, and a console that reaches past the API can disagree with it. **Reversed
if:** never.

### D17 — Structural edits in the console are estate-file changes
Adding, removing or changing racks, devices, fidelity, cabling, fabrics or facility in the
console produces a draft of the estate file, which is validated, diffed and applied, never a
direct change to the running model. Run-time acts (faults, power, cables, clock) are events, and
never touch the file. **Why:** D1. **Reversed if:** never wholesale. A frequently used edit that
is clumsy as a draft gets a shortcut that still produces the same diff.

### D18 — The console draws from layout data; it has no vendor code
Rack elevations, faceplates, fabric graphs and fault forms come from layout fields in formats,
profiles, templates and catalogues ([04](04-devices-and-racks.md#layout)). **Why:** D6 applies to
the console too. **Reversed if:** a device cannot be drawn usefully from data. That device gets a
richer layout field, not a special case in the console.

### D19 — Model fields are owned or observed; observers reconcile the substrate
Every model field is either **owned** (the engine is authoritative and adapters project it) or
**observed** (the substrate is authoritative: a VM's power state and NVRAM, a NOS's port and
routing state, swtpm's keys; an observer reports it into the model as a committed event). The table
is in [03 — State](03-estate-model.md#state). **Why:** D2's one-way flow made Redfish report a
power state a crashed VM did not have, and a boot order an installer had already rewritten.
**Supersedes:** part of D2. **Reversed if:** never; the owned/observed split may move per field as
substrates gain control hooks.

### D20 — Endpoints are hosted per modelled switch port
The userspace stack owns **one TAP per modelled switch port**, veth-wired into the real NOS's
matching interface or bridged into a model switch's segment. Where the switch is a model switch
(`nos: none`), the substrate is one bridge per modelled L2 segment plus a **twin relay** per
segment that inserts the circuit id and remote id the model's cabling implies, and link selection
on request. **Why:** one TAP for every BMC put them all behind one switch port: one circuit id,
`lldpd`'s per-port neighbour cap, no per-port link-down, and no relay at all on a plain bridge.
Netdevs are cheap; what D8 rightly avoids is a kernel stack per endpoint. **Supersedes:** D8's
single TAP. **Reversed if:** measurements show per-port TAPs cannot reach hall scale; then a
model switch would aggregate ports behind one TAP and be labelled as such.

### D21 — Model switches are a fidelity level; fabric-device fidelity derives from `nos`
A fabric with `nos: none` is served by **model switches**: cabling, port state, LLDP, interface
counters and the twin relay, projected from the model, with **no routing protocol**. They provide
no `switch/bgp-*`, `switch/evpn` or NOS management capability, and `dctwin check` says so. A
switch's fidelity is **derived from its fabric's `nos`**: `none` → `model`, a real NOS → `vm`;
an override that disagrees is a validation error. **Why:** scale and the virtual clock need
switches that are not a NOS each, and D4 had no place for them; two sources of truth for switch
fidelity let the estate contradict itself. **Supersedes:** part of D4. **Reversed if:** never.

### D22 — An installed stack forces the wall clock; exact replay is a twin-only run
`clock: virtual` is legal only when every device is `model`, every fabric is `nos: none` and the
estate installs **no stack**. A run with a stack is wall-clock, repeatable and not bit-exact.
**Replay** re-drives recorded inputs (acts, faults and the stack's requests as a ghost) against the
engine under the virtual clock, with no stack, and must reproduce the log; it debugs the twin and
says nothing about the stack. **Why:** the stack runs on wall time; time-warping the devices under
it distorts what it sees, and replaying its requests does not run it. **Supersedes:** D9.
**Reversed if:** never.

### D23 — Two in-host modes for `vm` hosts
A `vm` host runs in one of two labelled modes, chosen per device (`os:` in a fidelity override):
- **`os: twin`** — the twin provisions the guest OS from its own image with the in-host agent
  and the accelerator shim baked in. The stack may still PXE-boot it, but a reinstall by the stack
  ends the mode. Needed for anything in-host: NVSentinel, the GPU Operator, kernel-log faults.
- **`os: stack`** — the stack installs the OS it wants over PXE. There is no agent and no shim in
  the guest. The twin supplies what the hardware would: SMBIOS serial and UUID from the identity,
  PCI stub devices with the profile's vendor and device ids so inventory tools see the accelerators
  (with no driver behind them), NIC MACs, the swtpm. Needed for NICo's own ingestion path.

The fidelity report prints the mode of every `vm` host used. **Why:** nothing in draft 0.1 said how
a twin process gets into an OS the stack installs; it cannot, so the two cases must be named.
**Reversed if:** Q15 finds a supported way to inject the shim into a stack-installed image, which
would merge the modes for that stack.

### D24 — KWOK and vendor agent mocks are impersonation
Any component that registers itself in the stack's own control plane as if it were the stack's
agent or kubelet is an **impersonator**: NICo's `machine-a-tron`, DPF's mock DPU agent, and the
twin's own KWOK projection (it registers Node objects with a credential the twin holds). Enabling
one labels the run `impersonated`; such a run is a scale run and never a conformance pass. Stack
definitions list their impersonators; estates enable them by name. **Why:** D3 without this
let the most convenient projection escape the rule. **Clarifies:** D3. **Reversed if:** never.

### D25 — A protocol engine's scope is the stack's call list; the dialect binding is data
The Redfish engine (and every other protocol engine) implements **what the stacks under test call**,
enumerated per dialect in `requests.yaml` from the stack's source (NICo's `libredfish` trait, about
80 operations), mapped to canonical request names ([14](14-expressions.md#canonical-request-names)),
and verified by a DMTF Interop profile generated from that list. It does not implement the Redfish
schema catalogue. The **binding** of a captured mockup to the model is data in the dialect:
JSON-pointer overlays naming which properties are dynamic and from which model field, and an
action-to-behaviour map; OEM behaviour data cannot express is a `DialectHandler`. **Why:** the
scope listed in draft 0.1 was a BMC firmware stack, and the one thing that makes it tractable (the
binding) was undefined. **Refines:** D7. **Reversed if:** never; the call list grows with each
stack.

### D26 — Identity derivation is versioned and includes the profile
Identities derive from `(seed, path, profile@major, kind, index)` by HKDF-SHA256 as specified in
[13](13-schemas.md#identity-derivation), with per-profile serial grammar and OUI. A profile change
at a path is a new machine; a fidelity or substrate change keeps the identity. TPM endorsement keys
are not derived: swtpm state is persisted per device path. **Why:** D1 and the ledger depend on
identities that are stable and specified; the draft gave a new machine the old serial. **Reversed
if:** never within an apiVersion; a new derivation is a new version.

### D27 — Committed and derived state; event retention and redaction
Requests, behaviour transitions, faults, acts, health changes and observer reports are
**committed events**, logged with sequence, clock and wall time. Sensor readings and computed power
are **derived**: computed on read from seed, clock and committed state, never logged. The log has
a retention policy (by count and by age) with snapshot-based compaction, and request bodies are
redacted of credentials and tokens before commit ([15](15-security.md#secrets)). **Why:** logging
sensors every tick was thousands of events per second, and the prototype already truncated and
broke cause chains. **Reversed if:** never. *Amended (2026-11-02), the log on disk:* the engine
kept its retention for the window it holds in memory, while `state/events.jsonl` grew without
bound (100 GB in four days on a 263-device estate NICo polls: almost all of it reads). The file
now rolls into segments named by the sequence numbers they hold (`events.<first>-<last>.jsonl`)
at a segment size, and closed segments, an estate restart's `events.<time>.jsonl` among them, are
removed oldest first while the log is over its total or past its age (`dctwin up --log-max 2G
--log-age 168h --log-segment 256M`, the defaults); each removal is committed as a twin event
naming what went. Snapshot-based compaction is not built: a removed segment's events are gone, and
a cause chain into them ends at the retention event. The Helm chart gives the log half of the
state volume's `sizeLimit`, at most the 2 GiB, so a full log does not get the pod evicted.

### D28 — One expression language and a trigger registry
Every condition, predicate and input mapping in profiles, formats, stacks and scenarios is **CEL**
over the environment in [14](14-expressions.md), type-checked at validation. Named triggers
(`device.acCycle`, `firmware.applied`, …) and canonical request names are registries the core
defines and packs extend. **Why:** the draft had five informal languages. **Reversed if:** CEL
cannot express a needed predicate; then a named predicate is added to the registry, not a second
language.

### D29 — Security baseline from M0
The control API is authenticated from the first release (unix socket and per-estate token locally;
OIDC with three roles for shared twins); secrets live in a secret store and never in the estate
file, the snapshot or the event log; adapters and sidecars run in their own network namespaces with
no forwarding; observers use a one-way path; the install path goes through an artifact mirror; CI
scans for the control address from inside the twin ([15](15-security.md)). **Why:** D10 had no
mechanism and the draft left the API open for six milestones. **Reversed if:** never.

### D30 — One site per estate in v1alpha1
Networks, fabrics and facility are estate-global and an estate has exactly one site. **Why:**
multi-site scoping touches every section and no milestone needs it before M11. **Reversed if:**
M11 (scale-out) or a stack needs it; then `v1beta1` scopes those sections per site.

### D31 — Capability contract semantics
A provider declares `{capability, at: [levels], via}`. A requirement declares `{capability,
scope: estate | each(selector), min, anyOf, when, gate}`. The verdict per requirement is `met`,
`reduced` (met at a lower level than the stack's preferred level, or on some but not all of
`each`), `stub`, `impersonated` or `missing`. Only requirements with `gate: install` refuse the
estate; the rest warn and mark their scenarios `not-run`. The qualifier after `:` is a parameter
whose meaning the capability's registry entry defines. **Why:** the draft's contract was met by
one tray while every other BMC spoke something else, and `dpu/hbn` made the full stack
unvalidatable. **Reversed if:** never; the registry grows.

### D32 — Compatibility policy
`v1alpha1` may change until frozen as `v1beta1`; within an apiVersion fields and enums only grow,
and identity derivation, path grammar and event schema do not change; `dctwin convert` moves files
between apiVersions; snapshots and logs carry their apiVersion; the control API and sidecar
interface are versioned separately and keep one deprecated version. **Closes:** Q12.
**Reversed if:** never.

### D33 — Every file is read with YAML 1.2 semantics
Estates, packs, scenarios and stacks are decoded with YAML 1.2 rules and then strictly, with
unknown fields refused. **Why:** YAML 1.1 reads the key `on:` as the boolean `true`, which broke
every `clears.on` and every `event.on` written the way this specification writes them, and the
failure looked like an unknown field. **Reversed if:** never.

### D34 — A loopback substrate and a site gateway where there are no TAPs
On a host without TAPs (macOS, an unprivileged CI container) every endpoint is its own loopback
TCP or UDP port, allocated in a stable order, and the software under test reaches a device at its
site address (the address its DHCP lease gave it) or its host name through the **site gateway**,
an HTTP CONNECT proxy that routes only to estate endpoints. DHCP segments are identified by
RFC 3527 link selection, because giaddr cannot be a per-segment address there. The fidelity
report prints the substrate's `isNot` (no L2: no ARP, LLDP frames or MAC learning). `vm` and
`hardware` devices and real NOSes are refused on this substrate with the reason. **Why:** D20's
TAP substrate needs Linux privileges; the protocols a lifecycle manager speaks are all reachable
this way, and the gateway is the honest place to say what is not. **Reversed if:** never; the
TAP substrate (D20) is added beside it for Linux hosts.

### D35 — Dialects bind captured trees obtained at a pinned commit
The vendor dialects serve the captured BMC trees NICo's `libredfish` ships as test mockups (MIT,
obtained by `dctwin assets fetch` from a pinned commit, never committed), bound to the model by
data: identities scrubbed through the identity derivation (equal captured values stay equal; the
bound serial, UUID and BMC MAC become the device's), overlays, component, sensor and leak bindings,
an action map, seeded accounts, boot order, Secure Boot state and firmware versions, and **the
captured answers to writes** (`patch_response.json`: status, headers such as a job `Location`,
body) replayed with the job recorded as a model task. A dialect's factory user is the capture's
admin account. *Clarified (2026-10-29), firmware:* a dialect over its own product's capture serves
the capture's firmware levels, and every profile that uses it states those levels as its
baselines; a dialect that presents another product's capture (`nvidia/gb300-bmc` over the GB200
capture) sets `firmwareFromProfile`, and its devices serve their profile's baselines, the
capture's levels being another product's. Either way a profile's firmware list is what its
device's FirmwareInventory reports until an update lands (`TestDevicesServeTheirProfilesFirmware`);
found when the GB tray, BlueField-3 and DL385 profiles stated levels their BMCs did not serve. **Closes:** Q2 (the core's engine stands; `bmc-mock` is not wrapped) and Q19 (every
NVIDIA and OEM capture at once; libredfish's integration suite is the completeness test).
**Reversed if:** a vendor's capture cannot be redistributed or obtained; that dialect falls back to
the generated DMTF tree, labelled. *Amended after running NICo, Ironic and libredfish against the
twin:* what a capture records as a moment of the captured machine is bound to the model too: each
Manager's `DateTime` runs on the twin's clock (a `DateTime` PATCH sets it, `bmc.clock`), the
system's `BootProgress` follows power and boot, and the host's DPU resources follow the model's
DPU sub-devices (`dpus`: their serials, and absent where the model has fewer). A captured write
answer that names the request body it answers (`match_request_body_contains`) answers only that
body; another settings PATCH gets the dialect's `settingsJobs` job (iDRAC) or `204`.

### D36 — Behaviour durations scale
`spec.timeScale` multiplies every behaviour duration (power transitions, BMC boot, tasks, thermal
lag), so a wall-clock estate with a stack can run its scenarios in minutes. The fidelity report
prints the scale. **Why:** a 40 s power-on per tray makes a leak scenario take most of an hour at
scale 1 without telling anything more. **Reversed if:** a stack's timing behaviour is the subject
of a test; then the estate runs at 1.

### D37 — Oracle mode for Redfish authentication
`spec.adapters.redfish.auth: optional` accepts unauthenticated requests as the factory account
(so a factory password that must be changed still answers 403). It exists for client test suites
written against an unauthenticated mockup server, such as libredfish's, and the fidelity report
prints it. **Reversed if:** those suites gain credentials. *Amended:* `spec.adapters.redfish.dpus:
capture` is the same kind of oracle switch: a host's captured tree is otherwise bound to the
model's DPUs (D35), so a suite that counts the captured machine's devices (libredfish's
Supermicro test counts the BlueField-2 the capture holds) needs the capture's.

### D38 — The twin hands a stack its expected machines
At `up`, an estate with a stack gets `stack-inputs/expected-machines.json` in its state directory:
each BMC's MAC, serial, factory credentials and rack, as a site hands a lifecycle manager its
expected-machines list. Nothing else of the twin's state is handed over. **Why:** a stack cannot
log in to a BMC whose credentials it was never given, and inventing them in the stack would be
reading the twin. **Reversed if:** never. *Amended by D46:* a switch tray's entry also carries its
NVOS management MACs (`nvosMACs`). *Amended (2026-12-11):* the file is written whenever the model
has a device with a BMC, whether or not the estate lists a stack: software installed by other
tooling (GPU Foundry's `foundryctl site install`, its estate `stacks: []`) needs the same list.

### D39 — A reference stack for protocol-level end-to-end runs
`cmd/refstack` is the twin's own stand-in for software under test: relayed DHCP, Redfish through
the site gateway, MQTT, and the leak policies NICo documents, read through declared accessors. Its
results show the twin is a datacenter protocol-level software can discover, read and act on; they
say nothing about any vendor's stack, and its stack definition's `isNot` says so. **Reversed if:**
never; vendor stacks are installed beside it.

### D40 — The BMS publisher follows the AsyncAPI; consumer divergences are mirrors
The DSX Exchange publisher publishes exactly what the AsyncAPI schemas define and validates every
message against them. NICo's current `dsx-exchange-consumer` reads an older shape (point types
`LeakDetectRack`…, `rackName`/`rackID`, timestamps in seconds); an opt-in `nico-legacy` mirror
publishes that shape for the rack leak points. **Why:** the stack doc said to publish what the
consumer reads; the consumer and the schema disagree, and the schema is the contract both sides
will converge on. **Reversed if:** the consumer moves to the AsyncAPI; the mirror is removed.
*Amended after running nico-api against the twin:* nico-api's own integration
(`crates/bms-dsx-exchange`) reads a third shape — `integration` on every metadata message,
`rackName`/`rackId` on the isolation requests, value `quality` the string `"1"` — and the AsyncAPI
forbids those names on a request's metadata topic (`unevaluatedProperties: false`). So a second
opt-in mirror, `nico-api`, publishes each isolation request's metadata in that shape, retained on a
topic of its own (the request's tagPath plus `/nico-api`, under `BMS/v1/PUB/Metadata/`, the one
prefix nico-api reads), and the BMS takes a request on the value topic nico-api derives from it as
it takes one on the AsyncAPI topic: the same rack, effect, delay and status points. Mirrors are a
list (`bmsConsumerMirror: "nico-legacy,nico-api"`; NICo runs both components on one broker). The
integration's `HeartbeatTimestampIntegration` metadata is not a mirror: the BMS publishes it in the
AsyncAPI's shape, which nico-api's parser accepts as it is. **Reversed if:** each mirror goes when
the component it serves reads the AsyncAPI.

### D41 — LeakDetector state is a Resource.Health value
Tray leak detectors answer `DetectorState` with DMTF `Resource.Health` values (`OK`, `Warning`,
`Critical`), as the captured GB200 tree does; a scenario asserts `Critical`. **Corrects:** the
draft's scenario, which asserted `Leak`, a value no Redfish service returns.

### D42 — `vm` fidelity runs QEMU directly; libvirt is not required
The `vm` adapter starts one QEMU process per `vm` device and controls it over its QMP socket:
start, `quit`, ACPI `system_powerdown` and `system_reset` for power, QMP events and the process's
exit as the observer, the UEFI variable store read from its file for `BootOrder`. It uses `-accel
hvf` on macOS and `kvm` on Linux for a guest of the host's architecture; TCG only with
`--allow-tcg`, printed in the fidelity report. **Why:** libvirt on macOS has no maintained
Hypervisor.framework driver, and the observations 02 and 19 name (running, paused, crashed, off; a
guest-initiated shutdown or reboot; NVRAM) come from QEMU in any case: QMP gives them without a
daemon. **Corrects:** 02, 03, 04, 09 and M1's wording, which say libvirt. **Reversed if:** a
site's hosts are managed through libvirt and the twin must share them; the observer contract is
the same either way.

### D43 — A Node goes NotReady for its host, not for one accelerator; GPU labels are derived
The Kubernetes projection (D24) posts `Ready=False` when the host has no input power, is off or
in transition, has not booted, or is Critical from something other than an accelerator. A failed
accelerator leaves `Ready=True`: its own condition (`GpuHealthy`, `HpuHealthy`) goes `False` and
allocatable drops by one, as a kubelet and a device plugin behave after an Xid. The twin's cordon
of a Critical host is unchanged and stays labelled in the adapter's `isNot`. GPU Feature
Discovery's labels (`nvidia.com/gpu.present`, `.product`, `.count`, `.family`, `.memory`,
`.compute.major/minor`, `.machine`) are derived from the host's NVIDIA accelerator component,
whose `model` is the NVML name dcgm-exporter's `modelName` also reports, so the two agree as NVML
makes them agree on a host. **Why:** with a real kube-controller-manager, `Ready=False` adds the
`not-ready:NoExecute` taint and evicts every pod on the tray after 300 s, including those on its
healthy GPUs; and hand-written product labels disagreed with the exporters' names on three
profiles (found by running KAI Scheduler, AICR and Prometheus against the twin). **Corrects:** the
first implementation, which set `Ready=False` for any Critical host health.

### D44 — A NOS registry; SONiC-VS runs, emulated where it is not native, and SONiC's own components stand in where it cannot
A fabric's `nos` names an entry of the twin's NOS registry (`internal/nos`): what the image is,
which architectures it runs on natively and which under emulation, whether the twin can render its
start-up configuration, what its DHCP relay inserts, and its `isNot`. `none` is a model switch;
`cumulus-vx` is registered but not runnable (its reason is printed). **`sonic-vs`** is SONiC's own
virtual switch, `docker-sonic-vs` as the SONiC project publishes it (pinned by digest), one
container per switch, with SONiC's own `dhcp_relay` container beside it in its network namespace
(pinned by build and sha256: the project publishes it only as a build artifact). The twin renders
what the switch boots from and hands over to its supervisord: a HWSKU whose lane map binds each
cabled port to the container's `eth<n>`, n its place on the front panel, which SONiC names
`Ethernet<first lane>` (lanes counted by speed) and aliases with the model's port name; CONFIG_DB
(`Vlan1000`… with the segment's gateway and `dhcp_servers`, a routed /31 per fabric link,
`BGP_NEIGHBOR`); and, because `docker-sonic-vs` carries no bgpcfgd, FRR's bgpd configuration for
the same neighbours. SONiC's relay renders its own `dhcrelay -a %h:%p` from CONFIG_DB, so a BMC's
circuit id is SONiC's `<hostname>:<alias>`, the same string the twin relay sends for that port
(`<rack>-<switch>:<port>`), and its remote id is the switch's MAC (its management port's). The
image is linux/amd64 only: on an aarch64 Docker host it runs under the host's binary translation
(binfmt_misc: Rosetta in an Apple-silicon Mac's Linux VM, or QEMU user mode), unmodified; `up`
checks that the host can run it, and the fidelity report says the switches are emulated. Only
cabled ports are configured (SONiC-VS needs an interface behind every port it creates), at MTU
1500 like the twin's cables. A host cabled to a SONiC-VS port, an attached server or a peer
switch's fabric port, checksums in software: SAI's virtual switch copies frames between a port and
its host interface with a packet socket, which passes a checksum left to offload on unfilled, and
the switch's kernel drops the frame (Kea's replies did, `bad udp cksum`), so the twin turns transmit
checksum offload off on those veths, as SONiC's own test harness does. **`generic/frr-dhcrelay`**
is FRR, SONiC's routing suite, and ISC dhcrelay, the relay SONiC's dhcp_relay container runs, from
Debian bookworm, in one container per switch, configured by the twin: a bridge per rack segment
named as SONiC names VLANs (`Vlan1000`…) holding the segment's gateway, dhcrelay on it relaying to
the stack's server, numbered eBGP over a /31 per fabric link, connected routes redistributed; it
runs natively on any architecture. A name not in the registry is a validation error; a registered
NOS that cannot run on the host is refused at `up` with its reason. **Why:** D4's default should
be SONiC itself wherever it can run, and an arm64 Docker host does run amd64 containers under
binary translation; what SONiC adds over FRR and dhcrelay is what a stack meets on a management
network: CONFIG_DB, SONiC's CLI, and its relay's per-port circuit id. `generic/frr-dhcrelay` stays
for a host with no amd64 emulation and for an estate whose switch count emulation makes too slow;
its dhcrelay is unpatched, so its circuit id is the VLAN interface, the same for every port of a
segment, and the registry and the fidelity report say so. **Narrows:** D4's default where it cannot
run; D45's "named as the model names the port": a SONiC-VS port is its container's `eth<n>`.
**Amends:** this decision's first form, under which `sonic-vs` was registered but not runnable
("x86_64 only; the twin does not render config_db.json"). **Reversed if:** SONiC publishes
`docker-sonic-vs` for arm64 (it then runs natively), or SONiC publishes its relay image to a
registry (it is then pinned by digest like the switch).

### D45 — The TAP is the switch port; a cable is its carrier
On the TAP substrate (D20) each BMC's management port is one TAP whose file descriptor is a NIC of
the twin's userspace stack (gVisor's netstack) with the model's MAC, and whose network device is
the switch port: a port of the segment's bridge, or made in the real NOS's network namespace
and named as the model names the port, with the switch port's MAC. There is no veth between them.
A pulled cable, a port forced down by a fault or a BMC without power turns the TAP's carrier off
(TUNSETCARRIER), so the switch sees its port lose its link with its admin state untouched; a fabric
link between real switches is a cable the twin holds the middle of (two veths and a two-port
bridge), downed the same way. Each TAP carries the NIC's receive filter in the kernel (its own MAC
and group addresses, TUNSETTXFILTER). The twin's TAPs, bridges and cable middles live in a network
namespace of their own (`dctwin-<estate>`); hosts outside the twin (the stack's DHCP server, a
probe) are cabled to a real switch's port by `spec.adapters.network.attach`. **Why:** a veth's
admin state is the only way to drop its peer's carrier, and taking the twin's end down makes its
packet socket report `ENETDOWN`, which ends the userspace stack's reader for good; a TAP's carrier
is set without touching either side's admin state. gVisor's reader for a TAP stops on the first
frame not addressed to its NIC, and a bridge floods unknown unicast to every port (it did, the
moment one BMC's cable was pulled and the bridge forgot its MAC): the filter is what NIC hardware does, and
without it a single pulled cable silenced its whole segment. **Supersedes:** D20's "veth-wired into the real
NOS's matching interface". **Reversed if:** a NOS must see a veth (a driver it requires).

### D46 — NVOS leases its own address, and the stack is handed its MAC
An NVLink switch tray's NVOS management ports (its management-role Ethernet ports other than the
BMC's: `mgmt0`) are DHCP clients while the tray is powered on, relayed as a BMC's port is, with
their own circuit id; NVOS runs on the tray's CPU, so its client stops the moment the tray leaves
On and asks for its address again (INIT-REBOOT) when it is On again. NVUE answers at the lease
(`:443` and `nvos-<serial>`, through the site gateway) only while NVOS runs. The model holds one
lease per device, and a switch tray's is its BMC's, so NVOS's lease is committed as a `state`
event on the port's path (field `lease`, from the address it held to the new one) that the
adapters serving NVOS follow. `stack-inputs/expected-machines.json` gives each switch tray's NVOS
management MACs as `nvosMACs`, beside its `bmcMAC`. **Why:** a stack finds a switch's OS by that
MAC alone: NICo will not manage a switch whose expected entry has none (`No NVOS MAC addresses on
expected switch`), waits until a DHCP request from one has created its interface
(`WaitForOsMachineInterface`), and reaches NVUE, NMX-C and power control at that interface's
address (`NVOS MAC or IP not available` without it); a site's inventory lists the MAC as it lists
the BMC's. What NVOS's DHCP client sends is not published: the twin's sends no vendor class, as
NICo's own switch simulator sends none, and the fidelity report says so. **Amends:** D38.
**Reversed if:** the model holds a lease per port; the events become the port's state.

### D47 — A stack's own subnet manager runs against ibsim, fed from the model
For stacks that run a subnet manager or read the fabric with infiniband-diags (05's "InfiniBand:
subnet manager"; 06's vendor-neutral "OpenSM" slot), the `ibsim` adapter renders each InfiniBand
fabric as a topology in ibnetdiscover's format and runs ibsim on it; OpenSM and the diags reach it,
unmodified, through ibsim's preload library in place of `/dev/infiniband`. The topology is a pure
function of the model's structure, named as the `ufm` adapter names it: each switch once, with the
GUID of its first InfiniBand port (UFM REST's system GUID) shared by all its ports; each InfiniBand
port of a host a one-port channel adapter carrying the model's port GUID, with node GUID = port
GUID − 1 because ibsim answers PortGUID = NodeGUID + port number; node descriptions as UFM REST's;
a model GUID longer than 64 bits cut to its leading 64. The fabric manager appliance's HCA comes
first, so a subnet manager attaches where UFM runs its own. The model's link state is applied while
the twin runs through ibsim's console, `Unlink` when either end of a cable is down by
`engine.PortUp` (a pulled cable, a port fault, a host off, a switch without AC) and `Link` when
both are up again, on the event that changed it, so the SM receives the switch's trap 128 and
sweeps as it would. What ibsim then holds (port logical state, LIDs, forwarding tables, the SM's own
state) is the substrate's and the stack's SM's, not the model's (D19); the fidelity report labels
the fabric SIMULATED, with no data plane. Once a subnet manager has assigned LIDs in ibsim, UFM
REST serves those LIDs, read from ibsim (its console `Dump`, at most twice a second, through
package `smstate`, so neither adapter imports the other), as a UFM serves what its embedded
OpenSM assigned; without one it serves LIDs of its own, kept like guid2lid. Its port states stay
the model's. Where no ibsim runs (macOS), the topology is still written to the state directory.
**Why:** UFM REST serves the model's InfiniBand (D25: NICo's call list), but a stack whose fabric
manager is OpenSM drives SMPs and reads what a subnet manager assigned; ibsim answers those MADs
from a topology file, so the model can be that file and need not be reimplemented as a MAD
responder. Running it (`compat/opensm`) found three things a projection of the model could not
show, all since fixed: the `rail` generator built no spine tier, so one SM reached one rail leaf of
20 while UFM REST reported every port Active (the generator now builds `spines`, default 2); the
QM9700 profile's GUIDs were 72 bits (identity/v1 now derives 8 − len(prefix) bytes); and UFM REST's
LIDs were its own (now the SM's, above). **Refines:** 05 (InfiniBand: subnet manager).
**Reversed if:** a stack needs the SM's port states through UFM REST (then the `ufm` adapter reads
them from ibsim as it reads LIDs), or a data plane.

### D48 — A `vm` host's NICs are cabled to the twin's switch ports; the segment gateway routes to the stack
Each NIC of a `vm` host is a QEMU `stream` netdev to a unix socket the twin holds, with the model's
MAC: the twin is the switch port the model cables that NIC to (`netsim.HostPort`), in userspace,
on any host. The guest's DHCP enters the twin relay of the port's segment at that port, so the
relay inserts the circuit id, remote id and link selection the cabling implies and forwards to the
segment's server (the stack's, on a `dhcp: stack` network), and its replies leave the port as a
relay delivers them. The segment gateway is a router with the switch's MAC (gVisor's netstack, as
on the TAP substrate) that routes the guest's traffic to three places and nowhere else: **at L3,
without NAT**, a routed site network the stack's outputs name (`siteNetwork`): a Linux network
namespace whose TAP is the far end of a frame link from the router, where the stack's services
run and see the guest's own lease as its address; an estate endpoint at its site address (the
site gateway's routes); and a stack service on this host at the site address the outputs name
(`siteServices`), through a proxy that terminates the guest's TCP (the service then sees this
host's loopback address). What the guest's DHCP was leased and every connection it opened or was
refused are committed as `observe` events on the port's path. The host's **boot options are its
firmware's**: the observer reads the machine's UEFI variable store whenever the firmware writes
it and commits the load options (`nvram.bootOptions`), which the BMC serves as the system's
BootOptions (display name, UEFI device path, alias, at ids in the captured BMC's style) and
BootOrder in place of the capture's, and the NICs those options name as the system's
EthernetInterfaces (MAC, the interface's device path); a boot order set through the BMC is written
into the store before the machine next starts, a restart with one pending being a cold start. The machine's TPM is manufactured on first use with RSA and ECC EK
certificates and a platform certificate signed by the estate CA (`swtpm_setup`, `swtpm_localca`),
as a vendor provisions one. Two networks relayed to the same stack server share one upstream relay
leg. **Why:** QEMU user-mode networking put the guest on QEMU's own NAT, where no stack's DHCP or
boot service is; on macOS a TAP or a vmnet interface needs root or an entitlement; and running NICo
found that its PXE service identifies a booting host only by the TCP peer address (it ignores
`X-Forwarded-For` by design) and nico-api's `DiscoverMachine` the same way, so a proxy cannot carry
what they key on, while a namespace the twin routes into can (on macOS no native process can see a
guest's own address, so the Ready path runs on Linux). A lifecycle manager picks the host's boot
option by the firmware's own name for it ("UEFI HTTPv4 (MAC:…)", an alias and a device path with
the NIC's MAC), which the capture's options, naming the captured machine's NICs and disks, never
matched, and takes the host's NICs from the system's EthernetInterfaces (NICo waits there for a
zero-DPU host's boot NIC). NICo answers a relay at one fixed port, which two upstream legs could not share.
**Supersedes:** the first `vm` implementation's `user,restrict=on` NICs (D42). **Amends:** D34,
which refused `vm` devices on the loopback substrate. **Reversed if:** the TAP substrate (D20) gives
`vm` hosts TAPs on their segments' bridges, where the gateway can be a real router; the observer
contract stays. *Amended by D52's amendment:* the site gateway routes `siteServices` for stack
processes too, and a switch port's relay serves more than one DHCP client behind it, each by its
own MAC (a BlueField's BMC and its Arm).

### D49 — Container hosts: real kubelets whose GPUs are the model, through Mokka
A twin host's Kubernetes software may run on a **container host**: a real kubelet and containerd
in a container (a Kind node) registered under the host's Node name (`<rack>-<device>`, as the
`kwok` projection and the dcgm-exporter impersonation name it) and labelled
`dc-twin.io/host=container`, with NVIDIA's Mokka (nvml-mock: a mock `libnvidia-ml.so`, driver
tree, CDI specs and NRI injection) staged on it from a GPU profile the twin renders from the model
(`internal/mokka`, `cmd/dctwin-mokka`): the NVML name, count, identity/v1 UUIDs and serials, the
twin's PCI bus numbering, memory, VBIOS, the NVL domain's cluster UUID and clique and the tray's
rack placement, written over Mokka's own profile of the same silicon, which supplies what the model
has no source for. While the twin runs, each node's Mokka override document (Mokka's one runtime
mechanism, re-read by every loaded library on a one-second TTL) is rendered whole from committed
model state: an accelerator fault whose catalogue declares a `shim: {driver: nvidia/mokka}` effect
becomes that GPU's failure block (`xid-79` → `fallen_off_bus` with Xid 79 on the NVML event set),
and clearing it empties the block. A container host is not a fidelity level of the estate: the
device stays `model` in the twin (whose fidelity report still lists the shim effect as recorded
only), and the container host is software run beside it. Real: the kubelet, containerd, the
device plugin, GFD, NFD, the DRA driver, dcgm-exporter, `nvidia-smi` and the pods. The twin's: the
GPUs' identity and fault state. Neither: the OS, kernel, PCI bus, NUMA, architecture and power
(the Docker host's) and every GPU reading the model has no source for (Mokka's). Not carried:
power and AC state, port, thermal and NVLink-lane faults, kernel-log lines (a Kind node's ring
buffer is the Docker host's, shared by every node). Mokka makes its driver tree's character devices
with `mknod`, which the kernel refuses in every user namespace but the first, so a container host
needs a rootful container engine; where the host's is rootless, the cluster runs inside a KVM
guest (`compat/gpu-operator/guest.sh`). **Why:** the Kubernetes-enablement and
Metrics slots (06) need the vendor's real device plugin, GFD, DRA driver and exporter on a kubelet;
the `kwok` projection impersonates the kubelet and runs none of them, and `vm` hosts with kubelets
are M3's. A container host runs them now, cheaply, against the twin's GPUs, and shows where the
twin's projections and the real software disagree (`compat/gpu-operator`). **Amends:** 10's M3
row (Mokka also runs outside `os: twin` guests). **Reversed if:** `vm` hosts run kubelets with the
in-host agent's Mokka; container hosts then remain for runs that need many nodes.

### D50 — The in-host agent speaks on the serial console; a fault's kernel line is printk'd by its kernel module
The in-host agent (`internal/inhost`, [05](05-interfaces.md#inside-a-booted-host-vm-fidelity)) reaches
an `os: twin` guest through the guest's **serial console**, in lines marked `@@dc-twin`, and
through nothing else. The guest sends nothing until the twin attaches, and the twin attaches only
once the guest's OS is up (bytes on the console while the firmware owns it are keystrokes to the
firmware); a kernel record travels base64-encoded, because the vm adapter's boot observer reads the
same console for the kernel's banner and the guest's ready line. A fault's `kernelLog` line is
**printk'd by the agent's kernel module**, `dctwin-kmsg` (`internal/inhost/kmod`): the agent writes
`<level>line` to the module's `/proc/dctwin-kmsg`, and the record the kernel keeps is a kernel
record, facility `kern`, at the catalogue entry's `level` (default 4, `KERN_WARNING`, at which the
NVIDIA driver prints its Xids), with the text whole. The module is built for the guest image's own
kernel (`kmod/build.sh`, in a throwaway container) and goes into the guest's initramfs beside the
agent, which loads it at boot. Every kernel record comes back out as `/dev/kmsg` gives it, kept
once per boot by sequence number as journald keeps its kernel-seqnum: to `kmsg.log`, and, mapped as
journald's `dev_kmsg_record` maps a record, to `journal.export` in the journal export format that
`systemd-journal-remote` writes into a journal file, so a fault's line is a `_TRANSPORT=kernel`,
`SYSLOG_FACILITY=0`, `SYSLOG_IDENTIFIER=kernel` entry with the line as its message, as a driver's
is. Where the image carries no module, or its kernel refuses it, the agent says so when it attaches
(`kmod=absent|refused`) and writes the line to the guest's `/dev/kmsg` instead; the kernel marks such
a record facility `user`, and journald would then take a driver line's `NVRM:` for a syslog
identifier and strip it from the message, so that entry is entered as a driver's printk is and
marked `DCTWIN_FAULT`, `DCTWIN_FAULT_ID` and `DCTWIN_KMSG_FACILITY`, and the fidelity report names
the path. Alpine's mirror keeps only a branch's newest `linux-virt-dev`, so the pinned netboot
image's kernel has no headers of its own: the module is built against the branch's current headers
carrying the guest kernel's release, and kept only if the kernel would load it — its `vermagic`
equal to the image's own modules', and the version (CRC) of every kernel symbol it uses equal to the
one those modules were linked against. A second guest a compat harness boots beside the twin (a
Debian guest with Mokka's NVML, where a glibc agent runs) builds the same source against its own
kernel's headers (`kmod/guest-load.sh`), and the harness's relay enters the twin guest's NVRM
records into that kernel through it. With the stack's kubeconfig the agent also registers the host's
Node and keeps its Lease, as the kwok projection does for `model` hosts (an impersonated kubelet,
D24): Ready while the agent of the running boot is alive and the machine is on, the guest's own boot
ID, kernel, CPUs and memory, never cordoned or tainted by the twin.
**Why:** QEMU on macOS has no vsock device (vhost-vsock is Linux's), and the console is a channel no
stack network carries (D10); NVSentinel's syslog-health-monitor reads only `_TRANSPORT=kernel`
journal entries and its remediation completes on a changed boot ID, so a kernel log forged outside
the guest, or a Node whose boot ID the twin invents, would test neither (found by running NVSentinel
against the twin, `compat/nvsentinel`). A record userspace writes is told apart from a driver's by
its facility, which no userspace write can set; a kernel module's printk is the only way to give a
twin-rendered line the facility a driver's has, and DCGM's host engine reads Xids from `/dev/kmsg`
itself, so the record has to be in the kernel that DCGM's process shares. **Corrects:** 05's
"virtio-vsock only" for the in-host agent; this decision's first form, which wrote through
`/dev/kmsg` and marked every fault entry, now the labelled fallback. **Reversed if:** the substrate
gives every guest vsock or virtio-serial (the channel moves, the protocol stays), or the twin's
guest gets journald (the mapping goes) or the NVIDIA driver itself (the module goes).

### D51 — BlueField BMCs are fronted by the `bluefield` adapter until the engine has dialect handlers
What a BlueField BMC (OpenBMC's bmcweb) does beyond the generic Redfish service is served by the
`bluefield` adapter in front of the engine's service for each `nvidia/bluefield` BMC: it takes the
BMC's site routes over, answers what a BlueField BMC owns and forwards everything else. It owns
certificates and mutual TLS (a Manager Truststore of ten slots; `CertificateService.GenerateCSR`
from a key the BMC generates and holds in memory, lost when the BMC reboots; `ReplaceCertificate`
checked against that key and then served; client certificates verified against the Truststore and
mapped to an account by CommonName), `ResetToDefaults` (Truststore, certificate, OEM settings and the
factory account's password reset, `PasswordChangeRequired` until changed, a BMC reboot), the BFB
push (`SimpleUpdate` to `DPU_OS`: the image fetched, its boot stream read image by image with each
CRC checked, the transfer as task progress, the Arm reset into the stream), BMC firmware pushed to
the HttpPushUri as a DSP0267 PLDM package (staged by the engine under the version its BMC image
carries), the rshim and mode OEM writes, and bmcweb's 200 with a Base Success message where the
engine answers a write with 204. What changes the model goes through the engine (firmware versions,
the account's password, the BMC's reboot, the Arm's reset); the Truststore, the installed
certificate and its key, the update tasks and the rshim and mode settings are the front's own
state, an unsynchronised adapter in D2's sense, which its fidelity report says. The canonical names
it logs are in [14](14-expressions.md#canonical-request-names)'s registry:
`certificate.read`, `certificate.install`, `certificate.delete`, `certificate.csr`,
`certificate.replace`, `firmware.update.push`, `dpu.rshim.set`, `dpu.mode.set`. A pushed BMC image
is staged `applyOn: reset` and runs when the BMC reboots, which DPF requests once the update task
completes (the engine applies a staged BMC component at the BMC's reboot, not only at a reset of
the host). **Why:** DPF in zero-trust
mode does all of this to every DPU before it provisions it, and the engine has no hook through which
a dialect answers a request or chooses a BMC's TLS identity (D25 names a `DialectHandler`; it is not
built): the engine's 204s, its inert `ResetToDefaults` and its one certificate per BMC stopped DPF at
its first BMC write (found by running DPF against the twin, `compat/dpf`). **Refines:** D25.
**Reversed if:** the engine gains a per-dialect handler consulted before dispatch and a per-BMC TLS
configuration callback; the front's handlers move behind them unchanged, and the route takeover
and the forwarding hop go.

### D52 — A BlueField at `vm` has an Arm the BMC's BFB push installs
A BlueField DPU at `vm` fidelity keeps its model BMC (fronted, D51) and gets an Arm: a QEMU aarch64
machine (edk2, an NVMe disk) that the `bluefield` adapter runs as the DPU's substrate (power
observed from it, D19). It runs NVIDIA's software and nothing the twin wrote: with nothing
installed, its UEFI firmware; after a BFB push (SimpleUpdate to `DPU_OS`, the stream saved as the
BMC receives it), the stream's own installer, booted from the stream's Linux image, initramfs and
boot arguments, with the bf.cfg that followed the last image placed as `/etc/bf.cfg`; after the
installer, GRUB's default entry read from the installed disk at every reset, so what the DPU OS
writes to its boot configuration takes effect at its next reset. The installer's ARM capsule (ATF
and UEFI, which it writes to a BlueField's boot partitions and on the Arm reports passed although
the write fails for want of an eMMC) is modelled as firmware: when the installer reports it, the
stream's `info` versions (`BF3_UEFI`, `BF3_ATF`, `BF3_BSP`) are staged on the DPU's `uefi`, `atf`
and `bsp` components and applied at the Arm's next reset, so the BMC's `DPU_UEFI`, `DPU_ATF` and
`DPU_BSP` report the BFB's, which DPF checks before it puts a DPU in service. Nothing is flashed:
the Arm keeps QEMU's edk2. The DPU OS runs in the profile's cost (4 GB); the installer is given 8
GB, the least a 64K-page BFB's installer unpacks its initramfs with (Q1), backed by a file in the
Arm's state directory (QEMU's `memory-backend-file`, shared, removed when the installer ends), so
that the host writes the guest's pages back to disk rather than holding them: anonymous, the 8 GB
guest, QEMU's own copy of the 1.6 GB initramfs and the translation cache exceed a 9G memory cap, and
file-backed the installer finished with QEMU at 5.5 GiB resident. Under TCG the translation cache is
capped at 256 MiB, which QEMU would otherwise grow to 1 GiB. The twin supplies, and the fidelity
report names, what QEMU's `virt` machine lacks of a BlueField and the boot cannot do without: a UART
at the early console (`earlycon=pl011,0x9000000` ahead of GRUB's command line, which follows
verbatim; Linux takes the first earlycon, so `/proc/cmdline` still carries every parameter the DPU
OS set); the boot FIFO at installation (a cpio archive appended to the initramfs); the out-of-band
port's name (a systemd link file matching the NIC's MAC, written into the installed root once,
clean, after the installer); and the out-of-band address (answered on the Arm's cable with a fixed
host .9 in its BMC's segment, because the twin relay serves one client per switch port and a
BlueField's OOB port has two). The Arm's NIC is cabled to the BMC's switch port through
`netsim.HostPort`, so it reaches exactly what D48's guests reach: the stack's site services and the
estate's endpoints. **Why:** DPF's provisioning ends where the DPU OS begins (its agent, the DPU
cluster join, HBN); Q1 showed the BFB installs and boots under QEMU once the early console is given
a UART, and that DPF's first boot needs only a network to run. Run with DPF (`compat/dpf`,
`DPU=vm`), DPF's own DPU agent reports from the Arm and stops at its first operation that needs the
ConnectX; told by its flavor to skip those, the DPU joins its cluster and DPF puts it in service
(Q1). **Refines:** D25, D48, D51. **Reversed if:** the twin relay serves two clients behind one
switch port (the address stand-in goes), or a machine model with a BlueField's UART map, rshim and
ConnectX ports exists. *Amended (2026-10-20): the address stand-in is gone, and the two other
things the first form left to the `bluefield` adapter are the twin's.* **The twin relay serves
several clients behind one switch port:** it keeps each port's clients by hardware address and
delivers a server's reply by the circuit id the server echoed and then, within the port, by
chaddr, as a switch delivers a frame out of the port it learned the MAC on (a port with one client
still takes every reply for its circuit, as before). The Arm's NIC is plugged into its BMC's
switch port by its own MAC (`netsim.Net.PlugRelay(ref, mac)`), a second client behind the port,
so its DHCP is the network's: on a `dhcp: twin` network the twin site DHCP leases it from the
segment's dynamic range (from .200: the port's cabled address stays the BMC's whichever of the two
asks first), on a `dhcp: stack` network the stack's server answers it (where the first form refused
the Arm), and the BMC keeps its lease and its renewals. The Arm's lease is observed (`oob.lease`,
not `lease`, which is its BMC's field on the same device path), and the dhcp adapter's report
counts each shared port's replies by client. **The site gateway routes the stack's site
services:** up gives the substrate the `siteServices` output, and the site gateway routes a stack
process's TCP to a service at its site address, as a guest's segment gateway does, whichever
adapters run; the `bluefield` adapter no longer adds those routes. **A `vm` device is run by one
substrate:** up claims each `vm` device for one enabled substrate adapter that accepts it, a
specialised one (`bluefield`, which runs only BlueFields' Arms) before the general `vm` adapter,
in `--adapters` order among equals, and each plans only the devices claimed for it, so
`--adapters …,vm,bluefield` runs a BlueField's Arm once (the `vm` adapter had planned every `vm`
device, and the engine kept whichever substrate attached last). **Why:** the stand-in gave the Arm
an address no site DHCP chose and refused `dhcp: stack` networks, stack processes reached the
stack's services at their site addresses only when an Arm ran, and a BlueField at `vm` could not
run beside `vm` hosts. **Amends:** D48 (the site gateway, not only a guest's segment gateway,
routes `siteServices`).

### D53 — A firmware update task lives in its BMC and is lost when the BMC goes down
An update's task (`firmware.update.simple`, `.multipart`, `.push`, and the RMS updates that start
the same tasks) runs only while its BMC is up. When the BMC goes down while the task is running —
its reset (`Manager.Reset`, `ResetToDefaults`, the `generic/bmc/reset` fault), the loss of its
standby power (an AC cycle, a reseat, a feed, outlet or isolation that removes the device's input),
or a hang (`generic/bmc/unreachable`) — the task ends there: `TaskState` Exception, its end time the
moment the BMC went down, its percentage where it stood, the Redfish message `TaskAborted`, and a
`task.<id>` state event in the log. Nothing is staged and nothing is applied; once the BMC answers
again the task reads Exception, never Running and never Completed. A BMC that is down refuses an
update outright (`ErrBMCDown`, as it refuses a power request). An update whose task **completed**
before the BMC went down is unaffected: its image is staged, and a BMC component staged
`applyOn: reset` is applied when the BMC reboots (D51), so DPF's order — the task completes, DPF
resets the BMC — still lands, and a second push DPF makes in the second before the reset takes the
BMC down (it reads the version again within about 100 ms and finds the old one, `compat/dpf`) is
accepted, then lost with the BMC, while the first push's image is applied at the reboot. **Why:**
the engine completed the task on its own timer whatever happened to the BMC meanwhile, so an
update survived a reset, a power loss or a hang that a real BMC's would not, and a stack's recovery
from a lost update (polling a task that never completes, re-pushing after a reset) went untested.
DMTF's TaskState offers Exception ("stopped due to an exception condition"), Interrupted ("expected
to restart") and Cancelled ("by an operator or internal process"); the task does not restart, so
it is Exception, with the TaskEvent registry's `TaskAborted`. bmcweb, which holds its tasks in
memory, answers 404 for the task after its reboot instead; the twin keeps the task so that its
numbering stays stable and a client keyed on its id (RMS's jobs, which treat a missing task as
still running) sees it end — a client polling it sees a failed update either way. **Amends:** D51
(the BMC's reboot applies what a completed task staged, not what a running one would have).
**Reversed if:** a dialect's behaviour is captured that resumes an interrupted update after the
BMC's reboot (then that dialect's tasks go Interrupted and resume), or a stack is found that
behaves differently on a 404 from a rebooted bmcweb than on an Exception (then bmcweb dialects
forget the task, with task ids that do not collide).

## Open questions

### Q1
**BlueField.** Can a BFB's kernel and initramfs, extracted with `mlx-mkbfb`, boot under QEMU
aarch64 well enough to run the DPU agent and HBN? *Spike before M6.* **Partly answered (2026-10-19
and 20, `compat/dpf/q1.sh` and `compat/dpf` with `DPU=vm`):** the BFBs are public
(`content.mellanox.com/BlueField/BFBs`, NVIDIA's licence, never committed: D13); DPF's HBN guide
installs `bf-bundle-3.5.0-89_26.07_ubuntu-24.04_64k_prod.bfb` (1,677,035,416 bytes), and a
4K-page build of the same bundle exists. Each is a boot stream of 49 images: boot loaders, a UEFI
capsule, boot arguments, an `info` inventory, the Linux `Image` (LZMA, Ubuntu
`6.8.0-1030-bluefield`) and a 1.6 GB installer initramfs holding the DPU OS as a 1.5 GB
`image.tar.xz`. Found:
- **The kernel boots on QEMU's `virt` machine.** The 4K-page kernel under HVF on Apple silicon
  reaches its root mount in 0.4 s; the 64K-page kernel (the guide's) prints nothing under HVF,
  because Apple silicon has no 64 KB translation granule, and boots under TCG (to the root mount in
  about 2 s of guest time, behind edk2 for aarch64 on QEMU 10.2 only with `-cpu neoverse-n1` or
  `cortex-a57`: with `-cpu max` edk2 prints nothing past its banner).
- **The BFB's own installer runs to completion** (2026-10-20, the guide's 64K BFB under TCG on
  x86_64, 4 vCPUs, 8 GB, edk2, 777 s; earlier the 4K BFB under HVF as far as the host's disk
  allowed). It needs 8 GB of guest memory (it unpacks its 1.6 GB initramfs into a RAM file system of
  half the memory; 4–6 GB fail for the 64K kernel, 4 GB for the 4K one). Every BlueField probe fails
  (no IPMB on `i2c-1`, no ConnectX/MST device, no eMMC, no `RshimMacAddr` EFI variable, no boot FIFO
  and therefore no bf.cfg) and it carries on: it partitions the NVMe disk, extracts the DPU OS
  (540 s of the 777), rebuilds its initramfs, installs GRUB with shim for arm64-efi, writes the
  `ubuntu0` UEFI boot entry, then reports its firmware steps passed without hardware to apply them
  to (the ATF/UEFI capsule fails on the missing eMMC and is reported as passed; the BMC components
  are skipped for want of credentials; the NIC firmware is "the same as provided") and reboots.
- **The installed DPU OS does not boot on `virt` unmodified.** edk2 starts the installer's
  `ubuntu0` entry, shim, GRUB and its two-second countdown, and the kernel's EFI stub exits boot
  services; then nothing more, with one vCPU busy. GRUB's command line carries the BFB's
  `earlycon=pl011,0x01000000` (the installer rewrites the address to BlueField-3's `0x13010000`
  only when it finds BlueField-3's ACPI table), which on `virt` is inside the firmware flash. QEMU's
  pflash trace shows the kernel writing `[` and a space to it: the flash takes 0x20 for the first
  cycle of a CFI block erase and answers every later read with its status, `0xA0`, whose bit 5 is the
  PL011's "transmit FIFO full", so the kernel waits on the second character of its first line
  (39 million reads a minute). With `virt`'s UART address the same kernel prints at once.
  With that one argument changed (`q1.sh`'s `BOOT_EARLYCON`, booting GRUB's kernel, initramfs and
  command line directly) **the DPU OS boots**: Ubuntu 24.04.4 to a login prompt in 111 s, the BFB's
  default cloud-init finished by 361 s (it enables containerd and kubelet and imports the bundled
  container images); `mlx_ipmid`, `systemd-networkd-wait-online` and SPDK's `vhost` fail, and the
  only network device is QEMU's: no `oob_net0`, `tmfifo_net0` or ConnectX ports.
  Given **DPF's bf.cfg** (the one DPF rendered for a DPU at PrepareBFB, handed to the installer as
  `/etc/bf.cfg` in a second initramfs archive where the boot FIFO would put it), the installer runs
  DPF's hooks (`bfb_modify_os` writes DPF's cloud-init; its BMC user and BMC firmware steps fail for
  want of IPMI and the out-of-band port) and the DPU OS boots as DPF's named DPU and runs DPF's
  first boot: DPF's CA trusted, then `apt-get install dpu-agent` from the bfb-registry's `/deb`,
  refused 60 times because the registry address DPF wrote is the harness host's loopback, and
  `cloud-final` fails. That is as far as a DPU OS gets without the twin's help.
- **What a `vm` DPU would need from the twin** for that OS to become a DPU that DPF can provision
  and HBN can run on, in the order the runs above meet them: a UART where GRUB's `earlycon` points
  (or a BlueField-3 ACPI table, so that the installer writes 0x13010000, and a UART there); the
  BlueField boot FIFO (`MLNXBF04:00/bootfifo`), through which the BMC's rshim push hands the
  installer the rest of the stream and the bf.cfg DPF appends (`q1.sh` stands in for it with a
  second initramfs archive) — the twin's BMC already receives and checks that stream (D51) and would
  hand it over; `oob_net0`, the out-of-band port the `mlxbf_gige` driver names, on the management
  network, which DPF's netplan brings up by DHCP and through which the DPU reaches the bfb-registry,
  the host cluster's API and the BMC (the installer's BMC firmware flow needs it too); the
  bfb-registry's `/deb` repository with DPF's arm64 `dpu-agent` package, which DPF builds from its
  source; IPMI towards the BMC (`mlx_ipmid`, the installer's BMC user); rshim's `tmfifo_net0`
  between the host and the DPU (DPF's agent syncs its clock over it); and the ConnectX ports
  `p0`/`p1` with their representors and SFs (OVS-DOCA, HBN's uplinks), which have no QEMU device.
- **As a `vm` DPU with DPF** (D52, `compat/dpf` `DPU=vm`, 2026-10-20, the whole run in a 9G
  memory cap): the twin now supplies the first four of those (the UART, the boot FIFO's bf.cfg,
  `oob_net0` with an address on the management network, and the `/deb` repository with DPF's
  `dpu-agent` built from its source). The BMC's push installs the BFB on the Arm with DPF's bf.cfg,
  the DPU OS boots as DPF's named DPU, DPF's first boot installs the agent from the registry at its
  site address, and **DPF's DPU agent reports to DPF** (`lastStartupTime`; DPF moves the DPU from
  OS Installing to DPU Config). The agent then runs every operation that needs only an operating
  system and a network (13 conditions True, among them the kernel command line written to GRUB and
  containerd configured) and stops at the first that needs the ConnectX: `nvconfig` finds no
  physical ports through devlink (`no physical ports from devlink (p0/p1)`) and retries for good;
  DPF waits for the reboot method the agent reports after it. So with the guide's flavor the DPU
  does not join the DPU cluster. With a flavor that tells the agent to skip the ConnectX's steps
  (`AGENT_SKIP=connectx`: a systemd drop-in among the flavor's `configFiles` adding the agent's own
  skip flags for the NVConfig, the reboot, the kernel parameters, SFs, VF MACs and the OVS
  script), the agent starts its kubelet with DPF's `kubeadm join`, **the DPU joins the DPU cluster
  as a Ready Node** (kubelet v1.34.11 against the 1.37.0 API server), and once the twin modelled
  the installer's ARM capsule (D52), whose versions DPF checks through the BMC, **DPF puts the DPU
  in service, phase Ready**, 403 s after the Arm's reset into its OS. HBN is not deployed: DPF's
  DPUService controller and Argo CD are not run, and its pod could not be placed anyway, its
  DPUServiceTemplate asking 6Gi of memory (the Node allocates 3.3 GiB) and four
  `nvidia.com/bf_sf`, scalable functions of the ConnectX. Its chart and image are fetched from NGC
  without an account. Memory: the installer needs its 8 GB guest file-backed to fit the cap
  (anonymous it is killed at the cap); the DPU OS at 4 GB beside the twin, both clusters and DPF's
  controllers peaks at about 6 GiB of the 9. What stays open is the ConnectX: `p0`/`p1`, their
  representors and SFs, which have no QEMU device.

### Q2
**Wrapping `bmc-mock`.** Can NICo's `bmc-mock`, or its successor, take its state from outside?
Its libvirt backend suggests a seam. If it can, D7 is reversed and D25's binding applies to it.
*Closed by D35: the core's engine binds captured trees; `bmc-mock` is not wrapped.*

### Q3
**SONiC-VS against NICo's switch expectations.** BGP unnumbered toward DPUs with NICo's ASN
scheme, its EVPN route targets, and a default route into the overlay. Its ISC `dhcrelay` has no
RFC 3527 link selection and its circuit-id format is `hostname:interface`; does NICo's Kea hook
parse that, and is giaddr selection enough for every NICo flow? Is the relay's source-interface
option enabled in containerlab's images? Cumulus VX is no longer downloadable on its own.
*Answered by M2.*

### Q4
**MaxLPS and DSX Flex.** Can they be obtained, under what licence, and do they run against a
shimmed NVML? *Gates their part of M5.* *Partly answered (2026-10-19):* not obtainable. MaxLPS's
documentation requires NVOnline access and its software, Dynamic Power Software, is a developer
preview for authorised collaborations; DSX Flex is a set of specifications, not software. Open
until NVIDIA publishes them.

### Q5
**TPM attestation end to end.** An swtpm endorsement certificate issued by the estate's CA,
uploaded through NICo's `tpm_ca add`, with a PCR policy over OVMF's measurements; swtpm state
persisted per device path so a reseat keeps its EK; scout's probe order `/dev/tpmrm0` then
`/dev/tpm0`. *Answered by M1.*

### Q6
**Scale-out.** How should one estate be partitioned across hosts: VXLAN between segments,
containerlab's multi-host mode, one engine with remote adapter shards? *Before M11.*

### Q7
**AMD and Intel shims.** Do AMD SMI and HLML have upstream mock or injection modes, or must the
twin build library shims as Mokka does for NVML? *Before M8 and M9.*

### Q8
**NMX-C telemetry.** What does the subscription stream carry, and at what rate, so that
health-gated allocation can be tested? NICo's mock returns UNIMPLEMENTED for it. *Before M4's exit.*

### Q9
**Fleet Intelligence backend.** May a stub implement the agent's enrolment and node APIs for
testing, under the agent's licence and NVIDIA's terms? Until answered, the agent runs only in
offline mode.

### Q10
**Provenance and licensing of captured and derived assets.** What may be captured from a vendor's
BMC and published under Apache-2.0? Scrubbing covers identities, but OEM resources and message
registries may carry vendor content; topic dialects derived from DSX Exchange's AsyncAPI schemas
and vendor SNMP MIBs raise the same question. *Before the first captured mockup is committed;
`pack.yaml` `assets` records the answer per asset.*

### Q11
**NVOS.** Is there a runnable NVOS image, or is emulating the NVUE REST API (and now SSH/SFTP for
RMS) the ceiling for switch trays?

### Q12
**Closed by D32.**

### Q13
**DSX Air as an optional backend.** Should an estate be able to delegate its network fabric or its
DPUs to NVIDIA's cloud twin? It would raise fidelity there, at the cost of the twin being
standalone (G8).

### Q14
**Console rendering at hall scale.** Canvas 2D or WebGL for the floor plan, and which graph
layout library for fabric topology, decided by measuring a hall of several thousand racks and a
rail-optimised fabric of several hundred switches. *Before the M0 console.*

### Q15
**Injecting the shim into a stack-installed image.** Is there a supported way to get Mokka and the
in-host agent into an OS that NICo installs (an image hook, a cloud-init stage, a bind-mounted
volume), so that `os: stack` hosts could also serve in-host tests? Does Mokka support runtime
fault injection, or does fault fan-out at `vm` need a driver reload? *Spike before M3.*

### Q16
**Mokka's sysfs for Go consumers.** Mokka's PCI and InfiniBand surfaces are `LD_PRELOAD`
interception, which Go binaries bypass. Does a bind-mounted, model-driven `/sys/class/infiniband`
tree satisfy NVSentinel's NIC health monitor, and do DCGM diagnostics under Mokka return canned
results as assumed? *Answered by M3.*

### Q17
**arm64 hosts for GB-series `vm` trays.** Which arm64 KVM hosts (Grace, Ampere, cloud) run the
substrate, and what does a `vm` GB300 tray cost there? Until measured, GB trays are `model` on x86
and the M4 conformance exit is arm64-only.

### Q18
**NICo's leak policy.** The overview mentions gravity-aware handling of trays below a leak source;
the operations guide's default policy is "shut down all leaking trays" with a threshold for the
isolation request, and the BMS path powers nothing off. Which is current, and is the policy
configurable? *Before M5's scenario is final; the scenario asserts the documented default.*

### Q19
**The first dialect.** Which device on NICo's hardware compatibility list has the smallest OEM
surface in `libredfish` (the generic AMI path, DGX H100 "Viking", or Dell's XE9680 with its job
queue), so that M0 and M1 implement one dialect completely rather than three partially? *Decides
M0's scope and whether `oem-dell` ships at M1.* *Closed by D35: every capture libredfish ships is
bound at once, and libredfish's own integration suite is the completeness test.*

### D54 — A twin in a cluster may serve its control API beyond loopback, by the operator's choice
`dctwin up --allow-remote-control` lets `--listen` be an address beyond loopback, so a twin in a
Kubernetes cluster can be reached at a URL through an Ingress; without the flag the API still
refuses any address but loopback. There the estate token is the only authentication: whoever
holds it is a designer (15). So the operator keeps the token (`--token-file`, from a Secret the
chart makes once and keeps across upgrades), the server compares it in constant time, and the
console never puts it in a URL it requests: it reads `#token=` (a fragment, which no proxy sees)
or `?token=` from the address, takes it out of the address bar, keeps it for the tab, sends it in
the `Authorization` header (the event stream too, read with `fetch` instead of `EventSource`), and
asks for it on a twin's page rather than falling back to the demo. The event stream sends a
comment every 20 s and `X-Accel-Buffering: no`, so a proxy neither buffers it nor closes it when
quiet, and the console reconnects it with a backoff (1 s, doubling to 15 s, and from 1 s again after
a stream that lasted 5 s). Every other response
is gzip-compressed for a client that accepts it: the device list the console polls every 5 s is
1.2 MB for a 354-device hall and 46 KB compressed, which decides whether the console is usable
over a wide-area link. The chart enables the flag only with its control Service or Ingress, and its NetworkPolicy
lets only the named peers (the Ingress controller) reach the control port, so the software under
test, on the same cluster network, cannot reach it; the site gateway still routes only to estate
endpoints. **Why:** a team running the twin in a cluster wants it at a URL, and a port-forward per
person is the only way otherwise; a shared token behind TLS, a NetworkPolicy and whatever login
the Ingress puts in front is enough for a twin that drives no real hardware. **Amends:** 15 (the
control zone on no twin network: in a cluster it is on the cluster network, closed by the
NetworkPolicy). **Reversed if:** OIDC (15's shared mode) is built; then a remote API takes users
and roles, not one token.

### D55 — SONiC-VS runs SONiC's bgp and gnmi containers; FRR is configured from CONFIG_DB
Beside each `sonic-vs` switch, in its network namespace and sharing its `/etc/sonic` and redis,
the twin runs SONiC's own **bgp** (`docker-fpm-frr`) and **gnmi** (`docker-sonic-gnmi`)
containers, pinned at the dhcp_relay's build (D44: build artifacts, by sha256, loaded under a
local tag), as a switch runs them beside swss. The switch container no longer starts the routing
daemons `docker-sonic-vs` carries (zebra, staticd, mgmtd, fpmsyncd): they are the bgp
container's. CONFIG_DB is in SONiC's **unified** routing mode (`docker_routing_config_mode:
unified`, `frr_mgmt_framework_config: true`), so frrcfgd renders FRR from CONFIG_DB's `BGP_*`
tables at start and applies every later write to them; the twin writes the fabric's numbered eBGP
there (`BGP_GLOBALS`, `BGP_NEIGHBOR|default|<peer>`, …, each session with a permit-all route-map
both ways, since FRR exchanges nothing on an eBGP session without a policy) and nothing into FRR. A VRF, a VNI or an
EVPN address family a stack writes to CONFIG_DB reaches the kernel through SONiC's managers
(vrfmgrd, vxlanmgrd) and FRR through frrcfgd. Every real switch has a **Loopback0**, its router
id, from the top of the underlay down, redistributed into BGP; the gnmi container answers there on
port 8080 over TLS with a certificate the estate CA issues at `up`, and accepts any client whose
certificate the same CA issued (`client_auth`, `user_auth: none`): `stack-inputs/switches.json`
names each switch's loopback and gNMI address, beside `switch-client.{crt,key}` and
`switch-ca.crt`. gNMI reads every SONiC database and writes CONFIG_DB through SONiC's YANG models
(the management framework's translib, e.g. `/sonic-vrf:sonic-vrf/VRF/VRF_LIST`); its native
CONFIG_DB writes go through the host's D-Bus services, which no container runs, and fail. The twin
supplies `/etc/sonic/constants.yml`, which a switch has from its host image and the bgp container
reads. The bgp container loads its rendered `frr.conf` as soon as bgpd runs, which can be before
bgpd answers; `up` checks that FRR holds the instance and loads it again (`vtysh -b`) until it
does. A VRF needs the Docker host's kernel to have VRF devices and a VNI its vxlan driver: `up`
probes for both in a switch's namespace and the fidelity report says what it found, since a
host without them (a stock Colima VM has no `vrf` module) makes SONiC's managers and FRR refuse
what is written. **Why:** tenant networking (VRFs, VNIs, EVPN) is configured on SONiC through
CONFIG_DB, and only SONiC's own config daemon in its own bgp container takes CONFIG_DB to FRR as
a switch does; the twin rendering bgpd.conf itself froze FRR at `up`. gNMI is the management
interface SONiC switches are automated through, and an in-band loopback is where a fabric's
automation reaches it. **Amends:** D44 (the twin no longer writes bgpd's configuration).
**Reversed if:** SONiC publishes a VS image whose own containers run as a switch's do (then the
twin starts that, not its parts), or a stack needs gNMI at the management port's address (then
the switch's management port leases an address as NVOS's does, D46).

### D56 — Cumulus is NVUE emulated over what Cumulus is built from: `generic/nvue-frr`
Cumulus Linux is not freely redistributable and Cumulus VX has no standalone image after 5.13, so
`cumulus-vx` stays registered and not runnable. **`generic/nvue-frr`** is a switch built from what
Cumulus Linux is built from (Debian bookworm, FRR, ifupdown2, ISC dhcrelay; native on aarch64 and
x86_64), configured the way Cumulus is: through **NVUE**, which the twin emulates (package
`internal/nos/nvue`). Its ports are `swp<n>`, n the port's place on the front panel. At `up` the
twin applies the switch's startup configuration from the model through NVUE (hostname, Loopback0,
the rack segment's access ports in `br_default` with the gateway on the VLAN's SVI, addresses on
fabric and service ports, BGP with a numbered neighbour per fabric link, the DHCP relay), then
serves NVUE's REST API at the switch's Loopback0, port 8765, over TLS with a certificate the estate
CA issues, from a socket made in the switch's own network namespace, so it is reached in band as
gNMI on SONiC is (D55); user `cumulus`, with a password `stack-inputs/switches.json` gives.
Revisions are NVUE's: `POST /nvue_v1/revision`, `PATCH`/`DELETE` of any path with `?rev=` (a JSON
merge; null unsets), `PATCH /nvue_v1/revision/<id>` `{"state":"apply"}`, `GET` of any path at
`?rev=applied|startup|<id>`. Applying renders the tree as Cumulus does, to
`/etc/network/interfaces` and `/etc/frr/frr.conf`, and runs the switch's own `ifreload -a` and
`frr-reload.py --reload` (each VRF's stanza given to vtysh first, so frr-reload sends no `vrf`
line, which its diff could put in a `router bgp` context, D57), and restarts dhcrelay when its arguments change; a revision that cannot
render is `invalid` before the switch is touched, one a tool fails on is `apply_fail` with what it
printed, and the applied configuration stays the last that applied. A request's body has a minute to
arrive (a change's at most 1 MiB), and is refused (400) after it; a client slow to send or to read
holds up no other. Only part of NVUE's schema is
emulated (interfaces, the one bridge domain, VLAN VNIs, VRFs with L3 VNIs on VLANs from 4024 up,
BGP per VRF with ipv4-unicast and l2vpn-evpn, the NVE, EVPN, the default VRF's relay); a path
outside it is refused by name. A VNI is a VXLAN device of its own in the bridge, not Cumulus 5's
single VXLAN device. **Why:** stacks automate Cumulus switches through NVUE, and the twin needs a
switch they can configure for tenants (VRFs, VNIs, EVPN) on any host; the data plane and routing
must be real for the configuration to mean anything, and FRR, ifupdown2 and the kernel are what a
Cumulus switch uses for both, so only NVUE, the layer above them, is emulated, and labelled so.
**Narrows:** D4's "the NOS's management API is emulated where no runnable image exists" (Q11) to
NVUE's schema as listed. **Reversed if:** a Cumulus VX image an operator supplies runs here; then
`cumulus-vx` becomes runnable beside this.

### D57 — A `vm` host's port on a real NOS is that switch's port: its NIC spliced onto a TAP
On the TAP substrate, each data port of a `vm` host (its host ports: the ports its OS sees, D48)
that the model cables to a real NOS's front-panel port is that switch's port. The substrate makes
it a TAP in the twin's namespace with the switch port's MAC, moves it into the NOS's namespace and
names it as the NOS names the port (`swp<n>`, `eth<n>`), as a BMC's endpoint is (D45); its carrier
follows `engine.PortUp` (the cable, a port fault, the host's power). The NIC's QEMU stream cable
(D48) is spliced onto the TAP (`netsim.Splice`): frames cross unchanged both ways, and the switch's
VLAN, relay and routing carry the guest; the twin relays and routes nothing for the port. The
switch carries each of the host's networks as its rack segment's VLAN with the segment gateway
(the network's /24 for the rack, numbered as a DHCP network's segments are),
relaying by giaddr to the stack's server when the network has DHCP; a network without DHCP gets
the VLAN and gateway alone, and the host is addressed by its OS. A switch carrying two networks'
segments of one rack gives each its own VLAN id (`Vlan<1000 + segment index>`, else the next one
free). The observer contract is D48's: each DHCP message the splice carries is observed (the lease
is a `lease` event on the port, relayed "by the switch"), and each connection the guest opens (a
TCP SYN, a first UDP datagram) is a `flow` routed by the switch. A port on a model switch, and
every port on the loopback substrate, keeps the twin's switch port and gateway (D48). Every `vm`
NIC, spliced or not, has the carrier its cable has: the vm adapter sets each NIC's link through
QMP `set_link` from `engine.LinkUp` (cabled, the cable in, no port fault) and the far end's port,
so a pulled cable is link-down in the guest as it is on the switch. The in-host
agent gains `exec` (a script, base64 on console lines of at most 2 KiB of it each, run once it is
whole; answered with its exit code and all of its output, in pieces that each carry an MD5, because
the kernel writes to the same console: the twin asks again for a piece that did not arrive as it was
sent, and output over 1 MiB is an error rather than cut), the twin's own hand in an `os: twin` guest, which the twin's guest
needs to configure its NICs; no stack is given it (D10). **Why:** a tenant's traffic across a VRF
or a VNI could not be sent from a server: the guest's NICs reached only the twin's userspace
gateway. The TAP is what D45 already makes a switch port of; splicing the existing cable onto it
keeps QEMU's command line, power cycles (each new QEMU process connects to the same socket) and
the observer as they are, and needs nothing QEMU-side on Linux. **Costs:** a userspace copy per
frame; enough for function, not for measurement. **Amends:** D48 (its "Reversed if": the gateway
of a port on a real NOS is the switch). **Reversed if:** throughput matters; then the TAP's
descriptor is handed to QEMU (`-netdev tap,fd=`) and the observer reads a packet socket on it.

### D58 — NICo's software on a model machine is impersonated on the machine's own network path
At `model` fidelity a BlueField and a host run no OS, so NICo holds every managed host it ingests
at `DPUInitializing/Init`, waiting for the DPU's discovery, and nothing after it (host discovery,
Ready, the rack's maintenance, the NVLink domain) can be tested with NICo on a rack of `model`
trays. The `nicoagent` adapter stands in for what NICo runs on its machines, when the estate
enables the stack's impersonators (D24; the run is labelled impersonated): `nico-dpu-agent` for
every BlueField at `model` (NICo's DPU image and the installed DPU OS's forge-dpu-agent), and
`nico-scout` for every host at `model` (scout). Each machine follows its power: a power-on or a
reset (the engine's events, so NICo's own restarts through the BMC drive it) starts a boot, a
power-off ends what runs.

**The boot** is the machine's UEFI HTTP boot: DHCP as an HTTP client of its architecture
(option 60 in EDK2's five fields, `HTTPClient:Arch:<arch>:UNDI:003000`; NICo's DHCP server offers
any other shape no boot URI), the iPXE the server names fetched and the script built into it run
(NICo embeds its own; one the server names instead when the image has none) by the boot walker's
interpreter, with the machine's SMBIOS as iPXE's settings. It ends at the kernel NICo's boot
service names, at `exit`, or at `sanboot` of a local drive (NICo's answer to a DPU past discovery),
the latter two booting the machine's disk; a boot that fails before any answer (no DHCP offer, a
service down) is tried again after a pause, as UEFI cycles its boot options. The boot walker leaves
a host the adapter boots alone (`Runtime.ClaimBoot`).

**A DPU**, at `carbide.efi`, fetches the root CA from `pxe_uri` and calls `DiscoverMachine`
(reporter DPU_AGENT, the `machine_id` interface from the command line, a BlueField-3's hardware
with the identity the DPU's BMC serves: its system serial as the DMI product serial with the two
placeholder serials a BlueField's DMI carries, from which NICo derives the machine id its site
explorer derived from the BMC, and `BaseMAC` as the factory MAC, by which NICo pairs the DPU with
its host), retried while NICo does not yet know the machine; then, as the installed OS's agent,
over mutual TLS with the machine certificate it was issued, `ForgeAgentControl`
(`DiscoveryCompleted` when told to finish discovery) and `GetManagedHostNetworkConfig` with
`RecordDpuNetworkStatus` reporting the configuration's version applied and the DPU healthy. From
its disk it runs the agent again, once NICo's image has run on it (what it installed is kept in the
adapter's state directory). The agent also answers its host's DHCP, as the forge-dhcp-server it
runs does: the interface NICo configured for the host (the admin interface, NICo's `addresses`
entry: the address, the gateway CIDR, the segment), the boot URI for an HTTP client (the
interface's, else NICo's iPXE on NICo's PXE service), as the `netsim.PortRelay` of the host's port.

**A host** boots through its DPU when the DPU is impersonated (the host PF's MAC, its DPU's
`BaseMAC`, out of the DPU's data port), else on its own provisioning port through the twin relay.
At `scout.efi`, scout calls `DiscoverMachine` (reporter SCOUT) with the host's SMBIOS identity as
the `vm` adapter gives a `vm` host's firmware (the profile's manufacturer and product, the device's
serial and UUID), a TPM EK certificate kept for the host and signed by the estate CA (which the
stack loads as its TPM vendors' CA; NICo derives the host's machine id from it), its boot NIC, and
its GPUs with the NVLink placement NVML reports, from package `nvl` so that it is what the twin's
NMX-C and RMS report for the same GPUs (the rack's chassis serial, the tray's slot and index, each
GPU's fabric GUID); then `RebootCompleted`, and `ForgeAgentControl` until the host resets:
`DiscoveryCompleted`, `CleanupMachineCompleted` (every step OK: nothing is wiped),
`MachineValidationCompleted` (nothing runs).

**The network path** is the machine's own: a userspace NIC (gVisor's netstack) cabled in memory
to a `netsim.HostPort` at the machine's switch port (a DPU's BMC port, as a second client behind it
by the MAC the BMC serves for `oob0`, D52's relay), so NICo's DHCP server sees the machine's MAC
with the port's circuit id and its TCP is routed from its own address: at L3 on the stack's routed
site network (D48; the vm adapter's uplink when it runs), else through the gateway's proxy from
this host's loopback address, which a service that identifies its client by address (carbide-pxe,
`DiscoverMachine`) does not know, as the report says. The routed site network also carries the
namespace's TCP to estate endpoints at their site addresses (`Uplink.SetSiteRoutes`: the router
terminates it and connects to where the twin serves the address), so NICo's nvlink-manager reaches
a switch tray's NMX-C at its NVOS lease. The Forge API is compiled at start from NICo's protos,
obtained at the pinned commit (`nico-forge-proto`; D13 as for NMX-C's). The only model state the
adapter changes is the machines' boot progress, as an observer (`SetBooted`).

**What a site configures around it.** NICo's DPU image installs the firmware its BlueField bundle
carries, and an operator keeps NICo's `dpu_models` catalog in step with that bundle; the image is
impersonated and installs nothing, so the trays path's NICo configuration names the firmware the
estate's BlueFields run (read from the twin) as the bundle's.

**Why:** NICo's state machine past DPU discovery, its rack maintenance and its NVLink partitioning,
and everything Foundry and the console do with a rack NICo makes Ready, are the behaviour under
test; the machines' own software is not, and `vm` machines cannot carry it at rack scale (4 GB a
DPU, a 64K-page image Apple's hypervisor cannot run, a DPU agent that stops at the ConnectX QEMU
does not have, and a tray of GPUs QEMU does not have). machine-a-tron run beside the twin would
replace the twin's BMCs, switches and power shelves with its own mocks and discover from one
address with `allow_insecure_discovery`; the stand-ins keep the estate's BMCs and each machine's
own address. **Refines:** D24, D48, D52. **Reversed if:** `vm` machines run NICo's DPU image,
agent and scout at the scale of a rack (Q1).

### D59 — A shared storage system is an estate list over the storage racks' devices; what it holds is the engine's
A storage system is not a device: it is the storage nodes and drive enclosures of the racks it
selects made one system with protocols, a pool, a protection, networks and a management address,
declared in `spec.storageSystems` from a `StorageTemplate` (as a fabric is from a fabric
template). The compiler checks it: its racks hold nodes of the template's class with pool drives,
its protection fits those drives, its data network has the `storage` role and reaches every node,
its management network the `management` role. What it holds (file systems with their export
rules, volumes with their host mappings, buckets, snapshots, known NVMe hosts) is owned state in
the engine, changed by its management API, by acts and, at `vm`, observed from its nodes' used
bytes; its health, the node serving each object (a node down for `failoverSeconds` hands its
objects to the next node that is up), its used capacity and its alerts (pool nearly full, quota
exceeded, node down, pool degraded or failed, object offline, a fault's) are derived. A system's
faults (`target: {storageSystem: true}`) set its use, take an object offline, fail a node's
storage service or raise an alert. **Why:** a volume made through one API is read back through
Swordfish, a vendor dialect, the exporter, the console, faults and scenario assertions; D2 needs
them to agree, and only the engine orders them (the deep dive's S-Q1, S-Q4). **Reversed if:** a
stack needs storage state that only one protocol reads, as UFM's partition keys.

### D60 — A `vm` host's drives are QEMU NVMe controllers with the model's identity, on a patched QEMU
Each drive of a `vm` host's profile is one NVMe controller on a PCIe root port of its own, in an
NVM subsystem of its own (so its namespace outlives the controller across a hot-plug), with the
model's serial, model and firmware strings (QEMU 11.1 or later) and an EUI-64 from the identity
deriver, its namespace a sparse backing in the state directory that persists across restarts (an
installed OS stays installed), capped at the largest file the host's file system holds. A failed
or pulled drive leaves the guest's bus, a replacement (keeping the bay's identity, as the
subsystem's serial must) comes back empty, a SMART fault sets its critical-warning bits, and a
secure erase with the host off empties the backing. QEMU's NVMe controller advertises namespace
management it does not implement and reports no capacity; `scripts/qemu/build.sh` builds QEMU
with `0001-hw-nvme-namespace-management.patch`, which implements it over the subsystem's backing,
so NICo's scout cleanup (format, delete-ns, create-ns, attach-ns) runs as on a real drive.
**Why:** the deep dive's S-15 and S-Q5: without a real block device a `vm` host's cleanup,
discovery and SKU checks are vacuous. **Reversed if:** QEMU upstream implements namespace
management, when the patch is dropped.

### D61 — A storage system at `vm` is its nodes as `os: twin` guests serving Linux's own targets
At `fidelity: vm` each storage node is an `os: twin` guest whose initramfs adds Alpine's own
packages at the image's release, pinned by digest and obtained with the image (nfs-utils,
e2fsprogs, rclone), laid out for its merged `/usr`, and the twin's `dctwin-storage` script. The
storage adapter drives each node through its in-host agent (D50): its storage address on its
data port (static, `.20` onwards of its segment, numbered over every `vm` system's nodes on the
network, so the data network is `dhcp: none`), an ext4 pool on its first data drive, and the
objects the model homes on it, set up again whenever the node no longer serves them (after a
restart, an object's data is in the pool but its bind mount and subsystem are gone): a file
system bind-mounted at its path under the NFSv4 pseudo-root `/exports` and exported by the kernel
NFS server with its export rules, a volume an nvmet subsystem over a file admitting exactly its
mapped hosts' NQNs on an NVMe/TCP port, a bucket a directory `rclone serve s3` serves. What each
node holds is observed back. Each node's targets are published through the segment gateway the
twin is on its data port: at the node's storage address as a site route for the estate's `vm`
hosts, and on this machine's loopback for clients outside the twin (`dctwin storage credentials`).
**Why:** the protocols are real because Linux's own servers run them, on any host the twin runs
QEMU on, without the host's kernel modules or configfs (the deep dive's S-Q2); the management API
stays the twin's. **Not modelled:** an object's data stays on its home node (a failover moves its
service in the model only), snapshots hold no data at `vm`, quotas are not enforced on the node,
and a client through the published endpoint reaches the node from its segment's gateway address.

### D62 — A DPU's NVMe emulation at `vm` is the twin's stand-in for DOCA SNAP
A BlueField whose profile emulates NVMe (`behaviours.nvmeEmulation`) presents NVMe functions to
its host: owned state, turned on (`NVME_EMULATION_ENABLE`) and given a storage system's volume by
an act or the control API, which maps the volume to the DPU's host NQN in the storage system. When
the host is a `vm` host, the stand-in connects to the volume's NVMe/TCP target as the DPU (a
userspace NVMe/TCP host, `internal/substrate/nvmetcp`) and serves that namespace over NBD
(`internal/substrate/nbd`) to a QEMU NVMe controller hot-plugged into one of the host's spare root
ports, with the function's serial: the host's guest reads and writes the storage system's volume
through an NVMe drive, as SNAP presents a remote volume. A write that fits the command capsule the
target reports (IOCCSZ; 16 KiB of data at Linux's) carries its data in it, a larger one's data goes
when the target asks for it. Each NVMe/TCP command is bounded, and a
session whose connection breaks (the node restarted) is dialled again on the next I/O; a volume a
function presents cannot be deleted until it is detached. **Why:** DOCA SNAP is NVIDIA's binary on
the BlueField's emulation hardware, which a QEMU Arm cannot run (the deep dive's 5.3). **Not
modelled:** the function's PCI id is QEMU's, the stand-in runs beside the host's machine rather
than on the DPU, and DPF's `DPUVolume` objects are not read (the twin's API attaches).

### D63 — Storage management APIs: Swordfish for the generic system, vendor dialects scoped by their CSI drivers
A storage system serves its template's manager at its management address (`.5` onwards of its
first node's rack segment): `generic/swordfish`, SNIA Swordfish 1.2.9's resources over Redfish at
the URIs the schemas allow (Storage, StoragePool, Volume, FileSystem with ExportedFileShares, the
NVMe-oF Fabric with Endpoints and Connections, Chassis and Drives, a ComputerSystem with the
`StorageServer` hosting role), checked by DMTF's validators with SNIA's Discovery, File and Block
Provisioning profiles; or a vendor's API as a dialect in its vendor pack, scoped by the calls its
CSI driver makes (D25): `vast/vms`, from vast-csi's source. Its Prometheus exporter
(`storage_system_*`) is served beside it. **Why:** the deep dive's S-Q3 and S-Q6: standards-based
clients read Swordfish, and what a platform calls is its vendor's CSI driver. **Reversed if:** a
vendor publishes an emulator of its own API that is bound to the model.


### D64 — The critic judges only from the event log, the model and declared accessors
A run is judged from its committed events: the requests the stack made (with their canonical
names and classes), the state they changed, the faults and their cause chains, the twin's pushes
to the stack, and every answer the twin read from the stack's accessors, which is committed when it
changed. A start marker records every device's state, so the run can be rebuilt as of any event.
Nothing is read from the stack's code, logs or database. **Why:** D10 and G1; it is what makes the
critic stack-neutral, and a recorded run re-judgeable offline under another policy without running
the stack again (`dctwin critic judge`). **Reversed if:** a class of defect matters that leaves no
trace on any device or accessor.

### D65 — The verdict is rule-based; the score never decides it
A run fails on a failed scenario assertion, a violated key rule or a failed key objective; the
weighted score of its dimensions is a summary for trends and an optional CI gate. **Why:** a
weighted mean can average a safety violation away. **Reversed if:** scores prove stable enough
across seeds to gate on alone.

### D66 — The four results of 08 stand; the critic adds none
`passed`, `failed`, `not-run`, `impersonated` for scenario, suite and judgement alike; a gate on
the score is a property of the pipeline (exit code 4), not a fifth verdict.

### D67 — Generic policies apply by default, disabled only by name with a reason
`generic/safety`, `restraint`, `hygiene`, `liveness` and `allocation` are added to every policy;
a policy turns one of their rules off with `disable: [{rule, reason}]`, and the reason is printed
in every judgement. A rule a run cannot judge (no stack installed, an alias not mapped) is `n/a`,
listed with why, and neither passes nor fails. **Why:** a floor that needs no work from the stack.
**Reversed if:** they produce false violations on stacks with legitimately different behaviour.

### D68 — The twin's reads of a stack are committed events
Every accessor read (by a scenario or by the critic's sampler, which evaluates every condition that
reads the stack while the run goes on) is committed as an `observe` event when its answer differed
from the last for the same accessor and arguments. **Why:** offline re-judgement and witnesses need
what the stack said, and when. **Reversed if:** their volume crowds the log (then: a side log with
the same retention).

### D69 — Timeliness is wall time, and void against a baseline under `timeScale ≠ 1`
The stack is not time-scaled; a run on the virtual clock (no stack) measures on the twin's clock.

### D70 — Holdout scenarios reveal verdicts only
A holdout run's judgement keeps its verdict, score and dimensions; its steps, faults and
violations are withheld from the control API, the CLI and the MCP server. **Why:** a developer or
an agent iterating against a critic it can read in full fits the critic rather than the software.

### D71 — A BlueField's HBN is emulated over FRR; NICo's own DPU agent configures it
*Built (2026-11-10): the emulated HBN, its wiring, NICo's agent in it and the stand-in's hand-off
to it; in the agent's test a Forge API harness stands in for NICo's control plane, and on
compat/nico's DPU path real NICo drives a DPU-managed host to Ready and through a tenant
instance in an FNN VPC. The design, its decisions and phases, and what building it
changed are in [the DPU isolation design](../reviews/2026-11-10-dpu-isolation.md), section 10.*
A BlueField at `model` whose host is at `vm` on the TAP substrate may be given an emulated data
plane, when the estate enables it: one container in its own network namespace, built on
`generic/nvue-frr`'s image (D56), on its host's only path to the frontend. The host's NIC is
spliced onto `pf0hpf_if` in it (D57's splice); the BlueField's `p0` and `p1` are TAPs that are leaf
ports (D45), named `p0_if` and `p1_if`; the leaf renders those ports as routed, unnumbered eBGP
interfaces carrying EVPN; and `compile.HostPorts` gives such a host the BlueField's host function,
not its uplinks. NICo's own `forge-dpu-agent` and `forge-dhcp-server`, built from NICo's source at
the pinned commit (D13), run in the container as DPF runs the agent
(`AGENT_PLATFORM_TYPE=containerized`, `HBN_CONFIG_MODE=nvue-rest`). The agent's identity is the
`DiscoveryInfo` the twin writes from the model to `/data/hw_output.json`, as D58's stand-in sends
it in `DiscoverMachine`, and it configures the container's NVUE, which the twin extends to the
schema NICo's FNN and ETV templates write (neighbours named by interface and unnumbered, peer
groups, route targets, route policy, static routes in VRFs, ACLs rendered to nftables) and refuses
beyond it by name. supervisord runs FRR, rsyslog, the DHCP server and an `nl2doca` that does
nothing; `crictl` answers for the container itself, so the agent's health checks read real FRR and
ifupdown2 state. D58's stand-in keeps the DPU's boot and install and hands over to the real agent
where the installed DPU OS would start. Every NVUE revision a client creates, changes or applies,
on a DPU or a switch, is a committed `request` event. **Why:** a DPU-managed NICo site isolates
tenants through its DPUs, and NVIDIA's HBN cannot run on the twin without the ConnectX its
`nl2doca` and SFs need (Q1). The agent's containerized mode and NVUE REST path, both NICo's own,
put the boundary at an interface the twin already emulates, so NICo's code computes, applies and
acknowledges each VPC and the kernel's VRFs enforce it, at a few hundred MB per DPU rather than an
Arm of 10 GB or more. **Costs:** HBN is the twin's NVUE over FRR, not NVIDIA's; nothing is
offloaded, and each spliced cable copies frames in userspace; the agent does not run in a DPU OS.
**Refines:** D52, D56, D57, D58. **Reversed if:** a BlueField at `vm` has a ConnectX its DPU OS
can use (Q1); then NVIDIA's HBN runs on the Arm in its place.

### D72 — A fabric may come up in factory state; the twin then configures nothing a day-0 tool would
*Built (2026-11-11), [18](18-day0.md).* A fabric with `bringUp: factory` starts its switches as
they leave the factory, each in its NOS's factory state, and the twin renders and applies no
start-up configuration to them (D55 and D56 apply only under `bringUp: twin`, the default).
`factory.select` limits it to some switches. **Why:** the twin applying day 0 itself means the
software that brings a fabric up is never tested. **Reversed if:** —

### D73 — A real switch's management port is a DHCP client; its management interfaces answer at that lease
*Built (2026-11-11), [18](18-day0.md#the-management-port).* A real switch's `eth0` is a TAP
with its port's MAC on the OOB network; the NOS's own DHCP client runs on it in VRF `mgmt` while
the switch is powered on, its lease a `state` event in D46's form, and SSH, NVUE and gNMI answer at
that lease. In-band access at Loopback0 remains once something configures a loopback.
**Why:** a switch in factory state has no loopback; on a site the management port is where day 0
reaches it. **Amends:** D55 and D56 (in band only). **Reversed if:** the model holds per-port
leases; then the lease is the port's state, as D46 says.

### D74 — ZTP is the NOS's own client where its image carries one, otherwise the twin's after the NOS's documented contract
*Built (2026-11-11), [18](18-day0.md#ztp).* Cumulus's contract (DHCP option 239, the
`CUMULUS-AUTOPROVISIONING` marker, `ztp -s/-r/-R`) on `generic/nvue-frr`; SONiC's ZTP document
(option 67) on `sonic-vs` where the image does not carry `sonic-ztp` (Q25). The twin's client is
labelled in the fidelity report. **Why:** Cumulus's ZTP is not redistributable, and the VS image
may not carry SONiC's.

### D75 — ONIE is modelled: discovery and fetch are real, the image is recognised not run
*Built (2026-11-11), [18](18-day0.md#onie).* A switch with `install: onie` runs a stand-in for
ONIE's install environment: ONIE's DHCP vendor class and options, its installer-name waterfall and
its request headers are real; the fetched file is matched by sha256 or name against
`spec.adapters.network.nos.images`, and a match boots the registry's container for that NOS in
factory state after `installTime`. **Why:** NOS installers write a switch's disk and cannot run in a
container; what a day-0 tool controls is discovery and what it serves. **Reversed if:** a NOS
installer can run in the twin's containers.

### D76 — `generic/nvue-frr` gains SSH and an `nv` CLI over the same emulated tree
*Built (2026-11-11), [18](18-day0.md#the-first-push).* OpenSSH in the image, factory user
`cumulus`, and the twin's `nv` (`set`, `unset`, `show`, `config apply/diff/replace/save/history/patch`)
on the NVUE tree REST already serves. **Amends:** D56 (no `nv` CLI or SSH). **Reversed if:** an
operator's Cumulus VX image runs here.

### D77 — The design is handed to the day-0 tool as a site hands it, and is the oracle
*Built (2026-11-11), [18](18-day0.md#what-the-sut-is-given).* `stack-inputs/day0/` holds the
expected switches, the cabling plan (CSV and `topology.dot`), with `plan: given` the address plan
the twin would have applied, and the same design as NetBox bulk-import CSVs. That plan is what the
SUT's result is compared with; under `plan: tool` the comparison is structural. **Why:** a site's
day-0 tool starts from a design, and the twin's own plan makes an exact oracle.

### D78 — LLDP is real on real NOSes, and the twin speaks it for model endpoints
*Built (2026-11-11), [18](18-day0.md#lldp-and-cabling).* `lldpd` in `generic/nvue-frr`,
SONiC's `lldp` container beside `sonic-vs`, and LLDP frames from the twin on the TAPs of powered
model hosts, BMC ports and model switches. As-built cabling may differ from the design under
`generic/cabling` faults. **Why:** cabling validation is a day-0 step, and miscabling is the
commonest day-0 defect.

### D79 — Day 0 is integrated through NetBox with Ansible, on NVIDIA's own templates
*Decided (2026-11-12, revised the same day), [18](18-day0.md#open-questions) Q28.* The priority
integration is fully open source: a real NetBox (Apache-2.0) loaded from
`stack-inputs/day0/netbox` as the source of truth, Ansible's `netbox.netbox` inventory reading
it, and NVIDIA's `nvidia.nvue` collection pushing over NVUE's REST API, with Kea serving ZTP and
ONIE. The fabric configuration comes from NVIDIA's own templates: those of NVIDIA's
`enterprise-ras` `net-configurator` (MIT, nc-v8.0.0), ported to read NetBox in place of its Excel
workbook, so the configurations are the ones NVIDIA validates. Validation of the NetQ kind (BGP,
interfaces, LLDP cabling against the plan) is the twin's oracle and critic and, where it runs,
an open-source collector such as SuzieQ; NetQ itself needs a licensed server and is out of scope.
The emulated NVUE grows towards Cumulus 5.15+'s grammar (`state enabled`, the `ipv4` namespace,
`system ntp/dns/syslog`) and the surface those templates use (route maps, prefix lists, BFD,
multi-VRF EVPN, VRR, EVPN multihoming, RBAC), feature by feature, the customers' features
first. `net-configurator` run unmodified, from its workbook, is a later check of the same
emulation. **Why:** the customers run NVIDIA switches, and NetBox with Ansible is the commonest
open day-0 stack; NVIDIA's templates make it NVIDIA's configuration without a licensed tool. The
emulation work is the same whichever tool generates the configuration. **Reversed if:** a
customer's day-0 tool is neither, or a customer needs NetQ itself.

### D80 — DSX OS's switch day 0 is NVIDIA Config Manager's contract, run unmodified
*Decided and built (2026-11-13, Z7a to Z7c, and Z7d's relay path with a stand-in for NICo's DHCP; NICo itself and the DPU half not), [18](18-day0.md#dsx-os-nvidia-config-managers-ztp).* On a DSX OS site NICo
configures no switch, and the tool DSX's organisation publishes for switch day 0 is NVIDIA Config
Manager (`dsx-ai-factory/nv-config-manager`, Apache-2.0, a Developer Preview). The twin serves
its contract as it stands at a pinned release (1.4.1): relayed DHCP to its Kea with per-switch
reservations and option 239; its ZTP endpoints reached from the switch's reserved address; its
Cumulus boot script and NVUE `startup.yaml` run on the emulated Cumulus with nothing refused, its
24 goldens the conformance test; its NVUE REST workflows answered. The design is also handed to
the SUT in NVCM's own loader's form (`stack-inputs/day0/nvcm/`, a Design Builder blueprint), and
the DSX day-0 estate relays BMC DHCP on the OOB switches as NICo's reference does. `compat/nvcm`
runs NVCM's services unmodified, from its own Dockerfiles, outside Kubernetes, as `compat/nico`
runs NICo. **Why:** a day-0 tool for DSX, Foundry's or another, is tested against what DSX
itself does; NVCM's templates are NVIDIA's own validated configurations for those switches, and
its goldens make the emulation's coverage measurable. **Reversed if:** DSX names another switch
tool, or NVCM leaves DSX OS.

### D81 — The twin's own images are published, pulled by the names it runs them by, and never re-tagged
*Built (2026-11-15).* The images the twin runs and the e2e script builds (its NOSes', HBN's, the
tests' Kea, runner and controllers) and SONiC's sidecars (which SONiC publishes only as build
artifacts, which expire) are published to a registry (`scripts/publish-images.sh`, run by
`.github/workflows/images.yml`; `registry.bud.studio/gpu-foundry`, a Harbor). A Docker host that lacks one pulls
`<registry>/<name>:<tag>` and tags it with the name the twin runs it by
(`spec.adapters.network.nos.registry`, `DCTWIN_REGISTRY`; the e2e script's `REGISTRY`), so nothing
that runs it changes, and a host with no registry builds as before. An image named with a registry
of its own, SONiC's switch image by digest, is pulled from there. A tag is published once:
publishing labels each image with the git tree it is built from and refuses to push a changed one
under a published tag, since a host that has the tag never pulls it again. The twin itself, as
`charts/dc-twin` runs it, is published by the same workflow: each commit's image as
`dc-twin:sha-<commit>`, and the chart's `appVersion` once, from the first commit that publishes
it (its content changes with every commit, so its version is what names a release). **Why:** a fresh host
(after a reinstall, a new lab) spends most of its first run building images and fetching SONiC's,
and SONiC's pinned build can expire. **Reversed if:** the images move to content-addressed tags
(then any changed content is a new tag by construction), or the twin is only ever run where it is
built.

### D82 — The chart runs the tap substrate in a privileged pod, with its engine beside the twin
*Built (2026-11-16).* `charts/dc-twin` with `substrate: tap` runs an estate with real NOSes and
day 0 (18) in Kubernetes. The pod is privileged and shares its process namespace. Its engine is a
sidecar serving Podman's Docker-compatible API on a socket in a shared volume (`DOCKER_HOST`), so
the twin drives it as it drives a host's, and opens each switch's network namespace through
`/proc/<pid>`, as `nos.Docker` requires. The twin's state directory is at one path in both,
because the twin hands the engine paths in it to mount into switches; the day-0 programs, now built
into the twin's image (`/opt/dctwin/day0`), are copied by an init container of that image
(`dctwin-day0 install-to`, as it has no shell) to a shared directory the twin is told of by `DCTWIN_DAY0_BINARIES` (after the estate's `nos.day0Binaries`, before the directory
beside the twin's executable). The engine pulls the twin's switch images from a registry (D81)
with a pull secret's login, which the twin sends with each pull (`X-Registry-Auth`, read from
`REGISTRY_AUTH_FILE` or Docker's `config.json`) as the Docker CLI does: neither engine's API logs
in with anything else, Podman's included, though its own CLI reads its auth file. The site's day-0 servers are containers the engine starts before the twin, attached
by name as on a host: DHCP and ZTP happen on a switch's management network, which no other pod is
on. Each is a management server's two networks: the switch network through the attach (its
`routes` the site's networks), and its backend on an engine network whose default route leaves
through the pod, so the tooling's backend runs in the cluster; files, flags and networks are the
chart's (`tap.files`, `options`, `tap.networks`), and the engine clears a previous pod's
containers when it starts, since its store outlives the pod. Software in the cluster reaches the
site's networks through the site gateway: an attach marked `siteGateway` is its way on, and a
CONNECT that no estate endpoint answers, to an address in that host's subnet or routes, is dialled
from the host's network namespace (the socket made there, `netsim.SiteDialer`), as a management
server on the OOB network reaches a switch at its lease, so the gateway stays closed to anything
else. The line between the twin and the software under test is the site's own: what a site has
before day 0 (the switches, the aggregation switch, the management node's NICs as `tap.hosts`, the
gateway) is the twin's; the DHCP and ZTP servers, their configuration and everything after are the
tooling's, in its own values file over the twin's release. A device on a `dhcp: stack` management
network is not routed by host name before its lease (a BMC's Redfish, NVOS's NVUE and NMX-C):
otherwise software would reach a BMC the site has given no address or name. **Why:** GPU Foundry, the software under test, runs in a cluster and is integrated against a
twin at a URL; day 0 was otherwise only on a Linux host with the e2e script. **Amends:** D34 (the
loopback substrate is the chart's default, no longer its only one). **Reversed if:** a cluster
network can put a pod on a switch's management segment (Multus or a CNI the twin drives), so the
day-0 servers run as their own pods; or the engine is replaced by the node's containerd.

### D83 — clos-3tier is clos-2tier with a core tier, whose switches share an AS of their own
*Built (2026-12-11).* `generic/clos-3tier` (generator `clos3`, `layout.tiers: [core, spine,
leaf]`) builds clos-2tier's leaves and spines and `cores` core switches (`core-<n>`, default 2,
profile `core`) in the placement rack, every spine cabled to every core: spine *s*'s uplink to
core *k* is its last port counted down (`eth128` to `core-1`), core *k*'s port is `eth<s>`. One
pod: there are no pods of spines. On a real NOS the cores have loopbacks like every switch and
share AS 65001, the spines keeping 65000 and each leaf its own from 65101, so every tier boundary
is eBGP and a leaf's routes cross the core with each tier's AS once on the path (RFC 7938's
super-spine tier); eBGP's loop check keeps a core from another core's loopback as it does a spine
from another spine's, which the oracle already allows for. The day-0 design names a core's role
`super-spine` (the role 18 defines), and NetBox and NVCM take it as they take that role. `clos-2tier`
is unchanged; the alias `clos-3tier` no longer names it. **Why:** NVIDIA's AI Cloud Validation
(NET01-01, `BackendSwitchFabricCheck`) asks for each node's leaf, spine and core switch, and a
2-tier fabric has no core to name. **Reversed if:** a site needs pods of spines under the core
(then spines are per pod, sharing an AS per pod).

### D84 — A site without NVLink switch trays can declare an NMX-C endpoint of its own
*Built (2026-12-11).* `spec.adapters.nmxc.service` (an IPv4 address, or `auto` for the service
network's twenty-first; RMS takes the twentieth) declares an NMX-C on no tray: the same
`nmx_c.NMX_Controller` over TLS at `:9370`, routed by the site gateway at that address and at
`nmx-c` and `nmx-c.<site>`, with a certificate from the estate CA naming them. It answers for no
NVLink domain: Hello, no compute nodes, GPUs, switch nodes, switches, connections or partitions,
the control plane `UNCONFIGURED` and the controller `HEALTHY`, Subscribe with heartbeats. Its
requests are logged at the site, as RMS's are, and it is in `nmxc-endpoints.json` with
`service: true`. An estate with NVLink switch trays was refused one, since their NMX-C is on the
trays (D46); D104 allows it. **Why:** GPU Foundry's `dsx` site type requires an NMX-C endpoint and its Secret on
every site, and an HGX site has no switch tray to serve one; an address on the service network is
how a site names a management service that is no device's (RMS), and declaring it in the
estate keeps it stable without a stack's outputs, which an estate with `stacks: []` has none of.
**Reversed if:** NMX-C is modelled as a device (an appliance profile) with its own BMC and
management port, or Foundry stops requiring the endpoint on sites without NVLink.

### D85 — A fidelity override sizes the vm guests it selects
*Built (2026-12-11).* A `spec.fidelity.overrides[]` entry at `level: vm` may name `memoryMB` (at
least 256) and `cpus`. They size the guests it selects, over `spec.adapters.vm`'s size and over
the profile's `fidelity.vm.cost`. vCPUs and memory are resolved apart: each is the last matching
override's that names it, so a later override that changes only `os` keeps the size, and a
device the overrides leave off `vm` has none. A device's children inherit the size with the
level. The fidelity report says when a guest is sized by its override. An override at another
level that names a size is refused. **Why:** `spec.adapters.vm` sizes every guest alike, yet one
estate needs different sizes. NICo's imager holds the image it writes in RAM, so the servers it
installs need several GB, while storage nodes and `os: twin` hosts run in one or two. Raising the
global size for the servers raised them all. In the NCP validation site that was ≈ 50 GB of a
100 GB budget. The override already selects exactly those devices. **Reversed if:** sizes move
to the profile per estate (a profile variant), or the vm adapter sizes guests from what they
run.

### D86 — The design is written for twin-configured switches too
*Built (2026-12-11).* `stack-inputs/day0/` (D77) is written at `up` for every estate whose
switches the TAP substrate runs, not only for one with a `bringUp: factory` fabric. For switches
the twin configures, `plan.json` (`plan: given`) is the plan it applied, so a tool reads the
configuration in place as the design. The day-0 observer, ZTP, ONIE and the factory faults stay
factory-only, and `GET /v1/fabric/day0` (with `dctwin fabric status`) still reports `factory:
false` for such an estate (`TestDay0FilesForTwinConfiguredFabric`). A peer that is not in the
design, an emulated BlueField under HBN, is named by its physical port (`p0`, `p1`) as in
`cabling.csv`, not by HBN's interface (`p0_if`), so every peer in `plan.json` is a cable end in
`cabling.csv` (`TestDay0DesignNamesBlueFieldPeersByPhysicalPort`). `plan.json` carries each switch's
management (`eth0`) MAC beside its serial, as `expected-switches.json` does, since a site
reserves a switch's address by that MAC. **Why:** a site's fabric
software reads its design (cabling, expected switches, the address plan) whoever brought the
switches up. GPU Foundry's fabric import on the NCP validation site, whose switches the twin
configures, stopped at "no design" because only `switches.json` and `expected-machines.json`
were there. The design is the one the twin already builds for factory switches. **Reversed
if:** a twin-configured fabric is handed a design of its own form, or the design moves to an
estate-level output apart from the substrate.

### D87 — A BlueField serves its host's instance metadata from NICo's own agent, in each tenant VRF
*Built (2026-12-11): the agent's flag and configuration, and the address and translation in each
VPC's VRF; `TestHBNAgentServesMetadata`, and `TestMetadataInTenantVRFs` in namespaces of its own.
Not yet run with NICo's agent and a tenant's cloud-init on the substrate.*
NICo's `forge-dpu-agent` in an emulated BlueField (D71) runs with `--enable-metadata-service`, as
the DPU OS's unit runs it (`bluefield/misc/forge-dpu-agent.service`), and its `agent.toml` names
`[metadata-service] address = "0.0.0.0:7777"`, NICo's default. So the instance metadata, the
user-data and phone-home a tenant's cloud-init reads are NICo's own FMDS router
(`crates/fmds/src/rest_server.rs`), fed by the network configuration the agent fetches from
nico-api; the twin serves none of it. While the agent runs, the substrate keeps, in the
BlueField's namespace, every five seconds: `169.254.169.254/32` on each VRF device but `mgmt`, so
the address is local in every VPC's VRF and answers ARP on its SVIs and on `pf0hpf_if`, and in no
other table; an nftables table `ip dctwin_metadata` that translates TCP to `169.254.169.254:80` to
`:7777`; and `net.ipv4.tcp_l3mdev_accept=1`, so the agent's listener, bound to no VRF, takes a
connection in the VRF it came in by and answers in it. An address ifreload removes when the agent
re-renders the DPU is put back on the next pass; `StopHBNAgent` removes both. **Why:** on a
NICo site the DPU, not the host or the site, answers `169.254.169.254` in the tenant's VPC
(BOOT02-01, `BmCloudInitCheck`, `VmCloudInitCheck`), and serving it from NICo's own agent keeps
the data NICo's: what the instance was allocated with, not a copy the twin would have to keep in
step. GPU Foundry's stand-in (`hack/lab/m14-dpu-standin.sh`) proved the path by hand: the flag,
the address on `pf0hpf_if` and the SVIs, and `:80` redirected to `:7777`. The address is on the
VRF device rather than on each port, so one address per VPC covers FNN's routed port and ETV's
SVIs alike. On HBN a DPF site runs NICo's FMDS as its own pod behind `169.254.169.253/30` on the
host's SVI (the agent renders that address there when it is containerized); the twin runs no DPF,
so the agent's embedded service (the same router) stands in for the pod. **Reversed if:** the
twin runs NICo's `nico-fmds` beside the agent as DPF does (then its address is the pod's, on
`pf0dpu1_if`, and the translation goes), or NICo's agent stops serving metadata itself.

### D88 — A BMC's IPMI over LAN is turned off and on through Redfish, and stays as set
*Built (2026-12-11).* `ManagerNetworkProtocol` takes a PATCH of `IPMI`, `SSH` and `HTTP`'s
`ProtocolEnabled` (canonical `bmc.protocol`), as libredfish's `enable_ipmi_over_lan` sends it on
every vendor but Dell; on an iDRAC the Manager attribute `IPMILan.1.Enable` does the same. The
state is the device's owned state (`DeviceState.Protocols`, D19), kept across BMC resets and
adapter restarts as lockdown is, and shown on the generated tree's and every captured tree's
`NetworkProtocol` and in the device view (`protocols`). While IPMI is off the `ipmi` adapter
answers nothing on the BMC's IPMI port (not even RMCP's presence ping) and its sessions end; on
again, it answers. IPMI is turned on only on a BMC whose profile serves it, plain HTTP is never
turned on, and HTTPS is not turned off (it is the service the request reached): each is a 400
`PropertyValueNotInList`. SSH is recorded and shown only, since the twin's BMCs run no SSH.
**Why:** CNP10-01 asks that a BMC serve Redfish over TLS only with IPMI disabled, and NICo's
lockdown is how a site turns IPMI off; the profile's `ipmi: true` was the only switch, so no stack
could turn it off. **Reversed if:** a captured BMC answers these PATCHes otherwise (a settings job,
a refusal), or the suite probes the port with something that needs an ICMP port unreachable
rather than silence (then the adapter closes the socket while IPMI is off).
### D89 — A Cumulus switch takes an image upgrade over NVUE and keeps its identity
*Built (2026-12-11).* A Cumulus switch's NVUE serves the system image actions of Cumulus's
optimized image upgrade: `POST system/image {"@fetch": {"state": "start", "parameters":
{"remote-url": <url>}}}` (the switch's curl downloads it into `/var/images`, in VRF `mgmt` when it
has one), `POST system/image/files/<file> {"@install": …, "parameters": {"force": …}}` (into the
partition the switch is not running), `POST system/image {"@boot-next": …, "parameters":
{"partition": "other" | "partition1" | "partition2", "rollback": …}}`, and `GET system/image`
(`current`, `next`, `partition1`, `partition2` with `build-id`, `description`, `disk`, `release`)
and `system/image/files`. Each action answers with its id; `GET action/<id>` is its state
(`running`, `action_success`, `action_error`), as NVUE's actions are polled. The switch's `nv`
runs the same three actions (`nv action fetch system image <url>`, `… install system image files
<file> [force]`, `… boot-next system image other [rollback]`) and `nv show system image`. The next
reboot (`@reboot`, or the switch's `reboot`) boots the chosen partition: its release becomes the
switch's build (what NVUE reports, its grammar, `/etc/os-release` through
`/var/lib/dctwin/image/status.json`), while its configuration, serial, MACs and hostname are kept.
An image's release is read from its file name (`cumulus-linux-<x.y.z>-…`), not its metadata. An
ONIE install (D75) starts the partitions again. **Why:** CNP08-05 asks that a switch's
identifiers survive a firmware update, and Cumulus's documented upgrade keeps "the current switch
configuration"; NVUE's documentation gives the CLI forms and the action pattern but not these
actions' REST parameter names, so those are the twin's (`remote-url`, `force`, `partition`), as is
the files listing's shape. **Reversed if:** a captured NVUE answers these actions with other
parameter names or shapes, or the suite drives the update another way (ONIE, `cl-image-upgrade`).

### D90 — UFM keeps an event history and its subnet manager's log, filled by the twin's fabric
*Built (2026-12-11).* Each served UFM answers `GET app/logs/history_events?page_number=&rpp=`
(newest first, `{"content": [...], "page_number", "rpp", "total_pages", "total_records"}`, each
entry with UFM's fields: `id`, `name`, `event_type`, `severity`, `timestamp`, `counter`,
`category`, `object_name`, `object_path`, `write_to_syslog`, `description`, `type`) and
`GET app/logs/<Event|SM|UFM>?length=<1..10000>` (`{"content": "<the last lines>"}`: event.log,
OpenSM's opensm.log, ufm.log), logged as `log.read`. They are filled from the twin's own
fabric: the SM coming up with the UFM (MASTER, `SUBNET UP`), every change of a port's link as the
engine has it (a pulled cable, a powered-off host, a port fault: "Link is Down"/"Link is Up" per
port, and the SM's `GID out of service`/`GID in service` notice for a host port or link state
change trap 128 for a switch port, then `SUBNET UP`), and every partition key change made
through the UFM (added, membership changed, QoS, removed; the SM rereading partitions.conf). A
watcher follows the engine's events and looks at the fabric at most every 200 ms after one. The
history (2000 events) and each log (5000 lines) persist in the UFM's state file, as its database
and log files outlive a restart. **Why:** OBS13-01 and OBS12-01 read UFM's event history and
SM log, and NICo's provider scripts read them where a UFM serves them; the twin's UFM served
neither. Filling them from the engine keeps them true to what the fabric did rather than
canned. **Reversed if:** a UFM capture shows other event numbers, names or page fields (the
twin's are modelled on UFM's event list and OpenSM's messages, not checked against one), or a
stack's own SM in ibsim (D47) should own the SM log.

### D91 — The fabric's internet egress is an attach the twin NATs through a user-space NAT
*Built (2026-12-11).* An attach with `egress: true` (`spec.adapters.network.attach[]`, a `netns`,
with `routes` for the fabric's prefixes) is the border's way to the internet. The twin cables the
namespace to the border switch's port as any attach (making the namespace when there is none,
and removing it when it stops if it made it), then gives it the internet with slirp4netns, the
user-space NAT rootless Podman uses, started from the twin's own network namespace (or
`egressFrom`, a namespace path): a TAP `egress0` on `100.127.255.0/24` (RFC 6598) with the
default route. The namespace forwards, and nftables in it masquerades what leaves through
`egress0`. The border switch routes `0.0.0.0/0` to the attach (unless `serves` names other
prefixes) and, on a switch the twin configures, its BGP carries the route across the fabric; on
a factory switch the site's own configuration routes it, and a tenant VPC reaches it as the
site's NICo leaks the default route into the VPC, as a real border's is. Nothing is added to the
host's routes, firewall or sysctls. **Why:** BMAAS06-01 (Ethernet) pings 8.8.8.8 from a tenant
machine, and a site has a border; kernel NAT out of the twin needs a veth into the host's
namespace and the host's firewall, which a shared host forbids, while slirp4netns opens ordinary
sockets where it runs. TCP and UDP need no privilege; ICMP needs slirp4netns to open ICMP sockets
there, so CAP_NET_RAW (the tap substrate runs as root, D82) or a `net.ipv4.ping_group_range`
admitting it: on pnap (`1 0`) a rootless slirp4netns carries TCP but not ping, measured.
**Reversed if:** the twin runs where it may own a real uplink (a host of its own, a pod with its
own interface), when kernel NAT on that uplink is simpler and faster; or the suite needs inbound
reachability from the internet (slirp4netns forwards only what is set up explicitly).

### D92 — A `vm` host's GPUs are PCI functions with the product's identity, from a patched QEMU device
*Built (2026-12-11).* Each NVIDIA accelerator of a `vm` host is one PCI function in its guest:
`dctwin-gpu`, a PCI Express endpoint added to the twin's QEMU by
`scripts/qemu/0002-hw-misc-dctwin-gpu.patch` (built by `scripts/qemu/build.sh` with the NVMe
patch), whose vendor, device, subsystem and class codes, revision, BAR sizes and Device Serial
Number are properties. It carries the product's IDs (NVIDIA `0x10de`; an H100 SXM5 80GB
`0x2330`, subsystem `10de:16c1`; from the component's `pci:` block, else the twin's table by NVML
name), a GPU's BAR shape (16 MiB of registers; a 64-bit prefetchable aperture at the memory
rounded up to a power of two, 128 GiB for an H100; 32 MiB more), an MSI capability and a DSN
derived by identity/v1, and nothing behind its BARs: no RAM backs them, reads return zero, no
interrupt is raised. Each sits on a root port of its own `pxb-pcie` expander bridge whose bus
number puts it at the address every other surface gives the GPU (`mokka.BusID`: `18:00.0`,
`28:00.0`, … `88:00.0`, which the dcgm-exporter impersonation, the fault catalogue's kernel lines
and Mokka's profiles already use), the bridge on the NUMA node of its socket when the guest has
a node per socket (the profile's CPU count, given at least that many vCPUs: GPUs 0–3 on node 0,
4–7 on node 1 for an HGX). OVMF's 64-bit window is sized for the BARs through
`opt/ovmf/X-PciMmio64Mb`. A QEMU without the device (the distribution's) presents no GPU, and the
fidelity report says so. **Why:** NICo's scout counts devices with vendor `0x10de` bound to a
driver named `nvidia` before it asks `nvidia-smi` anything, and AI Cloud Validation's PCI check
runs `lspci -d 10de: -nn`; both read the guest's real PCI tree. QEMU's own devices fix their
IDs (`edu` is `1234:11e8`, `pci-testdev` `1b36:0005`) and take no ID properties; only `vfio-pci`
takes `x-pci-vendor-id`, and it needs a host device (or, as `vfio-user-pci` in QEMU 10.1+, a
vfio-user server the twin would have to write). A 180-line device in the patch set the twin
already builds is the lightest thing that carries the identity, and expander bridges place a
function at a chosen bus number with no firmware change. **Reversed if:** upstream QEMU gains a
generic device with ID properties, or a host's GPUs are passed through (`vfio-pci`, phase 9).

### D93 — A tenant image's GPU layer is Mokka, its profile rendered in the guest from fw_cfg
*Built (2026-12-11).* The twin hands a `vm` host's guest its GPUs through QEMU's fw_cfg at each
power-on: `opt/dctwin/gpu/host` (`dctwin-gpu-host/v1`: the host as `internal/mokka.HostOf` reads
it — names, identity/v1 UUIDs and serials, bus ids, memory, VBIOS, NVLink fabric — the PCI
functions of D92, the NUMA node count, and whether a host Fabric Manager runs) and
`opt/dctwin/gpu/overrides` (Mokka's override document for the GPUs as the model holds them, so a
GPU a fault has taken off the bus boots lost). A tenant image carries the twin's GPU layer
(`scripts/gpu-overlay`: `stage.sh` assembles the bundle, `install.sh` installs it on the image's
own system): NVIDIA's Mokka 0.5.0 (its node agent, mock `libnvidia-ml` and `libcuda`, and
NVIDIA's own `nvidia-smi`, from its released image at its pinned digest) with Mokka's profiles at
the pinned commit; `dctwin-gpu.service`, which on a twin guest renders the profile over Mokka's
profile of the product (`dctwin-gpu render`, `internal/mokka.Render`, as `dctwin-mokka render`
does for container hosts), starts the node agent and copies the overrides into its tree;
`/usr/bin/nvidia-smi`; `/usr/bin/dcgmi`, a stand-in (`discovery -l`, `diag -r N` passing healthy
GPUs and failing those Mokka holds failed; **impersonated**, D24); the Fabric Manager's log of a
healthy start, for an HGX (**impersonated**); and `nvidia.ko`, a stand-in driver built for the
image's kernel that binds the functions under the name `nvidia` and drives nothing, nouveau
blacklisted. So `nvidia-smi` in every form scout and AI Cloud Validation run (the table, `-L`,
`-q`, `--query-gpu`, `nvlink -s`/`-e`, `topo -m`) answers with the model's GPUs at the addresses
`lspci` lists. **Why:** fw_cfg is read by the guest with no network and no credentials, before
any service runs, and the twin sets it per power-on from committed state; the BMC's Redfish GPU
inventory is the dialect's capture with the model's identity overlaid only where the dialect
binds it, and a tenant has no BMC credentials. Rendering in the guest keeps Mokka's base profiles
in the image, with Mokka, rather than in the twin. Mokka's NVML is what scout, DCGM, Fleet
Intelligence and the container toolkit load, so one mock serves every NVML consumer, where an
`nvidia-smi` of the twin's own would serve only that binary. The identity is the same
derivation the dcgm-exporter impersonation, container hosts' Mokka (D49) and Fleet Intelligence's
run use, so serials and UUIDs agree across surfaces; Redfish's GPU Processors should serve it too.
**Not done:** a fault committed while the host runs reaches the guest at its next power-on, not
live (container hosts have `dctwin-mokka sync`; a `vm` guest has no channel for it yet); the
container toolkit (`docker run --gpus all … nvidia-smi`), the CUDA toolkit (`nvcc`) and
InfiniBand (`ibstat`) are not part of the layer; Secure Boot refuses the unsigned stand-in driver.
**Verified** (`TestGPUGuestUnderKVM`, KVM on the lab host, QEMU 11.1.2 with both patches, Ubuntu
24.04 cloud image, 2026-12-11, PASS in 176 s): the adapter's own machine for the HGX
`b01/server-01` lists eight `3D controller [0302]: NVIDIA Corporation GH100 [H100 SXM5 80GB]
[10de:2330]` at `18:00.0` … `88:00.0`, NUMA nodes 0,0,0,0,1,1,1,1, 128G BAR 1, Gen5 x16, a DSN,
`Kernel driver in use: nvidia`, eight devices with vendor `0x10de` and driver `nvidia`; `nvidia-smi
-L` lists the model's eight UUIDs; scout's fourteen-column query returns eight rows with the
model's serials and bus ids (its `platform.*` columns `[N/A]`, as an HGX's are); BMAAS08-01's
count is 8, the driver 580.65.06; `nvlink -s` has no inactive link; `topo -m` shows NV18;
`dcgmi discovery -l` finds 8 and `diag -r 2` passes; the Fabric Manager log is written.
**Reversed if:** a guest channel for runtime state exists (the in-host agent, Q16), or NVIDIA
publishes a mock that needs no profile.

### D94 — A rack's BMCs can be on a management network of their own, apart from the switches'

**Context.** A site's DHCP for switches (ZTP, Kea) and NICo's for BMCs are two servers. NICo's
DHCP leases every MAC relayed to it on an underlay segment (its `machine_interface.rs` at
02b92f18); expected machines gate machine creation, not leases. With one management VLAN per rack
relayed to both, NICo leased the leaves' `eth0`, and they never reached the site's ZTP. NICo's own
documentation puts BMCs on an OOB network relayed only to its DHCP.

**Decision.** A `management` network may name a `purpose`: `switch-management` or `bmc`. Two such
networks on one rack split its management ports by device. A switch's management port goes to
`switch-management`; every other device's goes to `bmc`: server BMCs, BlueField BMCs and OOB ports,
PDUs and storage systems. Each is its own segment and its own VLAN on the rack's management
switch, relayed to its own `server`. A real switch numbers a `bmc` segment's VLAN 2000 + the
segment's index, and every other segment's 1000 + it. So a rack's two management VLANs differ by
id, and a rack's id is the same on every switch that carries it. The day 0 design
(`stack-inputs/day0`, D77) names each VLAN's `purpose` in `plan.json` and the design, and each
switch management network's purpose in `managementNetworks`; `cabling.csv` does not change. A
network with no purpose keeps every management port, as before. It cannot share a rack with one
that has a purpose, and two networks of one purpose cannot either.

**Reversed if:** a site needs a third management class (PDUs apart from BMCs), or the split is by
port rather than by device.


### D95 — On a real NOS, a BlueField's Arm shares its BMC's switch port raw

**Context.** NICo's DPU stand-in (D58) gives a BlueField's Arm a userspace NIC with its `oob0`
MAC behind its BMC's switch port (D52). It plugged that NIC into the twin's relay of the port's
segment. Where a real NOS serves the port (the tap substrate, D20), the twin runs no relay there:
the switch relays. On the tap substrate a BMC's port is one TAP whose device is the switch port,
read by gVisor's fdbased link and filtered in the kernel to the BMC's MAC. So the Arm had no way
onto the port, and on a site whose BMC VLANs a real switch relays to an external NICo (D94), no
BlueField could boot.

**Decision.** A BlueField's BMC port on a real NOS is a shared port. Its NIC reads and writes its
TAP itself, not through fdbased. It sorts each frame it reads by destination: the BMC's MAC goes
to the BMC's stack, the sharing client's MAC to the client, and group addresses to both.
`netsim.PortSharer.SharePort` gives the stand-in that share and adds its MAC to the TAP's kernel
filter. The stand-in's NIC then sends its frames onto the port as they are. The switch relays its
DHCP to the network's `server` and routes its TCP, as it does the BMC's. No twin relay or gateway
is in the path, and the stand-in takes its router from the lease. Every other BMC port keeps
fdbased. On a model switch the twin's relay still takes the Arm as a second client (D52).

**Reversed if:** a profile cables the BlueField's `oob0` to a switch port of its own, or a real
NOS's port carries a host and its BMC together.

### D96 — A BMC keeps its accounts, lockdown and protocols across a twin restart

**Context.** The twin rebuilds its model from the estate at every `dctwin up`. Every BMC came back
with its factory accounts, as if each had been reset to defaults. NICo's site explorer rotates a
BlueField BMC's factory root password to its site-wide one at first contact and stores it per
BMC MAC. After a twin restart NICo's password no longer worked, and its explorer stopped trying
so as not to lock the account out. A real BMC keeps its users in non-volatile storage through a
power cycle.

**Decision.** What a stack sets on a BMC that its NVRAM would keep is saved in the state
directory (`bmc-nvram.json`) on every change: its accounts and passwords (created, deleted or
updated), lockdown, and its network protocols (D88). When the twin starts on that state directory,
after the adapters have seeded the factory and captured accounts, each saved record is put back
on its device, with an `nvram` state event. A record is put back only on the device it came from,
matched by path, serial and BMC MAC, so a changed seed or profile starts from the factory.
Sessions and lockouts don't survive, as after a BMC reboot. A fresh state directory is a factory
reset, and so is a BlueField BMC's `ResetToDefaults` (D51), which goes through the same account
update and is saved like any other change.

Two files hold the records, both mode 0600. Each change appends the changed BMC's record, one JSON
line, to `bmc-nvram.journal` before the request is answered, so a change to one BMC doesn't cost a
rewrite of the site's. `bmc-nvram.json` has every BMC's. While the twin runs it is rewritten with
the changes so far and fsynced, 0.1 s after a first change and about once a second during a run of
them. It is also rewritten at the start and at the stop. Each rewrite ends the journal, whose first line names the
`bmc-nvram.json` it goes on from by its SHA-256. A start ignores a journal that names another file,
which is older than the file beside it: one left by a crash during a rewrite, or by a dctwin from
before the journal. A damaged line is skipped with an incident, and its BMC keeps what was saved
before it. A last line cut short is a change that was never answered.

- **The process is killed:** nothing that was answered is lost.
- **The machine loses power, or an older dctwin (which reads `bmc-nvram.json` alone) is started after a
  kill:** about the last second of changes can be missing, up to 5 s where one rewrite takes 0.1 s or more.
- **A write fails:** it is an incident, not the request's failure. The missed change is written as soon
  as the files can be, without waiting for another change.
- **Something else changed the files** (a second dctwin on the state directory, or a deleted file): the
  next change rewrites `bmc-nvram.json`, as every change did before the journal.

**Reversed if:** the twin keeps its whole model across restarts (then this is part of it).

### D97 — Each management segment's gateway is on one real switch

**Context.** A management network's segments are per rack (D23): a rack's segment holds every
management port of that rack, whichever switch the port is cabled to. On the OOB fabric that is
two switches. A factory leaf's, spine's or core's `eth0` is cabled to its rack's management
switch, and that switch's own `eth0` to the OOB aggregation switch. On model switches the twin's
relay spans both. On real switches (the tap substrate) each held the segment's gateway
(`10.30.<rack>.1/24`) on a VLAN of its own, with no L2 between them. Kea's OFFER to that gateway
was routed to the aggregation switch, which owns it but isn't on the leaf's VLAN. No leaf, spine
or core in the NCP site's estate ever leased, so none ran ZTP.

**Decision.** In the tap plan, a gateway two real switches would hold stays on one of them: the
one nearest the ports, the rack's management switch. The switch that serves another's
management port (upstream: the aggregation switch) gives the rack's segment up. Every management
port it served on that network moves to one VLAN of its own, on a segment of the network's own
(`dhcp.UplinkSegment`): the top `/24` of the CIDR, above every `/24` a rack can take, with VLAN
id 1000 + that `/24`'s index (`10.30.255.1/24`, `Vlan1255`, in the NCP site). It relays to the
same server. Where neither switch serves the other, the first by path keeps the segment and the
others move. Model-switch segments don't change. `plan.json`'s `managementNetworks` gives one
entry per segment, naming its `gatewaySwitch` and the factory `switches` that lease on it. NVCM
numbers each switch's reserved address within the network it leases on.

**Reversed if:** the OOB fabric carries a rack's segment at L2 from the rack switch to the
aggregation switch, with the gateway on one side only.

### D98 — BGP prefix limits on a unicast family

**Decision:** NVUE's `prefix-limits` on a BGP neighbour's or peer group's `ipv4-unicast` and
`ipv6-unicast` family is in the schema the twin emulates: `inbound maximum`, `warning-threshold`
(percent), `warning-only` and `reestablish-wait` (seconds). It renders to FRR's
`neighbor <peer> maximum-prefix <max> [<threshold>] [warning-only | restart <minutes>]`, the
wait rounded up to whole minutes because FRR counts minutes. FRR enforces it: past the maximum
the session closes. `l2vpn-evpn` has no prefix limit and refuses one. NICo's leaf prerequisite,
an unnumbered session toward each BlueField limited to the DPU's loopbacks, needs it.

**Reversed if:** a Cumulus Linux release the twin emulates names the keys differently.

### D99 — A service port names its host and the prefixes behind it

**Decision:** in `plan.json`, each `kind: service` interface gives `peerAddress`, the attached
host's address on the segment (the attach's `address`), and `routes`, the prefixes behind that
host (the attach's `serves`, or `0.0.0.0/0` for an egress attach). The site routes them to
`peerAddress` and announces them into BGP, as the twin does on a switch it configures itself.
An attach that serves nothing has no `routes`. The twin also routes an attach's `routes` in the
attached namespace, so the dsx-site example routes NICo's admin network (`10.180.0.0/16`, the
DPUs' loopbacks) to the spine.

**Reversed if:** the site learns the prefixes behind a service host from the host itself, by BGP.

### D100 — A BMC's certificate names the address it is dialed at

**Decision:** a device endpoint's TLS certificate (a server's Redfish BMC, a BlueField's BMC)
is issued per handshake address. Its subject alternative names hold its host name, 127.0.0.1, its
site address if it has one, and the address the client dialed: the connection's local address,
which on the TAP substrate is the BMC's DHCP lease. A certificate is issued from the estate CA
once per set of addresses and kept, so a lease that moves gets a new certificate at the next
handshake. A client that dials a BMC by IP and trusts the estate CA verifies it without DNS. A
certificate a stack installs on a BlueField's BMC still replaces the factory one.

**Reversed if:** the twin publishes its BMCs' host names in a resolver the site uses, and the
stacks it serves dial BMCs by name.

### D101 — A BMC's PATCHed settings are NVRAM too

**Decision:** the BMC NVRAM record (D96) also keeps the settings a stack PATCHed on the BMC's
Redfish resources: its manager's OEM attributes (NICo's SysLockdown, KCS privilege and host
interface on a Supermicro BMC), BIOS settings (applied and staged), Secure Boot, and the boot
override and order. They are saved at every change and put back on the same device when the twin starts on the same state directory, as a
real BMC keeps them across a power cycle. Sessions start empty (not absent), so the first login
after a restart opens one.

No password is among these settings. One that a stack PATCHes on a resource other than an account
(iDRAC's `Users.2.Password` attribute, an SNMPv3 passphrase, a CHAP secret) is answered as before,
but is neither kept nor served back. One PATCHed on an account changes the account, which the
record keeps with the account (D96). Older versions kept such passwords here in clear text. A start
drops them from what it restores and from both files, and does not apply them: the password that
worked before the restart works after it.

**Reversed if:** a stack expects a twin restart to be a factory reset of its BMCs.

### D102 — A VRF ends in an unreachable default; eth0's lease default is VRF mgmt's

**Decision:** every VRF an NVUE switch or an emulated HBN renders (the switch's mgmt, a
tenant VRF) gets `unreachable default metric 4278198272` for IPv4 and IPv6, as Cumulus's
ifupdown2 installs one (`vrf-default-route`). Debian's ifupdown2, which the NOS image runs,
has no such policy. Without it, a lookup that found nothing in the VRF fell through to the main
table, so a host's traffic left a tenant VRF that a real BlueField would have dropped it in
(T21, T22). The DHCP default of a switch's eth0 is put in VRF mgmt's table: eth0's post-up
moves the one dhclient already installed, and a dhclient exit hook moves every later one.
dhclient runs outside the VRF because a container can't `ip vrf exec`. A factory switch's eth0,
in no VRF, keeps its default in the main table for ZTP. The main table then has no default
unless BGP gives one, so default-VRF traffic with no route is dropped instead of leaving by the
management port.

**Reversed if:** the NOS image carries Cumulus's ifupdown2 and runs dhclient in VRF mgmt.

### D103 — A BlueField on its host's standby power outlives the host's power-off
*Built (2026-12-13).* A host profile's `behaviours.power.dpuStandby: true` keeps its DPUs running
while the host is off: the host's power-off leaves them on, they power on when the host's input
power returns (with their BMC, not waiting for the host), and a twin started with
`initialState: off` starts them on. They still go off with the host's input power (an AC loss, a
feed, an outlet). A host power-on finds them running and does not reset them. Supermicro's
SYS-821GE-TNHR with a BlueField-3 sets it. Before, a DPU always powered off with its host, so
NICo's own forge-dpu-agent in the emulated HBN stopped whenever NICo powered a host off, and
every DPU fell into HeartbeatTimeout with no BGP or interface signal for BmDpuNetworkCheck (T24).
**Why:** a BlueField-3 is a computer of its own that NICo manages through its own BMC and
agent; NICo reboots it through that BMC, not by cycling the host, and expects its heartbeat
while the host is off. **Reversed if:** a server's slot is shown to cut the DPU's power in S5;
that profile leaves `dpuStandby` unset.


### D104 — An NMX-C service endpoint can sit beside NVLink switch trays

**Context:** D84 gave a site without NVLink switch trays an NMX-C endpoint of its own, and refused
one in an estate with trays, whose NMX-C is on the trays. A site of HGX servers that adds a GB300
NVL72 rack has both: its stack was given the service endpoint before the rack came, and the rack's
trays bring their own.

**Decision:** the service endpoint is served beside the trays' own. It answers for no NVLink domain,
as before; each tray's NMX-C answers for its rack's domain. Both are listed in the endpoints file,
the service one marked `service`.

**Reversed if:** a stack treats an endpoint of no domain beside tray endpoints as an error.

### D105 — A BMC's IPMI serves Serial over LAN, bridged to the host's serial console

**Context:** NICo's ssh-console gives a tenant (`ssh <instance-id>@nico-ssh-console-rs`) and an
operator the host's serial console. For Supermicro and NVIDIA BMCs it runs `ipmitool -I lanplus
sol activate` against the BMC's address, port 623, and `sol deactivate` first to clear a stale
session. The twin's IPMI answered only IPMI payloads, and on the TAP substrate only on a loopback
port, so neither reached a host's console.

**Decision:** the IPMI adapter serves the SOL payload (type 1), one instance per BMC: Activate and
Deactivate Payload (from any session: another session's SOL ends), Get Payload Activation Status,
Get Channel Payload Support, and the SOL configuration parameters (enabled, 115200, the session's
own port; a Set is accepted and kept nowhere). Characters move in acknowledged packets with SOL's
4-bit sequence, retried 7 times at 1 s, encrypted and authenticated with the session's keys.
- The console behind it is a `vm` host's QEMU serial socket, held while the payload is active and
  redialled across power cycles. A host at `model` has no guest: its SOL activates and prints
  nothing. An `os: twin` host's console is the in-host agent's, so its SOL answers disabled, as
  does a BMC whose profile sets `bmc.console: none` or `ssh`.
- On the TAP substrate a BMC also answers IPMI on its own address at 623, as it answers Redfish
  on 443: the site's ipmitool reaches it where it reaches Redfish.

**Reversed if:** a stack needs SOL's break, flush or modem-line operations, or more than one
instance per BMC.

### D106 — A `vm` host's InfiniBand ports are ConnectX functions an mlx5 stand-in reports

**Context:** NVIDIA's validation suite checks that a bare-metal host's InfiniBand is up
(BMAAS06-01: `ibstat` shows an `mlx5_*` CA with an Active port), and NICo's scout inventories a
host's PCI tree. A `vm` host had its InfiniBand ports in the model, on the fabric UFM and ibsim
serve, but nothing of them in its guest.

**Decision:** each InfiniBand port of a `vm` host is a PCI function on its own root port, port i's
behind GPU i's expander bridge (the bridge's second port, so the bus after the GPU's) as an HGX
board puts each ConnectX behind its GPU's PCIe switch, and on pcie.0 only past the host's GPUs.
pcie.0 has 32 slots and an HGX host's NVMe bays, GPU bridges, a BlueField's spare ports and NICs
leave fewer than eight: with the HCAs there, QEMU refused every such host ("no slot/function
available for pxb-pcie"), which `TestHGXHostPCIeFits` now starts. The function is QEMU's
`dctwin-gpu` (D92) with a ConnectX identity: Mellanox's vendor ID, the device ID of the generation
the port's speed gives (CX-6 200G, CX-7 400G, CX-8 800G), class 0x0207, a 32 MiB BAR 0 and the
port GUID as its PCIe serial number. At power-on fw_cfg `opt/dctwin/ib/ports` gives a line per port:
its GUID and the host's system image GUID, the LID and SM LID the fabric's subnet manager gave it
(the ufm adapter's table, which is ibsim's SM when one runs), its state (Active/LinkUp when both
ends of its cable are up, else Down/Polling), rate, CA type and firmware.
- In the guest, the twin's layer (scripts/gpu-overlay) builds `mlx5_core.ko` from `mlx5-stub/` for
  the running kernel, under `updates/` and in the initramfs (a hook), so it binds the functions in
  the distribution driver's place. It registers each with the RDMA core as `mlx5_<n>`, one IB port,
  node GUID from the serial number; `dctwin-ib.service` writes each port's line to the function's
  `dctwin_ib` attribute, and a port's change of state is dispatched as an IB event.
- The device keeps the kernel's name (a NAME_KERNEL udev rule): stock rdma-core renames by PCI path
  (`ibp1s0`); a host on DOCA-OFED, as NVIDIA's are, keeps `mlx5_<n>`.
- Tested on Ubuntu 24.04 (6.8): `ibstat`, `ibstatus`, `rdma dev`, `/sys/class/infiniband` and
  `lspci -k` read as a host's, through a reboot.

**Not:** no packet moves; verbs objects (PD, CQ, QP, MR) are refused, and with no userspace
provider `ibv_devices`/`ibv_devinfo` list nothing; the port has no MAD service, so no subnet
manager or `ibnetdiscover` in the guest sees it; a link change reaches the guest at its next
power-on.

**Reversed if:** a stack needs verbs (a provider over the stand-in, or soft-RoCE-like transport
between hosts), or live port state (a fw_cfg-free channel, as the GPU layer would also need).

### D107 — RMS activates the firmware it flashes; a host that fails to start says so in its SEL

**Context:** NICo hands a rack's firmware to RMS and trusts RMS's Completed: its preingestion
manager marks the tray done and resets nothing (`preingestion-manager/src/rack_firmware.rs`, "RMS
owns inventory/version decisions"). The twin's RMS staged each image for the component's next reset
or AC cycle, which nobody sent, so a tray kept reporting its old version after a completed update;
an NVLink switch tray's BMC inventory was unbound (`firmware: {}`), so its BMC version never
changed at all, and RMS skipped CPLD and BIOS, which NICo sends for switch trays. Separately, a
`vm` host whose QEMU failed to start (D106's PCIe overflow) answered NICo's power-on with success
and stayed Off with nothing on its BMC to say why; NICo retried every 5 s for hours.

**Decision:** an RMS firmware or switch-image job activates what it staged before it reports
Completed (`engine.ActivateFirmware`), and its result lists what was activated. The NVLink switch
tray's dialect binds the captured inventory to the tray's components (MGX_FW_BMC_0 bmc, MGX_FW_CPU_0
bios, CPLD_0 cpld, MGX_FW_FPGA_0 fpga, the ERoTs erot, the NVSwitches nvswitch), whose baselines
are the capture's. A substrate start that fails writes a Critical SEL entry,
`OpenBMC.0.1.SystemPowerOnFailed`, which IPMI's SEL carries as a power-unit soft power control
failure; the Reset action itself still answers success, as a BMC's does.

**Reversed if:** RMS is shown to leave activation to its caller, or a BMC is shown to fail the reset
action itself when the host does not start.

### D108 — NVLink telemetry: NMX-T on every switch tray, NVLink series in dcgm-exporter, reserved multicast groups

**Context:** the suite's switch and fabric NVLink telemetry checks (TELEM08-01, OBS09-01) need
NVSwitch port counters, and NICo's health service reads them from NMX-T, a Prometheus scrape at
`http://<NVOS address>:9352/xcset/nvlink_domain_telemetry` (`crates/health/src/collectors/nmxt.rs`).
The twin served no NMX-T, its dcgm-exporter served only NVLink bandwidth for TELEM07-01, and its
NMX-C never answered `NMX_ST_RESOURCE_EXHAUSTED`, so NICo's retry of a partition with a multicast
limit of 0 was never exercised.

**Decision:** each NVLink switch tray serves NMX-T, plain HTTP, at its NVOS address on 9352 while
the tray is on, routed with its NVUE. Every NVLink port has one series per family NICo maps
(Effective_BER, Symbol_Errors, Link_Down, recovery events, tx_los, rx_los), labelled Port_Number,
Node_GUID (NMX-C's switch_uid), link_partner_node_guid, the tray's serial and NVOS release. A port
whose lane is down counts a link-down and loss of signal; other error counters are 0. dcgm-exporter
adds the NVLink CRC, replay and recovery error totals per GPU; the recovery total counts the
GPU's lane-down faults and a repair leaves it. NMX-C reserves a partition's multicast limit from the domain's 1024
groups (the factory default partition reserves none, as NICo's sizing of 56 for 18 partitions
assumes), reports what is left as `available_multicast_groups`, and refuses a create past it with
`NMX_ST_RESOURCE_EXHAUSTED`.

**Reversed if:** NMX-T is shown to serve the whole domain only from the primary tray, or the default
partition is shown to reserve its limit.

### D109 — An HGX host's GPUs in its captured Redfish tree, and a GPU reset

**Context:** the suite's fleet-fact rows (BFX03, CAP05, STG04) read GPU and CPU serial numbers,
per-GPU temperature and power, and GPU, NVSwitch and NIC firmware from a host's BMC. The Supermicro
HGX capture NICo's tests use lists only its two CPUs (with no serial) as Processors and no per-GPU
sensor. Its firmware inventory lists the HGX GPUs, NVSwitches and ConnectX-7s, but at captured
levels the model did not track, so no update moved them. Nothing could reset one GPU.

**Decision:** a captured tree whose Processors lists no GPU serves the model's NVIDIA GPUs as an HGX
BMC aggregating its baseboard does:
- `Processors/GPU_SXM_<n>` has ProcessorType GPU, the serial and UUID the guest's nvidia-smi reports
  (Mokka's identity), the gpu firmware, health and state, and `#Processor.Reset` (ForceRestart).
- `Chassis/HGX_GPU_SXM_<n>` has the sensors `_TEMP_0` (the host's accelerator-max reading, with
  its thresholds) and `_Power_0` (the dcgm exporter's draw, or a fault's power.watts). There is no
  reading while the host is off or the GPU is offline.
- A captured CPU without a serial gets one derived from the model.

The Supermicro dialect binds the BMC, the eight GPUs (Supermicro's `GPU<n>` and NVIDIA's
`HGX_FW_GPU_SXM_<n>`), the four NVSwitches and the eight ConnectX-7s to the model's bmc, gpu,
nvswitch and nic firmware. The HGX profiles' baselines are the captured levels. BIOS stays
unbound: its member's version is a date string, not the system's BiosVersion. A bios or bmc that a
dialect's map leaves unbound is seeded from the system and the manager.

A GPU reset is `gpu.reset` (destructive), on a powered host only. It clears the faults on that GPU
that clear on the new trigger `component.reset`, which are Xid 48, Xid 94 and an NVLink lane down
(Xid 74), and logs the reset in the SEL. Xid 79 still needs an AC cycle.

**Reversed if:** the Supermicro HGX BMC is shown to list its GPUs under another system, such as
`HGX_Baseboard_0`, or under other ids.

### D110 — A BMC's SEL records the power transitions and resets it carries out

**Context:** NCP's BFX03-03 reads a host's BMC event log as the tenant holding it sees it, from the
time it was handed over (Foundry T47). On the twin, a01/b01's log held only the capture's 82 static
entries. A stop, start, reboot or power cycle wrote nothing. Two causes:
- The engine wrote no SEL entry for a power change.
- The Supermicro BMC's system event log is `Systems/1/LogServices/Log1`, and the twin appended
  its own entries only to a log named SEL, EventLog or Sel. So the faults, failed power-ons and GPU
  resets of D109 never showed up in Redfish on a Supermicro host either.

**Decision:** every device with a BMC writes a SEL entry, stamped with the BMC's clock, for each
power transition it carries out or observes:
- The host's DC power coming on: `OpenBMC.0.1.DCPowerOn`, "Host system DC power is on."
- The host's DC power going off: `OpenBMC.0.1.DCPowerOff`, "Host system DC power is off."
- A warm reset with power kept on (ForceRestart, GracefulRestart, IPMI chassis reset, a reset the
  guest asks for): `OpenBMC.0.1.SystemRestart`, "Host system was reset." This message id is the
  twin's own; OpenBMC's registry has none for it.

A power cycle writes off then on. An AC loss writes nothing while the BMC is down with it.

IPMI's SEL maps these to power unit (0x09) offset 0 asserted and deasserted, and to system restart
(sensor type 0x1D, offset 7).

Log ids never repeat, a clear or a twin restart included: the NVRAM record (D96) reserves them in
blocks of 64, so a restart skips up to that many. The entries themselves don't survive a twin
restart. A Redfish dialect may name its `eventLog` Entries
collection. Supermicro's is Log1. The twin's entries are served there after the captured ones,
with numeric ids following the capture's highest, as Supermicro's own entries are numbered.
Clearing another log, such as the manager's maintenance log, leaves the twin's entries in place.

**Reversed if:** a client is shown to need the vendor's own message text, for example
Supermicro's `[SYS-xxxx]` codes, in place of the OpenBMC registry's.

### D111 — One twin of an estate on a container engine

**Context:** real switches' containers are named by the estate, and a start removes any of those
names it finds (a crashed run's leftovers). Two twins of one estate on one engine so removed each
other's switches: started together, one or both failed, and a second started beside a running one
left the first up with no switches and nothing said.

**Decision:** before it writes or starts anything, a twin of an estate with real switches takes the
estate's name on its engine, and is refused, with the holder's pid and state directory, while
another twin has it.
- The name is an abstract unix socket the twin listens on. The kernel drops it with the process,
  however that ends, and a guest's QEMU that outlives the twin does not have it.
- The engine is its socket file's device and inode, so another engine's or another user's twin of
  the same estate is not refused.
- A twin that is stopping says so and is waited for, so `up` straight after a stop is not refused.
  An apply keeps the name from the old estate to the new.
- `/run/netns/dctwin-<estate>` is not part of the name: two starts of one estate at the same moment
  on two engines, in one mount namespace, can still fail on it, as before.
- An abstract socket is seen within one network namespace. Two twins that share an engine from two
  network namespaces, or through two sockets, are not refused and still collide.

**Reversed if:** an engine offers names of its own that end with their holder.
