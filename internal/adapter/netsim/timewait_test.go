package netsim

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// greeter answers each connection with "hello" and closes it first, so that TIME-WAIT is on its
// side: the gateway's, for a connection the gateway terminates.
func greeter(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "hello")
			c.Close()
		}
	}()
	return l.Addr().String()
}

// reusesAPort connects to site from one source port, and again from the same port once the
// gateway's TIME-WAIT is over. Without shortTimeWait the second SYN is dropped for 60 s.
func reusesAPort(t *testing.T, from *stack.Stack, src [4]byte, site string) {
	t.Helper()
	ap := netip.MustParseAddrPort(site)
	get := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		start := time.Now()
		c, err := gonet.DialTCPWithBind(ctx, from, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(src), Port: 40123},
			tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(ap.Addr().As4()), Port: ap.Port()}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("%s from source port 40123: %v after %s", site, err, time.Since(start))
		}
		b, err := io.ReadAll(c)
		c.Close()
		if err != nil || string(b) != "hello" {
			t.Fatalf("%s answered %q, %v", site, b, err)
		}
	}
	get()
	time.Sleep(gatewayTimeWait + 500*time.Millisecond)
	get()
}

func TestAGuestReusesASourcePort(t *testing.T) {
	cab, _, _, _ := startPort(t, nil, map[string]string{"10.30.2.40:443": greeter(t)})
	reusesAPort(t, guestStack(t, cab), [4]byte{10, 40, 2, 10}, "10.30.2.40:443")
}

func TestTheSiteNetworkReusesASourcePort(t *testing.T) {
	ns, link := nsStack(t)
	sn, err := ParseSiteNetwork("prefix=10.90.0.0/24 gateway=10.90.0.1 link=" + link)
	if err != nil {
		t.Fatal(err)
	}
	up := NewUplink(sn, net.HardwareAddr{0x02, 0xdc, 0, 0, 0, 0x01}, nil)
	defer up.Close()
	addr := greeter(t)
	up.SetSiteRoutes(func() map[string]string { return map[string]string{"10.30.2.16:9370": addr} })
	for deadline := time.Now().Add(5 * time.Second); !up.Linked() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	reusesAPort(t, ns, [4]byte{10, 90, 0, 17}, "10.30.2.16:9370")
}
