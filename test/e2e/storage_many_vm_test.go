package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sto "github.com/BudEcosystem/dc-twin/internal/adapter/storage"
	"github.com/BudEcosystem/dc-twin/internal/adapter/vm"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/inhost"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/substrate/nvmetcp"
	"github.com/BudEcosystem/dc-twin/internal/substrate/qemu"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// A storage system at fidelity vm serves every object it holds, however many: 100 and 200
// volumes with the names a CSI driver gives, each connected to as its host, and 40 exported file
// systems. A deleted volume leaves its node.
func TestVMStorageManyVolumes(t *testing.T) {
	if testing.Short() {
		t.Skip("boots two virtual machines")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("needs KVM: %v", err)
	}
	qdir := os.Getenv("DCTWIN_QEMU_DIR")
	if _, err := qemu.Find("x86_64", qdir, false); err != nil {
		t.Skipf("needs QEMU for x86_64: %v", err)
	}
	g := vm.Guests["x86_64"]
	gdir := vm.GuestDir(twin.AssetsDir(), "", g)
	if g.Present(gdir) != nil {
		t.Skipf("the twin's x86_64 guest image is not in %s (dctwin assets fetch)", twin.AssetsDir())
	}
	for _, f := range vm.StoragePackages["x86_64"] {
		if _, err := os.Stat(filepath.Join(gdir, f.Name)); err != nil {
			t.Skipf("the storage node packages are not fetched (dctwin assets fetch): %v", err)
		}
	}
	tw := up(t, "../../examples/estates/storage-vm-system.yaml", []string{"vm", "inhost", "storage"}, func(e *schema.Estate) { e.Spec.Adapters.VM.QEMU = qdir })
	ia := tw.Adapter("inhost").(*inhost.Adapter)
	sa := tw.Adapter("storage").(*sto.Adapter)
	const sys = "site-1/storage/lab-fs"
	const host = "nqn.2014-08.org.nvmexpress:uuid:00000000-0000-4000-8000-0000000000e2"
	req := engine.Request{Path: sys, Canonical: "storage.create", Source: schema.EventSource{Class: "user", Principal: "test"}}
	run := func(node, script string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, _, _ := ia.Exec(ctx, node, script)
		return strings.TrimSpace(out)
	}
	fail := func(format string, args ...any) {
		t.Helper()
		for _, l := range sa.Report().Lines {
			t.Log(l)
		}
		t.Fatalf(format, args...)
	}
	// connect is how a client finds a volume served: a session on its node's published target
	connect := func(v model.BlockVolume) error {
		parts := strings.Split(v.Home, "/")
		addr := sa.Credentials()[0].Endpoints[parts[len(parts)-2]+"-"+parts[len(parts)-1]+"/nvme-tcp"]
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s, err := nvmetcp.Dial(ctx, addr, v.NQN, host, nil)
		if err != nil {
			return err
		}
		defer s.Close()
		if s.Size() != v.CapacityBytes {
			return fmt.Errorf("%d bytes, want %d", s.Size(), v.CapacityBytes)
		}
		return nil
	}
	served := func(v model.BlockVolume, within time.Duration) {
		t.Helper()
		for end := time.Now().Add(within); ; time.Sleep(50 * time.Millisecond) {
			err := connect(v)
			if err == nil {
				return
			}
			if time.Now().After(end) {
				fail("volume %s on %s not served within %s: %v", v.Name, v.Home, within, err)
			}
		}
	}
	made := 0
	create := func() model.BlockVolume {
		t.Helper()
		made++
		v, err := tw.Engine.CreateStorageVolume(req, engine.VolumeCreate{Name: fmt.Sprintf("pvc-%08d-7d1f-4a51-9f6e-2b1d5b0a%04d", made, made), CapacityBytes: 100 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Engine.MapVolume(req, v.Name, host, false); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, n := range []string{"site-1/hall-a/s01/node-01", "site-1/hall-a/s01/node-02"} {
		for end := time.Now().Add(6 * time.Minute); !strings.Contains(run(n, "dctwin-storage report"), "up nvme-tcp"); time.Sleep(time.Second) {
			if time.Now().After(end) {
				fail("%s does not serve", n)
			}
		}
	}
	first := create()
	served(first, time.Minute)
	for _, n := range []int{100, 200} {
		start := time.Now()
		var vols []model.BlockVolume
		for made < n {
			vols = append(vols, create())
		}
		for _, v := range vols {
			served(v, 2*time.Minute)
		}
		t.Logf("%d volumes: the last %d served and connected to in %s", n, len(vols), time.Since(start))
		for range 3 {
			v, start := create(), time.Now()
			served(v, time.Minute)
			t.Logf("one more served after %s", time.Since(start))
		}
	}
	homes := map[string]int{}
	for i := range 40 {
		fs, err := tw.Engine.CreateFileSystem(req, engine.FileSystemSpec{Name: fmt.Sprintf("share-%08d-7d1f-4a51-9f6e-2b1d5b0a%04d", i, i),
			Exports: []model.Export{{Clients: "10.50.0.0/16", Access: "rw"}}})
		if err != nil {
			t.Fatal(err)
		}
		homes[fs.Home]++
	}
	for node, want := range homes {
		got := ""
		for end := time.Now().Add(time.Minute); got != fmt.Sprint(want); time.Sleep(time.Second) {
			if time.Now().After(end) {
				fail("%s exports %s of its %d file systems", node, got, want)
			}
			got = run(node, "exportfs -s | grep -c '^/exports/share-'")
		}
	}
	if _, err := tw.Engine.MapVolume(req, first.Name, host, true); err != nil {
		t.Fatal(err)
	}
	if err := tw.Engine.DeleteStorageObject(req, "volume", first.Name); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Minute); run(first.Home, "ls /pool/vol/"+first.Name+".img 2>/dev/null; echo end") != "end"; time.Sleep(time.Second) {
		if time.Now().After(end) {
			fail("a deleted volume is still on %s", first.Home)
		}
	}
	for _, l := range sa.Report().Lines {
		t.Log(l)
	}
}
