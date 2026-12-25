package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// A BMC keeps what a stack set on it across a twin restart on the same state directory (D96):
// NICo's rotated root password still logs in, lockdown and IPMI stay as set, sessions do not
// survive; a device whose identity changed starts from the factory.
func TestBMCNVRAMSurvivesATwinRestart(t *testing.T) {
	dir := t.TempDir()
	first := virtualNVL(t)
	if r, err := first.KeepNVRAM(dir); err != nil || len(r) != 0 {
		t.Fatalf("first run restored %v, %v; want nothing", r, err)
	}
	d := first.M.DeviceBy[tray7]
	user, factory := d.Identity.BMCUser, d.Identity.BMCPassword
	if _, err := first.CreateSession(Request{Path: tray7, Canonical: "session.create", Source: stack}, user, factory); err != nil {
		t.Fatal(err)
	}
	if err := first.UpdateAccount(Request{Path: tray7, Canonical: "account.password", Source: stack}, user, map[string]any{"Password": "site-wide-1"}); err != nil {
		t.Fatal(err)
	}
	if err := first.Patch(Request{Path: tray7, Canonical: "lockdown.set", Source: stack}, "/redfish/v1/Managers/1/Oem/Supermicro/SysLockdown", map[string]any{"SysLockdownEnabled": true}); err != nil {
		t.Fatal(err)
	}
	if err := first.SetFlag(Request{Path: tray7, Canonical: "lockdown.set", Source: stack}, "lockdown", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, nvramFile)); err != nil {
		t.Fatal(err)
	}

	second := virtualNVL(t) // the restart: the model rebuilt from the estate, at factory state
	d2 := second.M.DeviceBy[tray7]
	if _, ok := second.Authenticate(d2, user, "site-wide-1"); ok {
		t.Fatal("before the restore the rebuilt BMC already knows the rotated password")
	}
	r, err := second.KeepNVRAM(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range r {
		found = found || p == tray7
	}
	if !found {
		t.Fatalf("restored %v; want %s among them", r, tray7)
	}
	if _, ok := second.Authenticate(d2, user, "site-wide-1"); !ok {
		t.Fatal("after the restart NICo's rotated password does not log in")
	}
	if _, ok := second.Authenticate(d2, user, factory); ok {
		t.Fatal("after the restart the factory password still logs in")
	}
	if !d2.State.Lockdown {
		t.Fatal("lockdown was not kept")
	}
	if len(d2.State.Sessions) != 0 {
		t.Fatalf("sessions survived the restart: %v", d2.State.Sessions)
	}
	if got := d2.State.Patches["/redfish/v1/Managers/1/Oem/Supermicro/SysLockdown"]; got == nil || got["SysLockdownEnabled"] != true {
		t.Fatalf("a PATCHed BMC setting was not kept: %v", d2.State.Patches)
	}
	// a login after the restart opens a session (T19: a nil session map dropped the connection)
	s, err := second.CreateSession(Request{Path: tray7, Canonical: "session.create", Source: stack}, user, "site-wide-1")
	if err != nil {
		t.Fatalf("a login after the restart: %v", err)
	}
	if got, ok := second.SessionByToken(d2, s.Token); !ok || got.ID != s.ID {
		t.Fatal("the session's token does not authenticate")
	}
	if err := second.DeleteSession(Request{Path: tray7, Canonical: "session.delete", Source: stack}, s.ID); err != nil {
		t.Fatalf("logout: %v", err)
	}

	// another estate (a new seed) gives the tray another serial: it starts from the factory
	third := virtualNVL(t)
	d3 := third.M.DeviceBy[tray7]
	d3.Identity.Serial = "OTHER"
	if _, err := third.KeepNVRAM(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := third.Authenticate(d3, user, factory); !ok {
		t.Fatal("a device with another identity took the kept accounts")
	}
}

// BIOS settings, Secure Boot and the boot override and order are kept too (D101), and log ids go on
// after the previous run's (D110); a record written before they were kept leaves the factory's.
func TestBMCNVRAMKeepsHostSettingsAndLogIDs(t *testing.T) {
	dir := t.TempDir()
	first := virtualNVL(t)
	if _, err := first.KeepNVRAM(dir); err != nil {
		t.Fatal(err)
	}
	d := first.M.DeviceBy[tray7]
	req := Request{Path: tray7, Canonical: "bios.set", Source: stack}
	if err := first.SetBiosPending(req, map[string]any{"SRIOV": "Enabled"}); err != nil {
		t.Fatal(err)
	}
	if err := first.Power(Request{Path: tray7, Canonical: "power.restart", Source: stack}); err != nil {
		t.Fatal(err)
	}
	first.Advance(10 * time.Minute)
	if err := first.SetBiosPending(req, map[string]any{"Staged": "yes"}); err != nil {
		t.Fatal(err)
	}
	secure := !d.State.SecureBoot
	if err := first.SetFlag(Request{Path: tray7, Canonical: "secureboot.set", Source: stack}, "secureBoot", secure); err != nil {
		t.Fatal(err)
	}
	target, enabled := "Pxe", "Continuous"
	if err := first.SetBoot(Request{Path: tray7, Canonical: "boot.override", Source: stack}, BootPatch{Target: &target, Enabled: &enabled, Order: []string{"Hdd", "Pxe"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < logIDBlock+5; i++ { // past one reserved block
		first.PowerOnFailed(tray7, 0)
	}
	last := d.State.Log[len(d.State.Log)-1].ID

	second := virtualNVL(t)
	d2 := second.M.DeviceBy[tray7]
	second.PowerOnFailed(tray7, 0) // logged before the restore: numbered after the last run's too
	if _, err := second.KeepNVRAM(dir); err != nil {
		t.Fatal(err)
	}
	second.PowerOnFailed(tray7, 0)
	if l := d2.State.Log; len(l) != 2 || l[0].ID <= last || l[1].ID <= l[0].ID {
		t.Fatalf("log ids after the restart: %+v; want them past %d", l, last)
	}
	if d2.State.Bios["SRIOV"] != "Enabled" || d2.State.BiosPending["Staged"] != "yes" || d2.State.SecureBoot != secure {
		t.Fatalf("bios %v, pending %v, secure boot %v", d2.State.Bios, d2.State.BiosPending, d2.State.SecureBoot)
	}
	if b := d2.State.Boot; b.OverrideTarget != "Pxe" || b.OverrideEnabled != "Continuous" || len(b.Order) != 2 || b.Order[0] != "Hdd" {
		t.Fatalf("boot settings: %+v", b)
	}

	// an older record
	path := filepath.Join(dir, nvramFile)
	var recs map[string]map[string]any
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &recs); err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		for _, k := range []string{"boot", "secureBoot", "bios", "biosPending", "logSeq"} {
			delete(r, k)
		}
	}
	b, _ = json.Marshal(recs)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	third := virtualNVL(t)
	d3 := third.M.DeviceBy[tray7]
	want := d3.State.Boot
	if _, err := third.KeepNVRAM(dir); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d3.State.Boot, want) || d3.State.SecureBoot == secure || d3.State.Bios == nil || d3.State.BiosPending == nil {
		t.Fatalf("an older record changed the factory state: %+v", d3.State.Boot)
	}
}
