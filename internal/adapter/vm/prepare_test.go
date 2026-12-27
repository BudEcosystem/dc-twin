package vm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

func write(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// counting is an adapter that notes how often it reads each file for its digest.
func counting(a *Adapter) map[string]int {
	reads := map[string]int{}
	a.images.read = func(p string) (string, error) {
		reads[filepath.Base(p)]++ // under the digests' lock
		return fileSHA256(p)
	}
	return reads
}

// prepared is an estate of n `os: twin` hosts, powered off, on a stand-in QEMU that notes each
// time it is asked its version and a small guest image pinned in place of Alpine's.
type prepared struct {
	est    *schema.Estate
	hosts  []*model.Device
	rt     *adapter.Runtime
	image  string // the guest image's directory
	guest  GuestImage
	asked  func() int
	kernel string
}

func prepare(t *testing.T, n int) *prepared {
	t.Helper()
	root := t.TempDir()
	p := &prepared{image: filepath.Join(root, "image")}
	runs := filepath.Join(root, "runs")
	write(t, filepath.Join(root, "bin", "qemu-system-x86_64"),
		"#!/bin/sh\n[ \"$1\" = --version ] || exit 0\necho run >> "+runs+"\necho 'QEMU emulator version 8.2.2 (stand-in)'\n", 0o755)
	write(t, filepath.Join(root, "share", "qemu", "edk2-x86_64-code.fd"), "", 0o644)
	write(t, filepath.Join(root, "share", "qemu", "edk2-i386-vars.fd"), "", 0o644)
	p.asked = func() int {
		b, _ := os.ReadFile(runs)
		return strings.Count(string(b), "\n")
	}

	real := Guests["x86_64"]
	p.guest = real
	p.guest.Files = nil
	for _, f := range real.Files {
		body := "stand-in " + f.Name
		write(t, filepath.Join(p.image, f.Name), body, 0o644)
		sum := sha256.Sum256([]byte(body))
		p.guest.Files = append(p.guest.Files, GuestFile{Name: f.Name, SHA256: hex.EncodeToString(sum[:])})
	}
	p.kernel = filepath.Join(p.image, p.guest.Kernel)
	Guests["x86_64"] = p.guest
	t.Cleanup(func() { Guests["x86_64"] = real })

	var overrides strings.Builder
	for i := range n {
		fmt.Fprintf(&overrides, "      - { select: \"r1/server-%02d\", level: vm, os: twin }\n", i+1)
	}
	file := filepath.Join(root, "estate.yaml")
	write(t, file, fmt.Sprintf(`apiVersion: dc-twin/v1alpha1
kind: Estate
metadata: { name: prepare }
spec:
  seed: 7
  clock: wall
  packs: [generic@0.1.0]
  fidelity:
    default: model
    overrides:
%s  initialState: off
  adapters:
    vm: { memoryMB: 512, cpus: 1, qemu: %q, guest: %q }
  sites:
    - name: site-1
      halls:
        - name: hall-a
          rows:
            - name: w0
              positions: 1
              racks:
                - { name: r1, position: 1, format: generic/cpu-rack, params: { server: generic/server-2u, servers: %d } }
  networks:
    oob: { role: management, dhcp: twin, cidr: 10.32.0.0/16, fabric: oob }
  fabrics:
    - { name: oob, template: oob-flat, nos: none }
  facility:
    power: { feeds: [{ name: A, capacityW: 900000 }, { name: B, capacityW: 900000 }] }
  stacks: []
`, overrides.String(), filepath.Join(root, "bin"), p.image, n), 0o644)
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	if p.est, _, err = compile.LoadEstate(file); err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(p.est, reg, compile.Options{HostArch: "x86_64", AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	nw, err := netsim.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	p.rt = &adapter.Runtime{Engine: eng, Net: nw, StateDir: t.TempDir(), AllowTCG: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Claims: map[string]string{}}
	for _, d := range res.Model.Devices {
		if d.Fidelity == "vm" {
			p.hosts = append(p.hosts, d)
			p.rt.Claims[d.Path] = Name
		}
	}
	if len(p.hosts) != n {
		t.Fatalf("%d vm hosts, want %d", len(p.hosts), n)
	}
	return p
}

// accept asks for every host at once, as nothing in adapter.Substrate forbids.
func (p *prepared) accept(t *testing.T, a *Adapter) {
	t.Helper()
	var wg sync.WaitGroup
	for _, d := range p.hosts {
		wg.Go(func() {
			if err := a.Accepts(p.est, d, true); err != nil {
				t.Errorf("%s: %v", d.Path, err)
			}
		})
	}
	wg.Wait()
}

// The work of preparing hosts does not grow with their number: QEMU is asked its version once a
// start, and the guest image is read twice, when up accepts the hosts and when the adapter
// starts. Each host gets the machine it got when every host did the work itself.
func TestPreparingHostsIsDoneOnce(t *testing.T) {
	for _, n := range []int{1, 12} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			p := prepare(t, n)
			a := New()
			reads := counting(a)
			p.accept(t, a)
			if err := a.Start(t.Context(), p.rt); err != nil {
				t.Fatal(err)
			}
			defer a.Stop()
			if got := p.asked(); got != 1 {
				t.Errorf("QEMU was asked its version %d times", got)
			}
			for _, f := range p.guest.Files {
				if reads[f.Name] != 2 {
					t.Errorf("%s was read %d times for its digest, want 2", f.Name, reads[f.Name])
				}
			}
			if len(a.machines) != n {
				t.Fatalf("%d machines", len(a.machines))
			}
			for _, d := range p.hosts {
				// alone, with an adapter that has seen nothing
				alone := New()
				alone.rt, alone.log, alone.opts = p.rt, p.rt.Log, a.opts
				want, err := alone.plan(d)
				if err != nil {
					t.Fatal(err)
				}
				m := a.machines[d.Path]
				if *m.inst != *want.inst || m.initrd != want.initrd || m.guest.Files[0] != want.guest.Files[0] || m.cpus != want.cpus || m.mem != want.mem {
					t.Errorf("%s: %+v %s, want %+v %s", d.Path, m.inst, m.initrd, want.inst, want.initrd)
				}
			}
		})
	}
}

// What is wrong with the guest image is said as Present says it, whenever it goes wrong; a file
// put right is accepted by the same adapter.
func TestAChangedGuestImageIsNoticed(t *testing.T) {
	p := prepare(t, 2)
	good, err := os.ReadFile(p.kernel)
	if err != nil {
		t.Fatal(err)
	}
	a := New()
	same := func(what string, wantErr bool) {
		t.Helper()
		want := p.guest.Present(p.image)
		if (want != nil) != wantErr {
			t.Fatalf("%s: Present says %v", what, want)
		}
		for _, d := range p.hosts {
			if err := a.Accepts(p.est, d, true); fmt.Sprint(err) != fmt.Sprint(want) {
				t.Errorf("%s: %s: %v, want %v", what, d.Path, err, want)
			}
		}
	}
	same("as pinned", false)
	st, err := os.Stat(p.kernel)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("x", len(good))

	write(t, p.kernel, other, 0o644)
	if err := os.Chtimes(p.kernel, time.Now(), st.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	same("written over in place", true)
	write(t, p.kernel, string(good), 0o644)
	if err := os.Chtimes(p.kernel, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	same("put right", false)

	write(t, p.kernel+".new", other, 0o644)
	if err := os.Chtimes(p.kernel+".new", st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p.kernel+".new", p.kernel); err != nil {
		t.Fatal(err)
	}
	same("replaced by a file of the same size and time", true)
	if err := os.Remove(p.kernel); err != nil {
		t.Fatal(err)
	}
	same("removed", true)
	write(t, p.kernel, string(good), 0o644)
	same("put back", false)
	if os.Getuid() != 0 {
		if err := os.Chmod(p.kernel, 0); err != nil {
			t.Fatal(err)
		}
		same("unreadable", true)
		if err := os.Chmod(p.kernel, 0o644); err != nil {
			t.Fatal(err)
		}
		same("readable", false)
	}
}

// The one change a start cannot see from the file's size and time is seen when the adapter
// starts, before an initrd is built from the file and kept for later runs, and by the next up.
func TestStartReadsTheGuestImageAgain(t *testing.T) {
	p := prepare(t, 2)
	a := New()
	p.accept(t, a)
	modloop := filepath.Join(p.image, "modloop-virt")
	st, err := os.Stat(modloop)
	if err != nil {
		t.Fatal(err)
	}
	write(t, modloop, strings.Repeat("x", int(st.Size())), 0o644)
	if err := os.Chtimes(modloop, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	want := p.guest.Present(p.image)
	if want == nil {
		t.Fatal("Present accepts the wrong module image")
	}
	if err := a.Accepts(p.est, p.hosts[0], true); err != nil {
		t.Fatalf("the change was meant to be one the adapter cannot see: %v", err)
	}
	if err := New().Accepts(p.est, p.hosts[0], true); fmt.Sprint(err) != want.Error() {
		t.Errorf("the next up: %v, want %v", err, want)
	}
	if err := a.Start(t.Context(), p.rt); err == nil || !strings.HasSuffix(err.Error(), want.Error()) || !strings.HasPrefix(err.Error(), p.hosts[0].Path) {
		t.Errorf("Start: %v, want %s: %v", err, p.hosts[0].Path, want)
	}
	if built, _ := filepath.Glob(filepath.Join(p.image, "initrd-twin*")); built != nil {
		t.Error("an initrd was built from the wrong module image")
	}
}

// Hosts asking at once wait for one reading, a reading that failed is not kept, and two images
// have a digest each.
func TestDigests(t *testing.T) {
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	write(t, one, "one", 0o644)
	write(t, two, "two", 0o644)
	var reads atomic.Int32
	fail := true
	c := digests{read: func(p string) (string, error) {
		reads.Add(1)
		if fail {
			return "", errors.New("input/output error")
		}
		return fileSHA256(p)
	}}
	for range 2 {
		if _, err := c.of(one); err == nil {
			t.Fatal("a failed reading gave a digest")
		}
	}
	if reads.Load() != 2 {
		t.Fatalf("%d readings for two failures", reads.Load())
	}
	fail = false
	reads.Store(0)
	var wg sync.WaitGroup
	for _, p := range []string{one, two} {
		want, err := fileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		for range 20 {
			wg.Go(func() {
				if got, err := c.of(p); err != nil || got != want {
					t.Errorf("%s: %s %v, want %s", p, got, err, want)
				}
			})
		}
	}
	wg.Wait()
	if reads.Load() != 2 {
		t.Fatalf("two files were read %d times", reads.Load())
	}
}

// An initrd that is up to date is found without reading the images it was built from.
func TestAnUpToDateInitrdReadsNoImage(t *testing.T) {
	dir := t.TempDir()
	const size = 8 << 20
	for _, f := range []string{"initramfs-virt", "modloop-virt"} {
		write(t, filepath.Join(dir, f), strings.Repeat("x", size), 0o644)
	}
	if _, err := BuildInitrd(Guests["x86_64"], dir); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := BuildInitrd(Guests["x86_64"], dir); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > size/4 {
		t.Fatalf("finding an up-to-date initrd allocated %d bytes", n)
	}
}

// Twins of two versions share the image's directory: neither takes the other's initrd away, for a
// running twin boots its hosts again from the file it found at its start, and neither has the
// other build again. Twins of one version that build at once each get the whole file.
func TestTwinsOfTwoVersionsKeepTheirOwnInitrd(t *testing.T) {
	dir := t.TempDir()
	const arch = "x86_64"
	write(t, filepath.Join(dir, "initramfs-virt"), "alpine's", 0o644)
	write(t, filepath.Join(dir, "modloop-virt"), strings.Repeat("x", 8<<20), 0o644)
	init, pkgs := guestInit, StoragePackages[arch]
	defer func() { guestInit, StoragePackages[arch] = init, pkgs }()
	StoragePackages[arch] = nil
	for name, build := range map[string]func(GuestImage, string) (string, error){"host": BuildInitrd, "storage node": BuildStorageInitrd} {
		up := func(version string) (path, content string) {
			t.Helper()
			guestInit = "#!/bin/sh\n# " + version + "\n"
			paths, contents := make([]string, 8), make([]string, 8)
			var wg sync.WaitGroup
			for i := range paths {
				wg.Add(1)
				go func() {
					defer wg.Done()
					p, err := build(Guests[arch], dir)
					if err != nil {
						t.Error(err)
						return
					}
					b, _ := os.ReadFile(p)
					paths[i], contents[i] = p, string(b)
				}()
			}
			wg.Wait()
			for i := range paths {
				if paths[i] != paths[0] || contents[i] != contents[0] || !strings.Contains(contents[i], guestInit) {
					t.Fatalf("%s, %s: built at once, twin %d got %s with %d bytes, and twin 0 %s with %d", name, version, i, paths[i], len(contents[i]), paths[0], len(contents[0]))
				}
			}
			return paths[0], contents[0]
		}
		one, was := up("one " + name)
		st, _ := os.Stat(one)
		up("two " + name)
		if b, _ := os.ReadFile(one); string(b) != was {
			t.Errorf("%s: another version's twin replaced the initrd a running twin boots its hosts from", name)
		}
		again, _ := up("one " + name)
		if now, err := os.Stat(one); again != one || err != nil || !now.ModTime().Equal(st.ModTime()) {
			t.Errorf("%s: built again because another version's twin had started", name)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.partial*")); left != nil {
		t.Errorf("left behind: %v", left)
	}
}
