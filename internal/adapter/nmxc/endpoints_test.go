package nmxc

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/model"
)

// traysOf is an adapter with n switch trays that serve nothing: enough for the endpoints file,
// which so needs no protoset to test.
func traysOf(t *testing.T, n int) *Adapter {
	t.Helper()
	nw, err := netsim.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	a := &Adapter{rt: &adapter.Runtime{Net: nw, StateDir: t.TempDir()}, kickC: make(chan struct{}, 1)}
	d := &domain{shape: &shape{dom: &model.Domain{Path: "site-1/nvlink"}, uuid: "u"}, a: a}
	for i := range n {
		dev := &model.Device{Path: fmt.Sprintf("site-1/switch-tray-%03d", i)}
		a.servers = append(a.servers, &trayServer{a: a, d: d, dev: dev, addr: "127.0.0.1:1"})
	}
	return a
}

// A lease burst (a hall's BMCs coming up) writes the endpoints file once, at the flush after it,
// with every address.
func TestALeaseBurstWritesTheEndpointsFileOnce(t *testing.T) {
	a := traysOf(t, 9)
	for i, s := range a.servers {
		s.setSite(fmt.Sprintf("10.0.0.%d", 1+i))
	}
	if _, err := ReadEndpoints(a.rt.StateDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("written before the flush (%v)", err)
	}
	select {
	case <-a.kickC:
	default:
		t.Fatal("no flush asked for")
	}
	a.flush(nil)
	eps, err := ReadEndpoints(a.rt.StateDir)
	if err != nil || len(eps) != len(a.servers) {
		t.Fatalf("%d endpoints, %v", len(eps), err)
	}
	for i, e := range eps {
		if want := fmt.Sprintf("https://10.0.0.%d:%d", 1+i, Port); e.SiteURL != want {
			t.Errorf("%s at %q, want %q", e.Device, e.SiteURL, want)
		}
	}
}

// A client that reads the endpoints file while it is written gets a whole one.
func TestTheEndpointsFileIsNeverReadHalfWritten(t *testing.T) {
	a := traysOf(t, 300)
	if err := a.writeEndpoints(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		var err error
		for range 300 {
			err = errors.Join(err, a.writeEndpoints())
		}
		done <- err
	}()
	for reads := 0; ; reads++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if reads == 0 {
				t.Fatal("not read while it was written")
			}
			return
		default:
		}
		if eps, err := ReadEndpoints(a.rt.StateDir); err != nil || len(eps) != len(a.servers) {
			t.Fatalf("read %d: %d of %d endpoints: %v", reads, len(eps), len(a.servers), err)
		}
	}
}
