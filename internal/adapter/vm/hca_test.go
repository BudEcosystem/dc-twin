package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// upness is a fake engine: the ports named up are up, at both ends.
type upness map[*model.Port]bool

func (u upness) LinkUp(p *model.Port) bool { return u[p] }
func (u upness) PortUp(p *model.Port) bool { return u[p] }

func TestHGXServerHCAs(t *testing.T) {
	mm := compileHGX(t)
	d := mm.DeviceBy[hgxHost]
	var ib []*model.Port
	for _, p := range d.Ports {
		if p.Kind == "infiniband" {
			ib = append(ib, p)
		}
	}
	if len(ib) != 8 || ib[0].GUID == "" {
		t.Fatalf("%s has %d InfiniBand ports (first GUID %q)", hgxHost, len(ib), ib[0].GUID)
	}
	// nic-0 cabled to an up switch port, nic-1 cabled to a down one, the rest uncabled
	sw0, sw1 := &model.Port{Name: "p1"}, &model.Port{Name: "p2"}
	saved := []*model.Link{ib[0].Link, ib[1].Link}
	defer func() { ib[0].Link, ib[1].Link = saved[0], saved[1] }()
	ib[0].Link = &model.Link{A: ib[0], B: sw0, Up: true}
	ib[1].Link = &model.Link{A: ib[1], B: sw1, Up: true}
	for _, p := range ib[2:] {
		p.Link = nil
	}
	e := upness{ib[0]: true, sw0: true, ib[1]: true}
	lids := map[string]int{ib[0].GUID: 67}
	fs := planHCAs(e, d.Ports, func(g string) (int, int, bool) {
		l, ok := lids[g]
		return l, 1, ok
	})
	if len(fs) != 8 {
		t.Fatalf("%d functions", len(fs))
	}
	if f := fs[0]; !f.up || f.lid != 67 || f.smLID != 1 || f.cx.deviceID != 0x1021 || f.sysGUID != fs[0].guid {
		t.Errorf("nic-0 %+v", f)
	}
	if f := fs[1]; f.up || f.lid != 0 || f.sysGUID != fs[0].guid || f.guid == fs[0].guid {
		t.Errorf("nic-1 %+v", f)
	}

	dir := t.TempDir()
	args, err := hcaArgs(fs, dir, 6)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	for _, want := range []string{
		// behind GPU 0's bridge, the bus's second port; past the sixth GPU, on pcie.0
		"-device pcie-root-port,id=hcarp0,bus=gpupxb0,addr=0x1.0,chassis=160,slot=0,x-speed=32,x-width=16,io-reserve=0",
		"id=hcarp5,bus=gpupxb5,addr=0x1.0,chassis=165",
		"id=hcarp6,bus=pcie.0,chassis=166",
		"-device dctwin-gpu,id=hca0,bus=hcarp0,addr=0.0,vendor-id=0x15b3,device-id=0x1021,subsystem-vendor-id=0x15b3,subsystem-id=0x0041,class-code=0x020700,revision=0x00,bar0=33554432,bar1=0,bar3=0,dsn=",
		"id=hcarp7,bus=pcie.0,chassis=167",
		"-fw_cfg name=opt/dctwin/ib/ports,file=" + filepath.Join(dir, "ib", "ports"),
	} {
		if !strings.Contains(line, want) {
			t.Errorf("args lack %q", want)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "ib", "ports"))
	if err != nil {
		t.Fatal(err)
	}
	ls := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(ls) != 9 {
		t.Fatalf("ports file:\n%s", b)
	}
	g0 := "0x" + strings.TrimPrefix(strings.ToLower(ib[0].GUID), "0x")
	if !strings.HasPrefix(ls[1], "guid="+g0+" sys_guid="+g0+" lid=67 sm_lid=1 state=4 phys_state=5 rate=400 hca_type=MT4129 ") || !strings.HasSuffix(ls[1], " port=nic-0") {
		t.Errorf("nic-0 line %q", ls[1])
	}
	if !strings.Contains(ls[2], " lid=0 sm_lid=0 state=1 phys_state=2 ") {
		t.Errorf("nic-1 line %q", ls[2])
	}
	// no InfiniBand port: no device, no file
	if a, err := hcaArgs(nil, t.TempDir(), 8); err != nil || a != nil {
		t.Errorf("no HCAs: %v %v", a, err)
	}
}
