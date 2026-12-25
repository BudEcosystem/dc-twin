//go:build linux

package tap

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// metadataTable is the nftables table that carries MetadataAddr:80 to the agent's port (D87).
const metadataTable = "dctwin_metadata"

// metadataInterval is how often the substrate puts the metadata address back: NICo's agent
// re-renders the DPU's interfaces and ifreload removes an address it did not render.
var metadataInterval = 5 * time.Second

// ensureMetadata makes, in a BlueField's namespace, MetadataAddr:80 in every VPC's VRF the
// agent's metadata service, as HBN and the DPU OS make it on a BlueField (D87):
//   - the address on each VRF device but the management VRF's, so it is local in each tenant VRF
//     (and answers ARP on every interface in it) and never in mgmt or the default table;
//   - TCP to it on :80 translated to the agent's port, which serves the VRF it came in by
//     (net.ipv4.tcp_l3mdev_accept), as the agent's listener is bound to no VRF.
//
// It returns the VRFs given the address now; nothing is changed that is already in place.
func ensureMetadata(ns netns.NsHandle) ([]string, error) {
	if err := inNS(ns, func() error {
		return os.WriteFile("/proc/sys/net/ipv4/tcp_l3mdev_accept", []byte("1"), 0)
	}); err != nil {
		return nil, fmt.Errorf("tcp_l3mdev_accept: %w", err)
	}
	if err := metadataNAT(ns); err != nil {
		return nil, err
	}
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	links, err := h.LinkList()
	if err != nil {
		return nil, err
	}
	addr := metadataNet()
	var added []string
	for _, l := range links {
		if l.Type() != "vrf" || l.Attrs().Name == mgmtVRF {
			continue
		}
		have, err := h.AddrList(l, netlink.FAMILY_V4)
		if err != nil {
			return added, err
		}
		if hasAddr(have, addr) {
			continue
		}
		if err := h.AddrAdd(l, &netlink.Addr{IPNet: addr}); err != nil && !errors.Is(err, unix.EEXIST) {
			return added, fmt.Errorf("%s on %s: %w", MetadataAddr, l.Attrs().Name, err)
		}
		added = append(added, l.Attrs().Name)
	}
	return added, nil
}

// removeMetadata takes the metadata address and its translation away: the agent is stopped.
func removeMetadata(ns netns.NsHandle) {
	if c, err := nftables.New(nftables.WithNetNSFd(int(ns))); err == nil {
		c.DelTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: metadataTable})
		_ = c.Flush()
	}
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		return
	}
	defer h.Close()
	links, _ := h.LinkList()
	for _, l := range links {
		if l.Type() == "vrf" {
			_ = h.AddrDel(l, &netlink.Addr{IPNet: metadataNet()})
		}
	}
}

func metadataNet() *net.IPNet {
	return &net.IPNet{IP: net.ParseIP(MetadataAddr).To4(), Mask: net.CIDRMask(32, 32)}
}

func hasAddr(have []netlink.Addr, a *net.IPNet) bool {
	for _, h := range have {
		if h.IPNet != nil && h.IP.Equal(a.IP) && h.Mask.String() == a.Mask.String() {
			return true
		}
	}
	return false
}

// metadataNAT installs, once, `ip daddr 169.254.169.254 tcp dport 80 dnat to 169.254.169.254:7777`
// at prerouting: every VRF's traffic passes it, and the address is local only in tenant VRFs.
func metadataNAT(ns netns.NsHandle) error {
	c, err := nftables.New(nftables.WithNetNSFd(int(ns)))
	if err != nil {
		return err
	}
	if _, err := c.ListTableOfFamily(metadataTable, nftables.TableFamilyIPv4); err == nil {
		return nil
	}
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: metadataTable})
	ch := c.AddChain(&nftables.Chain{Name: "pre", Table: t, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest})
	ip := net.ParseIP(MetadataAddr).To4()
	be16 := func(v uint16) []byte { b := make([]byte, 2); binary.BigEndian.PutUint16(b, v); return b }
	c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip},
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: be16(metadataPort)},
		&expr.Immediate{Register: 1, Data: ip},
		&expr.Immediate{Register: 2, Data: be16(metadataAgentPort)},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
	}})
	if err := c.Flush(); err != nil {
		return fmt.Errorf("the metadata service's translation: %w", err)
	}
	return nil
}

// metadataLoop keeps a running agent's metadata service reachable in every tenant VRF until the
// agent stops or the substrate closes.
func (s *Substrate) metadataLoop(ctx context.Context, path string, ns netns.NsHandle, stop <-chan struct{}) {
	defer s.wg.Done()
	t := time.NewTicker(metadataInterval)
	defer t.Stop()
	var failing bool
	for {
		added, err := ensureMetadata(ns)
		switch {
		case err != nil && !failing:
			s.log.Warn("tap: the DPU's metadata service is not reachable in its VRFs (D87)", "dpu", path, "err", err)
			failing = true
		case err == nil:
			failing = false
		}
		if len(added) > 0 {
			s.log.Info("tap: the DPU's metadata service is at "+MetadataAddr+" in its VRFs (D87)", "dpu", path, "vrfs", added)
		}
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C:
		}
	}
}
