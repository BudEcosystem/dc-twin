package control

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// serveRestartable serves a mixed hall whose applies restart it, as `dctwin up` does.
func serveRestartable(t *testing.T) *Server {
	t.Helper()
	opt := twin.Options{StateDir: t.TempDir(), Adapters: []string{"storage"}}
	tw, err := twin.Up(mixedHall, opt)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Serve(tw, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock() // it is serving already
	defer srv.mu.Unlock()
	srv.Restart = func(old *twin.Twin, est *schema.Estate, file string) (*twin.Twin, error) {
		reg, err := compile.Registry()
		if err != nil {
			return old, err
		}
		old.Down()
		return twin.UpEstate(est, file, reg, opt)
	}
	t.Cleanup(func() { srv.Close(); srv.Twin().Down() })
	return srv
}

func getBody(t *testing.T, srv *Server, path string) (int, string) {
	t.Helper()
	r := get(t, "http://"+srv.Info.Addr+"/v1"+path, srv.Info.Token)
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r.StatusCode, string(b)
}

// TestConsoleViewIsOptIn: only view=console changes an answer; another client's /devices and
// /links are the lists they were, whatever else it sends.
func TestConsoleViewIsOptIn(t *testing.T) {
	srv := serveRestartable(t)
	var v struct {
		Version string
		Full    bool
	}
	for _, p := range []string{"/devices", "/links"} {
		sel := map[string]string{"/devices": "select=**", "/links": ""}[p]
		_, b := getBody(t, srv, p+"?"+sel+"&view=console")
		if err := json.Unmarshal([]byte(b), &v); err != nil || v.Version == "" || !v.Full {
			t.Fatalf("%s: %v, version %q, full %v", p, err, v.Version, v.Full)
		}
		var list []map[string]any
		if _, b := getBody(t, srv, p+"?"+sel+"&since="+v.Version); json.Unmarshal([]byte(b), &list) != nil || len(list) == 0 || !strings.HasPrefix(b, "[\n  {\n") {
			t.Errorf("%s without view=console is not the plain list: %.80s", p, b)
		}
		if code, b := getBody(t, srv, p+"?select=a01/**&view=console"); code != 400 {
			t.Errorf("%s of a part of the estate: %d %.80s", p, code, b)
		}
	}
}

// TestAClientThatDoesNotReadHoldsUpNoApply: a response is written with no lock held, so a client
// that asked for the largest one and went away keeps the estate neither from restarting nor, with
// that, from answering anyone else.
func TestAClientThatDoesNotReadHoldsUpNoApply(t *testing.T) {
	srv := serveRestartable(t)
	for i := 0; i < 4; i++ {
		c, err := net.Dial("tcp", srv.Info.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.(*net.TCPConn).SetReadBuffer(4096)
		// more than the sockets' buffers take: the cabling several times over
		for j := 0; j < 20; j++ {
			fmt.Fprintf(c, "GET /v1/links HTTP/1.1\r\nHost: twin\r\nAuthorization: Bearer %s\r\n\r\n", srv.Info.Token)
		}
	}
	time.Sleep(3 * time.Second)
	locked := make(chan struct{})
	go func() { srv.mu.Lock(); srv.mu.Unlock(); close(locked) }() //nolint:staticcheck // what a restart takes
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("clients that do not read hold the server's lock")
	}
}

// openStream asks for an event stream, and lines are what comes on it until it ends.
func openStream(t *testing.T, srv *Server, q string) (int, <-chan string) {
	t.Helper()
	r := get(t, "http://"+srv.Info.Addr+"/v1/events/stream"+q, srv.Info.Token)
	t.Cleanup(func() { r.Body.Close() })
	lines := make(chan string, 1000)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(r.Body); sc.Scan(); {
			if sc.Text() != "" {
				lines <- sc.Text()
			}
		}
	}()
	return r.StatusCode, lines
}

func nextLine(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case l, ok := <-lines:
		if !ok {
			return "ended"
		}
		return l
	case <-time.After(time.Minute):
		t.Fatal("nothing on the stream")
		return ""
	}
}

// TestAClientThatNamesItselfHasAShareOfStreams: past its share it is refused and its streams are
// told, and a page's next stream ends the one before.
func TestAClientThatNamesItselfHasAShareOfStreams(t *testing.T) {
	srv := serveRestartable(t)
	var held []<-chan string
	for i := 0; i < streamsPerClient; i++ {
		code, lines := openStream(t, srv, fmt.Sprintf("?client=a&page=%d", i))
		if held = append(held, lines); code != http.StatusOK {
			t.Fatalf("stream %d: %d", i, code)
		}
	}
	// a page that opens another, its connection having been cut off, has its own place
	code, again := openStream(t, srv, "?client=a&page=0")
	if l := nextLine(t, held[0]); code != http.StatusOK || l != "ended" {
		t.Errorf("a page's second stream: %d, and its first had %q, want it ended", code, l)
	}
	held[0] = again
	eng := srv.Twin().Engine
	seen := eng.Commit(schema.Event{Kind: "twin", Message: "seen"})
	next := eng.Commit(schema.Event{Kind: "twin", Message: "not seen"})
	code, body := getBody(t, srv, fmt.Sprintf("/events/stream?client=a&page=new&since=%d&limit=10", seen))
	var refused struct{ Events []schema.Event }
	if err := json.Unmarshal([]byte(body), &refused); err != nil || code != http.StatusTooManyRequests || len(refused.Events) != 1 || refused.Events[0].Seq != next {
		t.Errorf("one stream too many: %d %v %s, want refused with event %d", code, err, body, next)
	}
	for i, lines := range held {
		l := nextLine(t, lines)
		for strings.HasPrefix(l, "id: ") || strings.HasPrefix(l, "data: ") {
			l = nextLine(t, lines)
		}
		if l != ": crowded" {
			t.Errorf("stream %d was told %q", i, l)
		}
	}
	if code, _ := openStream(t, srv, "?client=b&page=new"); code != http.StatusOK {
		t.Errorf("another client's stream: %d", code)
	}
}

// TestAStreamThatEndsLeavesItsPlace, closed or cut off.
func TestAStreamThatEndsLeavesItsPlace(t *testing.T) {
	srv := serveRestartable(t)
	for i := 0; i < 3*streamsPerClient; i++ {
		r := get(t, "http://"+srv.Info.Addr+"/v1/events/stream?client=a", srv.Info.Token)
		if r.StatusCode == http.StatusTooManyRequests {
			i-- // the last has not been seen to end yet
			time.Sleep(20 * time.Millisecond)
		}
		r.Body.Close()
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		srv.streamsMu.Lock()
		n := len(srv.streams)
		srv.streamsMu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d clients still counted", n)
		}
	}
}

// TestAClientThatDoesNotNameItselfIsNeverCounted: any number of its streams are open, are not
// refused or told anything, and carry every event, while a client that names itself is crowded.
func TestAClientThatDoesNotNameItselfIsNeverCounted(t *testing.T) {
	srv := serveRestartable(t)
	var plain []<-chan string
	for i := 0; i < 4*streamsPerClient; i++ {
		q := []string{"", "?reads=false", "?page=x"}[i%3] // a page alone names no one
		code, lines := openStream(t, srv, q)
		if plain = append(plain, lines); code != http.StatusOK {
			t.Fatalf("stream %d%s: %d", i, q, code)
		}
	}
	for i := 0; i <= streamsPerClient; i++ {
		openStream(t, srv, fmt.Sprintf("?client=a&page=%d", i))
	}
	srv.streamsMu.Lock()
	n := len(srv.streams)
	srv.streamsMu.Unlock()
	if n != 1 {
		t.Errorf("%d clients are counted, want the one that named itself", n)
	}
	id := srv.Twin().Engine.Commit(schema.Event{Kind: "twin", Message: "the event after"})
	for i, lines := range plain {
		if l := nextLine(t, lines); l != fmt.Sprintf("id: %d", id) {
			t.Errorf("stream %d had %q first, want event %d", i, l, id)
		}
	}
}

// TestConsoleClientFollowsTheTwin runs the console's own client, console/js/live.js, against a
// twin (testdata/live_test.js): what it holds is the full lists after acts, a storm on a slow link,
// a hung connection, eight windows of one browser, another client's apply, and against a twin from before versions.
func TestConsoleClientFollowsTheTwin(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if v, _ := exec.Command(node, "-p", "+process.versions.node.split('.')[0] >= 18").Output(); strings.TrimSpace(string(v)) != "true" {
		t.Skip("node is older than 18 (no fetch)")
	}
	srv := serveRestartable(t)
	cmd := exec.Command(node, "testdata/live_test.js", "../../console", "http://"+srv.Info.Addr, srv.Info.Token)
	timer := time.AfterFunc(8*time.Minute, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
