package control

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A follower that falls behind a burst larger than the stream's buffer still gets every event, in
// order and once.
func TestEventStreamOutlivesABurst(t *testing.T) {
	tw := upMixedHall(t)
	srv, err := Serve(tw, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	r := get(t, "http://"+srv.Info.Addr+"/v1/events/stream?kind=run", srv.Info.Token)
	defer r.Body.Close()
	// 72 MB that nobody reads yet: far more than the connection buffers, and than 4,096 events
	const n = 9000
	ev := schema.Event{Kind: "run", Path: tw.Engine.M.Site, Message: strings.Repeat("x", 8<<10)}
	var want []uint64
	for range n {
		want = append(want, tw.Engine.Commit(ev))
	}
	timeout := time.AfterFunc(60*time.Second, func() { r.Body.Close() })
	defer timeout.Stop()
	sc := bufio.NewScanner(r.Body)
	sc.Buffer(nil, 1<<20)
	got := 0
	for got < n && sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev schema.Event
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Seq != want[got] {
			t.Fatalf("event %d is #%d, want #%d", got, ev.Seq, want[got])
		}
		got++
	}
	if got < n {
		t.Fatalf("the stream ended after %d of %d events: %v", got, n, sc.Err())
	}
}
