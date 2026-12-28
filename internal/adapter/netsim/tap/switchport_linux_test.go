//go:build linux

package tap

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/raw"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// TestSwitchPortInPlace: a port made in its switch's namespace is the port that moving it there
// made: the same attributes, the same per-interface sysctls, the same carrier, for a BMC, a
// BlueField's shared port and a vm host's. No thread is left in the switch's namespace.
//
// It needs CAP_NET_ADMIN and CAP_SYS_ADMIN; see TestMetadataInTenantVRFs for how to run it.
func TestSwitchPortInPlace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (CAP_NET_ADMIN) to make network namespaces")
	}
	for _, kind := range []string{"bmc", "dpu", "host"} {
		t.Run(kind, func(t *testing.T) {
			_, s, sw := switchLab(t)
			mac := net.HardwareAddr{2, 0, 0, 0, 2, 9}
			type port interface{ setCarrier(bool) error }
			var got, want port
			var closeAll func()
			if kind == "host" {
				must(t, s.addHostPort(&HostPortPlan{Ref: "h", TapIf: "h00001", SwitchIf: "swp1", Switch: sw.plan, Peer: &model.Port{MAC: "02:00:00:00:02:01"}}))
				fd, err := s.moveTAP(sw, "h00009", "swp9", mac, false)
				must(t, err)
				g, w := s.hosts["h"], &hostPort{plan: &HostPortPlan{}, f: os.NewFile(uintptr(fd), "h00009")}
				got, want, closeAll = g, w, func() { g.f.Close(); w.f.Close() }
			} else {
				ep := endpoint(sw, 1)
				ep.Dev.BaseClass = kind // a BlueField's NIC reads the TAP itself (demux.go)
				must(t, s.addEndpoint(ep))
				fd, err := s.moveTAP(sw, "p00009", "swp9", mac, true)
				must(t, err)
				w, err := s.addNICOn(fd, "p00009", net.HardwareAddr{2, 0, 0, 0, 1, 9}, kind == "dpu")
				must(t, err)
				g := s.ports[ep.Ref].nic
				if g.ifname != ep.TapIf {
					t.Errorf("the NIC is %s, want %s", g.ifname, ep.TapIf)
				}
				got, want, closeAll = g, w, func() { g.close(); w.close() }
			}
			compare := func(when string) {
				t.Helper()
				a, b := portState(t, sw, "swp1"), portState(t, sw, "swp9")
				if a["mac"] != "02:00:00:00:02:01" || b["mac"] != "02:00:00:00:02:09" {
					t.Errorf("%s: MACs %s and %s", when, a["mac"], b["mac"])
				}
				delete(a, "mac")
				delete(b, "mac")
				if len(a) < 60 {
					t.Fatalf("%s: only %d settings read: %v", when, len(a), a)
				}
				for k := range b {
					if a[k] != b[k] {
						t.Errorf("%s: %s is %q made in place, %q moved", when, k, a[k], b[k])
					}
				}
				if len(a) != len(b) {
					t.Errorf("%s: %d settings made in place, %d moved", when, len(a), len(b))
				}
			}
			compare("down")
			for _, n := range []string{"swp1", "swp9"} {
				l, err := sw.h.LinkByName(n)
				must(t, err)
				must(t, sw.h.LinkSetUp(l))
			}
			compare("up")
			for _, up := range []bool{false, true} {
				must(t, got.setCarrier(up))
				must(t, want.setCarrier(up))
				compare(fmt.Sprintf("carrier %v", up))
				if l, _ := sw.h.LinkByName("swp1"); (l.Attrs().RawFlags&unix.IFF_LOWER_UP != 0) != up {
					t.Errorf("carrier %v did not reach the switch's port", up)
				}
			}
			noThreadIn(t, sw.ns)

			// the port goes with its NIC, as a moved one does
			s.closed.Store(true) // a NIC that stops is no incident
			closeAll()
			for _, n := range []string{"swp1", "swp9"} {
				if _, err := sw.h.LinkByName(n); err == nil {
					t.Errorf("%s outlived its NIC", n)
				}
			}
		})
	}
}

// TestSwitchPortSeen: what a listener in the switch's namespace (ip monitor link) is told of a
// port as it is made. It has its own name from the first; it may be seen with another MAC, but
// only down, or up without carrier even when the NOS brings it up as soon as it is there.
func TestSwitchPortSeen(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (CAP_NET_ADMIN) to make network namespaces")
	}
	for _, eager := range []bool{false, true} {
		t.Run(fmt.Sprintf("eager=%v", eager), func(t *testing.T) {
			ns, s, sw := switchLab(t)
			const ports = 20
			updates, done := make(chan netlink.LinkUpdate, 4096), make(chan struct{})
			defer close(done)
			must(t, netlink.LinkSubscribeAt(ns, updates, done))
			stop := make(chan struct{})
			var nosUp sync.WaitGroup
			if eager { // a NOS that waits for nothing: up at the first sight of each port
				h, err := netlink.NewHandleAt(ns)
				must(t, err)
				nosUp.Go(func() {
					defer h.Close()
					for i := 1; i <= ports; i++ {
						for {
							if l, err := h.LinkByName(fmt.Sprintf("swp%d", i)); err == nil {
								_ = h.LinkSetUp(l)
								break
							}
							select {
							case <-stop:
								return
							default:
							}
						}
					}
				})
			}
			for i := 1; i <= ports; i++ {
				must(t, s.addEndpoint(endpoint(sw, i)))
			}
			time.AfterFunc(5*time.Second, func() { close(stop) })
			nosUp.Wait()
			other, upEarly := 0, 0
			for wait := time.After(300 * time.Millisecond); wait != nil; {
				select {
				case u := <-updates:
					a := u.Attrs()
					var i int
					if a.Name == "lo" {
						continue
					}
					if n, _ := fmt.Sscanf(a.Name, "swp%d", &i); n != 1 {
						t.Errorf("the switch saw a device named %s", a.Name)
						continue
					}
					if i == 1 {
						t.Logf("%s %s %s up=%v carrier=%v", a.Name, a.HardwareAddr, a.OperState, a.Flags&net.FlagUp != 0, a.RawFlags&unix.IFF_LOWER_UP != 0)
					}
					if a.HardwareAddr.String() == endpoint(sw, i).Peer.MAC {
						continue
					}
					other++
					if a.Flags&net.FlagUp != 0 {
						upEarly++
						if a.RawFlags&unix.IFF_LOWER_UP != 0 {
							t.Errorf("%s was up with a cable as %s", a.Name, a.HardwareAddr)
						}
					}
				case <-wait:
					wait = nil
				}
			}
			t.Logf("%d messages with another MAC, %d of them of a port already up, none with carrier", other, upEarly)
		})
	}
}

// Close takes every port down, whatever its kind, a few at a time, and leaves no descriptor of a
// NIC behind: every apply is a Close, in a process that goes on.
func TestCloseTakesPortsDown(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (CAP_NET_ADMIN) to make network namespaces")
	}
	_, s, sw := switchLab(t)
	s.siteNS = netns.None()
	fds, events := openFDs(t), eventFDs(t)
	for i := 1; i <= 3*closeAtOnce; i++ {
		must(t, s.addEndpoint(endpoint(sw, i)))
		must(t, s.addHostPort(&HostPortPlan{Ref: fmt.Sprint(i), TapIf: fmt.Sprintf("h%05x", i), SwitchIf: fmt.Sprintf("host%d", i), Switch: sw.plan}))
	}
	if n := openFDs(t) - fds; n != 6*closeAtOnce {
		t.Fatalf("%d TAPs open, want %d", n, 6*closeAtOnce)
	}
	h, err := netlink.NewHandleAt(sw.ns)
	must(t, err)
	defer h.Close()
	if eventFDs(t) == events {
		t.Fatal("the NICs hold no eventfd: this test shows nothing of them")
	}
	must(t, s.Close())
	if n := eventFDs(t); n != events {
		t.Errorf("%d eventfds open after Close, %d before the ports", n, events)
	}
	links, err := h.LinkList()
	must(t, err)
	for _, l := range links {
		if l.Type() == "tuntap" {
			t.Errorf("%s is left in the switch", l.Attrs().Name)
		}
	}
}

// endpoint is the plan of the ith port of a switch, a BMC behind it.
func endpoint(sw *nosSwitch, i int) *EndpointPlan {
	return &EndpointPlan{Ref: fmt.Sprintf("site/x%d:bmc0", i), Index: i, Device: fmt.Sprintf("site/x%d", i), Dev: &model.Device{},
		MAC:  net.HardwareAddr{2, 0, 0, 0, 1, byte(i)},
		Peer: &model.Port{MAC: fmt.Sprintf("02:00:00:00:02:%02x", i)}, Port: &model.Port{Name: "bmc0"},
		TapIf: fmt.Sprintf("p%05x", i), SwitchIf: fmt.Sprintf("swp%d", i), Switch: sw.plan}
}

// TestSwitchPortRefused: a port that cannot be made is an error that leaves nothing behind.
func TestSwitchPortRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (CAP_NET_ADMIN) to make network namespaces")
	}
	ns, s, sw := switchLab(t)
	s.closed.Store(true) // a NIC that stops is no incident
	// a TAP of the name exists with nobody on it: opening it by name would take it over
	must(t, inNS(ns, func() error {
		return netlink.LinkAdd(&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: "swp1"}, Mode: netlink.TUNTAP_MODE_TAP})
	}))
	fds := openFDs(t)
	if _, err := openTAPIn(ns, sw.h, "swp1", nil, true); !errors.Is(err, unix.EEXIST) {
		t.Errorf("a taken name: %v", err)
	}
	if _, err := openTAPIn(ns, sw.h, "a-name-of-16-chr", nil, true); err == nil {
		t.Errorf("a name too long: %v", err)
	}
	if _, err := openTAPIn(ns, sw.h, "swp/2", nil, true); !errors.Is(err, unix.EINVAL) {
		t.Errorf("a name the kernel refuses: %v", err)
	}
	if _, err := openTAPIn(netns.None(), sw.h, "swp3", nil, true); err == nil {
		t.Error("no namespace: no error")
	}
	// a group address is no port's: the device is made and must not stay
	if _, err := openTAPIn(ns, sw.h, "swp4", net.HardwareAddr{1, 0, 0, 0, 0, 1}, true); !errors.Is(err, unix.EADDRNOTAVAIL) {
		t.Errorf("a MAC the kernel refuses: %v", err)
	}
	if err := s.addEndpoint(endpoint(sw, 1)); !errors.Is(err, unix.EEXIST) {
		t.Errorf("an endpoint at a taken name: %v, want the rename's error", err)
	}
	if n := openFDs(t); n != fds {
		t.Errorf("%d TAPs and namespaces open, %d before", n, fds)
	}
	links, err := sw.h.LinkList()
	must(t, err)
	for _, l := range links {
		if n := l.Attrs().Name; strings.HasPrefix(n, "p0") || n == "swp3" || n == "swp4" {
			t.Errorf("%s was left in the switch", n)
		}
	}
	noThreadIn(t, ns)
}

// switchLab is a substrate with no more than an endpoint needs, and one switch with a namespace
// of its own.
func switchLab(t *testing.T) (netns.NsHandle, *Substrate, *nosSwitch) {
	twin, inside := newNS(t), newNS(t)
	// as the twin's namespace is (makeNetns): a setting its devices must not bring to a switch
	must(t, inNS(twin, func() error { return os.WriteFile("/proc/sys/net/ipv6/conf/default/disable_ipv6", []byte("1"), 0o644) }))
	th, err := netlink.NewHandleAt(twin)
	must(t, err)
	t.Cleanup(th.Close)
	sh, err := netlink.NewHandleAt(inside)
	must(t, err)
	t.Cleanup(sh.Close)
	sp := &SwitchPlan{Device: &model.Device{Path: "site/sw"}, Config: nos.Switch{}}
	sw := &nosSwitch{plan: sp, c: &nos.Container{Name: "sw"}, ns: inside, h: sh}
	s := &Substrate{plan: &Plan{Switches: []*SwitchPlan{sp}}, log: slog.New(slog.DiscardHandler), ns: twin, h: th, nextNIC: 1,
		st: stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{udp.NewProtocol},
			RawFactory: raw.EndpointFactory{}, AllowPacketEndpointWrite: true}),
		ports: map[string]*port{}, hosts: map[string]*hostPort{}, byDev: map[string]*port{}, byPath: map[string]*nosSwitch{"site/sw": sw}}
	t.Cleanup(func() {
		s.closed.Store(true)
		for _, p := range s.ports {
			p.close()
		}
		for _, h := range s.hosts {
			h.f.Close()
		}
	})
	return inside, s, sw
}

// portState is all the kernel says of a port but what names it: its link attributes and its
// IPv4 and IPv6 sysctls.
func portState(t *testing.T, sw *nosSwitch, name string) map[string]string {
	t.Helper()
	l, err := sw.h.LinkByName(name)
	must(t, err)
	a := l.Attrs()
	st := map[string]string{"mac": a.HardwareAddr.String(), "mtu": fmt.Sprint(a.MTU), "flags": fmt.Sprintf("%#x", a.RawFlags), "oper": a.OperState.String(),
		"txqlen": fmt.Sprint(a.TxQLen), "alias": a.Alias, "altnames": fmt.Sprint(a.AltNames), "master": fmt.Sprint(a.MasterIndex), "parent": fmt.Sprint(a.ParentIndex),
		"netnsid": fmt.Sprint(a.NetNsID), "queues": fmt.Sprint(a.NumTxQueues, a.NumRxQueues), "gso": fmt.Sprint(a.GSOMaxSize, a.GSOMaxSegs, a.TSOMaxSize, a.TSOMaxSegs),
		"gro": fmt.Sprint(a.GROMaxSize), "group": fmt.Sprint(a.Group), "type": l.Type(), "encap": a.EncapType, "promisc": fmt.Sprint(a.Promisc)}
	if tt, ok := l.(*netlink.Tuntap); ok {
		st["tun"] = fmt.Sprint(tt.Mode, tt.Flags, tt.NonPersist, tt.Owner, tt.Group)
	}
	must(t, inNS(sw.ns, func() error {
		e, err := netlink.LinkByName(name)
		if err != nil {
			return err
		}
		f, err := ethtoolFeatures(name)
		if err != nil {
			return err
		}
		st["offloads"] = f
		addrs, err := netlink.AddrList(e, netlink.FAMILY_ALL)
		if err != nil {
			return err
		}
		st["addresses"] = fmt.Sprint(len(addrs))
		for _, fam := range []string{"ipv4", "ipv6"} {
			dir := "/proc/sys/net/" + fam + "/conf/" + name
			files, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, f := range files {
				if f.Name() == "stable_secret" {
					continue // unreadable until it is set
				}
				b, err := os.ReadFile(filepath.Join(dir, f.Name()))
				if err != nil {
					return err
				}
				st[fam+"."+f.Name()] = strings.TrimSpace(string(b))
			}
		}
		return nil
	}))
	return st
}

// ethtoolFeatures is a device's offloads: receive and transmit checksums, scatter-gather, TSO,
// GSO, GRO and the flags word (<linux/ethtool.h>).
func ethtoolFeatures(name string) (string, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer unix.Close(fd)
	out := ""
	for _, c := range []uint32{0x14, 0x16, 0x18, 0x1e, 0x23, 0x2b, 0x25} {
		val := struct{ cmd, data uint32 }{cmd: c}
		var ifr struct { // struct ifreq with ifr_data
			name [unix.IFNAMSIZ]byte
			data unsafe.Pointer
			_    [24 - unsafe.Sizeof(uintptr(0))]byte
		}
		copy(ifr.name[:], name)
		ifr.data = unsafe.Pointer(&val)
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.SIOCETHTOOL, uintptr(unsafe.Pointer(&ifr))); errno != 0 {
			return "", fmt.Errorf("ethtool %#x on %s: %w", c, name, errno)
		}
		out += fmt.Sprintf("%#x:%#x ", c, val.data)
	}
	return out, nil
}

// noThreadIn fails when a thread of the test's was left in a namespace.
func noThreadIn(t *testing.T, ns netns.NsHandle) {
	t.Helper()
	runtime.Gosched()
	var want unix.Stat_t
	must(t, unix.Fstat(int(ns), &want))
	tasks, err := filepath.Glob("/proc/self/task/*/ns/net")
	must(t, err)
	for _, f := range tasks {
		var st unix.Stat_t
		if unix.Stat(f, &st) == nil && st.Ino == want.Ino {
			t.Errorf("%s is in the switch's namespace", f)
		}
	}
}

// openFDs counts the test's open TAPs and namespaces.
func openFDs(t *testing.T) int {
	return countFDs(t, func(to string) bool { return to == "/dev/net/tun" || strings.HasPrefix(to, "net:") })
}

// eventFDs counts the test's open eventfds: gVisor stops a NIC's reader with one.
func eventFDs(t *testing.T) int {
	return countFDs(t, func(to string) bool { return strings.Contains(to, "eventfd") })
}

func countFDs(t *testing.T, is func(to string) bool) int {
	t.Helper()
	fds, err := filepath.Glob("/proc/self/fd/*")
	must(t, err)
	n := 0
	for _, f := range fds {
		if to, _ := os.Readlink(f); is(to) {
			n++
		}
	}
	return n
}
