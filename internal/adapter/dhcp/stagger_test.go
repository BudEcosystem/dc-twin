package dhcp

import (
	"testing"
	"time"
)

// The first DISCOVERs of a small estate's BMCs and NVOSes fall within a millisecond an endpoint
// where the twin's own DHCP server answers them, and within the two seconds of a large estate
// where a stack's does.
func TestTheStartWindowFollowsTheEstateSize(t *testing.T) {
	last := func(a *Adapter) (n int, last time.Duration) {
		for _, eps := range []map[string]*endpoint{a.endpoints, a.nosEPs} {
			for _, ep := range eps {
				n, last = n+1, max(last, a.spread(ep))
			}
		}
		return n, last
	}
	_, a := up(t, loadLab(t), nil)
	n, small := last(a)
	if want := time.Duration(n) * time.Millisecond; n == 0 || small >= want {
		t.Errorf("the last of %d clients starts after %s, want within %s", n, small, want)
	}

	est := loadLab(t)
	oob := est.Spec.Networks["oob"]
	oob.DHCP, oob.Server = "stack", "127.0.0.1:9" // nobody answers
	est.Spec.Networks["oob"] = oob
	_, a = up(t, est, nil)
	n, large := last(a)
	if n == 0 || large < defaultStagger/2 || large >= defaultStagger {
		t.Errorf("the last of %d clients of a stack's server starts after %s, want within %s", n, large, defaultStagger)
	}

	// a window that was set is used as it is
	_, a = up(t, loadLab(t), func(a *Adapter) { a.stagger = 1000 * time.Hour })
	if _, set := last(a); set < time.Hour {
		t.Errorf("a window of 1000 h gives %s", set)
	}
}
