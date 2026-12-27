package control

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// follower reads an event stream to its end.
type follower struct {
	seqs []uint64
	err  error // nil for a stream that ended, rather than was cut
	done chan struct{}
}

func follow(t *testing.T, srv *Server, query string) *follower {
	t.Helper()
	r := get(t, "http://"+srv.Info.Addr+"/v1/events/stream?"+query, srv.Info.Token)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("the event stream: %d", r.StatusCode)
	}
	f := &follower{done: make(chan struct{})}
	go func() {
		defer close(f.done)
		defer r.Body.Close()
		sc := bufio.NewScanner(r.Body)
		sc.Buffer(nil, 4<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var ev schema.Event
				if f.err = json.Unmarshal([]byte(data), &ev); f.err != nil {
					return
				}
				f.seqs = append(f.seqs, ev.Seq)
			}
		}
		f.err = sc.Err()
	}()
	return f
}

// wait returns when done is closed; the time limit is only for a test that hangs.
func wait(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal(what)
	}
}

func closing(srv *Server) <-chan struct{} {
	done := make(chan struct{})
	go func() { srv.Close(); close(done) }()
	return done
}

// allEnded fails unless every response has ended: a Close that gave up at its time limit leaves
// them open, and Shutdown with no time left then says so.
func allEnded(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.srv.Shutdown(ctx); err != nil {
		t.Errorf("Close left a response open: %v", err)
	}
}

// Close ends the event streams rather than waiting for them, and each follower has every event
// committed before it, once and in order, and then the stream's end.
func TestCloseEndsEventStreamsAfterTheirLastEvent(t *testing.T) {
	tw := upMixedHall(t)
	srv, err := Serve(tw, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	var fs []*follower
	for range 5 {
		fs = append(fs, follow(t, srv, "kind=run"))
	}
	var want []uint64
	for i := range 1000 { // faster than they are sent, so that many are queued at Close
		want = append(want, tw.Engine.Commit(schema.Event{Kind: "run", Path: tw.Engine.M.Site, Message: fmt.Sprint(i)}))
	}
	srv.Close()
	allEnded(t, srv)
	for i, f := range fs {
		wait(t, "the stream did not end", f.done)
		if f.err != nil {
			t.Errorf("follower %d: the stream was cut: %v", i, f.err)
		}
		if fmt.Sprint(f.seqs) != fmt.Sprint(want) {
			t.Errorf("follower %d has %d events, want the %d committed before Close, in order", i, len(f.seqs), len(want))
		}
	}
}

// A request in flight is still answered, here the one that brings the estate down.
func TestCloseWaitsForTheRequestInFlight(t *testing.T) {
	tw := upMixedHall(t)
	srv, err := Serve(tw, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := follow(t, srv, "")
	c, err := net.Dial("tcp", srv.Info.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "POST /v1/down HTTP/1.1\r\nHost: twin\r\nAuthorization: Bearer %s\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", srv.Info.Token)
	br := bufio.NewReader(c)
	if l, err := br.ReadString('\n'); err != nil || !strings.Contains(l, "100 Continue") {
		t.Fatalf("%q, %v: want the server to ask for the body", l, err)
	}
	_, _ = br.ReadString('\n')
	done := closing(srv)
	wait(t, "the stream did not end", f.done) // so Close is under way
	select {
	case <-done:
		t.Fatal("Close did not wait for the request")
	default:
	}
	io.WriteString(c, "{}")
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || err != nil || !strings.Contains(string(b), `"down": true`) {
		t.Errorf("down: %d %q %v", resp.StatusCode, b, err)
	}
	wait(t, "Close did not return", done)
	allEnded(t, srv)
	wait(t, "Down was not closed", srv.Down)
}

// Close more than once, during an apply's restart, and with a stream that opens after it: none
// panics, and no stream stays open.
func TestCloseTwiceAndDuringAnApply(t *testing.T) {
	tw := upMixedHall(t)
	srv, err := Serve(tw, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	restarting, goOn := make(chan struct{}), make(chan struct{})
	srv.Restart = func(old *twin.Twin, _ *schema.Estate, _ string) (*twin.Twin, error) {
		close(restarting)
		<-goOn
		return old, nil
	}
	f := follow(t, srv, "")
	if p, code := srv.apply([]Op{{Op: "rack.add", Row: "b", Name: "b04", Position: 4, Format: "generic/hgx-8gpu"}}, "", false); code != http.StatusAccepted {
		t.Fatalf("apply: %d %v", code, p.Problems)
	}
	wait(t, "the apply did not restart the estate", restarting)
	wait(t, "the apply did not end the stream", f.done)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(srv.Close)
	}
	wg.Wait()
	allEnded(t, srv)
	close(goOn)
	for {
		srv.genMu.Lock()
		over := !srv.restarting
		srv.genMu.Unlock()
		if over {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// the apply made new streams possible; a request that Close let in still gets one that ends
	r := httptest.NewRequest("GET", "/v1/events/stream", nil)
	r.Header.Set("Authorization", "Bearer "+srv.Info.Token)
	w, late := httptest.NewRecorder(), make(chan struct{})
	go func() { srv.ServeHTTP(w, r); close(late) }()
	wait(t, "a stream opened while closing did not end", late)
	if w.Code != http.StatusOK {
		t.Errorf("a stream opened while closing: %d", w.Code)
	}
}
