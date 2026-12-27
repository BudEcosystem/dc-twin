package redfish_test

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	rfa "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// openStream opens a BMC's event stream, or returns nil if its dialect has none.
func openStream(t *testing.T, a *rfa.Adapter, d *model.Device) io.ReadCloser {
	t.Helper()
	es, _ := a.Get(d.Path, "/redfish/v1/EventService")
	uri, _ := es["ServerSentEventUri"].(string)
	if uri == "" {
		return nil
	}
	addr, _, _ := a.BMC(d.Path)
	req, _ := http.NewRequest("GET", "https://"+addr+uri, nil)
	req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != 200 {
		t.Fatalf("%s: event stream answered %s", d.Path, resp.Status)
	}
	return resp.Body
}

// An open event stream ends when the estate goes down, and as a finished response:
// a stream only cut at the end of the shutdown's grace reads as an error, not as EOF. The BMCs'
// ports are free then: an apply brings the next estate up on them.
func TestEventStreamsEndWhenTheEstateGoesDown(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// away from the default ports, which another package's test may take as soon as they are free
	est.Spec.Adapters.Network.BasePort = 30500
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	a := tw.Adapter("redfish").(*rfa.Adapter)
	var streams []io.ReadCloser
	var addrs []string
	for _, d := range tw.Engine.M.Devices {
		addr, _, ok := a.BMC(d.Path)
		if !ok {
			continue
		}
		addrs = append(addrs, addr)
		if len(streams) < 8 {
			if s := openStream(t, a, d); s != nil {
				streams = append(streams, s)
			}
		}
	}
	if len(streams) < 2 {
		t.Fatalf("%d event streams open, want at least 2", len(streams))
	}
	tw.Down()
	for _, s := range streams {
		end := make(chan error, 1)
		go func() { _, err := io.Copy(io.Discard, s); end <- err }()
		select {
		case err := <-end:
			if err != nil {
				t.Errorf("an event stream was cut, not ended: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("an event stream outlived the estate")
		}
	}
	for _, addr := range addrs {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("a BMC's port is not free after the estate went down: %v", err)
			continue
		}
		l.Close()
	}
}
