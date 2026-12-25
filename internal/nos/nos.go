// Package nos is the registry of the switch operating systems a fabric's `nos` can name (D4,
// D21), and renders the start-up configuration the twin gives a real NOS it runs.
//
// A real NOS is what makes a fabric's routing and DHCP relay real: BGP sessions form between
// real routing daemons, and a BMC's DHCP reaches the stack's server through the relay the NOS
// runs, by giaddr. Which NOS an estate can run depends on the host. SONiC-VS (the spec's default,
// D4) is SONiC's own virtual switch image, published for x86_64 only: it runs natively on an
// x86_64 Docker host, and on an aarch64 one under the host's binary translation for amd64
// (binfmt_misc: Rosetta in an Apple-silicon Mac's Linux VM, or QEMU user mode), unmodified and
// slower, which the fidelity report says. `generic/frr-dhcrelay` runs natively anywhere: SONiC's
// own routing suite (FRR) and the relay SONiC's dhcp_relay container runs (ISC dhcrelay), from
// Debian, with nothing of SONiC around them. The registry says which is which, and the fidelity
// report prints it.
package nos

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Entry is one NOS a fabric can name.
type Entry struct {
	Name string
	// Real is false for `none`: model switches (D21).
	Real bool
	// Image is the container image a runtime starts for each switch.
	Image string
	// Obtain says how an operator gets the images onto the Docker host when one is missing.
	Obtain string
	// Arch lists the host architectures the image runs on natively (aarch64, x86_64).
	Arch []string
	// Platform is the image's OCI platform (linux/amd64); the runtime is asked for it, so an
	// image that runs emulated is started as what it is.
	Platform string
	// Emulated lists the host architectures the image runs on under the Docker host's binary
	// translation for its platform (binfmt_misc: Rosetta or QEMU user mode): unmodified, slower,
	// and labelled so in the fidelity report.
	Emulated []string
	// Privileged: the switch container runs privileged, as the image is run everywhere it is
	// run (SONiC-VS creates TAP devices for its host interfaces and writes its own sysctls).
	Privileged bool
	// Sysctls are the switch container's network sysctls.
	Sysctls map[string]string
	// Shared are directories the switch container shares with its relay container, one volume
	// each, as a SONiC switch's containers share the host's /etc/sonic and redis socket.
	Shared []Mount
	// RelayImage is the container the NOS runs its DHCP relay in, beside the switch container,
	// in its network namespace (SONiC's dhcp_relay container beside swss); empty when the relay
	// runs in the switch container.
	RelayImage string
	// Sidecars are the NOS's other containers, started beside the switch container in its
	// network namespace once it has started, as a SONiC switch runs bgp and gnmi beside swss.
	Sidecars []Sidecar
	// FactorySidecars are started beside a factory switch as well (D72): what day 0 reads that
	// the twin's own configuration does not need (SONiC's lldp).
	FactorySidecars []Sidecar
	// API is the management API the twin serves for the NOS and configures it through, once it
	// has started: "nvue" (package nvue, D56), or "" when the switch configures itself from its
	// start-up script.
	API string
	// StartTimeout bounds a switch's start-up: how long `up` waits for it to finish.
	StartTimeout time.Duration
	// SoftwareChecksum: a host cabled to one of its ports must checksum its own frames. SONiC-VS
	// copies frames between a port and its host interface with a packet socket, which delivers a
	// frame whose checksum the sender's kernel left to offload as it is, and the switch's kernel
	// then drops it; SONiC's own test harness turns transmit checksum offload off on every host
	// it cables to a SONiC-VS port, and the twin does the same on the veths it cables.
	SoftwareChecksum bool
	// Runnable is true when the twin renders this NOS's configuration and can start it.
	Runnable bool
	// Why is the reason a registered NOS is not runnable here.
	Why string
	// Relay is what the NOS's DHCP relay inserts and how it selects a segment.
	Relay Relay
	// Provides are the capabilities a fabric running it provides (06).
	Provides []string
	// IsNot is what the fidelity report prints for it.
	IsNot []string
}

// Sidecar is one container a NOS runs beside its switch container: in its network namespace
// (so with its hostname and its ports), with every shared directory (Entry.Shared; read-only
// where the relay's is), tmpfs at /tmp and /var/tmp.
type Sidecar struct {
	// Role names it: the container is <switch container>-<role>, labelled dc-twin.role=<role>.
	Role   string
	Image  string
	CapAdd []string
	// Check is what the substrate runs in it to see it ready; Pending reads Check's output and
	// says what it still waits for ("" when ready) and, when that is something a command run in
	// it fixes, the command (Repair, run once per check).
	Check   []string
	Pending func(sw Switch, out string) (waiting string, repair []string)
}

// Sidecar returns the NOS's sidecar of a role.
func (e Entry) Sidecar(role string) (Sidecar, bool) {
	for _, s := range e.Sidecars {
		if s.Role == role {
			return s, true
		}
	}
	return Sidecar{}, false
}

// Mount is a directory a switch container shares with its relay container.
type Mount struct {
	Path string
	// RelayReadOnly mounts it read-only in the relay container.
	RelayReadOnly bool
}

// Relay describes a NOS's DHCP relay as a stack sees it.
type Relay struct {
	Implementation string
	// Circuit is option 82's circuit id: "interface" (the interface the request arrived on, ISC
	// dhcrelay unpatched), or "hostname:port" (SONiC's patched dhcrelay, `-a %h:%p`).
	Circuit string
	// LinkSelection: whether the relay sends RFC 3527 link selection (none of these do).
	LinkSelection bool
}

var registry = map[string]Entry{
	"none": {Name: "none", Relay: Relay{Implementation: "the twin relay (model switch)", Circuit: "hostname:port", LinkSelection: true}},
	SonicVS: {Name: SonicVS, Real: true, Runnable: true,
		Image: SonicVSImage, RelayImage: SonicRelayImage, Sidecars: sonicSidecars, FactorySidecars: sonicFactorySidecars,
		Obtain: "docker pull --platform linux/amd64 " + SonicVSImage + "; the relay, bgp and gnmi images are SONiC's docker-dhcp-relay.gz, docker-fpm-frr.gz and docker-sonic-gnmi.gz from build " + SonicRelayBuild +
			" (" + SonicRelayArtifact + ", sha256 " + SonicRelaySHA256 + "; " + SonicBGPArtifact + ", sha256 " + SonicBGPSHA256 + "; " + SonicGNMIArtifact + ", sha256 " + SonicGNMISHA256 + "), each docker load-ed and tagged " +
			SonicRelayImage + ", " + SonicBGPImage + ", " + SonicGNMIImage + " (scripts/linux-substrate-e2e.sh does it)",
		Arch: []string{"x86_64"}, Platform: "linux/amd64", Emulated: []string{"aarch64"},
		Privileged: true, Sysctls: map[string]string{"net.ipv4.ip_forward": "1"},
		Shared: []Mount{{Path: "/etc/sonic", RelayReadOnly: true}, {Path: "/var/run/redis"}},
		// emulated, a switch boots in under 2 minutes on a quiet host and took over 10 with the
		// Docker host's load average near 90: every `supervisorctl start` in SONiC's start.sh is an
		// emulated Python process
		StartTimeout: 30 * time.Minute, SoftwareChecksum: true,
		Relay:    Relay{Implementation: "SONiC's dhcp_relay container: ISC dhcrelay 4.4.3-P1 with SONiC's patches, its command line rendered by SONiC from CONFIG_DB (`-a %h:%p`)", Circuit: "hostname:port"},
		Provides: []string{"dhcp/relay-giaddr", "dhcp/relay-option-82", "switch/bgp-numbered", "switch/evpn", "switch/vrf", "switch/gnmi"},
		IsNot: []string{
			"sonic-vs is SONiC's virtual switch (docker-sonic-vs " + SonicVSVersion + "): swss, syncd and the *mgrd daemons as SONiC runs them, over SAI's virtual switch (vslib), whose forwarding is the Linux kernel's; no buffers, queues, ACL hardware or ASIC counters behave as a switch's do.",
			"Routing is SONiC's bgp container (docker-fpm-frr, build " + SonicRelayBuild + ", a later build than the switch image; the two share only CONFIG_DB and the network namespace, as on a switch), in place of the FRR docker-sonic-vs carries, in its unified mode: FRR's configuration comes from CONFIG_DB's BGP_* tables through frrcfgd, so a VRF, a VNI or an EVPN address family written to CONFIG_DB reaches FRR as it does on a switch whose management framework configures it. The twin writes the fabric's numbered eBGP over /31s there; no BGP unnumbered and no LLDP.",
			"gNMI is SONiC's gnmi container (docker-sonic-gnmi, build " + SonicRelayBuild + ") at the switch's Loopback0, port 8080, over TLS with a certificate the estate CA issued, accepting only clients with a certificate from the same CA (stack-inputs/switches.json names the switches and the client's files). It reads every SONiC database and writes CONFIG_DB through SONiC's YANG models (the management framework's translib); its native CONFIG_DB writes go through the host's D-Bus services, which no container here runs, and fail. No REST, SSH CLI or management-port address: gNMI is reached in band, across the fabric.",
			"A VRF needs the Docker host's kernel to have VRF support (CONFIG_NET_VRF), and a VNI its vxlan driver: where one is missing, SONiC's managers cannot create the device and FRR refuses the VRF. `up` probes for both and the fidelity report says what it found.",
			"Its DHCP relay is SONiC's dhcp_relay container from a later SONiC build (" + SonicRelayBuild + ") than the switch image; the two share only CONFIG_DB and the network namespace, as on a switch. Option 82's circuit id is SONiC's `hostname:alias`, the alias being the model's port name, and its remote id the switch's MAC.",
			"Only a switch's cabled ports exist in its config_db (SONiC-VS needs an interface behind every port it creates): an uncabled port is absent, not down. Ports are named EthernetN by their first lane, lanes by speed (1 up to 25G, 2 at 50G, 4 up to 200G, 8 above), with MTU 1500, the twin's cables'.",
			"Hosts cabled to a SONiC-VS port (attached hosts, a peer switch's fabric port) checksum in software: the twin turns transmit checksum offload off on their veths, as SONiC's own test harness does.",
		}},
	"cumulus-vx": {Name: "cumulus-vx", Real: true, Arch: []string{"x86_64"},
		Why:   "Cumulus VX is not freely redistributable; an operator's image would plug in as another entry here",
		Relay: Relay{Implementation: "ISC dhcrelay with Cumulus's patches", Circuit: "interface"}},
	FRRDHCRelay: {Name: FRRDHCRelay, Real: true, Image: "dctwin-nos-frr-dhcrelay:bookworm", Arch: []string{"aarch64", "x86_64"}, Runnable: true,
		Obtain:       "build it (test/linuxnet/nos/Containerfile) or set spec.adapters.network.nos.image",
		Sysctls:      map[string]string{"net.ipv4.ip_forward": "1", "net.ipv6.conf.all.disable_ipv6": "1", "net.ipv6.conf.default.disable_ipv6": "1"},
		StartTimeout: 90 * time.Second,
		Relay:        Relay{Implementation: "ISC dhcrelay 4.4.3-P1 (Debian bookworm, unpatched)", Circuit: "interface"},
		Provides:     []string{"dhcp/relay-giaddr", "switch/bgp-numbered"},
		IsNot: []string{
			"generic/frr-dhcrelay is not SONiC: it is FRR (SONiC's routing suite) and ISC dhcrelay (the relay SONiC's dhcp_relay container runs), from Debian, configured by the twin with ip(8) and an frr.conf; there is no config_db, no SAI, no SONiC CLI or management API.",
			"Its dhcrelay is unpatched: option 82's circuit id is the interface the request arrived on (the segment's VLAN), the same for every port of a segment, where SONiC's patched build sends hostname:port; no remote id and no link selection.",
			"BGP is numbered eBGP over /31s on each fabric link; no BGP unnumbered, no EVPN and no LLDP daemon.",
		}},
	HBN: {Name: HBN, Real: true, Image: HBNImage, Arch: []string{"aarch64", "x86_64"}, Runnable: true, API: "nvue",
		Obtain: "build it (test/linuxnet/nos-hbn/Containerfile, on generic/nvue-frr's image; scripts/linux-substrate-e2e.sh does)",
		Sysctls: map[string]string{"net.ipv4.ip_forward": "1", "net.ipv6.conf.all.disable_ipv6": "0", "net.ipv6.conf.default.disable_ipv6": "0", "net.ipv6.conf.all.forwarding": "1",
			// a route through a port without carrier is not used, as Cumulus and HBN set it: a
			// pulled uplink's ECMP path goes at once, not when BGP's hold timer ends
			"net.ipv4.conf.all.ignore_routes_with_linkdown": "1", "net.ipv4.conf.default.ignore_routes_with_linkdown": "1",
			"net.ipv6.conf.all.ignore_routes_with_linkdown": "1", "net.ipv6.conf.default.ignore_routes_with_linkdown": "1",
			// no reverse-path filter, as on a fabric switch: ECMP sends a flow up one uplink and
			// back down another, and the kernel's loose check fails a route whose next hop is
			// IPv6 (RFC 5549) on another port
			"net.ipv4.conf.all.rp_filter": "0", "net.ipv4.conf.default.rp_filter": "0"},
		StartTimeout: 90 * time.Second,
		Provides:     []string{"switch/bgp-unnumbered", "switch/evpn", "switch/vrf", "switch/nvue", "switch/acl"},
		IsNot: []string{
			"emulated/hbn is not NVIDIA's HBN (doca_hbn), which needs a BlueField's ConnectX, its SFs and DOCA flow offload and is NVIDIA-licensed: it is generic/nvue-frr's emulation (D56) with HBN's interface names (p0_if, p1_if, pf0hpf_if, pf1hpf_if, pf0vf0_if … pf0vf15_if, pf0dpu1_if, pf0dpu3_if), run per BlueField in a container of its own (D71). NVUE reports its build as HBN's (HBNBuild); its schema is what NICo's FNN and Ethernet Virtualizer templates write.",
			"There is no ConnectX and no offload: the kernel forwards (VRFs, VXLAN, the bridge), nl2doca does nothing, ACLs are nftables in the container's namespace, and each cable is a TAP or a veth with a userspace copy where a guest's NIC is spliced on. The representors the host does not use are dummy interfaces.",
			"The BlueField's Arm, its DPU OS and its boot are not here: the BlueField stays at model fidelity, its BMC fronted (D51), its install impersonated (D58).",
		}},
	NVUEFRR: {Name: NVUEFRR, Real: true, Image: NVUEFRRImage, Arch: []string{"aarch64", "x86_64"}, Runnable: true, API: "nvue",
		Obtain: "build it (test/linuxnet/nos-nvue/Containerfile; scripts/linux-substrate-e2e.sh does) or set spec.adapters.network.nos.image",
		Sysctls: map[string]string{"net.ipv4.ip_forward": "1", "net.ipv6.conf.all.disable_ipv6": "1", "net.ipv6.conf.default.disable_ipv6": "1",
			"net.ipv4.conf.all.ignore_routes_with_linkdown": "1", "net.ipv4.conf.default.ignore_routes_with_linkdown": "1",
			"net.ipv4.conf.all.rp_filter": "0", "net.ipv4.conf.default.rp_filter": "0"},
		StartTimeout: 90 * time.Second,
		Relay:        Relay{Implementation: "ISC dhcrelay 4.4.3-P1 (Debian bookworm, unpatched; Cumulus Linux patches its own)", Circuit: "interface"},
		Provides:     []string{"dhcp/relay-giaddr", "switch/bgp-numbered", "switch/evpn", "switch/vrf", "switch/nvue"},
		IsNot: []string{
			"generic/nvue-frr is not Cumulus Linux, which is not freely redistributable: it is what Cumulus Linux is built from (Debian bookworm, FRR 8.4, ifupdown2, ISC dhcrelay) configured as Cumulus is, through NVUE. NVUE is the twin's emulation (D56): its REST API at the switch's Loopback0, port 8765, over TLS with a certificate the estate CA issued, user cumulus with a password stack-inputs/switches.json gives; revisions are created, patched and applied as NVUE's are, and applying renders /etc/network/interfaces and /etc/frr/frr.conf, which the switch's own ifreload and frr-reload.py apply. No `nv` CLI, SSH or management-port address: NVUE is reached in band, across the fabric.",
			"NVUE's schema is emulated in part: system hostname; interfaces (swp<n> ports, vlan<id> SVIs, lo) with addresses, VRF membership, link state and bridge access VLANs; the one VLAN-aware bridge, br_default, and its VLANs' VNIs; VRFs with an L3 VNI (on a VLAN from 4024 up, as NVUE reserves); BGP (the router's AS and router id; per VRF, numbered neighbours with ipv4-unicast and l2vpn-evpn, connected and static redistribution, export to EVPN); the NVE's VXLAN source address; EVPN; the default VRF's DHCP relay. A path outside it is refused by name. Revisions are numbered 1, 2, …, kept for the life of the twin, and applied synchronously; no rollback, no `nv config save` and nothing operational beyond the applied configuration.",
			"A VNI is a VXLAN device of its own in br_default (one per VNI, not Cumulus 5's single VXLAN device), learning off; a VRF needs the Docker host's kernel to have VRF devices and a VNI its vxlan driver, which `up` probes for.",
			"Its dhcrelay is unpatched: option 82's circuit id is the interface the request arrived on (the SVI), the same for every port of a segment; no remote id and no link selection.",
		}},
}

// HBN is a BlueField's HBN, emulated as generic/nvue-frr is (D71): NVUE over FRR, ifupdown2
// and the kernel, in a container of the BlueField's own, with HBN's interface names.
const HBN = "emulated/hbn"

// HBNImage is its container image (test/linuxnet/nos-hbn/Containerfile).
const HBNImage = "dctwin-nos-hbn:bookworm"

// FRRDHCRelay is the generic NOS the twin can run on any architecture.
const FRRDHCRelay = "generic/frr-dhcrelay"

// NVUEFRR is the NOS configured through NVUE, Cumulus Linux's API, emulated over what Cumulus
// Linux is built from (D56).
const NVUEFRR = "generic/nvue-frr"

// NVUEFRRImage is its container image (test/linuxnet/nos-nvue/Containerfile).
const NVUEFRRImage = "dctwin-nos-nvue-frr:bookworm"

// SonicVS is SONiC's virtual switch.
const SonicVS = "sonic-vs"

// The SONiC images, pinned. The switch is docker-sonic-vs as the SONiC project publishes it in its
// Azure container registry (master build 1112479, commit 83775acca, 2026-05-13), by digest. The
// project publishes no dhcp_relay, bgp or gnmi image to a registry; its official VS build
// publishes each as a build artifact (docker-dhcp-relay.gz, docker-fpm-frr.gz,
// docker-sonic-gnmi.gz, each a `docker save`), pinned here by build and by the tarball's sha256,
// loaded under a local tag. The three come from one build; they share CONFIG_DB's schema with the
// switch image, which is what they read and write.
const (
	SonicVSImage       = "sonicdev-microsoft.azurecr.io/docker-sonic-vs@sha256:0de1c335c5ce02b1f1102068eeb44c8272147535647acd6a3153e0cb857b44ed"
	SonicVSVersion     = "master.1112479-83775acca"
	SonicRelayImage    = "dctwin-sonic-dhcp-relay:master.1250767-408ffc98c"
	SonicRelayBuild    = "master.1250767-408ffc98c"
	SonicRelayArtifact = "https://sonic-build.azurewebsites.net/api/sonic/artifacts?branchName=master&buildId=1250767&platform=vs&target=target/docker-dhcp-relay.gz"
	SonicRelaySHA256   = "939cbdb454b76849284d3e8f51e26da41f63a87a3e763047bf61ecad091fc980"
	SonicBGPImage      = "dctwin-sonic-fpm-frr:master.1250767-408ffc98c"
	SonicBGPArtifact   = "https://sonic-build.azurewebsites.net/api/sonic/artifacts?branchName=master&buildId=1250767&platform=vs&target=target/docker-fpm-frr.gz"
	SonicBGPSHA256     = "c1daf6372d1eca20eeac6da7a7f52678a1964e2d215ff30edc6cb3a1b794116d"
	SonicGNMIImage     = "dctwin-sonic-gnmi:master.1250767-408ffc98c"
	SonicGNMIArtifact  = "https://sonic-build.azurewebsites.net/api/sonic/artifacts?branchName=master&buildId=1250767&platform=vs&target=target/docker-sonic-gnmi.gz"
	SonicGNMISHA256    = "864ed2431d7f6b963fff005dbb458d84e0b8ae12779b20fbd96ccd29027a9244"
	// SONiC's lldp container (lldpd, lldp_syncd, lldpmgrd), beside a factory switch (D78), from
	// the same build
	SonicLLDPImage    = "dctwin-sonic-lldp:master.1250767-408ffc98c"
	SonicLLDPArtifact = "https://sonic-build.azurewebsites.net/api/sonic/artifacts?branchName=master&buildId=1250767&platform=vs&target=target/docker-lldp.gz"
	SonicLLDPSHA256   = "728214e5726229075248a3227e59c4f9b5639502c2b543e479281dd8ada4a022"
)

// Lookup returns a registered NOS.
func Lookup(name string) (Entry, bool) {
	e, ok := registry[name]
	return e, ok
}

// Names lists the registry.
func Names() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// RunsOn reports whether the entry's image runs natively on a host architecture.
func (e Entry) RunsOn(arch string) bool {
	for _, a := range e.Arch {
		if a == arch {
			return true
		}
	}
	return false
}

// RunsEmulated reports whether the image runs on a host architecture only under emulation.
func (e Entry) RunsEmulated(arch string) bool {
	if e.RunsOn(arch) {
		return false
	}
	for _, a := range e.Emulated {
		if a == arch {
			return true
		}
	}
	return false
}

// Switch is one real switch's configuration, as the substrate derives it from the model. Every
// port in it is named as the model names it; a NOS maps those names to its own (Interface).
type Switch struct {
	Path     string // model device path
	Hostname string // "<rack>-<name>", the hostname the twin relay uses for the same switch
	Profile  string // the device profile, which names the SONiC HWSKU the twin renders for it
	// MAC is the switch's own MAC (its management port's): a NOS's system and router MAC.
	MAC      string
	ASN      uint32
	RouterID netip.Addr
	// Loopback is the switch's Loopback0 address (a /32, its router id), where its management
	// interfaces answer in band; invalid when the plan gave it none.
	Loopback netip.Addr
	// GNMI is the TLS material of the switch's gNMI server, issued by the estate CA at up; nil
	// at plan time and for a NOS without one.
	GNMI *TLSFiles
	// Panel is every front-panel port of the switch in the profile's order (its Ethernet ports
	// that are not management ports), cabled or not: what a NOS that numbers its ports numbers
	// them from, so a port's number does not depend on what is cabled.
	Panel   []PanelPort
	Vlans   []Vlan
	Routed  []Routed
	Service []Service
	// Unnumbered are fabric ports whose eBGP session is unnumbered (RFC 5549, remote-as external),
	// carrying IPv4 and EVPN: a leaf's ports facing BlueFields whose HBN is emulated (D71).
	Unnumbered []Unnumbered
	// EVPN: every fabric session carries the L2VPN EVPN address family (a fabric with emulated
	// BlueFields on it, D71).
	EVPN bool
	// Native: the panel's names are the NOS's own interface names, every one present whether
	// cabled or not, as a BlueField's HBN has p0_if, p1_if, pf0hpf_if and its representors (D71).
	Native bool
	// Build is what the NOS's NVUE reports as its build (GET /system); "" for a switch.
	Build string
	// Cabled are ports the twin moves in that the twin itself configures nothing on: an
	// emulated BlueField's uplinks and host PF, which NICo's agent configures (D71).
	Cabled []string
	// Factory is set when the switch starts in its NOS's factory state (D72): the fields above
	// are then its design, which the twin does not apply.
	Factory *Factory
	// Mgmt: the switch's management port (eth0) is cabled into it (D73).
	Mgmt bool
	// LLDP: the switch runs LLDP though the twin configures it (Cumulus's default, service lldp):
	// a factory switch is cabled to it, whose day-0 tool reads its neighbours (18 — Z7d).
	LLDP bool
}

// Unnumbered is a fabric port with an unnumbered eBGP session to whatever is cabled to it.
type Unnumbered struct {
	Port     string
	PeerName string // "<peer>:<peer port>", for the session's description
}

// TLSFiles is a server's certificate, its key and the CA its clients' certificates must chain to,
// all PEM.
type TLSFiles struct {
	CA, Cert, Key string
}

// PanelPort is a front-panel port: the model's name and speed ("1G", "400G").
type PanelPort struct {
	Name  string
	Speed string
	// Ifname is the port's interface in a Native NOS ("p0_if" for a BlueField's p0); "" is its
	// model name.
	Ifname string
}

// If is a panel port's interface name in a Native NOS.
func (p PanelPort) If() string {
	if p.Ifname != "" {
		return p.Ifname
	}
	return p.Name
}

// Vlan is an access segment: the bridge a rack segment's ports are members of, with the
// segment's gateway on it and the DHCP servers it relays to.
type Vlan struct {
	Name    string // Vlan<id>, as SONiC names its VLAN interfaces
	Network string
	Purpose string // the network's (D94): bmc, switch-management, or empty
	Rack    string
	Gateway netip.Prefix // the segment's .1 with its prefix length
	Ports   []string
	Relay   []netip.Addr
}

// Routed is a fabric port to another real switch: a /31, an eBGP session.
type Routed struct {
	Port     string
	Addr     netip.Prefix
	Peer     netip.Addr
	PeerASN  uint32
	PeerName string // "<peer hostname>:<peer port>", for the session's description
}

// Service is a port a stack's service host is attached to: the gateway of its subnet.
type Service struct {
	Port    string
	Gateway netip.Prefix
	// Host is the attached host's address on the subnet (the far end)
	Host netip.Addr
	// Serves are prefixes the host answers for, routed to it (static routes the switch's BGP
	// redistributes).
	Serves []Static
}

// Static is a static route.
type Static struct {
	Prefix netip.Prefix
	Via    netip.Addr
}

// Ports is every interface the twin moves into the switch, sorted.
func (s Switch) Ports() []string {
	seen := map[string]bool{}
	for _, v := range s.Vlans {
		for _, p := range v.Ports {
			seen[p] = true
		}
	}
	for _, r := range s.Routed {
		seen[r.Port] = true
	}
	for _, sv := range s.Service {
		seen[sv.Port] = true
	}
	for _, u := range s.Unnumbered {
		seen[u.Port] = true
	}
	for _, c := range s.Cabled {
		seen[c] = true
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Interface is the name a model port has inside the switch's container: the model's own name for
// generic/frr-dhcrelay, and eth<n> for SONiC-VS, whose front-panel ports are its container's
// eth1, eth2, … in panel order (eth0 is its management port). Empty when the NOS has no such
// port.
func (e Entry) Interface(sw Switch, port string) string {
	if sw.Native {
		for _, p := range sw.Panel {
			if p.Name == port {
				return p.If()
			}
		}
		return ""
	}
	prefix := ""
	switch e.Name {
	case SonicVS:
		prefix = "eth"
	case NVUEFRR:
		prefix = "swp" // Cumulus Linux's front-panel ports
	default:
		return port
	}
	for i, p := range sw.Panel {
		if p.Name == port {
			return fmt.Sprintf("%s%d", prefix, i+1)
		}
	}
	return ""
}

// Entrypoint is the switch container's entrypoint: a shell running the start-up script, which is
// its command.
var Entrypoint = []string{"/bin/sh", "-c"}

// StartScript renders the shell script a switch's container runs as its command: wait for the
// twin to move the ports in, configure the NOS from the model, start it and stay up. It says it
// is up with a line of its own that Started recognises.
func (e Entry) StartScript(sw Switch) (string, error) {
	for _, p := range sw.Ports() {
		ifname := e.Interface(sw, p)
		if ifname == "" {
			return "", fmt.Errorf("%s: port %s is not a front-panel port %s can carry", sw.Path, p, e.Name)
		}
		if len(ifname) > 15 || strings.ContainsAny(ifname, " /:") {
			return "", fmt.Errorf("%s: port %q is not a usable interface name", sw.Path, ifname)
		}
	}
	switch e.Name {
	case FRRDHCRelay:
		return e.frrStartScript(sw), nil
	case SonicVS:
		return sonicStartScript(sw)
	case NVUEFRR:
		return e.nvueStartScript(sw), nil
	case HBN:
		return e.hbnStartScript(sw), nil
	}
	return "", fmt.Errorf("nos %s: the twin renders no configuration for it", e.Name)
}

// startedLine is how a start-up script says its switch is up: `dctwin-nos <time>: started`, on a
// line of its own (SONiC's supervisord also logs "supervisord started").
var startedLine = regexp.MustCompile(`(?m)^dctwin-nos [0-9:]+: started\s*$`)

// Started reports whether a switch container's output says its start-up finished.
func Started(logs string) bool { return startedLine.MatchString(logs) }

func (e Entry) frrStartScript(sw Switch) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("#!/bin/sh")
	w("# dc-twin: %s for %s (%s), rendered from the estate", e.Name, sw.Hostname, sw.Path)
	w("log() { echo \"dctwin-nos $(date +%%H:%%M:%%S): $*\"; }")
	w("want=%q", strings.Join(sw.Ports(), " "))
	w("n=0")
	w("for p in $want; do")
	w("  while [ ! -e /sys/class/net/$p ]; do n=$((n+1)); [ $n -gt 3000 ] && { log \"port $p never arrived\"; exit 1; }; sleep 0.1; done")
	w("done")
	w("log \"ports present: $want\"")
	w("ip link set lo up")
	if sw.Loopback.IsValid() {
		w("ip addr add %s/32 dev lo", sw.Loopback)
	}
	for _, v := range sw.Vlans {
		w("# %s: network %s, rack %s", v.Name, v.Network, v.Rack)
		w("ip link add %s type bridge", v.Name)
		for _, p := range v.Ports {
			w("ip link set %s master %s && ip link set %s up", p, v.Name, p)
		}
		w("ip addr add %s dev %s", v.Gateway, v.Name)
		w("ip link set %s up", v.Name)
	}
	for _, r := range sw.Routed {
		w("ip addr add %s dev %s && ip link set %s up", r.Addr, r.Port, r.Port)
	}
	for _, s := range sw.Service {
		w("ip addr add %s dev %s && ip link set %s up", s.Gateway, s.Port, s.Port)
	}
	w("mkdir -p /var/log/frr /var/run/frr && chown frr:frr /var/log/frr /var/run/frr")
	w("sed -i 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons")
	w("echo 'service integrated-vtysh-config' > /etc/frr/vtysh.conf")
	w("cat > /etc/frr/frr.conf <<'FRR'")
	b.WriteString(e.frrConf(sw))
	w("FRR")
	w("chown frr:frr /etc/frr/frr.conf /etc/frr/vtysh.conf")
	w("/usr/lib/frr/frrinit.sh start")
	if args := e.relayArgs(sw); args != "" {
		w("log 'dhcrelay %s'", args)
		w("dhcrelay %s >/var/log/dhcrelay.log 2>&1 &", args)
	}
	w("log started")
	w("exec sleep infinity")
	return b.String()
}

// nvueStartScript brings a generic/nvue-frr switch up unconfigured, as a switch boots before its
// startup configuration is applied: its ports present, FRR running with no routing, ifupdown2's
// state directory in place. The twin then applies the startup configuration through NVUE.
func (e Entry) nvueStartScript(sw Switch) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	var want []string
	for _, p := range sw.Ports() {
		want = append(want, e.Interface(sw, p))
	}
	sort.Strings(want)
	w("#!/bin/sh")
	w("# dc-twin: %s for %s (%s); configured through NVUE once up", e.Name, sw.Hostname, sw.Path)
	w("log() { echo \"dctwin-nos $(date +%%H:%%M:%%S): $*\"; }")
	w("want=%q", strings.Join(want, " "))
	w("n=0")
	w("for p in $want; do")
	w("  while [ ! -e /sys/class/net/$p ]; do n=$((n+1)); [ $n -gt 3000 ] && { log \"port $p never arrived\"; exit 1; }; sleep 0.1; done")
	w("done")
	w("log \"ports present: $want\"")
	if sw.Factory != nil {
		factoryPreamble(w, sw.Factory, true)
	}
	w("ip link set lo up")
	w("mkdir -p /run/network /etc/network/interfaces.d /var/log/frr /var/run/frr && chown frr:frr /var/log/frr /var/run/frr")
	w("printf 'auto lo\\niface lo inet loopback\\n' > /etc/network/interfaces")
	// bfdd too: NVUE's router bfd profiles and a peer's bfd are FRR's bfdd's, as on Cumulus
	w("sed -i 's/^bgpd=no/bgpd=yes/; s/^bfdd=no/bfdd=yes/' /etc/frr/daemons")
	w("echo 'service integrated-vtysh-config' > /etc/frr/vtysh.conf")
	w("printf 'frr defaults datacenter\\nhostname %s\\nlog syslog informational\\nservice integrated-vtysh-config\\n!\\n' > /etc/frr/frr.conf", sw.Hostname)
	w("chown frr:frr /etc/frr/frr.conf /etc/frr/vtysh.conf")
	w("/usr/lib/frr/frrinit.sh start")
	if sw.Factory != nil {
		w("# Cumulus's factory services: sshd on every address (in VRF mgmt through tcp_l3mdev_accept)")
		w("# host keys of its own (the image's were made at build, shared by every switch)")
		w("mkdir -p /run/sshd && rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub && ssh-keygen -A >/dev/null 2>&1")
		w("command -v sshd >/dev/null 2>&1 && /usr/sbin/sshd || log 'no sshd in the image'")
		w("# lldpd and rsyslog are started by NVUE's factory apply (service lldp, system syslog)")
	}
	// D102: Cumulus runs eth0's dhclient in VRF mgmt, so its lease's default route is VRF mgmt's.
	// The twin's dhclient runs outside the VRF (a container cannot ip vrf exec), so this exit hook
	// moves the default into the VRF eth0 is in; a factory switch's eth0, in no VRF, keeps it in
	// the main table for ZTP.
	w("mkdir -p /etc/dhcp/dhclient-exit-hooks.d")
	w("cat > /etc/dhcp/dhclient-exit-hooks.d/dctwin-vrf <<'DCTWIN_VRF'")
	w("# dc-twin (D102): eth0's default route in the VRF eth0 is in, as Cumulus's dhclient@mgmt has it")
	w("if [ \"$interface\" = eth0 ] && [ -n \"$new_routers\" ]; then")
	w("\tcase \"$reason\" in BOUND|RENEW|REBIND|REBOOT)")
	w("\t\tdctwin_vrf=$(basename \"$(readlink /sys/class/net/eth0/master 2>/dev/null)\")")
	w("\t\tif [ -n \"$dctwin_vrf\" ] && ip -d link show \"$dctwin_vrf\" 2>/dev/null | grep -q ' vrf table '; then")
	w("\t\t\tfor dctwin_r in $new_routers; do")
	w("\t\t\t\tip route replace default via $dctwin_r dev eth0 vrf $dctwin_vrf")
	w("\t\t\t\tip route del default via $dctwin_r dev eth0 table main 2>/dev/null")
	w("\t\t\t\tbreak")
	w("\t\t\tdone")
	w("\t\tfi")
	w("\t\tunset dctwin_vrf dctwin_r;;")
	w("\tesac")
	w("fi")
	w("DCTWIN_VRF")
	w("# the DHCP relays NVUE configures, one line of /run/dctwin-relay each (\"<vrf> <dhcrelay's")
	w("# arguments>\"): one dhcrelay per line, a tenant VRF's bound to it (dctwin-vrf-exec, as Cumulus")
	w("# runs dhcrelay@<vrf>), each restarted when it ends; one that ends at once is retried every 30 s.")
	w("# An apply that changes the file ends them all, and they start again from it. The log is kept")
	w("# to its last 200 lines")
	w("(")
	w("  while :; do")
	w("    a=$(cat /run/dctwin-relay 2>/dev/null)")
	w("    if [ -z \"$a\" ]; then sleep 1; continue; fi")
	w("    printf '%%s\\n' \"$a\" | while read -r vrf args; do")
	w("      [ -n \"$vrf\" ] || continue")
	w("      (")
	w("        while [ \"$a\" = \"$(cat /run/dctwin-relay 2>/dev/null)\" ]; do")
	w("          t=$(date +%%s)")
	w("          if [ \"$vrf\" = default ]; then dhcrelay $args; else dctwin-vrf-exec \"$vrf\" dhcrelay $args; fi </dev/null >>/var/log/dhcrelay.log 2>&1")
	w("          tail -n 200 /var/log/dhcrelay.log > /var/log/dhcrelay.log.1 && mv /var/log/dhcrelay.log.1 /var/log/dhcrelay.log")
	w("          if [ $(($(date +%%s) - t)) -lt 5 ]; then sleep 30; else sleep 1; fi")
	w("        done")
	w("      ) &")
	w("    done")
	w("    while [ \"$a\" = \"$(cat /run/dctwin-relay 2>/dev/null)\" ]; do sleep 1; done")
	w("    pkill -x dhcrelay 2>/dev/null || true")
	w("  done")
	w(") &")
	w("log started")
	w("exec sleep infinity")
	return b.String()
}

// hbnStartScript brings an emulated BlueField HBN up unconfigured, as HBN starts before NICo's
// agent configures it: the cabled ports present (p0_if, p1_if, pf0hpf_if), the representors it
// does not use as dummy interfaces, FRR running with no routing, and supervisord running HBN's
// other programs (rsyslog, nl2doca, which has nothing to offload to) and whatever is put in
// /etc/supervisor/conf.d later (NICo's agent and DHCP server, D71).
func (e Entry) hbnStartScript(sw Switch) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	cabled := map[string]bool{}
	var want []string
	for _, p := range sw.Ports() {
		n := e.Interface(sw, p)
		want = append(want, n)
		cabled[n] = true
	}
	sort.Strings(want)
	w("#!/bin/sh")
	w("# dc-twin: %s for %s (%s); configured through NVUE by NICo's agent", e.Name, sw.Hostname, sw.Path)
	w("log() { echo \"dctwin-nos $(date +%%H:%%M:%%S): $*\"; }")
	w("want=%q", strings.Join(want, " "))
	w("n=0")
	w("for p in $want; do")
	w("  while [ ! -e /sys/class/net/$p ]; do n=$((n+1)); [ $n -gt 3000 ] && { log \"port $p never arrived\"; exit 1; }; sleep 0.1; done")
	w("done")
	w("log \"ports present: $want\"")
	for _, p := range sw.Panel {
		if !cabled[p.If()] {
			w("ip link add %s type dummy 2>/dev/null; ip link set %s up", p.If(), p.If())
		}
	}
	w("ip link set lo up")
	w("mkdir -p /run/network /etc/network/interfaces.d /var/log/frr /var/run/frr /var/log/supervisor /etc/supervisor/conf.d && chown frr:frr /var/log/frr /var/run/frr")
	w("printf 'auto lo\\niface lo inet loopback\\n' > /etc/network/interfaces")
	w("sed -i 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons")
	w("echo 'service integrated-vtysh-config' > /etc/frr/vtysh.conf")
	w("printf 'frr defaults datacenter\\nhostname %s\\nlog syslog informational\\nservice integrated-vtysh-config\\n!\\n' > /etc/frr/frr.conf", sw.Hostname)
	w("chown frr:frr /etc/frr/frr.conf /etc/frr/vtysh.conf")
	w("/usr/lib/frr/frrinit.sh start")
	w("if command -v supervisord >/dev/null 2>&1; then supervisord -c /etc/supervisor/supervisord.conf; fi")
	w("log started")
	w("# PID 1 reaps the daemons it inherits, so watchfrr can restart one that dies")
	w("while :; do sleep 60 & wait $!; done")
	return b.String()
}

func (e Entry) frrConf(sw Switch) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("frr defaults datacenter")
	w("hostname %s", sw.Hostname)
	w("log file /var/log/frr/frr.log informational")
	w("service integrated-vtysh-config")
	w("!")
	if len(sw.Routed) > 0 {
		w("router bgp %d", sw.ASN)
		w(" bgp router-id %s", sw.RouterID)
		w(" no bgp ebgp-requires-policy")
		w(" bgp bestpath as-path multipath-relax")
		for _, r := range sw.Routed {
			w(" neighbor %s remote-as %d", r.Peer, r.PeerASN)
			w(" neighbor %s description %s", r.Peer, r.PeerName)
		}
		w(" address-family ipv4 unicast")
		w("  redistribute connected")
		w(" exit-address-family")
		w("!")
	}
	return b.String()
}

// relayArgs is dhcrelay's command line: every access VLAN downstream, every routed port
// upstream, the servers last. `-a` appends option 82, `-m discard` drops a request that already
// carries one, as SONiC runs it.
func (e Entry) relayArgs(sw Switch) string {
	servers := map[netip.Addr]bool{}
	var down, up []string
	for _, v := range sw.Vlans {
		if len(v.Relay) == 0 {
			continue
		}
		down = append(down, v.Name)
		for _, s := range v.Relay {
			servers[s] = true
		}
	}
	if len(servers) == 0 {
		return ""
	}
	for _, r := range sw.Routed {
		up = append(up, r.Port)
	}
	for _, s := range sw.Service {
		up = append(up, s.Port)
	}
	var ss []string
	for s := range servers {
		ss = append(ss, s.String())
	}
	sort.Strings(ss)
	return strings.Join(DHCRelayArgs(down, up, ss), " ")
}

// DHCRelayArgs is ISC dhcrelay's command line for interfaces it relays from (downstream), to
// (upstream) and the servers: `-a` appends option 82, `-m discard` drops a request that already
// carries one, as SONiC and Cumulus run it.
func DHCRelayArgs(down, up, servers []string) []string {
	args := []string{"-4", "-d", "-a", "-m", "discard"}
	for _, i := range down {
		args = append(args, "-id", i)
	}
	for _, i := range up {
		args = append(args, "-iu", i)
	}
	return append(args, servers...)
}

// SidecarsOf is every sidecar a switch runs: its NOS's, and its factory ones when it is a
// factory switch.
func (e Entry) SidecarsOf(sw Switch) []Sidecar {
	if sw.Factory == nil {
		return e.Sidecars
	}
	return append(append([]Sidecar{}, e.Sidecars...), e.FactorySidecars...)
}
