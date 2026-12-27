package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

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
//
// Two files hold the records. bmc-nvram.json has every BMC's. Writing it costs in proportion to the
// site, so a change does not: it appends the changed BMC's whole record to bmc-nvram.journal
// before the call returns, and bmc-nvram.json is rewritten with all changes so far within about a
// second (nvramLoop). The journal's first line names the bmc-nvram.json it goes on from by its
// SHA-256, and a start replays it over that file only: a journal left behind by a crash halfway
// through a rewrite, or by an older dctwin (which reads and writes bmc-nvram.json alone), is
// older than the file beside it and is ignored.

const (
	nvramFile    = "bmc-nvram.json"
	nvramJournal = "bmc-nvram.journal"
)

// nvramJournalMin is the least a journal grows to before the change that got it there rewrites
// bmc-nvram.json itself, without waiting for nvramLoop (which can't run while a virtual clock
// advances). Past it, a journal may grow as large as that file, so the cost per change still does
// not grow with the site.
const nvramJournalMin = 1 << 20

// nvramEvery is the least time between two rewrites by nvramLoop.
const nvramEvery = time.Second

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
	// attributes, KCS privilege, host interface, BIOS settings, boot override), by resource, with
	// no password among them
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

var errNVRAMReplaced = errors.New("the BMC NVRAM files were changed by something else")

var nvramSrc = schema.EventSource{Class: "twin", Principal: "nvram"}

// nvramLine is one line of the journal: the file it goes on from (the first line), or a BMC's
// record, null once the BMC keeps nothing (its last account was deleted).
type nvramLine struct {
	Snapshot string       `json:"snapshot,omitempty"`
	Path     string       `json:"path,omitempty"`
	Record   *nvramRecord `json:"record,omitempty"`
}

// nvramStore is where the records are written; the engine's lock guards it.
type nvramStore struct {
	dir      string
	snapshot string      // SHA-256 of bmc-nvram.json as last written
	file     os.FileInfo // and that file, to tell when something else has replaced it
	size     int64       // bytes in the journal that goes on from it; 0 before the first change
	limit    int64       // the size at which the journal is folded into bmc-nvram.json
	// behind is set when a change could not be written, until bmc-nvram.json is rewritten with
	// it: the journal lacks that change and may end in part of a line
	behind bool
	// stuck is set while bmc-nvram.json can't be rewritten, which is one incident and not one at
	// every try
	stuck bool
}

// readNVRAM reads the records kept in dir, and how many lines of the journal are damaged.
func readNVRAM(dir string) (saved map[string]nvramRecord, damaged int, err error) {
	saved = map[string]nvramRecord{}
	path := filepath.Join(dir, nvramFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return saved, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		return nil, 0, fmt.Errorf("%s: %w", path, err)
	}
	j, err := os.ReadFile(filepath.Join(dir, nvramJournal))
	if errors.Is(err, os.ErrNotExist) {
		return saved, 0, nil
	}
	if err != nil { // the file is still good
		return saved, 1, nil
	}
	for first := true; len(j) > 0; first = false {
		line, rest, whole := bytes.Cut(j, []byte("\n"))
		j = rest
		var l nvramLine
		if json.Unmarshal(line, &l) != nil || (l.Path == "" && l.Snapshot == "") {
			if whole { // else a write cut short, of a change whose call never returned
				damaged++
			}
			if first {
				break // nothing says which file the rest goes on from
			}
			continue
		}
		switch {
		case first && l.Snapshot != fingerprint(b):
			return saved, 0, nil
		case l.Path == "":
		case l.Record == nil:
			delete(saved, l.Path)
		default:
			saved[l.Path] = *l.Record
		}
	}
	return saved, damaged, nil
}

func fingerprint(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// KeepNVRAM puts back the BMC state a previous run on dir kept, and keeps it from now on. Call it
// once the adapters have seeded their BMCs (a captured tree's accounts) and before the engine
// starts. It returns the devices restored.
func (e *Engine) KeepNVRAM(dir string) ([]string, error) {
	saved, damaged, err := readNVRAM(dir)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if damaged > 0 {
		e.nvramIncident(fmt.Sprintf("BMC NVRAM: %d damaged or unreadable part(s) of %s skipped; a BMC they were for keeps what was saved before them (D96)", damaged, nvramJournal))
	}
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
			// an older dctwin kept passwords here; the rewrite below takes them off the disk
			if props = withoutPasswords(props); len(props) > 0 {
				d.State.Patches[res] = props
			}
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
	e.nvram = &nvramStore{dir: dir, behind: true}
	return restored, e.rewriteNVRAM()
}

// nvramRecordOf is what d's BMC keeps now, or nil when it keeps nothing. It reserves the next
// block of log entry ids if d has used up its last. The caller holds e.mu.
func nvramRecordOf(d *model.Device) *nvramRecord {
	if !d.HasBMC() || len(d.State.Accounts) == 0 {
		return nil
	}
	if d.State.LogSeq > d.State.LogKept {
		d.State.LogKept = d.State.LogSeq + logIDBlock
	}
	return &nvramRecord{Serial: d.Identity.Serial, BMCMAC: d.Identity.BMCMAC, Accounts: d.State.Accounts, Lockdown: d.State.Lockdown, Protocols: d.State.Protocols,
		Patches: d.State.Patches, Boot: &d.State.Boot, SecureBoot: &d.State.SecureBoot, Bios: d.State.Bios, BiosPending: d.State.BiosPending, LogSeq: d.State.LogKept}
}

// rewriteNVRAM writes every BMC's record to bmc-nvram.json, which ends the journal: what is in
// it is in the file too. The caller holds e.mu.
func (e *Engine) rewriteNVRAM() error {
	s := e.nvram
	out := map[string]*nvramRecord{}
	for _, d := range e.M.Devices {
		if rec := nvramRecordOf(d); rec != nil {
			out[d.Path] = rec
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, nvramFile)
	// not fsynced here, under the engine's lock: nvramLoop does it
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	// The old journal does not name the new file, so a crash before this ignores it. If it can't
	// be removed the next change can't start a new one, and rewrites the file again.
	_ = os.Remove(filepath.Join(s.dir, nvramJournal))
	s.file, _ = os.Stat(path)
	s.snapshot, s.size, s.behind, s.stuck = fingerprint(b), 0, false, false
	s.limit = max(nvramJournalMin, int64(len(b)))
	return nil
}

// append adds d's record to the journal. It fails if the files aren't as this engine left them (one
// was deleted, or another dctwin runs on the state directory), as the journal would then not be
// read: bmc-nvram.json has to be rewritten.
func (s *nvramStore) append(d *model.Device) error {
	st, err := os.Stat(filepath.Join(s.dir, nvramFile))
	if err != nil {
		return err
	}
	if s.file == nil || !os.SameFile(st, s.file) || st.Size() != s.file.Size() || !st.ModTime().Equal(s.file.ModTime()) {
		return errNVRAMReplaced
	}
	b, err := json.Marshal(nvramLine{Path: d.Path, Record: nvramRecordOf(d)})
	if err != nil {
		return err
	}
	b = append(b, '\n')
	flag := os.O_WRONLY | os.O_APPEND
	if s.size == 0 {
		flag = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		b = append([]byte(`{"snapshot":"`+s.snapshot+"\"}\n"), b...)
	}
	f, err := os.OpenFile(filepath.Join(s.dir, nvramJournal), flag, 0o600)
	if err != nil {
		return err
	}
	if st, err = f.Stat(); err == nil && st.Size() != s.size {
		err = errNVRAMReplaced
	}
	if err == nil {
		_, err = f.Write(b)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		s.size += int64(len(b))
	}
	return err
}

// nvramChanged saves d's record after a change to its kept state, before the call that made the
// change returns; the caller holds e.mu. It is a no-op until KeepNVRAM has run. A write that fails
// is an incident, not the request's failure: the BMC took the change, and nvramLoop or the next
// change to any BMC writes it too.
func (e *Engine) nvramChanged(d *model.Device) {
	s := e.nvram
	if s == nil || !d.HasBMC() {
		return
	}
	if !s.behind {
		err := s.append(d)
		if err == nil {
			if s.size >= s.limit {
				s.limit += s.size // if it fails, not again at every change
				e.foldNVRAM()
			}
			return
		}
		s.behind = true
	}
	if err := e.rewriteNVRAM(); err != nil {
		e.nvramIncident("BMC NVRAM not saved (D96): " + err.Error())
	}
}

// foldNVRAM rewrites bmc-nvram.json with the changes it doesn't have yet, and reports whether it
// did. A failure loses nothing: the journal has the changes, or the incident of the change that
// got into neither file has been raised. The caller holds e.mu.
func (e *Engine) foldNVRAM() bool {
	s := e.nvram
	if s == nil || (s.size == 0 && !s.behind) {
		return false
	}
	err := e.rewriteNVRAM()
	if err != nil && !s.behind && !s.stuck {
		s.stuck = true
		e.nvramIncident(fmt.Sprintf("BMC NVRAM: %s not rewritten, %s keeps the changes (D96): %v", nvramFile, nvramJournal, err))
	}
	return err == nil
}

// nvramLoop keeps bmc-nvram.json close behind the changes while the engine runs: a first change is
// in it within 0.1 s, and a run of them at most once per nvramEvery. A rewrite that takes long (a
// large site on a starved machine) waits 50 times as long before the next, up to 5 s, so that
// rewrites hold the lock for about 2% of the time. The file is then fsynced, outside the lock. So
// an older dctwin started after this one was killed, or this one after the machine lost power,
// misses about the last second of changes, and the last 5 s at worst.
func (e *Engine) nvramLoop() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	var next time.Time
	unsynced := false // reported once: a filesystem may have no fsync at all
	for {
		select {
		case <-e.stop:
			return
		case <-t.C:
		}
		if time.Now().Before(next) {
			continue
		}
		if !e.nvramToFold() {
			continue
		}
		e.mu.Lock()
		s, start := e.nvram, time.Now()
		folded := e.foldNVRAM()
		took := time.Since(start)
		e.mu.Unlock()
		if folded {
			if err := syncNVRAM(s.dir); err != nil && !unsynced {
				unsynced = true
				e.Incident("nvram", "BMC NVRAM not flushed to disk (D96): "+err.Error())
			}
		}
		next = time.Now().Add(min(max(nvramEvery, 50*took), 5*nvramEvery))
	}
}

// nvramToFold reports whether the journal has changes bmc-nvram.json does not. It only reads: this
// is asked ten times a second, and taking the lock for writing would have every tick derive.
func (e *Engine) nvramToFold() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.nvram != nil && (e.nvram.size > 0 || e.nvram.behind)
}

// syncNVRAM makes bmc-nvram.json, and its name in dir, outlive a power loss.
func syncNVRAM(dir string) error {
	f, err := os.Open(filepath.Join(dir, nvramFile))
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil { // not every filesystem can, or needs to, sync a directory
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (e *Engine) nvramIncident(msg string) {
	e.commit(schema.Event{Kind: "twin", Severity: "incident", Source: nvramSrc, Path: e.M.Site, Message: msg})
}
