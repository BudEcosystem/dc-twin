package netsim

import (
	"crypto/x509"
	"net"
	"slices"
	"testing"
)

// A BMC's certificate names the address its client dialed, so a client that verifies by IP
// accepts it; a lease that moves gets a new certificate (D100).
func TestServerCertsNameTheDialedAddress(t *testing.T) {
	n, err := New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	site := "10.0.0.9"
	sc := n.ServerCerts("a01-server-01-bmc", []string{"a01-server-01-bmc"}, func() []string { return []string{site} })
	ips := func(addr net.Addr) []string {
		t.Helper()
		c, err := sc.For(addr)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(c.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		pool.AddCert(n.caCert)
		var out []string
		for _, ip := range leaf.IPAddresses {
			out = append(out, ip.String())
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: ip.String()}); err != nil {
				t.Errorf("verify by %s: %v", ip, err)
			}
		}
		slices.Sort(out)
		return out
	}
	lease := &net.TCPAddr{IP: net.ParseIP("10.31.0.5"), Port: 443}
	if got := ips(lease); !slices.Equal(got, []string{"10.0.0.9", "10.31.0.5", "127.0.0.1"}) {
		t.Errorf("dialed at its lease: %v", got)
	}
	if got := ips(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 24001}); !slices.Equal(got, []string{"10.0.0.9", "127.0.0.1"}) {
		t.Errorf("dialed on loopback: %v", got)
	}
	a, _ := sc.For(lease)
	b, _ := sc.For(lease)
	if a != b {
		t.Error("the same addresses issued twice")
	}
	if got := ips(&net.TCPAddr{IP: net.ParseIP("10.31.0.8"), Port: 443}); !slices.Contains(got, "10.31.0.8") {
		t.Errorf("a moved lease: %v", got)
	}
}
