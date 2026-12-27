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
// The write itself marks: what deviceHealth, componentHealth and evalDomains read of the owned
// state is written only by the write functions below and by applyEffects, which marks after each
// effect (TestHealthInputsAreWrittenWhereTheyAreMarked holds the source to that). Sensor
// thresholds are evaluated only by the tick, and the tick rolls up everything, so a change that
// was not marked would be committed at most a tick late, never lost.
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
// write lock. The health of a sub-device (a DPU) is committed by its parent (rollup), so that is
// marked too.
func (e *Engine) touch(d *model.Device) {
	for x := d; x != nil; x = x.Parent {
		if i, ok := e.stale.deviceAt[x]; ok {
			e.stale.devices.add(i)
		}
	}
	if r := d.RackOf(); r != nil {
		for _, i := range e.stale.domainsAt[r] {
			e.stale.domains.add(i)
		}
	}
}

func (e *Engine) writePower(d *model.Device, to string) {
	d.State.Power = to
	e.touch(d)
}

func (e *Engine) writeAC(d *model.Device, on bool) {
	d.State.AC = on
	e.touch(d)
}

func (e *Engine) writeMode(n *model.PowerNode, mode string) {
	n.Mode = mode
	e.touch(n.Device)
}

// writeFaults replaces the active faults, by a list with f added or removed.
func (e *Engine) writeFaults(f *ActiveFault, faults []*ActiveFault) {
	e.faults = faults
	var at []*ActiveFault
	for _, x := range faults {
		if x.Device == f.Device {
			at = append(at, x)
		}
	}
	if e.faultsAt[f.Device] = at; at == nil {
		delete(e.faultsAt, f.Device)
	}
	e.touch(f.Device)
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
	if len(s.list) == len(all) {
		clear(s.in)
		s.list = s.list[:0]
		return all
	}
	slices.Sort(s.list)
	out := make([]T, len(s.list))
	for n, i := range s.list {
		out[n], s.in[i] = all[i], false
	}
	s.list = s.list[:0]
	return out
}
