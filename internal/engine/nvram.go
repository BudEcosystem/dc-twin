package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A BMC's NVRAM (D96). What a stack sets on a BMC that a real BMC keeps in non-volatile storage
// (its user accounts and passwords, lockdown, its network protocols) is kept in the state
// directory, and put back when the twin starts again on that state directory. So are the
// settings it PATCHed on the BMC's resources (NICo's lockdown, KCS privilege and host interface
// on a Supermicro BMC; BIOS settings), which a real BMC keeps across a power cycle. A twin restart is
// then a power cycle of the site, not a factory reset: NICo's rotated BMC passwords still work.
// A record is put back only on the device it was taken from (the same path, serial and BMC MAC),
// so an estate whose seed or profile changed starts from the factory. Sessions, locked-out
// accounts and everything else of a BMC's state start afresh, as after a BMC reboot.

const nvramFile = "bmc-nvram.json"

// logIDBlock is how many log entry ids a save reserves, so that not every entry is a write; a
// restart skips what is left of the block.
const logIDBlock = 64

type nvramRecord struct {
	Serial    string          `json:"serial"`
	BMCMAC    string          `json:"bmcMAC"`
	Accounts  []model.Account `json:"accounts"`
	Lockdown  bool            `json:"lockdown,omitempty"`
	Protocols map[string]bool `json:"protocols,omitempty"`
	// Patches are the settings a stack PATCHed on the BMC's resources (its manager's OEM
	// attributes, KCS privilege, host interface, BIOS settings, boot override), by resource
	Patches map[string]map[string]any `json:"patches,omitempty"`
	// Boot, SecureBoot and the BIOS attributes, applied and staged; absent from a record written
	// before they were kept, which leaves the factory's (D101)
	Boot        *model.BootState `json:"boot,omitempty"`
	SecureBoot  *bool            `json:"secureBoot,omitempty"`
	Bios        map[string]any   `json:"bios,omitempty"`
	BiosPending map[string]any   `json:"biosPending,omitempty"`
	// LogSeq is a log entry id no entry has passed (DeviceState.LogKept): the next run numbers
	// its entries after it (D110)
	LogSeq int `json:"logSeq,omitempty"`
}

var nvramSrc = schema.EventSource{Class: "twin", Principal: "nvram"}

// KeepNVRAM puts back the BMC state a previous run on dir kept, and keeps it from now on. Call it
// once the adapters have seeded their BMCs (a captured tree's accounts) and before the engine
// starts. It returns the devices restored.
func (e *Engine) KeepNVRAM(dir string) ([]string, error) {
	path := filepath.Join(dir, nvramFile)
	saved := map[string]nvramRecord{}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &saved); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var restored []string
	for p, rec := range saved {
		d := e.M.DeviceBy[p]
		if d == nil || !d.HasBMC() || d.Identity.Serial != rec.Serial || d.Identity.BMCMAC != rec.BMCMAC || len(rec.Accounts) == 0 {
			continue
		}
		accts := make([]model.Account, len(rec.Accounts))
		copy(accts, rec.Accounts)
		for i := range accts {
			accts[i].Locked = false
		}
		d.State.Accounts = accts
		// empty, not nil: a login adds to it (T19)
		d.State.Sessions = map[string]model.Session{}
		d.State.Lockdown = rec.Lockdown
		if len(rec.Protocols) > 0 {
			d.State.Protocols = map[string]bool{}
			for k, v := range rec.Protocols {
				d.State.Protocols[k] = v
			}
		}
		d.State.Patches = map[string]map[string]any{}
		for res, props := range rec.Patches {
			d.State.Patches[res] = props
		}
		if rec.Boot != nil {
			d.State.Boot = *rec.Boot
		}
		if rec.SecureBoot != nil {
			d.State.SecureBoot = *rec.SecureBoot
		}
		if rec.Bios != nil {
			d.State.Bios = rec.Bios
		}
		if rec.BiosPending != nil {
			d.State.BiosPending = rec.BiosPending
		}
		// entries logged since the start are numbered after the previous run's too
		for i := range d.State.Log {
			d.State.Log[i].ID += rec.LogSeq
		}
		d.State.LogSeq += rec.LogSeq
		d.State.LogKept = rec.LogSeq
		restored = append(restored, p)
		e.stateEvent(p, "nvram", nil, "restored", nvramSrc, 0, "")
	}
	sort.Strings(restored)
	e.nvramPath = path
	return restored, e.saveNVRAMLocked()
}

// saveNVRAMLocked writes every BMC's kept state; the caller holds e.mu. It is a no-op until
// KeepNVRAM has run. A write that fails is an incident, not the request's failure: the BMC took
// the change.
func (e *Engine) saveNVRAMLocked() error {
	if e.nvramPath == "" {
		return nil
	}
	out := map[string]nvramRecord{}
	for _, d := range e.M.Devices {
		if !d.HasBMC() || len(d.State.Accounts) == 0 {
			continue
		}
		accts := make([]model.Account, len(d.State.Accounts))
		copy(accts, d.State.Accounts)
		var prot map[string]bool
		if len(d.State.Protocols) > 0 {
			prot = map[string]bool{}
			for k, v := range d.State.Protocols {
				prot[k] = v
			}
		}
		if d.State.LogSeq > d.State.LogKept {
			d.State.LogKept = d.State.LogSeq + logIDBlock
		}
		boot, secureBoot := d.State.Boot, d.State.SecureBoot
		out[d.Path] = nvramRecord{Serial: d.Identity.Serial, BMCMAC: d.Identity.BMCMAC, Accounts: accts, Lockdown: d.State.Lockdown, Protocols: prot,
			Patches: d.State.Patches, Boot: &boot, SecureBoot: &secureBoot, Bios: d.State.Bios, BiosPending: d.State.BiosPending, LogSeq: d.State.LogKept}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	tmp := e.nvramPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, e.nvramPath)
}

// nvramChanged saves after a change to kept state; the caller holds e.mu.
func (e *Engine) nvramChanged() {
	if err := e.saveNVRAMLocked(); err != nil {
		e.commit(schema.Event{Kind: "twin", Severity: "incident", Source: nvramSrc, Path: e.M.Site, Message: "BMC NVRAM not saved (D96): " + err.Error()})
	}
}
