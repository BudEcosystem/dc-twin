package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/stmcginnis/gofish"
)

// bmc is a tray's Redfish service: one system and one leak detector.
type bmc struct {
	mu     sync.Mutex
	cut    bool // it drops every connection, as generic/bmc/unreachable does
	leak   string
	resets []string
}

func (b *bmc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cut {
		panic(http.ErrAbortHandler)
	}
	const system, chassis = "/redfish/v1/Systems/System_0", "/redfish/v1/Chassis/Chassis_0"
	const detectors = chassis + "/ThermalSubsystem/LeakDetection/LeakDetectors"
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/redfish/v1/":
		io.WriteString(w, `{"@odata.id":"/redfish/v1/","Systems":{"@odata.id":"/redfish/v1/Systems"},"Chassis":{"@odata.id":"/redfish/v1/Chassis"}}`)
	case "/redfish/v1/Systems":
		fmt.Fprintf(w, `{"Members":[{"@odata.id":%q}]}`, system)
	case "/redfish/v1/Chassis":
		fmt.Fprintf(w, `{"Members":[{"@odata.id":%q}]}`, chassis)
	case system:
		fmt.Fprintf(w, `{"@odata.id":%q,"Id":"System_0","PowerState":"On","Actions":{"#ComputerSystem.Reset":{"target":%q}}}`, system, system+"/Reset")
	case chassis:
		fmt.Fprintf(w, `{"@odata.id":%q,"Id":"Chassis_0"}`, chassis)
	case detectors:
		fmt.Fprintf(w, `{"Members":[{"@odata.id":%q}]}`, detectors+"/0")
	case detectors + "/0":
		fmt.Fprintf(w, `{"DetectorState":%q}`, b.leak)
	case system + "/Reset":
		body, _ := io.ReadAll(r.Body)
		b.resets = append(b.resets, string(body))
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// rack is a stack that has ingested n trays of one rack, at rising addresses.
func rack(t *testing.T, mutant string, n int) (*stack, []*Machine, []*bmc) {
	t.Helper()
	s := &stack{machines: map[string]*Machine{}, alerts: map[string]*Alert{}, log: log.New(io.Discard, "", 0), mut: mutants{mutant: true}}
	var ms []*Machine
	var bs []*bmc
	for i := range n {
		b := &bmc{leak: "OK"}
		srv := httptest.NewUnstartedServer(b)
		srv.Config.ErrorLog = s.log
		srv.Start()
		t.Cleanup(srv.Close)
		c, err := gofish.Connect(gofish.ClientConfig{Endpoint: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		m := &Machine{Serial: fmt.Sprintf("tray-%d", i), BMCIP: fmt.Sprintf("10.30.0.%d", 11+i), Type: "gb300-tray", Rack: "a03",
			Power: "On", Leak: "NoLeak", Handling: "None", client: c}
		s.machines[m.Serial] = m
		ms, bs = append(ms, m), append(bs, b)
	}
	return s, ms, bs
}

func resetCounts(bs []*bmc) []int {
	var n []int
	for _, b := range bs {
		b.mu.Lock()
		n = append(n, len(b.resets))
		b.mu.Unlock()
	}
	return n
}

// The defect must reach a tray whichever BMC a scenario has cut off: with nothing reset, the
// critic would pass the faulty stack.
func TestWrongTrayGoesPastACutOffBMC(t *testing.T) {
	for _, tc := range []struct {
		name    string
		leaking int
		cut     []int
		want    []int
	}{
		{"every BMC answers", 1, nil, []int{0, 1, 1, 0}},
		{"the next is cut off", 1, []int{2}, []int{0, 1, 0, 1}},
		{"the next two are cut off", 1, []int{2, 3}, []int{1, 1, 0, 0}},
		{"the last leaks and the first is cut off", 3, []int{0}, []int{0, 1, 0, 1}},
		{"no other answers", 1, []int{0, 2, 3}, []int{0, 1, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ms, bs := rack(t, "wrong-tray", 4)
			for _, i := range tc.cut {
				bs[i].cut = true
			}
			bs[tc.leaking].leak = "Critical"
			s.checkMachine(ms[tc.leaking])
			if got := resetCounts(bs); !slices.Equal(got, tc.want) {
				t.Errorf("resets per tray %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRackLeakPowerOffGoesPastACutOffBMC(t *testing.T) {
	s, _, bs := rack(t, "rack-leak-poweroff", 3)
	bs[0].cut = true
	s.rackLeakPowerOff("a03")
	if got := resetCounts(bs); !slices.Equal(got, []int{0, 1, 0}) {
		t.Errorf("resets per tray %v, want only the second", got)
	}
}
