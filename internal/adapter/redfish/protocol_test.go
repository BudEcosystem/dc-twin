package redfish_test

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter/ipmi"
	rfa "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// asfPing sends RMCP's ASF Presence Ping, what a port probe of UDP 623 sends, and reports
// whether the BMC answered with a Pong.
func asfPing(t *testing.T, addr string) bool {
	t.Helper()
	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ping := []byte{0x06, 0x00, 0xff, 0x06, 0x00, 0x00, 0x11, 0xbe, 0x80, 0x01, 0x00, 0x00}
	if _, err := c.Write(ping); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	return err == nil && n >= 9 && buf[8] == 0x40
}

func protocolEnabled(t *testing.T, a *rfa.Adapter, d *model.Device, path, name string) any {
	t.Helper()
	addr, _, _ := a.BMC(d.Path)
	req, _ := http.NewRequest("GET", "https://"+addr+path, nil)
	req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	p, _ := m[name].(map[string]any)
	return p["ProtocolEnabled"]
}

// IPMI over LAN turned off through Redfish (CNP10-01, D88), as NICo's lockdown does it
// (libredfish enable_ipmi_over_lan: PATCH NetworkProtocol {"IPMI": {"ProtocolEnabled": false}}):
// the BMC stops answering on its IPMI port, the setting outlives a BMC reset, and IPMI answers
// again once turned back on. A Dell iDRAC's attribute does the same.
func TestIPMITurnedOffThroughRedfish(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish", "ipmi"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	a := tw.Adapter("redfish").(*rfa.Adapter)
	ia := tw.Adapter("ipmi").(*ipmi.Adapter)

	d := dev(tw, "site-1/hall-a/c02/server-01") // the generated tree
	const np = "/redfish/v1/Managers/1/NetworkProtocol"
	ep := ia.Endpoint(d.Path)
	if !asfPing(t, ep) || protocolEnabled(t, a, d, np, "IPMI") != true {
		t.Fatalf("IPMI should start on: ping %v, %v", asfPing(t, ep), protocolEnabled(t, a, d, np, "IPMI"))
	}
	if st, _, out := send(t, a, d, "PATCH", np, `{"IPMI": {"ProtocolEnabled": false}}`); st/100 != 2 {
		t.Fatalf("PATCH IPMI off: %d %v", st, out)
	}
	if protocolEnabled(t, a, d, np, "IPMI") != false {
		t.Fatal("NetworkProtocol still shows IPMI on")
	}
	if asfPing(t, ep) {
		t.Fatal("IPMI answered after being turned off")
	}
	var logged bool
	for _, ev := range tw.Engine.Events(0, nil) {
		logged = logged || ev.Path == d.Path && ev.Request != nil && ev.Request.Canonical == "bmc.protocol"
	}
	if !logged {
		t.Error("no bmc.protocol request logged")
	}

	// a BMC reset keeps it off: down, then back
	if st, _, out := send(t, a, d, "POST", "/redfish/v1/Managers/1/Actions/Manager.Reset", `{"ResetType": "GracefulRestart"}`); st/100 != 2 {
		t.Fatalf("Manager.Reset: %d %v", st, out)
	}
	bmcUp := func() bool {
		var up bool
		tw.Engine.Read(func(*model.Model) { up = d.State.BMCUp })
		return up
	}
	for _, want := range []bool{false, true} {
		deadline := time.Now().Add(60 * time.Second)
		for bmcUp() != want {
			if time.Now().After(deadline) {
				t.Fatalf("the BMC never went up=%v", want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if asfPing(t, ep) || protocolEnabled(t, a, d, np, "IPMI") != false {
		t.Fatal("IPMI came back on after a BMC reset")
	}

	// what the BMC refuses: plain HTTP on, HTTPS off
	if st, _, _ := send(t, a, d, "PATCH", np, `{"HTTP": {"ProtocolEnabled": true}}`); st != 400 {
		t.Errorf("HTTP on: %d", st)
	}
	if st, _, _ := send(t, a, d, "PATCH", np, `{"HTTPS": {"ProtocolEnabled": false}}`); st != 400 {
		t.Errorf("HTTPS off: %d", st)
	}
	if st, _, _ := send(t, a, d, "PATCH", np, `{"SSH": {"ProtocolEnabled": false}}`); st/100 != 2 || protocolEnabled(t, a, d, np, "SSH") != false {
		t.Errorf("SSH off: %d", st)
	}

	if st, _, out := send(t, a, d, "PATCH", np, `{"IPMI": {"ProtocolEnabled": true}}`); st/100 != 2 {
		t.Fatalf("PATCH IPMI on: %d %v", st, out)
	}
	if !asfPing(t, ep) || protocolEnabled(t, a, d, np, "IPMI") != true {
		t.Fatal("IPMI did not come back on")
	}

	// a Dell iDRAC: its IPMI over LAN attribute, and its captured NetworkProtocol follows
	dell := dev(tw, "site-1/hall-a/b01/server-01")
	dep := ia.Endpoint(dell.Path)
	const idrac = "/redfish/v1/Managers/iDRAC.Embedded.1"
	if !asfPing(t, dep) {
		t.Fatal("the iDRAC's IPMI should start on")
	}
	if st, _, out := send(t, a, dell, "PATCH", idrac+"/Attributes", `{"Attributes": {"IPMILan.1.Enable": "Disabled"}}`); st/100 != 2 {
		t.Fatalf("iDRAC attribute: %d %v", st, out)
	}
	if asfPing(t, dep) {
		t.Fatal("the iDRAC's IPMI answered after IPMILan.1.Enable Disabled")
	}
	if v := protocolEnabled(t, a, dell, idrac+"/NetworkProtocol", "IPMI"); v != false {
		t.Errorf("the iDRAC's NetworkProtocol IPMI: %v", v)
	}
}
