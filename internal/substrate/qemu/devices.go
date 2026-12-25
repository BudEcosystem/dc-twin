package qemu

import (
	"os/exec"
	"strings"
	"sync"
)

// HasDevice reports whether this QEMU offers a device by name (-device help), e.g. the twin's
// patched dctwin-gpu (scripts/qemu/0002-hw-misc-dctwin-gpu.patch). Read once per binary.
func (in *Installation) HasDevice(name string) bool {
	devicesMu.Lock()
	defer devicesMu.Unlock()
	ds, ok := devices[in.Binary]
	if !ok {
		ds = map[string]bool{}
		out, _ := exec.Command(in.Binary, "-machine", "none", "-device", "help").CombinedOutput()
		for _, line := range strings.Split(string(out), "\n") {
			if n, ok := deviceName(line); ok {
				ds[n] = true
			}
		}
		devices[in.Binary] = ds
	}
	return ds[name]
}

// deviceName reads `name "dctwin-gpu", bus PCI, desc "…"`.
func deviceName(line string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), `name "`)
	if !ok {
		return "", false
	}
	n, _, ok := strings.Cut(rest, `"`)
	return n, ok
}

var (
	devicesMu sync.Mutex
	devices   = map[string]map[string]bool{}
)
