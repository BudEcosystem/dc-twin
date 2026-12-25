//go:build linux

package tap

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// TestMetadataInTenantVRFs: a tenant host behind a BlueField reaches the agent's metadata
// service at 169.254.169.254:80 through its VPC's VRF (D87), as cloud-init does; the address is
// in no VRF but the tenants', is put back when ifreload takes it away, and goes with the agent.
// It needs CAP_NET_ADMIN, and makes its namespaces in a namespace of its own:
//
//	go test -c -o /tmp/tap.test ./internal/adapter/netsim/tap
//	sudo unshare --net /tmp/tap.test -test.run TestMetadataInTenantVRFs -test.v
func TestMetadataInTenantVRFs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (CAP_NET_ADMIN) to make network namespaces")
	}
	dpu, tenant, other := newNS(t), newNS(t), newNS(t)

	// the BlueField: mgmt (oob_net0), and two VPCs, each with its host's port: pf0hpf_if in
	// vpc_1 (an FNN L3 port) and an SVI in vpc_2 (ETV)
	h, err := netlink.NewHandleAt(dpu)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, v := range []struct {
		name  string
		table uint32
	}{{mgmtVRF, mgmtTable}, {"vpc_1", 2001}, {"vpc_2", 2002}} {
		must(t, h.LinkAdd(&netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: v.name}, Table: v.table}))
		l, _ := h.LinkByName(v.name)
		must(t, h.LinkSetUp(l))
	}
	tenantPort(t, h, "pf0hpf_if", "vpc_1", "10.9.1.1/30", tenant, "10.9.1.2/30")
	tenantPort(t, h, "vlan20", "vpc_2", "10.9.2.1/30", other, "10.9.2.2/30")

	// NICo's agent: one listener on :7777, in no VRF, answering with the VRF it was reached in
	ln := listenIn(t, dpu, "0.0.0.0:7777")
	defer ln.Close()
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.URL.Path+" for "+r.RemoteAddr)
		}))
	}()

	added, err := ensureMetadata(dpu)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(added)
	if !slices.Equal(added, []string{"vpc_1", "vpc_2"}) {
		t.Fatalf("the address went on %v, want the two VPCs' VRFs and not mgmt", added)
	}
	if again, err := ensureMetadata(dpu); err != nil || len(again) != 0 {
		t.Fatalf("a second pass changed %v (%v)", again, err)
	}
	if addrs := vrfAddrs(t, h, mgmtVRF); len(addrs) != 0 {
		t.Fatalf("mgmt holds %v", addrs)
	}

	for _, c := range []struct {
		ns   netns.NsHandle
		from string
	}{{tenant, "10.9.1.2"}, {other, "10.9.2.2"}} {
		got, err := getIn(c.ns, "http://169.254.169.254/latest/meta-data/instance-id")
		if err != nil {
			t.Fatalf("from %s: %v", c.from, err)
		}
		if want := "/latest/meta-data/instance-id for " + c.from + ":"; len(got) < len(want) || got[:len(want)] != want {
			t.Fatalf("from %s: %q", c.from, got)
		}
	}

	// ifreload takes the address away from vpc_1's VRF; the next pass puts it back
	l, _ := h.LinkByName("vpc_1")
	must(t, h.AddrDel(l, &netlink.Addr{IPNet: metadataNet()}))
	if added, err := ensureMetadata(dpu); err != nil || !slices.Equal(added, []string{"vpc_1"}) {
		t.Fatalf("after ifreload: %v (%v)", added, err)
	}
	if _, err := getIn(tenant, "http://169.254.169.254/latest/user-data"); err != nil {
		t.Fatalf("after ifreload: %v", err)
	}

	// the agent stops: the address and the translation go with it
	removeMetadata(dpu)
	if addrs := vrfAddrs(t, h, "vpc_1"); len(addrs) != 0 {
		t.Fatalf("vpc_1 still holds %v", addrs)
	}
	if _, err := getIn(tenant, "http://169.254.169.254/latest/meta-data/instance-id"); err == nil {
		t.Fatal("the metadata service answers with no agent")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newNS(t *testing.T) netns.NsHandle {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer orig.Close()
	ns, err := netns.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := netns.Set(orig); err != nil {
		t.Fatal(err)
	}
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		t.Fatal(err)
	}
	lo, _ := h.LinkByName("lo")
	_ = h.LinkSetUp(lo)
	h.Close()
	t.Cleanup(func() { ns.Close() })
	return ns
}

// tenantPort is a veth from the BlueField's VRF vrf (named port) to a host's eth0, routed by
// its default route through the port's address.
func tenantPort(t *testing.T, h *netlink.Handle, port, vrf, portAddr string, host netns.NsHandle, hostAddr string) {
	t.Helper()
	must(t, h.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: port}, PeerName: "eth0", PeerNamespace: netlink.NsFd(host)}))
	l, _ := h.LinkByName(port)
	v, _ := h.LinkByName(vrf)
	must(t, h.LinkSetMasterByIndex(l, v.Attrs().Index))
	a, _ := netlink.ParseAddr(portAddr)
	must(t, h.AddrAdd(l, a))
	must(t, h.LinkSetUp(l))
	hh, err := netlink.NewHandleAt(host)
	must(t, err)
	defer hh.Close()
	e, _ := hh.LinkByName("eth0")
	b, _ := netlink.ParseAddr(hostAddr)
	must(t, hh.AddrAdd(e, b))
	must(t, hh.LinkSetUp(e))
	gw, _, _ := net.ParseCIDR(portAddr)
	must(t, hh.RouteAdd(&netlink.Route{LinkIndex: e.Attrs().Index, Gw: gw}))
}

func vrfAddrs(t *testing.T, h *netlink.Handle, vrf string) []netlink.Addr {
	t.Helper()
	l, err := h.LinkByName(vrf)
	must(t, err)
	a, err := h.AddrList(l, netlink.FAMILY_V4)
	must(t, err)
	return a
}

func listenIn(t *testing.T, ns netns.NsHandle, addr string) net.Listener {
	t.Helper()
	var ln net.Listener
	must(t, inNS(ns, func() (err error) { ln, err = net.Listen("tcp4", addr); return err }))
	return ln
}

func getIn(ns netns.NsHandle, url string) (string, error) {
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (conn net.Conn, err error) {
			err = inNS(ns, func() error {
				d := net.Dialer{Timeout: 2 * time.Second}
				conn, err = d.DialContext(ctx, network, addr)
				return err
			})
			return conn, err
		}}}
	r, err := c.Get(url)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return string(b), err
}
