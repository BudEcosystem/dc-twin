package nmxc

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

const hgxEstate = "../../../examples/estates/supermicro-nico-dpu.yaml"

// hgxSite is the Supermicro HGX estate as a site with no NVLink switch trays and no stack, on
// model switches (the loopback substrate), with the NMX-C service endpoint set to service.
func hgxSite(t *testing.T, service string) *schema.Estate {
	t.Helper()
	est, _, err := compile.LoadEstate(hgxEstate)
	if err != nil {
		t.Fatal(err)
	}
	est.Spec.Stacks = nil
	est.Spec.Fidelity.Overrides = nil
	est.Spec.Adapters.Network = schema.NetworkOptions{}
	for i := range est.Spec.Fabrics {
		est.Spec.Fabrics[i].NOS = "none"
	}
	est.Spec.Adapters.NMXC.Service = service
	return est
}

// A site of HGX servers has no NVLink switch tray, so no NMX-C on a tray; the site's own endpoint
// (D84, spec.adapters.nmxc.service) answers for no NVLink domain at the service network's
// twenty-first address and at nmx-c through the site gateway, over TLS from the estate CA.
func TestNMXCServiceWithNoNVLinkDomain(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	ps := protoOrSkip(t, reg)
	est := hgxSite(t, "auto")
	tw, err := twin.UpEstate(est, hgxEstate, reg, twin.Options{Adapters: []string{Name}, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer tw.Down()
	a := tw.Adapter(Name).(*Adapter)
	eps := a.Endpoints()
	if len(eps) != 1 || !eps[0].Service || eps[0].Device != "" || eps[0].Domain != "" || eps[0].Authority != ServiceHost {
		t.Fatalf("endpoints: %+v", eps)
	}
	if want := "https://10.90.0.21:9370"; eps[0].SiteURL != want {
		t.Fatalf("site URL %s, want %s", eps[0].SiteURL, want)
	}
	if fromFile, err := ReadEndpoints(tw.Runtime.StateDir); err != nil || len(fromFile) != 1 || !fromFile[0].Service {
		t.Fatalf("%s: %+v %v", EndpointsFile, fromFile, err)
	}

	viaGateway := func(ctx context.Context, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", tw.Net.Gateway)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", addr, addr)
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != 200 {
			c.Close()
			return nil, fmt.Errorf("CONNECT %s: %v %v", addr, resp, err)
		}
		return c, nil
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(tw.Net.CAPEM)
	for _, target := range []struct{ addr, name string }{{"10.90.0.21:9370", "10.90.0.21"}, {"nmx-c:9370", "nmx-c"}, {"nmx-c.site-1:9370", "nmx-c.site-1"}} {
		t.Run(target.addr, func(t *testing.T) {
			cc, err := grpc.NewClient("passthrough:///"+target.addr, grpc.WithContextDialer(viaGateway),
				grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: target.name})))
			if err != nil {
				t.Fatal(err)
			}
			defer cc.Close()
			c := &client{t: t, ps: ps, cc: cc}
			gw := obj{"gateway_id": "nmxc-service-test"}
			h := c.call("Hello", obj{"gateway_id": "nmxc-service-test", "major_version": "PROTO_MSG_MAJOR_VERSION", "minor_version": "PROTO_MSG_MINOR_VERSION"})
			if rc(h) != "NMX_ST_SUCCESS" || !strings.Contains(fmt.Sprint(h["host_os_details"]), "no NVLink switch trays") {
				t.Fatalf("Hello: %v", h)
			}
			s := c.call("GetDomainStateInfo", gw)
			if s["control_plane_state"] != "NMX_CONTROL_PLANE_STATE_UNCONFIGURED" || s["nmx_controller_health"] != "NMX_CONTROLLER_HEALTH_HEALTHY" {
				t.Fatalf("state: %v", s)
			}
			for _, q := range []struct {
				rpc string
				req obj
				key string
			}{
				{"GetComputeNodeCount", obj{"attr": "NMX_COMPUTE_NODE_ATTR_ALL"}, "num_nodes"},
				{"GetSwitchNodeCount", obj{"attr": "NMX_SWITCH_NODE_ATTR_ALL"}, "num_nodes"},
				{"GetPartitionCount", obj{"info_attr": "NMX_PARTITION_INFO_ATTR_ALL"}, "num_partitions"},
				{"GetConnCount", obj{"conn_type": "NMX_NVLINK_CONN_TYPE_ALL", "conn_attr": "NMX_NVLINK_CONN_ATTR_EXPECTED_ACTIVE"}, "num_conns"},
			} {
				if v := c.call(q.rpc, q.req); v[q.key] != nil && v[q.key] != float64(0) {
					t.Errorf("%s: %v", q.rpc, v)
				}
			}
			if l := list(c.call("GetGpuInfoList", obj{"attr": "NMX_GPU_ATTR_ALL", "gateway_id": "nmxc-service-test"}), "gpu_info_list"); len(l) != 0 {
				t.Errorf("%d GPUs", len(l))
			}
		})
	}
	// requests are logged at the site, as RMS's are
	n := len(tw.Engine.Events(0, func(e schema.Event) bool {
		return e.Kind == "request" && e.Request != nil && e.Request.Protocol == Protocol && e.Path == "site-1"
	}))
	if n == 0 {
		t.Error("no NMX-C request logged at the site")
	}
}

// The service address is an IPv4 address or auto; an estate with NVLink switch trays keeps a
// service endpoint beside the trays' own (D104).
func TestNMXCServiceRefusals(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	protoOrSkip(t, reg)
	if _, err := twin.UpEstate(hgxSite(t, "nmx-c.example"), hgxEstate, reg, twin.Options{Adapters: []string{Name}, StateDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "an IPv4 address or auto") {
		t.Errorf("a host name as the address: %v", err)
	}
	est, _, err := compile.LoadEstate(labEstate)
	if err != nil {
		t.Fatal(err)
	}
	est.Spec.Adapters.NMXC.Service = "10.90.0.21"
	mixed, err := twin.UpEstate(est, labEstate, reg, twin.Options{Adapters: []string{Name}, StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("a service endpoint beside NVL72 racks: %v", err)
	}
	svc, trays := 0, 0
	for _, e := range mixed.Adapter(Name).(*Adapter).Endpoints() {
		if e.Service {
			svc++
		} else {
			trays++
		}
	}
	mixed.Down()
	if svc != 1 || trays == 0 {
		t.Errorf("beside NVL72 racks: %d service endpoints and %d on trays; want 1 and the trays'", svc, trays)
	}
	// none declared on an HGX site: no endpoint, as before
	tw, err := twin.UpEstate(hgxSite(t, ""), hgxEstate, reg, twin.Options{Adapters: []string{Name}, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer tw.Down()
	if eps := tw.Adapter(Name).(*Adapter).Endpoints(); len(eps) != 0 {
		t.Errorf("endpoints with none declared: %+v", eps)
	}
}
