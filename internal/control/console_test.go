package control

import (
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

// TestAClientThatNamesItselfHasAShareOfStreams: past its share it is refused, which costs no one
// else a stream, and one that ends, closed or cut off, leaves its place.
func TestAClientThatNamesItselfHasAShareOfStreams(t *testing.T) {
	srv := serveRestartable(t)
	open := func(q string) *http.Response {
		return get(t, "http://"+srv.Info.Addr+"/v1/events/stream"+q, srv.Info.Token)
	}
	var held []*http.Response
	for i := 0; i < streamsPerClient; i++ {
		r := open("?client=a")
		defer r.Body.Close()
		if held = append(held, r); r.StatusCode != http.StatusOK {
			t.Fatalf("stream %d: %d", i, r.StatusCode)
		}
	}
	for q, want := range map[string]int{"?client=a": http.StatusTooManyRequests, "?client=b": http.StatusOK, "": http.StatusOK} {
		r := open(q)
		r.Body.Close()
		if r.StatusCode != want {
			t.Errorf("stream%s: %d, want %d", q, r.StatusCode, want)
		}
	}
	held[0].Body.Close()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		r := open("?client=a")
		r.Body.Close()
		if r.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a stream that ended keeps its place")
		}
	}
	for _, r := range held {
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
