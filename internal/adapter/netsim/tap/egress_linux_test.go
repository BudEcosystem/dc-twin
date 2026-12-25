//go:build linux

package tap

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// The fabric's egress (D91) carries a tenant's traffic to the internet: a tenant namespace routed
// through an egress namespace, which startEgress gives the internet through slirp4netns and NATs,
// reaches 8.8.8.8 by TCP and by ping. Nothing on the host is changed: both namespaces are
// transient (unshare), slirp4netns opens its sockets in the test's own namespace. Opt-in
// (DCTWIN_EGRESS_TEST=1): it needs root (for ping, slirp4netns' ICMP sockets) and the internet.
func TestEgressReachesTheInternet(t *testing.T) {
	if os.Getenv("DCTWIN_EGRESS_TEST") == "" || os.Geteuid() != 0 {
		t.Skip("DCTWIN_EGRESS_TEST=1, as root, with the internet")
	}
	ns := func() (int, netns.NsHandle) {
		t.Helper()
		cmd := exec.Command("unshare", "-n", "sleep", "120")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		var h netns.NsHandle
		var err error
		for i := 0; i < 50; i++ { // until unshare has made the namespace and exec'd sleep
			time.Sleep(20 * time.Millisecond)
			if b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", cmd.Process.Pid)); strings.TrimSpace(string(b)) == "sleep" {
				break
			}
		}
		if h, err = netns.GetFromPid(cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.Close() })
		return cmd.Process.Pid, h
	}
	ePid, eNS := ns()
	tPid, tNS := ns()
	if err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "fab0", Namespace: netlink.NsFd(int(eNS))},
		PeerName: "ten0", PeerNamespace: netlink.NsFd(int(tNS))}); err != nil {
		t.Fatal(err)
	}
	setup := func(h netns.NsHandle, ifname, addr, gw string) {
		t.Helper()
		nh, err := netlink.NewHandleAt(h)
		if err != nil {
			t.Fatal(err)
		}
		defer nh.Close()
		for _, n := range []string{"lo", ifname} {
			l, err := nh.LinkByName(n)
			if err != nil {
				t.Fatal(err)
			}
			if n == ifname {
				ip, pfx, _ := net.ParseCIDR(addr)
				pfx.IP = ip
				if err := nh.AddrAdd(l, &netlink.Addr{IPNet: pfx}); err != nil {
					t.Fatal(err)
				}
			}
			if err := nh.LinkSetUp(l); err != nil {
				t.Fatal(err)
			}
			if n == ifname && gw != "" {
				if err := nh.RouteAdd(&netlink.Route{LinkIndex: l.Attrs().Index, Gw: net.ParseIP(gw)}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	setup(eNS, "fab0", "10.199.0.1/24", "")
	setup(tNS, "ten0", "10.199.0.2/24", "10.199.0.1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e, err := startEgress(ctx, fmt.Sprintf("/proc/%d/ns/net", ePid), eNS, "")
	if err != nil {
		t.Fatal(err)
	}
	in := func(script string) (string, error) {
		out, err := exec.Command("nsenter", "-t", fmt.Sprint(tPid), "-n", "sh", "-c", script).CombinedOutput()
		return string(out), err
	}
	if out, err := in("timeout 10 bash -c 'exec 3<>/dev/tcp/8.8.8.8/53' && echo tcp-ok"); err != nil || !strings.Contains(out, "tcp-ok") {
		t.Errorf("TCP to 8.8.8.8:53 from the tenant: %v %s", err, out)
	}
	if out, err := in("ping -c2 -W3 8.8.8.8"); err != nil || !strings.Contains(out, " 0% packet loss") {
		t.Errorf("ping 8.8.8.8 from the tenant: %v %s", err, out)
	} else {
		t.Logf("from the tenant namespace:\n%s", out)
	}
	e.close()
	if out, err := in("ping -c1 -W2 8.8.8.8"); err == nil {
		t.Errorf("the internet answered with the egress closed: %s", out)
	}
}
