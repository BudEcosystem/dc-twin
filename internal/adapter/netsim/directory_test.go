package netsim

import (
	"encoding/json"
	"sync"
	"testing"
)

// The endpoint directory the control API encodes is a copy: endpoints still open while the twin runs
// (a vm storage node's, once its guest serves).
func TestTheDirectoryIsACopy(t *testing.T) {
	n, err := New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	open := func(kind string) {
		l, err := n.Listen("rack/node", kind)
		if err != nil {
			t.Error(err)
			return
		}
		l.Close()
	}
	open("swordfish")
	dir := n.Directory()
	before, _ := json.Marshal(dir)
	var wg sync.WaitGroup
	wg.Go(func() { open("nfs") })
	_, _ = json.Marshal(dir)
	wg.Wait()
	if after, _ := json.Marshal(dir); string(after) != string(before) {
		t.Errorf("the directory handed out changed: %s, then %s", before, after)
	}
}
