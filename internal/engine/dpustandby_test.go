package engine

import (
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
)

// A DPU on its host's standby power (D103) keeps running when the host powers off, and goes off
// only when the host loses input power; without dpuStandby it goes off with the host.
func TestDPUOnStandbyOutlivesItsHostsPowerOff(t *testing.T) {
	e, host, dpu := standbyRig(t, true)
	e.mu.Lock()
	e.powerOff(host, behaviourSrc, 0, false, nil)
	e.mu.Unlock()
	if host.State.Power != model.Off || dpu.State.Power != model.On {
		t.Fatalf("host %s, dpu %s: the DPU on standby should stay on", host.State.Power, dpu.State.Power)
	}
	e.mu.Lock()
	e.loseAC(host, 0)
	e.mu.Unlock()
	if dpu.State.Power != model.Off {
		t.Fatalf("dpu %s after the host lost input power", dpu.State.Power)
	}

	e, host, dpu = standbyRig(t, false)
	e.mu.Lock()
	e.powerOff(host, behaviourSrc, 0, false, nil)
	e.mu.Unlock()
	if dpu.State.Power != model.Off {
		t.Fatalf("dpu %s: without dpuStandby the DPU goes off with its host", dpu.State.Power)
	}
}

// standbyRig is the NCP validation estate (no adapters, so power is the engine's own), its first HGX host and that host's BlueField,
// the host's profile copied with dpuStandby set as asked.
func standbyRig(t *testing.T, standby bool) (*Engine, *model.Device, *model.Device) {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../examples/estates/dsx-ncp-hgx.yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: "x86_64", AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	host := e.M.DeviceBy["site-1/hall-a/a01/server-01"]
	if host == nil {
		t.Fatal("no a01/server-01")
	}
	p := *host.Profile
	p.Spec.Behaviours = map[string]map[string]any{}
	for k, v := range host.Profile.Spec.Behaviours {
		m := map[string]any{}
		for kk, vv := range v {
			m[kk] = vv
		}
		p.Spec.Behaviours[k] = m
	}
	p.Spec.Behaviours["power"]["dpuStandby"] = standby
	host.Profile = &p
	var dpu *model.Device
	for _, ch := range host.Children {
		if ch.BaseClass == "dpu" {
			dpu = ch
		}
	}
	if dpu == nil || host.State.Power != model.On || dpu.State.Power != model.On {
		t.Fatalf("rig: dpu %v, host on %v", dpu != nil, host.State.Power)
	}
	return e, host, dpu
}
