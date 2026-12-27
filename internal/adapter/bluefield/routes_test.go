package bluefield

import (
	"fmt"
	"iter"
	"maps"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
)

// routed is an adapter with n fronts over a real routing table, without their servers. Every BMC
// but the last has a redfish service.
func routed(t *testing.T, n int) *Adapter {
	t.Helper()
	nw, err := netsim.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	a := New()
	a.rt = &adapter.Runtime{Net: nw}
	for i := range n {
		p := fmt.Sprintf("dpu-%d", i)
		a.order = append(a.order, p)
		a.fronts[p] = &front{a: a, addr: "front-" + p}
		if i < n-1 {
			nw.Endpoints[p] = map[string]string{"redfish": "redfish-" + p}
		}
	}
	return a
}

// scanned is what a pass must leave: the table after comparing every route with every BlueField's
// redfish service.
func scanned(a *Adapter) map[string]string {
	want := a.rt.Net.Routes()
	for _, p := range a.order {
		up := a.rt.Net.Endpoint(p, "redfish")
		for site, local := range want {
			if up != "" && local == up {
				want[site] = a.fronts[p].addr
			}
		}
	}
	return want
}

// The routes a front takes are those a scan of the whole table per BlueField finds, as the redfish
// adapter adds, moves and removes them.
func TestTakeRoutes(t *testing.T) {
	a := routed(t, 4)
	nw := a.rt.Net
	started := time.Now()
	pass := func(when string, expect map[string]string) {
		t.Helper()
		want := scanned(a)
		a.takeRoutes(maps.All(nw.Routes()), started)
		if got := nw.Routes(); !maps.Equal(got, want) || !maps.Equal(got, expect) {
			t.Fatalf("%s:\n got    %v\n scan   %v\n expect %v", when, got, want, expect)
		}
	}
	pass("no routes yet", map[string]string{})

	// Host names, leases, a name the stack's DHCP gave, and routes that are no front's business.
	nw.Route("bf-0:443", "redfish-dpu-0")
	nw.Route("10.0.0.10:443", "redfish-dpu-0")
	nw.Route("stack-named-0:443", "redfish-dpu-0")
	nw.Route("bf-1:443", "redfish-dpu-1")
	nw.Route("10.0.0.99:443", "redfish-of-a-server")
	nw.Route("bf-3:443", "redfish-dpu-3") // dpu-3's service is not recorded yet
	routes := map[string]string{"bf-0:443": "front-dpu-0", "10.0.0.10:443": "front-dpu-0", "stack-named-0:443": "front-dpu-0",
		"bf-1:443": "front-dpu-1", "10.0.0.99:443": "redfish-of-a-server", "bf-3:443": "redfish-dpu-3"}
	pass("first routes", routes)
	pass("nothing changed", routes)

	// A lease moves: the old address goes, and the redfish adapter re-points the name at itself.
	nw.Unroute("10.0.0.10:443")
	nw.Route("10.0.0.11:443", "redfish-dpu-0")
	nw.Route("bf-0:443", "redfish-dpu-0")
	delete(routes, "10.0.0.10:443")
	routes["10.0.0.11:443"] = "front-dpu-0"
	pass("lease moved", routes)

	// The address one BMC gave up is leased to another.
	nw.Route("10.0.0.11:443", "redfish-dpu-1")
	routes["10.0.0.11:443"] = "front-dpu-1"
	pass("address leased to another BMC", routes)

	// A lease and a name are lost: a pass does not bring them back.
	nw.Unroute("10.0.0.11:443")
	nw.Unroute("stack-named-0:443")
	delete(routes, "10.0.0.11:443")
	delete(routes, "stack-named-0:443")
	pass("routes removed", routes)

	// A redfish service appears after the routes to it.
	nw.Endpoints["dpu-3"] = map[string]string{"redfish": "redfish-dpu-3"}
	routes["bf-3:443"] = "front-dpu-3"
	pass("late redfish service", routes)
	if up := a.fronts["dpu-3"].upstream; up != "redfish-dpu-3" {
		t.Fatalf("dpu-3 forwards to %q", up)
	}
}

// A pass reads each route once, however many BlueFields there are.
func TestTakeRoutesReadsEachRouteOnce(t *testing.T) {
	a := routed(t, 50)
	for _, p := range a.order {
		a.rt.Net.Route(p+":443", "redfish-"+p)
	}
	read := 0
	counted := func(routes iter.Seq2[string, string]) iter.Seq2[string, string] {
		return func(yield func(string, string) bool) {
			for site, local := range routes {
				read++
				if !yield(site, local) {
					return
				}
			}
		}
	}
	a.takeRoutes(counted(maps.All(a.rt.Net.Routes())), time.Now())
	if read != len(a.order) {
		t.Fatalf("a pass over %d routes and %d BlueFields read %d routes", len(a.order), len(a.order), read)
	}
}
