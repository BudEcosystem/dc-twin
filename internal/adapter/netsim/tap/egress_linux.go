//go:build linux

package tap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// The fabric's internet egress (D91): an attach with `egress: true` is the border's way out. The
// twin cables the attach's network namespace to the border switch's port as any attach, then
// gives that namespace the internet and NATs the fabric's traffic there:
//
//   - slirp4netns, a user-space NAT (what rootless Podman uses), started from the twin's own
//     network namespace (or the attach's egressFrom), gives the namespace a TAP (EgressIf) on
//     EgressCIDR with its default route; its sockets are opened where it runs, so nothing is
//     added to the host's routing or firewall;
//   - the namespace forwards, and nftables in it masquerades what leaves through that TAP, so a
//     tenant machine's packets leave with the namespace's address, and their answers come back
//     to the fabric by the attach's routes.
//
// TCP and UDP need no privilege. ICMP (ping 8.8.8.8) needs slirp4netns to open ICMP sockets
// where it runs: CAP_NET_RAW there, which the tap substrate has as root, or the host's
// net.ipv4.ping_group_range admitting it; the twin changes neither.

// EgressIf is the egress namespace's way out, slirp4netns' TAP.
const EgressIf = "egress0"

// EgressCIDR is slirp4netns' network in the egress namespace: the namespace is .100, slirp's
// gateway .2, its DNS .3. In the shared address space (RFC 6598), which no site uses for its own.
const EgressCIDR = "100.127.255.0/24"

// egressTable is the nftables table of the egress namespace's NAT.
const egressTable = "dctwin_egress"

// egress is one running egress: its NAT process.
type egress struct {
	cmd  *exec.Cmd
	done chan struct{}
	name string
}

func (e *egress) close() {
	if e == nil || e.cmd == nil || e.cmd.Process == nil {
		return
	}
	_ = e.cmd.Process.Kill()
	<-e.done
}

// startEgress gives the namespace at nsPath (target, open) the internet through slirp4netns run
// from the namespace at from ("" for the calling process's own), and masquerades what it
// forwards out of it.
func startEgress(ctx context.Context, nsPath string, target netns.NsHandle, from string) (*egress, error) {
	bin, err := exec.LookPath("slirp4netns")
	if err != nil {
		return nil, errors.New("an egress attach needs slirp4netns (the user-space NAT rootless Podman uses) on the twin's PATH")
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "--configure", "--mtu=65520", "--disable-host-loopback", "--cidr="+EgressCIDR,
		"--netns-type=path", nsPath, EgressIf)
	cmd.Stdout, cmd.Stderr = &out, &out
	start := func() error { return cmd.Start() }
	if from != "" {
		up, err := netns.GetFromPath(from)
		if err != nil {
			return nil, fmt.Errorf("egressFrom %s: %w", from, err)
		}
		defer up.Close()
		// the child is forked from this thread, so it starts in the namespace the thread is in
		err = inNS(up, start)
	} else {
		err = start()
	}
	if err != nil {
		return nil, fmt.Errorf("starting slirp4netns: %w", err)
	}
	e := &egress{cmd: cmd, done: make(chan struct{}), name: nsPath}
	go func() { _ = cmd.Wait(); close(e.done) }()
	fail := func(err error) (*egress, error) {
		e.close()
		return nil, fmt.Errorf("%w (slirp4netns: %s)", err, bytes.TrimSpace(out.Bytes()))
	}
	h, err := netlink.NewHandleAt(target)
	if err != nil {
		return fail(err)
	}
	defer h.Close()
	// slirp4netns configures its TAP (address, up, default route) once it has made it
	deadline := time.Now().Add(15 * time.Second)
	for {
		if l, err := h.LinkByName(EgressIf); err == nil && l.Attrs().Flags&net.FlagUp != 0 {
			if routes, _ := h.RouteList(l, netlink.FAMILY_V4); hasDefault(routes) {
				break
			}
		}
		select {
		case <-e.done:
			return fail(errors.New("slirp4netns ended before configuring " + EgressIf))
		default:
		}
		if time.Now().After(deadline) {
			return fail(errors.New("slirp4netns did not configure " + EgressIf + " within 15 s"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := inNS(target, func() error {
		return os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644)
	}); err != nil {
		return fail(fmt.Errorf("forwarding in the egress namespace: %w", err))
	}
	if err := masquerade(target, EgressIf); err != nil {
		return fail(err)
	}
	return e, nil
}

func hasDefault(routes []netlink.Route) bool {
	for _, r := range routes {
		if r.Dst == nil || r.Dst.String() == "0.0.0.0/0" {
			return true
		}
	}
	return false
}

// masquerade NATs what the namespace forwards out of ifname to ifname's address.
func masquerade(ns netns.NsHandle, ifname string) error {
	c, err := nftables.New(nftables.WithNetNSFd(int(ns)))
	if err != nil {
		return err
	}
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: egressTable})
	prio := nftables.ChainPriority(100)
	ch := c.AddChain(&nftables.Chain{Name: "postrouting", Table: t, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: &prio})
	name := make([]byte, unix.IFNAMSIZ)
	copy(name, ifname)
	c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: []expr.Any{
		&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: name},
		&expr.Masq{},
	}})
	if err := c.Flush(); err != nil {
		return fmt.Errorf("the egress NAT: %w", err)
	}
	return nil
}

// ensureNetns opens a namespace under /var/run/netns, making it when there is none; created says
// the twin made it (and removes it when it stops).
func ensureNetns(name string) (created bool, err error) {
	if h, err := netns.GetFromName(name); err == nil {
		h.Close()
		return false, nil
	}
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		orig, err := netns.Get()
		if err != nil {
			runtime.UnlockOSThread()
			errc <- err
			return
		}
		defer orig.Close()
		ns, err := netns.NewNamed(name)
		if err != nil {
			_ = netns.Set(orig)
			runtime.UnlockOSThread()
			errc <- fmt.Errorf("create network namespace %s: %w", name, err)
			return
		}
		ns.Close()
		if err := netns.Set(orig); err != nil {
			errc <- err // the thread stays locked and is discarded
			return
		}
		runtime.UnlockOSThread()
		errc <- nil
	}()
	if err := <-errc; err != nil {
		return false, err
	}
	return true, nil
}
