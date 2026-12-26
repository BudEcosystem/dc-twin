package engine

import (
	"slices"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// stale is what the next roll-up must look at: the devices whose health may differ from the
// committed one, and the domains whose state may. A power-on of every host is one event per host
// under one hold of the write lock, so a roll-up that looked at the whole estate each time froze
// every reader for as long as hosts x estate takes.
//
// Whatever changes an input of deviceHealth, componentHealth or evalDomains calls touch: a
// fault's effects and its clearing, a device's power and input power, a power-chain node's mode.
// (Sensor thresholds are evaluated only by the tick.) The tick rolls up everything, so a change
// that was not touched is committed at most a tick late, never lost.
type stale struct {
	devices, domains indexSet
	deviceAt         map[*model.Device]int
	domainsAt        map[*model.Rack][]int
}

func newStale(m *model.Model) stale {
	s := stale{devices: newIndexSet(len(m.Devices)), domains: newIndexSet(len(m.Domains)),
		deviceAt: make(map[*model.Device]int, len(m.Devices)), domainsAt: map[*model.Rack][]int{}}
	for i, d := range m.Devices {
		s.deviceAt[d] = i
	}
	for i, dom := range m.Domains {
		for _, r := range dom.Racks {
			s.domainsAt[r] = append(s.domainsAt[r], i)
		}
	}
	s.everything()
	return s
}

// touch marks a device and the domains of its rack for the next roll-up; the caller holds the
// write lock.
func (e *Engine) touch(d *model.Device) {
	e.stale.family(d)
	if r := d.RackOf(); r != nil {
		for _, i := range e.stale.domainsAt[r] {
			e.stale.domains.add(i)
		}
	}
}

// family marks a device with its parent and its sub-devices: a sub-device and the component it is
// in its parent (a DPU) share a path, and so one committed health, which a roll-up commits from
// both.
func (s *stale) family(d *model.Device) {
	for _, x := range append([]*model.Device{d, d.Parent}, d.Children...) {
		if i, ok := s.deviceAt[x]; ok {
			s.devices.add(i)
		}
	}
}

func (s *stale) everything() {
	s.devices.fill()
	s.domains.fill()
}

// indexSet is a set of indexes into a list, taken in the list's order: events are committed in
// the order a scan of the whole list would commit them.
type indexSet struct {
	in   []bool
	list []int
}

func newIndexSet(n int) indexSet { return indexSet{in: make([]bool, n)} }

func (s *indexSet) add(i int) {
	if !s.in[i] {
		s.in[i] = true
		s.list = append(s.list, i)
	}
}

func (s *indexSet) fill() {
	for i := range s.in {
		s.add(i)
	}
}

// takeStale empties the set and returns its members of all, in order.
func takeStale[T any](s *indexSet, all []T) []T {
	slices.Sort(s.list)
	out := make([]T, len(s.list))
	for n, i := range s.list {
		out[n], s.in[i] = all[i], false
	}
	s.list = s.list[:0]
	return out
}
