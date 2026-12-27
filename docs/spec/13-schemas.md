# 13 — Schemas

The normative shape of every file the twin reads or writes. Earlier documents show examples; this
one says what is required, what is optional, what the enums are, and what each field means. A
machine-readable copy (`schemas/*.v1alpha1.json`, JSON Schema) is generated from this document at
M0 and validated against `examples/` in CI ([16](16-testing.md)). Where this document and an
example disagree, this document wins and the example is a bug.

Conventions: **R** required, **O** optional, **D** default. Field paths are dotted. Lists marked
`[]`. Enumerations are closed unless the field says it is a **registry**, in which case packs
may add values ([04 — Open registries](04-devices-and-racks.md#open-registries)).

## Estate

`apiVersion: dc-twin/v1alpha1`, `kind: Estate`.

| Field | | Type | Meaning |
|---|---|---|---|
| `metadata.name` | R | name | The estate's name; also the default file name |
| `spec.seed` | R | integer | Root of every derived identity and of fault randomness ([D26](11-decisions.md#d26--identity-derivation-is-versioned-and-includes-the-profile)) |
| `spec.clock` | O | `wall` \| `virtual`, D `wall` | `virtual` is refused if any device is `vm` or `hardware`, any fabric has a real `nos`, or any stack is installed ([D22](11-decisions.md#d22--an-installed-stack-forces-the-wall-clock-exact-replay-is-a-twin-only-run)) |
| `spec.packs[]` | R | `name@version` | Pinned packs. Resolution and the lockfile: [Names, pins and the lockfile](#names-pins-and-the-lockfile) |
| `spec.fidelity.default` | O | level, D `model` | `model` \| `vm` \| `hardware` |
| `spec.fidelity.overrides[]` | O | `{select, level, os?, memoryMB?, cpus?}` | Evaluated in order; **the last match wins**. `os` is `twin` \| `stack` for `vm` hosts ([D23](11-decisions.md#d23--two-in-host-modes-for-vm-hosts)), D `twin`. `memoryMB` (≥ 256) and `cpus` size the `vm` guests it selects, over `spec.adapters.vm` and the profile's `fidelity.vm.cost`; each is the last matching override's that names it, and only an override at `level: vm` may name them ([D85](11-decisions.md#d85--a-fidelity-override-sizes-the-vm-guests-it-selects)) |
| `spec.initialState` | O | `on` \| `off`, D `on` | Power state of every device at `dctwin up`. Devices added by `apply` always start `off` with the BMC on standby |
| `spec.sites[]` | R | exactly one in v1alpha1 ([D30](11-decisions.md#d30--one-site-per-estate-in-v1alpha1)) | |
| `sites[].name` | R | name | |
| `sites[].halls[]` | R | | |
| `halls[].name` | R | name | |
| `halls[].layout` | O | `{rowOrientation: ew\|ns, aisles: [...]}` | Floor-plan hints for the console; no effect on behaviour |
| `halls[].rows[]` | R | | |
| `rows[].name` | R | name | Not a path segment; rack names are unique per hall |
| `rows[].positions` | R | integer ≥ 1 | Number of rack positions in the row; empty positions are legal |
| `rows[].racks[]` | O | | |
| `racks[].name` | R | name | Unique per hall |
| `racks[].position` | R | 1..`positions` | |
| `racks[].format` | R | `pack/format` | |
| `racks[].params` | O | map | Values for the format's declared parameters; unset ones take the format's defaults |
| `racks[].feeds` | O | `[feedName]` | Binds the format's declared power inputs to estate feeds in order; D the first inputs' worth of `facility.power.feeds` |
| `racks[].slots` | O | map `slotName → {profile?, params?, empty?: true}` | Per-slot overrides of the format: a different profile that the slot `accepts`, or an empty slot |
| `spec.cabling` | O | `{add: [{a, b, kind}], remove: [portRef]}` | Hand-written cabling that amends or replaces what fabric templates generate; validated like generated links |
| `spec.networks` | R | map `name → network` | |
| `network.role` | R | `management` \| `provisioning` \| `frontend` \| `scale-out` \| `storage` \| `service` | Profiles bind ports to roles, never to network names ([R-37](../reviews/2026-10-18-spec-review.md)). A role maps to at most one network per rack, except two `management` networks that split its management ports by `purpose` (D94) |
| `network.cidr` | O | CIDR | Required when `dhcp: twin` or when the twin allocates static addresses on it |
| `network.dhcp` | O | `stack` \| `twin` \| `none`, D `stack` | Who serves DHCP on it. `stack`: the software under test, through the relays the fabric provides ([05](05-interfaces.md#boot-and-addressing)). On a management network with `dhcp: stack`, a device has neither an address nor a name until the stack leases it one: the site gateway routes a BMC's Redfish, and NVOS's NVUE and NMX-C, by host name only while it holds a lease, as by address |
| `network.purpose` | O | `bmc` \| `switch-management` | On a `management` network: two networks split a rack's management ports, the switches' to `switch-management`, every other device's (BMCs, BlueField BMCs, PDUs, storage systems) to `bmc`. A real switch puts a `bmc` segment on VLAN 2000 + its index (1000 + it otherwise); the day 0 design names each VLAN's and management network's purpose (D94) |
| `network.fabric` | R for every network a NOS or model switch serves | fabric name | The fabric that carries it and relays it |
| `spec.fabrics[]` | R | | |
| `fabric.name` | R | name | |
| `fabric.template` | R | `clos-2tier` \| `clos-3tier` \| `rail-optimised` \| `oob-flat` \| `pack/template` (registry) | |
| `fabric.nos` | R | `none` \| `sonic-vs` \| `cumulus-vx` \| `generic/frr-dhcrelay` \| `pack/nos` (the NOS registry, D44; a name not in it is a validation error) | `none` is a model switch ([D21](11-decisions.md#d21--model-switches-are-a-fidelity-level-fabric-device-fidelity-derives-from-nos)); anything else is a real NOS and forces `clock: wall`. On the TAP substrate `generic/frr-dhcrelay` runs natively everywhere and `sonic-vs` natively on x86_64 and emulated (its linux/amd64 image under binfmt_misc) on aarch64; `cumulus-vx` is refused with its reason |
| `fabric.technology` | O | `ethernet` \| `ethernet-roce` \| `infiniband`, D `ethernet` | |
| `fabric.manager` | O | `pack/manager` | A fabric-manager adapter (UFM, NMX-C, UALink) |
| `fabric.params` | O | map | Template parameters (`leafsPerRack`, `spines`, `rails`, `underlay`, `overlay`, `relay: {linkSelection: nos\|twin\|kea}`) |
| `fabric.select` | O | selector, D every rack | Which racks the template wires |
| `fabric.placeIn` | O | rack selector | Where generated switches are placed when the format reserves no room ([13 — Rack format](#rack-format) `reserved`); D the hall's network racks |
| `spec.facility.power.feeds[]` | R | `{name, capacityW, phases?: 1\|3, voltage?}` | |
| `spec.facility.power.topology[]` | O | `{name, kind: ups\|busway\|pdu-panel, from: feed\|node, capacityW, serves: [rack selector], runtimeS?, profile?}` | The one-line diagram between feeds and racks; D feeds serve racks directly. Each node is a facility device at `<hall>/facility/power/<name>` made from `profile` (D `generic/<kind>`). A rack source draws through the deepest node of its feed's chain that serves its rack; two nodes on different branches serving one rack from one feed is refused, and so is a loop. `runtimeS` is a UPS's battery ride-through at its rated load (a UPS only) |
| `spec.facility.cooling.loops[]` | O | `{name, profile, racks: [rackName], capacityKW, supplyC?}` | |
| `spec.facility.devices[]` | O | `{name, profile, at: hall\|row\|floor, position?}` | Facility devices that belong to no rack: UPS, under-floor leak sensors, room sensors |
| `spec.facility.bms.dialect` | R if any device publishes BMS points | `pack/dialect` | |
| `spec.facility.grid.dialect` | O | `pack/dialect` | |
| `spec.stacks[]` | O | | |
| `stack.name` | R | `name@version` | A stack definition the twin knows ([Stack](#stack)) |
| `stack.components[]` | O | names, D all | |
| `stack.options` | O | map | Validated against the stack's `options` schema |
| `stack.impersonators[]` | O | names from the stack's `impersonators` | Enabling one labels the run **impersonated** ([D24](11-decisions.md#d24--kwok-and-vendor-agent-mocks-are-impersonation)) |
| `spec.hardware[]` | O | `{select, bridge: {interface, network}, identity: observed\|{serial,…}, controls: [{kind: pdu-outlet\|switch-port, ref}], credentialsRef}` | Real devices on the hardware bridge ([07](07-fidelity.md#hardware)). `credentialsRef` names a secret in the secret store, never a value ([15](15-security.md)) |

## Device profile

`kind: DeviceProfile`, `metadata.name: pack/name`, `metadata.version`.

| Field | | Meaning |
|---|---|---|
| `class` | R | registry; core classes: `server`, `compute-tray`, `switch`, `switch-tray`, `dpu`, `power-shelf`, `pdu`, `ups`, `busway`, `pdu-panel`, `cdu`, `sensor`, `rack-controller`, `appliance`. A pack class names the core class whose behaviours it inherits |
| `form` | R | `{mounting: rack\|tray\|zero-u\|none, units}` |
| `identity` | R if the device has a BMC, MAC or serial | `{serialFormat, macOUI, guidPrefix?, uuidNamespace?}` ([Identity derivation](#identity-derivation)) |
| `components[]` | O | `{name, kind, count, model, vendor?, profile?, ports?, maxW?, pad?}`. `kind` is a registry over core kinds `cpu`, `accelerator`, `nic`, `dpu`, `drive`, `psu`, `fan`, `tpm`, `bmc`, `memory`, `asic`, `pump`, `valve`, `breaker`. Component names are `<name>-<index>`, index from 0, zero-padded to `pad` digits when given. A component with `profile` is a **sub-device** ([04](04-devices-and-racks.md#sub-devices)). Components may own ports (`ports`), which is how a GPU owns its scale-up lanes |
| `bmc` | O | `{dialect, mockup, ipmi: bool, console: sol\|ssh\|none, dhcpVendorClass?}`. Absent for devices with no management controller. With `ipmi`, SOL is served unless `console` is `none` or `ssh` (D105) |
| `ports[]` | R | `{name, kind, speed?, role?, count?, lanes?, owner?}`. `kind` is a registry over `ethernet`, `infiniband`, `scale-up`, `pcie`, `power-in`, `power-out`, `coolant-in`, `coolant-out`, `serial`; `scale-up` ports carry `technology` (`nvlink`, `ualink`, `xgmi`, …). `role` is a network role ([Estate](#estate)); never a network name. `owner` names a component group for component-owned ports |
| `power` | R | `{standbyW, idleW, maxW, model: per-device\|per-component}` |
| `cooling` | R | `{kind: air\|liquid\|none, loop?: rack-manifold\|external}` |
| `sensors[]` | O | `{name, quantity, unit, warn?, crit?, source}`; `source` is a core sensor behaviour (`coolant-in`, `accelerator-max`, `inlet`, `exhaust`, `power`, `flow`, …) or a pack hook |
| `firmware[]` | O | `{component, baseline, updateable: bool, applyOn: reset\|ac-cycle\|immediate}` |
| `behaviours` | O | Parameters for core primitives (`power`, `boot`, `firmware`, `settings`, `accounts`, `sensors`, `links`, `health`) and named pack hooks; preconditions are CEL ([14](14-expressions.md)); a host's `power.dpuStandby: true` keeps its DPUs running while it is off (D103) |
| `faults[]` | R | Catalogues that may target this profile. **A strict allow-list**: a fault outside it is refused |
| `quirks[]` | O | Dialect quirks that are **on** for this profile by default |
| `kubernetes` | O | `{resources: {name: count}, labels, dra?}` — what a KWOK projection advertises for this profile |
| `bms` | O | `{objectType, points: [{name, pointType, sensor}]}` — how the device's points are published in a BMS dialect |
| `fidelity` | R | `{model: {}, vm?: {arch, firmware: uefi, tpm: bool, image?, inHost: [], cost: {ramGB, vcpu}}, hardware?: {}}` |
| `layout` | O | `{faceplate: {front: [...], back: [...]}}` — positions of components and ports for the console |
| `provides[]` | R | `{capability, at: [levels], via?}` ([06](06-packs-and-stacks.md#the-capability-contract)) |
| `isNot` | R | `{all: [], model?: [], vm?: [], hardware?: []}` or a plain list meaning `all` ([07](07-fidelity.md)) |
| `sources[]` | R | `{what, url, date}` for every count and version |

## Rack format

`kind: RackFormat`, `metadata.name: pack/name`.

| Field | | Meaning |
|---|---|---|
| `archetype` | R | `rack-scale` \| `server-scale` \| `pcie` \| `cpu` \| `storage` \| `network` |
| `params` | O | map `name → {type: int\|profile\|string\|rack, default, range?, allowed?, class?, provides?, label}`. A `profile`-typed parameter is constrained by `class` and `provides`, never by a list of names from other packs |
| `slots[]` | R | `{names, profile, accepts?: {class, mounting, units, cooling, maxW}, u?, side?: front\|back\|zero-u, at?}`. `names` takes brace ranges and `$param`. `u` is explicit when given, otherwise assigned from `layout.front` top to bottom. `at` places an unslotted device (a leak sensor) at another slot's level |
| `layout` | R | `{height, uNumbering: eia, front: [{slots, group?}], back: [views], reserved?: [{u, units, for: fabric\|facility}]}`. `uNumbering: eia` means U1 is at the bottom. `reserved` is room kept for template-generated devices |
| `fixedLinks[]` | O | `{template}` or explicit `{a, b, kind: fixed}` |
| `domains[]` | O | `{kind, technology?, members, manager, formation: <CEL>, spans?: $param}`. `kind` is a registry over `scale-up`, `ib-subnet`, `ethernet-fabric`, `power`, `cooling`, `failure`, `maintenance`. A spanning domain lives at the path of the rack named first in sorted order and requires `peer` to be mutual |
| `power` | R | `{inputs: [{name, kind: busbar\|pdu\|psu, capacityW, redundancy: N\|N+1\|N+N, minSources}], capacityW}` |
| `cooling` | R | `{kind, manifold?: liquid, loop: external\|internal}` |
| `propagation` | O | `{leak: {from: sensorSelector, to: deviceSelector, effect}}` — the format's rule for how a facility fault reaches devices |
| `management` | O | `{rackController: pack/adapter}` |
| `behaviours` | O | `{powerOn: {sequence}, …}` |
| `provides[]` | O | capabilities the format itself provides (a rack controller) |
| `isNot` | R | |
| `sources[]` | R | |

## Fabric template

`kind: FabricTemplate`. Input: racks selected, their devices' ports by role, `params`. Output:
devices (with `placeIn`), links, per-NOS configuration, and `provides`. **Port allocation is a pure
function of the endpoint's path** so that adding a rack never moves another rack's links
([03](03-estate-model.md#changing-a-running-estate)). `layout.tiers` for the console. `isNot` required.

## Storage template

`kind: StorageTemplate` (D59). What a shared storage system of the estate's `storageSystems` is
made of and serves: `nodes` and `enclosures` (the device classes of the selected racks that are its
storage nodes and drive enclosures; a device of the class without pool drives is not the
system's), `media` (the drive media its pool is made of; D `[ssd]`; boot drives never are),
`protocols` (`nfs`, `s3`, `nvme-tcp`), `managers` (the management APIs it can serve, the first by
default: `generic/swordfish`, `vast/vms`), typed `params` (`protection` as `data+parity`,
`poolFullPercent`, `minNodes`, `failoverSeconds`), `faults` (the catalogues a system of it accepts,
a strict allow-list as a profile's), `provides` by fidelity, `isNot` (R) by fidelity, `sources`.

## Fault catalogue

`kind: FaultCatalogue`, `metadata.name: pack/catalogue`. Each fault:

| Field | | Meaning |
|---|---|---|
| `name` | R | Fault id is `pack/catalogue/name` |
| `title` | R | |
| `target` | R | `{component?: kind, device?: class, port?: true, deviceWith?: bmc\|firmware\|tpm\|leak-detector\|breaker\|host, vendor?, storageSystem?: true}`. `breaker` is a node of the power chain (a UPS, busway or panel); `storageSystem` targets the storage systems the selector names (`storage/<name>`), whose template must list the catalogue |
| `params` | O | map of typed parameters the injector may set |
| `effects[]` | R | Effect verbs ([08](08-scenarios-and-faults.md#faults)): `set`, `counter`, `ports`, `kernelLog`, `shim`, `redfish.logEntry`, `redfish.property`, `bms`, `power.loss`, `link`, `attestation`, or a pack `EffectHandler`. Each may carry `appliesAt: [levels]`; `kernelLog` takes `line`, `level` (default 4) and `when: boot` for a line written at every boot while the fault holds rather than when it is injected |
| `clears` | R | `{on: [triggers], after?: duration, manual: bool}`; triggers from the registry ([14](14-expressions.md#triggers)) |
| `isNot` | R | What the fault does not model (a real Xid 79 also resets PCIe link state; this one does not) |

## Scenario

`kind: Scenario`.

| Field | | Meaning |
|---|---|---|
| `estate` | R | `{requires: {formats?: [], capabilities?: [], racks?: {min}}}` — constraints, not a file. The scenario runs on the estate it is given |
| `stack` | R | `{components: [], accessors: {alias: <stack>.<component>.<accessor>}, aliases: [standard alias…]}` — the installed stack comes from the estate; the scenario names the components it needs and maps **stack-neutral aliases** to accessors so the same scenario can run against another stack; `aliases` names [standard aliases](17-critic.md#standard-aliases) bound through the installed stack's `critic.aliases`, and a scenario none maps is `not-run` |
| `timeout` | R | duration |
| `chaos` | O | `{enabled, ratePerDeviceHour}` |
| `setup[]` | O | steps run before the clock of `steps` starts |
| `steps[]` | R | each one of `wait`, `act`, `fault`, `expect` |
| `wait` | | `{for: <CEL over model, accessors, events>, within}` |
| `act` | | `{power: On\|…, select}` \| `{cable: pull\|replace, link}` \| `{reseat, select}` \| `{seconds}` |
| `fault` | | `{select, inject: faultId, params?, id?: name}` or `{clear: name \| {select, inject}}` |
| `expect` | | `{within, all: [observation \| {not: observation}]}`. A positive observation must become true within the window; **a `not` must hold for the entire window** |
| observation | | `redfish: {select, property, equals}` · `ipmi: {select, sensor, equals}` · `bms: {topic (MQTT filter with + and #), value}` (observed at the publisher's log) · `event: {canonical?, class?: read\|write\|destructive, from?: stack\|user\|scenario, on: selector, field?, to?}` · `domain: {path, state}` · `faults: {select, count}` · `accessor: {alias, args, equals}` |
| `report` | O | D `fidelity` |

A scenario result is `passed`, `failed`, `not-run` (a requirement unmet) or `impersonated` (it ran
with an impersonator, so it is not a conformance pass), and always carries its fidelity report.

## Stack

`kind: Stack`, `metadata.name`, `metadata.version`.

| Field | | Meaning |
|---|---|---|
| `components` | R | map `name → component` |
| `component.obtain` | R | `{source, ref, licence}` — pinned; nothing redistributable is bundled ([D13](11-decisions.md#d13--the-twin-redistributes-no-vendor-binaries-or-images)) |
| `component.install[]` | R | ordered steps: `{helm: {chart, values}}` \| `{kubectl: {manifests}}` \| `{script}`; images pinned by digest; pulled through the twin's artifact mirror ([15](15-security.md#the-install-path)) |
| `component.serviceZone` | O | `{kubernetes: {nodes, distro}, vms: [...]}` — the control plane the twin provisions for it |
| `component.clusters[]` | O | `{name, on: selector of vm hosts, distro, version}` — tenant clusters the twin builds on `vm` hosts for components that `installInto` one |
| `component.attach[]` | R | network roles its service zone joins |
| `component.requires[]` | R | `{capability, scope?: estate\|{each: selector}, min?, anyOf?: [...], when?: <CEL>, gate?: install\|scenario}` ([06](06-packs-and-stacks.md#the-capability-contract)) |
| `component.inputs` | O | map `name → <CEL over estate>` — what the twin hands it, and nothing more |
| `component.outputs` | O | map `name → {kind: endpoint\|credential\|kubeconfig, from}` — what flows back to the twin's adapters (a broker URL, an auth-callout credential, a cluster kubeconfig) |
| `component.accessors` | O | map `name → {kind: http\|grpc\|kube, endpoint, credential: twin-issued read-only, join: {twin: serial\|bmcMac, stack: field}}` — the only way scenarios and the console read the stack ([08](08-scenarios-and-faults.md#what-an-assertion-may-observe)) |
| `component.fabricProfile` | O | what it expects of the fabric (ASN scheme, route targets, default route) |
| `options` | O | JSON-Schema-like typed options the estate may set |
| `impersonators[]` | O | `{name, replaces: agent, obtain, appliesTo: model}` |
| `scenarios[]` | R | |
| `isNot` | R | |

## Event

The committed event log ([D27](11-decisions.md#d27--committed-and-derived-state-event-retention-and-redaction)).

| Field | | Meaning |
|---|---|---|
| `seq` | R | monotonic |
| `t` | R | clock time |
| `wall` | R | wall time |
| `kind` | R | `request` \| `state` \| `fault` \| `act` \| `observe` \| `twin` \| `stack` |
| `source` | R | `{class: stack\|user\|scenario\|behaviour\|twin\|observer\|impersonator, principal, address?}` |
| `path` | R | |
| `request` | O | `{protocol, method, target, canonical, detail?}` — `canonical` from [14](14-expressions.md#canonical-request-names); `detail`, string to string, what the request carried that its target does not say (an NVUE change's `spelling`, [18](18-day0.md#as-built-z7a-2026-11-13); a refused change's `issue`, the switch's reason) |
| `state` | O | `{field, from, to}` |
| `cause` | O | seq |
| `severity` | O | |
| `data` | O | **redacted**: credentials, session tokens and certificate private material never appear ([15](15-security.md)) |

Sensor readings and computed power are **derived state**: computed on read from the seed, the
clock and committed state, never logged.

## Identity derivation

Version `identity/v1` ([D26](11-decisions.md#d26--identity-derivation-is-versioned-and-includes-the-profile)):

```
prk      = HKDF-Extract(SHA-256, salt = "dc-twin/identity/v1", ikm = utf8(seed))
material = HKDF-Expand(SHA-256, prk, info = kind ‖ 0x00 ‖ path ‖ 0x00 ‖ profile@major ‖ 0x00 ‖ index, len)
```

| Identity | Kind | From material |
|---|---|---|
| Serial | `serial` | Rendered through the profile's `serialFormat`: literal text plus `{digits:n}`, `{upper:n}`, `{hex:n}`, `{alnum:n}` |
| System UUID | `uuid` | 16 bytes, version and variant bits set |
| MAC | `mac:<port>` | profile `identity.macOUI` + 3 bytes |
| InfiniBand GUID | `guid:<port>` | `guidPrefix` + as many bytes as make 64 bits (5 after a three-byte prefix) |
| Factory BMC credentials | `bmc-password` | 16 alphanumerics; the username is the dialect's factory default |
| DPU ↔ host pairing | derived from both paths | |
| TPM endorsement key | **not derived** | swtpm creates it; its state is persisted per device path and its EK certificate is issued by the estate CA with the serial in the subject |

Because `profile@major` is in the derivation, **changing a device's profile gives a new identity**
and changing its fidelity (same profile) keeps it. The derivation version is part of the apiVersion
compatibility contract.

The index is 0, except where that gives a MAC or a serial another device of the estate has: with
three derived bytes, an estate with 5,000 ports of one vendor prefix has an even chance of a repeat.
One of the devices that share the value keeps it, and each other takes the next index (1, 2, …)
whose value no other has. The one that keeps it is the first in this order: devices of no rack, then the
racks as the estate lists them. So a rack listed after the others changes no identity of the racks
before it; a rack inserted among them, or racks listed in another order, can change the later
device of a pair. Every interface serves the value so chosen.

### Captured identities

A captured BMC tree is one machine's. Every device that answers from it serves its own identities
instead, wherever the capture has the captured machine's: two devices of one profile share none.

- The device's own are the model's: the bound serial (a Dell's Service Tag, SKU and node id are its
  serial), the system UUID, the BMC's MAC, the BMC's host name. IPMI's FRU and system GUID, a `vm`
  host's SMBIOS and the DHCP client identifiers are the same values.
- A part's (a drive, a NIC, a DIMM, a baseboard) is derived from the captured value with the
  derivation above (kind `scrub:<kind>:<captured value>`): it keeps its shape and the vendor's
  prefix, values equal in the capture stay equal on the device, and it is the same after a restart.
- Text that quotes an identity (a boot option's name, a UEFI device path, a log message, a DUID, an
  SNMP engine id) quotes the device's. An identity made from another one follows it: `smbiosGUID` and
  `PlatformGUID` are the system UUID in two other byte orders, an adapter's GUID holds its MAC.
- `scrub` in a dialect names the vendor's own properties. Kinds: `serial`, `uuid`, `mac`,
  `hostname`, `bmcMAC`, `macGUID`, `guidOfBMCMAC`, `smbiosGUID`, `platformGUID`, `snmpEngineID`,
  `iqn`, `wwn` (EUI-64, NAA or UUID) and `hex`.
- Served as captured: what describes the LLDP neighbour or the connected switch (`LLDPReceive`,
  Dell's `SwitchConnectionID` and `SwitchPortConnectionID` and the iDRAC attributes of those names),
  which is not the machine's and which machines on one switch share; links and resource ids, certificates, the names of BIOS settings, and
  identifiers of a type (part numbers, PCI ids, device classes, Secure Boot owners).

## Names, pins and the lockfile

- A pack id has no `/`: `generic`, `nvidia`, `oem-dell`, `amd`. Every object a pack defines is
  named `<pack>/<name>`; a catalogue's faults are `<pack>/<catalogue>/<name>`. An object's prefix
  must equal its pack.
- A dialect id is `<pack>/<name>` and is the **only** spelling: the capability qualifier
  `redfish/dialect:<pack>/<name>` and the directory `dialects/redfish/<name>/` both derive from it.
- `name@version` in an estate is an exact version. `dctwin up` writes `<estate>.lock` with each
  pack's resolved version and digest and its transitive dependencies; `apply` and CI run against
  the lockfile.
- `pack.yaml` lists `assets: [{path, licence, obtain?}]`: anything captured or derived (a mockup,
  a MIB, a topic schema) names its licence, and anything that may not be committed names how to
  obtain it ([D13](11-decisions.md#d13--the-twin-redistributes-no-vendor-binaries-or-images), Q10).

## Implementation additions (draft 0.3)

Fields the first implementation reads that draft 0.2 did not define. Each is optional and
additive (D32); the Go types in `internal/schema` are the machine-readable copy until the JSON
Schema files are generated.

**Estate**

| Field | | Meaning |
|---|---|---|
| `spec.timeScale` | O, D 1 | Multiplies every behaviour duration (D36); printed in the fidelity report |
| `spec.adapters.redfish.auth` | O | `required` (D) or `optional` (oracle mode, D37) |
| `spec.adapters.network.basePort` | O, D 24000 | First loopback port endpoints are allocated from, passing over the ports already taken, up to 65535 (D34) |
| `spec.adapters.redfish.dpus` | O, D `model` | `capture` keeps every DPU resource a captured tree holds, whatever the model's host has: oracle mode for a suite that counts the captured machine's devices (D37); printed in the fidelity report |
| `spec.adapters.network.substrate` | O | `loopback` (D; D34) or `tap` (Linux, root; D20, D45): every BMC's management port its own TAP with the model's MAC, bridged per segment or wired into its real NOS; required by a fabric whose `nos` is not `none` |
| `spec.adapters.network.nos.{runtime, image, underlay, memory}` | O | Where real NOS instances run (`docker`, D: the Engine's unix socket); an image replacing the registry's switch image for every switch (a NOS's relay container, SONiC's `dhcp_relay`, keeps the registry's); the IPv4 prefix fabric links' /31s are numbered from (D `10.255.0.0/16`); every NOS container's memory limit, with no swap beyond it (`512m`; D none) (D44) |
| `spec.adapters.network.nos.registry` | O | Where a switch image the Docker host lacks is pulled from: the twin's own images (named with no registry, `dctwin-nos-nvue-frr:bookworm`) as `<registry>/<name>:<tag>`, then tagged as the twin names them (`registry.bud.studio/gpu-foundry`; a host with an optional port and path, no scheme). D: the `DCTWIN_REGISTRY` environment variable, else none, and a missing own image is an error. An image named with a registry of its own (SONiC's switch image, by digest) is pulled from that whether or not this is set |
| `spec.adapters.network.attach[]` | O | `{container \| netns, port, address, gateway, interface, routes?, serves?, siteGateway?}`: cable a host outside the twin (a running container, or a namespace under `/var/run/netns`) to a real switch's unused port (`<switch path>:<port>`) with an address and a default route via `gateway`, which the switch holds on that port; how a stack's DHCP server reaches the segments a real NOS relays (D45). `routes`: prefixes routed through the port in place of the default route. `serves`: prefixes the host answers for, which the switch routes to it. `siteGateway`: the site gateway reaches the host's subnet and `routes` from the host's namespace (a real switch's SSH, NVUE or gNMI, a tool's API); at most one host (D82). `egress` (with `egressFrom?`): the host is the fabric's internet egress (D91): a `netns`, made by the twin when absent, given the internet by slirp4netns run from the twin's own namespace (or `egressFrom`, a namespace path) and NATing what the fabric sends it; `routes` are required (the fabric's prefixes), and the switch routes `0.0.0.0/0` to it unless `serves` names other prefixes; at most one |
| `spec.adapters.nmxc.service` | O | The site's own NMX-C endpoint, on no switch tray (D84): an IPv4 address on the service network, or `auto` (its twenty-first address); served at `:9370` over TLS, at that address and at `nmx-c`, `nmx-c.<site>` through the site gateway, answering for no NVLink domain. Beside NVLink switch trays it answers for no domain while each tray's NMX-C answers for its rack's (D104) |
| `spec.adapters.vm.{memoryMB, cpus}` | O | Replace every `vm` guest's size from its profile's `fidelity.vm.cost`, unless a fidelity override sizes it (D85); printed in the fidelity report |
| `spec.adapters.vm.{qemu, guest, tpm}` | O | A directory searched for `qemu-system-<arch>` before `PATH`; the directory of the `os: twin` guest image (D: the pinned image `dctwin assets fetch` obtains); `auto` (D: swtpm when installed and the profile has a TPM) or `off` |
| `networks.<n>.server` | O | `host:port` the twin relay forwards to when `dhcp: stack`; normally a stack output |
| `facility.bms.broker` | O | `host:port` of the stack's MQTT broker; else the stack output `exchangeBroker`; else a twin-hosted broker, labelled |
| `stacks[].outputs` | O | `name → value` a stack installed outside the twin hands back: `dhcpServer`, `exchangeBroker`, `kubeconfig`, accessor bases (`<component>: http://…`); adapter settings such as `nmxc.authority` (an extra name on NMX-C's certificates, NICo's `nmx_c_tls_authority`), `nmxc.defaultPartition: "false"`, `rms.siteAddress`, `rms.version`, `rms.firmwareObjects`, `ibsim.binary` (the ibsim the `ibsim` adapter runs, or `none` to render InfiniBand topologies only; default `ibsim` on `PATH`, D47) |

**Pack manifest**: `assets[].obtain.files` (O) names the only files under `obtain.path` to obtain,
each fetched at the pinned `ref` instead of the repository's tarball: for a single interface
definition such as NMX-C's `nmx_c.proto`, which may be obtained but not redistributed (D13).

**Device profile**

| Field | | Meaning |
|---|---|---|
| `identity.manufacturer`, `identity.model`, `identity.partNumber` | O | Strings the generated tree and overlays answer with |
| `power.outputW` | O | What a source (shelf, PDU) can deliver |
| `ports[].source` | O | For `power-in` ports: `busbar`, `pdu` or `feed`: which rack input serves the device |
| `snmp` | O | `{mib, outlets}`: an SNMP agent in that MIB dialect |
| `metrics` | O | `{exporter: dcgm \| amd \| gaudi}`: the in-host exporter a `model` host impersonates |
| `components[].memoryGiB` | O | An accelerator's own memory, for exporters and GPU feature discovery; when absent, a `<n>GB` in `model` (D43). An NVIDIA accelerator's `model` is its NVML name |
| `components[].memoryMiB` | O | The exact figure NVML reports (a few percent under the marketed size); wins over `memoryGiB` |
| `components[].serialShare` | O | How many consecutive accelerators share one board serial (2 on GB200/GB300 trays, whose superchips carry two GPUs) |
| `components[].pci` | O | An accelerator's PCI identity, `{deviceID, subsystemID?, vendorID?, subsystemVendorID?, classCode?}` as `0x` hex: what a `vm` host's guest lists the GPU by (D92). Defaults: vendor `0x10de`, subsystem vendor the vendor, class `0x030200` (3D controller). Absent, the twin's table by NVML name (H100 80GB HBM3, H200, A100-SXM4-80GB, L40S); a product neither knows gets no PCI function |

**Rack format**

| Field | | Meaning |
|---|---|---|
| `slots[].when` | O | CEL over `params`; the slot is skipped when false |
| `power.inputs[].sources` | O | Slot pattern of the devices that feed the input (shelves, PDUs) |
| `power.inputs[].feeds` | O | Sides (`[A, B]`) the sources draw from, in order, bound to `racks[].feeds` |

**Fabric template**: `spec.generator` (`oob`, `clos`, `clos3`, `rail`, `nvlink-spine`, `node-mesh`) names
the core generator; `spec.provides` is keyed by `none` and `vm` (the fabric's `nos` level).

**Dialects** (kinds the draft named but did not define)

- `RedfishDialect`: `backend` (`mockup` \| `generated`), `mockup` (`<asset>/<dir>`), `inherits`,
  `serviceRoot` (properties merged into the root), `system`, `manager`, `chassis`, `bmcInterface`,
  `eventLog` (the Entries collection the twin's SEL entries go to when it is not named SEL or
  EventLog, D110),
  `bind` (`serial`, `uuid`, and the serial's other forms `serviceTag` and `sku`, as
  `<path>#<property>`), `scrub: [{property, kind}]` ([captured identities](#captured-identities)), `replace`, `factory: {user, password?}`,
  `seedAccounts`, `overlays: [{path, set, value | from}]`, `components: [{component, resources}]`
  (`{i}`/`{n}` index placeholders), `dpus` (patterns of the captured host's DPU resources, bound
  in order to the model's DPU sub-devices, absent beyond them), `settingsJobs` (the `Location`
  template, `{n}` a twelve-digit number, of the job a settings PATCH schedules when the capture
  has no answer for it), `sensors`, `leakDetectors`, `actions: [{path, canonical,
  byField, map, behaviour}]`, `firmware` (inventory id → component), `requests`, `quirks`,
  `identity: {dhcpVendorClass, ipmiManufacturer}`, `isNot`, `sources` (D35).
- `TopicDialect`: `value`, `metadata`, `heartbeat` topic templates, `pointTypes`, `requests:
  [{pointType, effect, status, delaySeconds}]`.
- `MibDialect`: `sysObjectID`, `sysDescr`, `objects: {name: oid}`.

**Fault catalogue effects**: `set` keys the engine understands: `health`, `state`,
`power.watts`, `sensor.<name>`, `sensorOffset.<name>`, `bmc` (`unavailable`, `resetting`),
`bmc.latencyMs`, `bmc.errorPercent`, `output`, `outlet.<n>`, `loop.flow`, `loop.supplyOffsetC`,
`firmware.<component>`, `firmware.failNext`, `account.rotate`, `account.passwordChangeRequired`;
`ports` takes `index`; `propagate: leak` applies the format's rule.

**Scenario**

| Field | | Meaning |
|---|---|---|
| `estate.requires.clock` | O | `virtual` or `wall` |
| `act.feed`, `act.up` | O | Take a facility feed down or up |
| `act.utilisation` | O | Set the selected hosts' load |
| `act.clock` | O | Advance the virtual clock |
| `act.power` | | Also `ACCycle` |
| observation `model` | | `{expr}`: CEL over the model |
| observation `dhcp` | | `{select, leased}` |
| observation `event` | | Also `kind`, `field`, `to`; an expect sees the events of the acts and faults that led to it |
| accessor `args` | | `"{serial:<selector>}"` passes the selected device's serial |
| `spec.storageSystems[]` | O | `{name, template, select, networks: {data, management}, protocols, params, manager, fidelity}`: a shared storage system made of the storage nodes and enclosures of the racks `select` names (D59). `networks` name an estate network of role `storage` that reaches every node and one of role `management`; `protocols` default to the template's; `fidelity` is `model` (D) or `vm`, whose nodes must be `vm` hosts with `os: twin` (D61) |
| `spec.adapters.vm.drives` | O | `nvme` (D: every drive of a `vm` host's profile is an NVMe drive in the guest, on a sparse backing in the state directory) or `off` (D60) |
| `spec.adapters.redfish.drives` | O | `model` (D: a captured tree's drives are bound to the model's) or `capture` (oracle mode) |
| `networks.<n>.overlay` | O | `{on, encap: vlan\|vxlan, id}`: a network that rides another network's ports (GB200/GB300 storage beside in-band management); takes no ports of its own role |
| `act.drive` | O | `pull`, `insert`, `replace` or `erase` the drives `select` names |
| `act.storage` | O | On the storage system `select` names: `{fill: <object>, usedBytes \| usedPercent}`, `{offline: <object>}`, `{online: <object>}` |

**Device profile** (drives, controllers and DPUs): a drive component takes `capacityBytes` or a
size in its `model`, `media` (`ssd`, `hdd`), `protocol` (`nvme`, `sas`, `sata`), `formFactor`,
`role` (`boot`, `data`, `cache`), `firmware`, `partNumber`, `serialFormat` and `controller` (the
`storage-controller` component it is behind); a `storage-controller` takes `raidTypes`. A
dialect's `storageControllers` maps a controller group to its Storage id in a captured tree
(Dell's `boss` to `BOSS.SL.14-1`). `behaviours.storage` sets `eraseSeconds`,
`eraseSecondsPerTB` and `rebuildSeconds`; a DPU's `behaviours.nvmeEmulation.functions` the NVMe
functions it can present to its host (D62).

**Stack**: `components.<c>.outputs` names what flows back (`dhcpServer`, `exchangeBroker`);
`impersonators[].projection` names the twin adapter that is the impersonator (`kwok`).

## Policy, Judgement, Campaign (the critic, 17)

`kind: Policy`, `metadata.name: <owner>/<name>` (`generic/safety`, `reference/default`). The Go
types are `internal/schema/critic.go`.

| Field | | Meaning |
|---|---|---|
| `extends[]` | O | policies merged in first; the generic ones are always included (D67) |
| `disable[]` | O | `{rule: <policy>/<name> glob, reason}`; the reason is required |
| `playbook[]` | O | `{on: fault glob, where?, acknowledged?, mitigated?, within?, then?: {recovered, within}, permits[], forbids[], key? (D true)}`; conditions are CEL over `fault` (`id`, `fault`, `catalogue`, `path`, `device`, `rack`, `rackName`, `serial`, `class`); `permits`/`forbids` are `{canonical?, class?, on?, except?, when?}` with `on`/`except` CEL giving a selector |
| `invariants[]` | O | `{name, dimension, severity: error\|warning, key, message, requires: [stack \| alias…], never \| always \| leadsTo \| atMost \| sometimes}` (17 — Invariants); event filters `{kind, canonical, class, from, principal, on, field, to}` take globs with `\|` |
| `objectives[]` | O | `{name, measure, where?, aggregate: max (D)\|p50\|p95\|min\|sum\|mean, pass, warn?, key, dimension?}`; criteria `<=45s`, `==0`, `>=0.9`, `<=+10%` (against the baseline) |
| `weights` | O | per dimension; D correctness 4, safety 4, timeliness 2, restraint 1, hygiene 1 |
| `gate` | O | `{score: ">=0.9"}` |
| `sampling` | O | `{accessors: 2s}` |
| `isNot[]` | O | what passing this policy does not show |

The CEL environment of a condition (`expr.EnvCritic`): `event`, `before` (the event's device as of
the event before it: `path`, `known`, `class`, `rack`, `rackName`, `serial`, `power`, `health`,
`ac`, `rackIsolated`, `faults`, `affected`), `fault`, `device`, `affected`, `permitted`, `run`;
member functions `model.device(path)`, `model.affected(path)`, `model.openFaults({fault, rack,
device})`, `model.bySerial(serial)`, `model.state({path, field})`, `events.count({kind, canonical,
class, from, on, status, within})`, and `accessors.<alias>(args)` for the standard aliases and the
stack's.

**Stack**: `critic: {aliases: {<standard alias>: <component>.<accessor>}, stateMap: {<stack
state>: <standard state>}, principals: {<component>: {users, addresses}}, policy: policy.yaml}`.

**Event**: `request.class` (`read`, `write`, `destructive`, `other`; set at commit from the
canonical name, 14); `kind: run` markers (`data.phase: start|end`, `run`, `runKind`, `scenario`,
`subject`, `clock`, `stacks`, `aliases`, `stateMap`, `snapshot` of every device; the end marker's
`verdict` and `steps`); `kind: observe` with `data.accessor`, `args`, `value` (D68) or
`data.push: true` (the BMS pushed a discrete point to the stack).

`kind: Judgement` (JSON, `<state>/judgements/<run>.json`): `run`, `subject`, `policies`, `disabled`,
`verdict`, `reason`, `score`, `dimensions{score, pass, warn, fail, items}`, `assertions`,
`violations[{rule, policy, dimension, severity, key, message, fault, expected, observed,
witness{events, offset, request, principal, causeChain, before, reads, openFaults}}]`,
`faults[{…, affected, moments{injected, exposed, acknowledged, firstAction, mitigated, recovered:
{seq, after}}, response{requests, writes, destructive, byCanonical, collateral}}]`, `measures`,
`objectives`, `coverage`, `na`, `incidents`, `gate`, `fidelity`, `holdout`.

`kind: Campaign`: `estates[]`, `adapters[]`, `scenarios.files[]`, `holdout.files[]`, `policy`,
`subject`, `seeds: {count, from}`, `stack: {command, outputs, server, broker, ready}` with
placeholders `{tcp:<name>}`, `{udp:<name>}` (free loopback addresses per cell; `{tcp:gateway}` is
the twin's site gateway) and `{state}`, `generate: {runs, select, faults[], count, within,
settle, maxConcurrent, setup[], stack, shrink}`, `baseline: {file}`, `budget: {wall}`. The result
is `kind: CampaignResult` (`campaign.json`).

## Compatibility

`v1alpha1` may change between minor releases until it is frozen as `v1beta1`
([D32](11-decisions.md#d32--compatibility-policy)). Within an apiVersion: fields are only added;
enums only grow; the identity derivation, the path grammar and the event schema do not change.
`dctwin convert` rewrites an estate, scenario or stack file from one apiVersion to the next and
refuses what it cannot convert. The model-store snapshot and the event-log format carry their
apiVersion; an engine resumes only a snapshot of its own apiVersion. The control API and the
sidecar interface are versioned independently and keep one deprecated version alive.
