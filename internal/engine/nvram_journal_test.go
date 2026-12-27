package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// keptNow is what the whole of bmc-nvram.json held after every change before the journal: every
// BMC's record, taken from the model.
func keptNow(e *Engine) map[string]nvramRecord {
	out := map[string]nvramRecord{}
	for _, d := range e.M.Devices {
		if !d.HasBMC() || len(d.State.Accounts) == 0 {
			continue
		}
		boot, secure := d.State.Boot, d.State.SecureBoot
		out[d.Path] = nvramRecord{Serial: d.Identity.Serial, BMCMAC: d.Identity.BMCMAC, Accounts: d.State.Accounts, Lockdown: d.State.Lockdown,
			Protocols: d.State.Protocols, Patches: d.State.Patches, Boot: &boot, SecureBoot: &secure, Bios: d.State.Bios, BiosPending: d.State.BiosPending, LogSeq: d.State.LogKept}
	}
	return out
}

func sameRecords(t *testing.T, when, dir string, want map[string]nvramRecord) {
	t.Helper()
	got, damaged, err := readNVRAM(dir)
	if err != nil || damaged != 0 {
		t.Fatalf("%s: %d damaged, %v", when, damaged, err)
	}
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if !bytes.Equal(g, w) {
		t.Fatalf("%s: the state directory does not hold what the BMCs keep", when)
	}
}

func keep(t *testing.T, e *Engine, dir string) *Engine {
	t.Helper()
	if _, err := e.KeepNVRAM(dir); err != nil {
		t.Fatal(err)
	}
	return e
}

func setPassword(t *testing.T, e *Engine, path, pw string) {
	t.Helper()
	d := e.M.DeviceBy[path]
	if err := e.UpdateAccount(Request{Path: path, Canonical: "account.password", Source: stack}, d.Identity.BMCUser, map[string]any{"Password": pw}); err != nil {
		t.Fatal(err)
	}
}

func hasPassword(e *Engine, path, pw string) bool {
	d := e.M.DeviceBy[path]
	_, ok := e.Authenticate(d, d.Identity.BMCUser, pw)
	return ok
}

func bmcsWithAccounts(e *Engine) []*model.Device {
	var out []*model.Device
	for _, d := range e.M.Devices {
		if d.HasBMC() && len(d.State.Accounts) > 0 {
			out = append(out, d)
		}
	}
	return out
}

func nvramIncidents(e *Engine) (n int) {
	for _, ev := range e.Incidents() {
		if ev.Source.Principal == "nvram" {
			n++
		}
	}
	return n
}

func readFile(t *testing.T, elem ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, b []byte, elem ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(elem...), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// After every change of any kind, a crash there and then leaves on disk what rewriting every
// BMC's record at each change left (D96, D101, D110).
func TestBMCNVRAMJournalHoldsWhatAFullRewriteDid(t *testing.T) {
	dir := t.TempDir()
	e := virtualNVL(t)
	keep(t, e, dir)
	bmcs := bmcsWithAccounts(e)
	rng := rand.New(rand.NewSource(1))
	kinds := map[string]func(d *model.Device, i int) error{
		"password": func(d *model.Device, i int) error {
			if len(d.State.Accounts) == 0 {
				return nil
			}
			return e.UpdateAccount(Request{Path: d.Path, Source: stack}, d.State.Accounts[0].ID, map[string]any{"Password": fmt.Sprint("p<&>\n", i)})
		},
		"create": func(d *model.Device, i int) error {
			_, err := e.CreateAccount(Request{Path: d.Path, Source: stack}, fmt.Sprint("u", i), "x", "")
			return err
		},
		"delete": func(d *model.Device, i int) error { // down to none, when nothing is kept
			if len(d.State.Accounts) == 0 {
				return nil
			}
			return e.DeleteAccount(Request{Path: d.Path, Source: stack}, d.State.Accounts[0].ID)
		},
		"boot": func(d *model.Device, i int) error {
			on, target := "Once", "Pxe"
			return e.SetBoot(Request{Path: d.Path, Source: stack}, BootPatch{Enabled: &on, Target: &target, Order: []string{fmt.Sprint(i)}})
		},
		"bios": func(d *model.Device, i int) error {
			return e.SetBiosPending(Request{Path: d.Path, Source: stack}, map[string]any{"A": i})
		},
		"bios reset": func(d *model.Device, i int) error { return e.ResetBios(Request{Path: d.Path, Source: stack}) },
		"bios clear": func(d *model.Device, i int) error { return e.ClearBiosPending(Request{Path: d.Path, Source: stack}) },
		"flag": func(d *model.Device, i int) error {
			return e.SetFlag(Request{Path: d.Path, Source: stack}, "lockdown", i%2 == 0)
		},
		"secureboot": func(d *model.Device, i int) error {
			return e.SetFlag(Request{Path: d.Path, Source: stack}, "secureBoot", i%2 == 0)
		},
		"protocol": func(d *model.Device, i int) error {
			return e.SetProtocol(Request{Path: d.Path, Source: stack}, "SSH", i%2 == 0)
		},
		"patch": func(d *model.Device, i int) error {
			return e.Patch(Request{Path: d.Path, Source: stack}, "/redfish/v1/Managers/1", map[string]any{"Oem": map[string]any{"K": i}})
		},
		"log": func(d *model.Device, i int) error { e.PowerOnFailed(d.Path, 0); return nil },
		"power": func(d *model.Device, i int) error {
			_ = e.Power(Request{Path: d.Path, Canonical: "power.restart", Source: stack})
			e.Advance(5 * time.Minute)
			return nil
		},
	}
	var names []string
	for k := range kinds {
		names = append(names, k)
	}
	sort.Strings(names) // a map's order is random; the sequence is not
	for i := 0; i < 200; i++ {
		k, d := names[rng.Intn(len(names))], bmcs[rng.Intn(len(bmcs))]
		if err := kinds[k](d, i); err != nil {
			t.Fatalf("%s on %s: %v", k, d.Path, err)
		}
		sameRecords(t, fmt.Sprintf("change %d, %s on %s", i, k, d.Path), dir, keptNow(e))
	}
	for _, name := range []string{nvramFile, nvramJournal} { // they hold passwords
		if st, err := os.Stat(filepath.Join(dir, name)); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v, %v; want mode 0600", name, st, err)
		}
	}
	// a stop leaves it all in the one file an older dctwin reads
	want := keptNow(e)
	e.Stop()
	if _, err := os.Stat(filepath.Join(dir, nvramJournal)); !os.IsNotExist(err) {
		t.Fatalf("the journal is still there after the stop: %v", err)
	}
	var one map[string]nvramRecord
	if err := json.Unmarshal(readFile(t, dir, nvramFile), &one); err != nil || len(one) != len(want) {
		t.Fatalf("%s holds %d of %d records after the stop: %v", nvramFile, len(one), len(want), err)
	}
	sameRecords(t, "after the stop", dir, want)
}

// A change writes its own BMC's record and no other's; every BMC's is written again only once as
// many bytes of changes have gone to the journal.
func TestBMCNVRAMChangeWritesOneRecord(t *testing.T) {
	dir := t.TempDir()
	e := virtualNVL(t)
	keep(t, e, dir)
	bmcs := bmcsWithAccounts(e)
	path, journal := filepath.Join(dir, nvramFile), filepath.Join(dir, nvramJournal)
	stat := func(p string) os.FileInfo { st, _ := os.Stat(p); return st }
	file, rewrites, appended, before := stat(path), 0, int64(0), int64(0)
	const changes = 6000
	for i := 0; i < changes; i++ {
		d := bmcs[i%len(bmcs)]
		setPassword(t, e, d.Path, fmt.Sprint("p", i))
		if now := stat(path); !os.SameFile(file, now) {
			file, before = now, 0
			rewrites++
			sameRecords(t, "after a rewrite", dir, keptNow(e))
			continue
		}
		size := stat(journal).Size()
		one, _ := json.Marshal(nvramLine{Path: d.Path, Record: nvramRecordOf(d)})
		grew := size - before
		if most := int64(len(one)) + 1 + 100; grew > most { // the first line of a journal is 80 bytes
			t.Fatalf("change %d wrote %d bytes; one record is %d", i, grew, len(one))
		}
		appended, before = appended+grew, size
	}
	if most := int(appended/nvramJournalMin) + 1; rewrites == 0 || rewrites > most {
		t.Fatalf("%s rewritten %d times for %d changes (%d bytes); want 1 to %d", nvramFile, rewrites, changes, appended, most)
	}
	if n := nvramIncidents(e); n != 0 {
		t.Fatalf("%d incidents", n)
	}
}

// A crash at each step of a rewrite, and a journal damaged in each way, still restore every change
// whose call had returned (or all but the damaged one).
func TestBMCNVRAMAfterACrash(t *testing.T) {
	src := t.TempDir()
	first := virtualNVL(t)
	bmcs := bmcsWithAccounts(first)
	a, b := bmcs[0].Path, bmcs[1].Path
	keep(t, first, src)
	setPassword(t, first, a, "a-1")
	setPassword(t, first, b, "b-1")
	oldFile, oldJournal := readFile(t, src, nvramFile), readFile(t, src, nvramJournal)
	setPassword(t, first, a, "a-2")
	journal := readFile(t, src, nvramJournal)
	want := keptNow(first)
	first.mu.Lock()
	if err := first.rewriteNVRAM(); err != nil {
		t.Fatal(err)
	}
	first.mu.Unlock()
	newFile := readFile(t, src, nvramFile)
	setPassword(t, first, a, "a-3")
	nextJournal := readFile(t, src, nvramJournal)
	lines := bytes.SplitAfter(journal, []byte("\n")) // the first line, a-1, b-1, a-2, ""

	for _, c := range []struct {
		name          string
		file, journal []byte
		tmp           []byte
		a, b          string
		incidents     int
	}{
		{name: "before the rewrite", file: oldFile, journal: journal, a: "a-2", b: "b-1"},
		{name: "the new file half written", file: oldFile, journal: journal, tmp: newFile[:len(newFile)/2], a: "a-2", b: "b-1"},
		{name: "the new file not yet in place", file: oldFile, journal: journal, tmp: newFile, a: "a-2", b: "b-1"},
		// the file has a-2; the journal beside it stops at a-1
		{name: "the old journal not yet removed", file: newFile, journal: oldJournal, a: "a-2", b: "b-1"},
		{name: "the rewrite done", file: newFile, a: "a-2", b: "b-1"},
		{name: "the next journal empty", file: newFile, journal: []byte{}, a: "a-2", b: "b-1"},
		{name: "the next journal's first line cut", file: newFile, journal: nextJournal[:30], a: "a-2", b: "b-1"},
		{name: "the next journal's first record cut", file: newFile, journal: nextJournal[:len(nextJournal)-20], a: "a-2", b: "b-1"},
		{name: "the next journal", file: newFile, journal: nextJournal, a: "a-3", b: "b-1"},
		{name: "the last line cut", file: oldFile, journal: journal[:len(journal)-20], a: "a-1", b: "b-1"},
		{name: "a damaged record", file: oldFile, journal: bytes.Join([][]byte{lines[0], lines[1], []byte("\x00\x00{\n"), lines[3]}, nil), a: "a-2", b: "", incidents: 1},
		{name: "a damaged first line", file: oldFile, journal: append([]byte("?\n"), journal[len(lines[0]):]...), incidents: 1},
		// removing the file is a factory reset, whatever journal is left
		{name: "the file deleted", journal: journal},
	} {
		dir := t.TempDir()
		if c.file != nil {
			writeFile(t, c.file, dir, nvramFile)
		}
		if c.journal != nil {
			writeFile(t, c.journal, dir, nvramJournal)
		}
		if c.tmp != nil {
			writeFile(t, c.tmp, dir, nvramFile+".tmp")
		}
		e := keep(t, virtualNVL(t), dir)
		for path, pw := range map[string]string{a: c.a, b: c.b} {
			if pw == "" {
				pw = e.M.DeviceBy[path].Identity.BMCPassword
			}
			if !hasPassword(e, path, pw) {
				t.Errorf("%s: %s is not on %s", c.name, path, pw)
			}
		}
		if n := nvramIncidents(e); n != c.incidents {
			t.Errorf("%s: %d incidents, want %d", c.name, n, c.incidents)
		}
		// and the next run goes on from there
		setPassword(t, e, b, "b-9")
		sameRecords(t, c.name+", then a change", dir, keptNow(e))
	}
	if len(want) != len(bmcs) {
		t.Fatalf("%d records of %d BMCs", len(want), len(bmcs))
	}
}

// Log entry ids don't repeat after a crash at any entry, a rewrite of the file among them: the
// block an id is from is on disk before the entry can be read (D110).
func TestBMCLogIDsDoNotRepeatAfterACrash(t *testing.T) {
	dir := t.TempDir()
	e := keep(t, virtualNVL(t), dir)
	d := e.M.DeviceBy[tray7]
	check := func(i int) {
		t.Helper()
		last := d.State.Log[len(d.State.Log)-1].ID
		saved, _, err := readNVRAM(dir) // the state directory as a crash now leaves it
		if err != nil || saved[tray7].LogSeq < last {
			t.Fatalf("entry %d has id %d, and only ids up to %d are reserved on disk (%v)", i, last, saved[tray7].LogSeq, err)
		}
	}
	for i := 0; i < 3*logIDBlock; i++ {
		if i%50 == 49 {
			e.nvram.limit = 1 // the next save rewrites the file
		}
		e.PowerOnFailed(tray7, 0)
		check(i)
	}
	last := d.State.Log[len(d.State.Log)-1].ID
	for run := 0; run < 3; run++ { // killed again and again: each start is on a copy, never stopped
		crashed := t.TempDir()
		for _, name := range []string{nvramFile, nvramJournal} {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
				writeFile(t, b, crashed, name)
			}
		}
		dir, e = crashed, keep(t, virtualNVL(t), crashed)
		d = e.M.DeviceBy[tray7]
		e.PowerOnFailed(tray7, 0)
		check(run)
		if id := d.State.Log[len(d.State.Log)-1].ID; id <= last {
			t.Fatalf("after crash %d the next entry has id %d; the last run reached %d", run, id, last)
		}
		last = d.State.Log[len(d.State.Log)-1].ID
	}
}

// A change that cannot be written is an incident, the BMC takes it all the same, and the next
// change that can be written brings it along. A full disk is /dev/full behind each file's name.
func TestBMCNVRAMOnAFullDisk(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full here")
	}
	dir := t.TempDir()
	e := virtualNVL(t)
	bmcs := bmcsWithAccounts(e)
	a, b := bmcs[0].Path, bmcs[1].Path
	keep(t, e, dir)
	journal, tmp := filepath.Join(dir, nvramJournal), filepath.Join(dir, nvramFile+".tmp")
	full := func(p string) {
		t.Helper()
		if err := os.Symlink("/dev/full", p); err != nil {
			t.Fatal(err)
		}
	}
	incidents := func(want int, last string) {
		t.Helper()
		inc := e.Incidents()
		if n := nvramIncidents(e); n != want || (n > 0 && !strings.Contains(inc[len(inc)-1].Message, last)) {
			t.Fatalf("%d incidents, want %d, the last with %q: %v", n, want, last, inc)
		}
	}

	// the append fails and so does the rewrite
	full(journal)
	full(tmp)
	setPassword(t, e, a, "a-1")
	incidents(1, "BMC NVRAM not saved (D96)")
	setPassword(t, e, a, "a-2")
	incidents(2, "BMC NVRAM not saved (D96)")
	if !hasPassword(e, a, "a-2") {
		t.Fatal("the BMC did not take the change")
	}
	// space again: b's change brings a's along
	_ = os.Remove(journal)
	_ = os.Remove(tmp)
	setPassword(t, e, b, "b-1")
	incidents(2, "")
	sameRecords(t, "after the disk had space again", dir, keptNow(e))

	// only the append fails: the file is rewritten instead
	full(journal)
	setPassword(t, e, a, "a-3")
	incidents(2, "")
	sameRecords(t, "after a failed append", dir, keptNow(e))

	// only the rewrite of a journal grown to its limit fails: the change is in the journal, and it
	// isn't tried again at every change
	setPassword(t, e, a, "a-4")
	full(tmp)
	e.nvram.limit = 1
	setPassword(t, e, a, "a-5")
	incidents(3, "not rewritten")
	sameRecords(t, "after a failed rewrite", dir, keptNow(e))
	e.nvram.limit = 1 << 20
	setPassword(t, e, a, "a-6")
	incidents(3, "")
	sameRecords(t, "the change after it", dir, keptNow(e))

	// and at the stop, which is no news
	e.Stop()
	incidents(3, "")
	_ = os.Remove(tmp)
	if next := keep(t, virtualNVL(t), dir); !hasPassword(next, a, "a-6") || !hasPassword(next, b, "b-1") {
		t.Fatal("a stop that could not rewrite the file lost what the journal held")
	}
}

// A state directory that cannot be written to at all.
func TestBMCNVRAMOnAReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := t.TempDir()
	e := virtualNVL(t)
	a := bmcsWithAccounts(e)[0].Path
	keep(t, e, dir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	setPassword(t, e, a, "a-1")
	if n := nvramIncidents(e); n != 1 || !hasPassword(e, a, "a-1") {
		t.Fatalf("%d incidents, want 1", n)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	setPassword(t, e, a, "a-2")
	sameRecords(t, "writable again", dir, keptNow(e))
}

// A dctwin from before the journal reads and rewrites bmc-nvram.json alone. After a crash it
// misses what the journal held; what it then saves is not undone by that journal.
func TestBMCNVRAMJournalIsIgnoredAfterAnOlderDctwin(t *testing.T) {
	dir := t.TempDir()
	e := virtualNVL(t)
	bmcs := bmcsWithAccounts(e)
	a, b := bmcs[0].Path, bmcs[1].Path
	keep(t, e, dir)
	setPassword(t, e, a, "journalled")
	var old map[string]nvramRecord
	if err := json.Unmarshal(readFile(t, dir, nvramFile), &old); err != nil {
		t.Fatal(err)
	}
	old[b].Accounts[0].Password = "from-the-older"
	out, _ := json.MarshalIndent(old, "", "  ")
	writeFile(t, out, dir, nvramFile)
	next := keep(t, virtualNVL(t), dir)
	if !hasPassword(next, a, next.M.DeviceBy[a].Identity.BMCPassword) || !hasPassword(next, b, "from-the-older") {
		t.Fatal("a journal older than the file was replayed over it")
	}
}

// A device taken out of the estate loses its record at the next start, from the journal as from
// the file: put back in, it starts from the factory. The others keep theirs.
func TestBMCNVRAMDropsARemovedDevice(t *testing.T) {
	dir := t.TempDir()
	e := virtualNVL(t)
	bmcs := bmcsWithAccounts(e)
	a, b := bmcs[0].Path, bmcs[1].Path
	keep(t, e, dir)
	setPassword(t, e, a, "a-1")
	setPassword(t, e, b, "b-1")

	without := virtualNVL(t) // the crashed run's journal, on an estate without a
	delete(without.M.DeviceBy, a)
	for i, d := range without.M.Devices {
		if d.Path == a {
			without.M.Devices = append(without.M.Devices[:i:i], without.M.Devices[i+1:]...)
			break
		}
	}
	keep(t, without, dir)
	if !hasPassword(without, b, "b-1") {
		t.Fatal("removing one device lost another's record")
	}
	again := keep(t, virtualNVL(t), dir)
	if !hasPassword(again, a, again.M.DeviceBy[a].Identity.BMCPassword) || !hasPassword(again, b, "b-1") {
		t.Fatal("a removed device's record came back")
	}
}

// The factory account's changes a fault makes are kept like a stack's.
func TestBMCNVRAMKeepsAFaultsAccountChanges(t *testing.T) {
	for _, fault := range []string{"generic/bmc/password-change-required", "generic/bmc/credentials-changed"} {
		dir := t.TempDir()
		e := keep(t, virtualNVL(t), dir)
		if _, err := e.Inject(tray7, fault, nil, "", user); err != nil {
			t.Fatal(err)
		}
		sameRecords(t, fault, dir, keptNow(e))
	}
}

// While the engine runs, bmc-nvram.json alone soon has every change, which is all an older dctwin
// reads and what a power loss leaves; a run of changes does not rewrite it each time.
func TestBMCNVRAMFileFollowsTheJournal(t *testing.T) {
	dir := t.TempDir()
	e := virtualNVL(t)
	bmcs := bmcsWithAccounts(e)
	keep(t, e, dir)
	path := filepath.Join(dir, nvramFile)
	alone := func(when string) {
		t.Helper()
		want, _ := json.Marshal(keptNow(e))
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			var saved map[string]nvramRecord
			if err := json.Unmarshal(readFile(t, path), &saved); err != nil {
				t.Fatal(err)
			}
			if got, _ := json.Marshal(saved); bytes.Equal(got, want) {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s: %s alone does not have the changes", when, nvramFile)
			}
		}
	}
	e.Start()
	setPassword(t, e, bmcs[0].Path, "first")
	alone("one change")

	file, rewrites, changes := readFile(t, path), 0, 0
	start := time.Now()
	for time.Since(start) < 2500*time.Millisecond {
		setPassword(t, e, bmcs[changes%len(bmcs)].Path, fmt.Sprint("p", changes))
		changes++
		if changes%10 == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if now := readFile(t, path); !bytes.Equal(now, file) {
			file = now
			rewrites++
		}
	}
	if most := int(time.Since(start)/nvramEvery) + 2; rewrites == 0 || rewrites > most {
		t.Fatalf("%d changes rewrote %s %d times; want 1 to %d", changes, nvramFile, rewrites, most)
	}
	alone("a run of changes")

	// nothing can be written, and then it can: saved without another change, after one incident
	if _, err := os.Stat("/dev/full"); err == nil {
		for _, name := range []string{nvramJournal, nvramFile + ".tmp"} {
			if err := os.Symlink("/dev/full", filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		setPassword(t, e, bmcs[0].Path, "on a full disk")
		time.Sleep(2500 * time.Millisecond)
		if n := nvramIncidents(e); n != 1 {
			t.Fatalf("%d incidents for one change that could not be saved", n)
		}
		_ = os.Remove(filepath.Join(dir, nvramFile+".tmp"))
		alone("the disk has space again")
	}
	e.Stop()
}

// Two dctwins on one state directory, or files deleted under a running one: after each change the
// directory holds what a full rewrite by the engine that made the change left.
func TestBMCNVRAMFilesChangedBySomethingElse(t *testing.T) {
	dir := t.TempDir()
	one, two := virtualNVL(t), virtualNVL(t)
	bmcs := bmcsWithAccounts(one)
	keep(t, one, dir)
	setPassword(t, one, bmcs[0].Path, "one-0")
	keep(t, two, dir)
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 200; i++ {
		e := []*Engine{one, two}[rng.Intn(2)]
		setPassword(t, e, bmcs[rng.Intn(len(bmcs))].Path, fmt.Sprint("p", i))
		sameRecords(t, fmt.Sprint("two engines, change ", i), dir, keptNow(e))
	}
	for i, names := range [][]string{{nvramFile}, {nvramJournal}, {nvramFile, nvramJournal}} {
		setPassword(t, one, bmcs[0].Path, fmt.Sprint("a", i))
		setPassword(t, one, bmcs[0].Path, fmt.Sprint("b", i))
		for _, name := range names {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		setPassword(t, one, bmcs[1].Path, fmt.Sprint("c", i))
		sameRecords(t, fmt.Sprint(names, " deleted"), dir, keptNow(one))
	}
	if n := nvramIncidents(one) + nvramIncidents(two); n != 0 {
		t.Fatalf("%d incidents", n)
	}
}

// A journal that can't be read costs what it held, not what bmc-nvram.json has, nor the start.
func TestBMCNVRAMWithAnUnreadableJournal(t *testing.T) {
	dir := t.TempDir()
	e := virtualNVL(t)
	a := bmcsWithAccounts(e)[0].Path
	keep(t, e, dir)
	setPassword(t, e, a, "a-1")
	e.Stop()
	if err := os.MkdirAll(filepath.Join(dir, nvramJournal, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	next := keep(t, virtualNVL(t), dir)
	if n := nvramIncidents(next); n != 1 || !hasPassword(next, a, "a-1") {
		t.Fatalf("%d incidents, want 1, and the file's records", n)
	}
	setPassword(t, next, a, "a-2") // the journal can't be started either: the file is rewritten
	var saved map[string]nvramRecord
	if err := json.Unmarshal(readFile(t, dir, nvramFile), &saved); err != nil || saved[a].Accounts[0].Password != "a-2" {
		t.Fatalf("the change is not in %s: %v", nvramFile, err)
	}
}

// Every file made is mode 0600, a half-done rewrite's too, and no incident or event has a password.
func TestBMCNVRAMKeepsPasswordsToItsFiles(t *testing.T) {
	const secret = "s3cret-Pw"
	dir := t.TempDir()
	e := virtualNVL(t)
	bmcs := bmcsWithAccounts(e)
	keep(t, e, dir)
	setPassword(t, e, bmcs[0].Path, secret)
	private := func(want ...string) {
		t.Helper()
		for _, name := range want {
			if st, err := os.Stat(filepath.Join(dir, name)); err != nil || st.Mode().Perm() != 0o600 {
				t.Fatalf("%s: %v, %v; want mode 0600", name, st, err)
			}
		}
	}
	private(nvramFile, nvramJournal)
	// a damaged line with a password in it
	j := append(readFile(t, dir, nvramJournal), []byte(`{"path":"x","record":{"accounts":[{"Password":"`+secret+`"}]`+"\n")...)
	writeFile(t, j, dir, nvramJournal)
	next := keep(t, virtualNVL(t), dir)
	// and a rewrite that can't put its file in place
	if err := os.Remove(filepath.Join(dir, nvramFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, nvramFile, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	setPassword(t, next, bmcs[1].Path, secret)
	private(nvramFile + ".tmp")
	if n := nvramIncidents(next); n != 2 {
		t.Fatalf("%d incidents, want the damaged line's and the failed save's", n)
	}
	for _, e := range []*Engine{e, next} {
		b, _ := json.Marshal(e.Events(0, nil))
		if strings.Contains(string(b), secret) {
			t.Fatal("a password is in the event log")
		}
	}
}

// No password a stack PATCHes on a BMC's resources is kept among its patches, in the journal or
// in bmc-nvram.json, whatever the vendor calls it; the settings beside it are. One an older
// dctwin left in either file is dropped at the start, off the disk too, and changes no account.
func TestBMCNVRAMKeepsNoPasswordAmongThePatches(t *testing.T) {
	const secret, res = "s3cret-Pw", "/redfish/v1/Managers/1"
	body := func() map[string]any {
		return map[string]any{
			"Password": secret,
			"Attributes": map[string]any{"Users.2.Password": secret, "Users.2.SNMPv3PrivacyPassphrase": secret, "Users.2.Enable": "Enabled",
				"Users.2.EnableSNMPv3Passphrase": "Disabled", "SecureDefaultPassword.1.ForceChangePassword": "True"},
			"Oem":               map[string]any{"Vendor": []any{map[string]any{"UserName": "u", "NewPassword": secret, "BackupPasswd2": secret}}},
			"MinPasswordLength": 12, "PasswordChangeRequired": true, "PasswordExpiration": "2027-01-01T00:00:00Z",
		}
	}
	want := `{"Attributes":{"SecureDefaultPassword.1.ForceChangePassword":"True","Users.2.Enable":"Enabled","Users.2.EnableSNMPv3Passphrase":"Disabled"},"MinPasswordLength":12,` +
		`"Oem":{"Vendor":[{"UserName":"u"}]},"PasswordChangeRequired":true,"PasswordExpiration":"2027-01-01T00:00:00Z"}`
	kept := func(e *Engine, path string) string {
		b, _ := json.Marshal(e.M.DeviceBy[path].State.Patches[res])
		return string(b)
	}
	onDisk := func(dir string) (where []string) {
		for _, name := range []string{nvramFile, nvramJournal} {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil && strings.Contains(string(b), secret) {
				where = append(where, name)
			}
		}
		return where
	}

	dir := t.TempDir()
	e := keep(t, virtualNVL(t), dir)
	bmcs := bmcsWithAccounts(e)
	a, b := bmcs[0].Path, bmcs[1].Path
	if err := e.Patch(Request{Path: a, Source: stack}, res, body()); err != nil {
		t.Fatal(err)
	}
	if err := e.Patch(Request{Path: a, Source: stack}, res+"/only", map[string]any{"Password": secret}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readFile(t, dir, nvramJournal)), "Users.2.Enable") {
		t.Fatal("the PATCH is not in the journal")
	}
	if got := kept(e, a); got != want {
		t.Errorf("kept %s, want %s", got, want)
	}
	if where := onDisk(dir); where != nil {
		t.Errorf("a PATCHed password is in %v", where)
	}
	e.foldNVRAM()
	if where := onDisk(dir); where != nil {
		t.Errorf("a PATCHed password is in %v after the rewrite", where)
	}

	// what an older dctwin left: a's in bmc-nvram.json, b's in the journal
	old := keptNow(e)
	account := "/redfish/v1/AccountService/Accounts/1"
	rec := old[a]
	rec.Patches = map[string]map[string]any{res: body(), account: {"Password": secret}}
	old[a] = rec
	f, _ := json.Marshal(old)
	writeFile(t, f, dir, nvramFile)
	rec = old[b]
	rec.Patches = map[string]map[string]any{res: body()}
	line, _ := json.Marshal(nvramLine{Path: b, Record: &rec})
	writeFile(t, []byte(`{"snapshot":"`+fingerprint(f)+"\"}\n"+string(line)+"\n"), dir, nvramJournal)
	if where := onDisk(dir); len(where) != 2 {
		t.Fatalf("the older files hold the password in %v", where)
	}
	next := keep(t, virtualNVL(t), dir)
	if kept(next, a) != want || kept(next, b) != want {
		t.Errorf("restored %s and %s, want %s", kept(next, a), kept(next, b), want)
	}
	if p, ok := next.M.DeviceBy[a].State.Patches[account]; ok {
		t.Errorf("an empty patch was restored: %v", p)
	}
	if hasPassword(next, a, secret) || !hasPassword(next, a, next.M.DeviceBy[a].Identity.BMCPassword) {
		t.Error("the older run's PATCH changed the account")
	}
	if where := onDisk(dir); where != nil {
		t.Errorf("the older run's password is still in %v", where)
	}
}
