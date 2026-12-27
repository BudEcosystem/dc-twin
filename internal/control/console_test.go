package control

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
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

// TestConsoleViewHasWhatTheConsoleReads: no field that only the full list has is read by the
// console's client. One it comes to read is added to the engine's consoleDevice.
func TestConsoleViewHasWhatTheConsoleReads(t *testing.T) {
	srv := serveRestartable(t)
	names := func(path string) map[string]bool {
		_, b := getBody(t, srv, path)
		var v any
		if err := json.Unmarshal([]byte(b), &v); err != nil {
			t.Fatal(err)
		}
		if o, ok := v.(map[string]any); ok {
			v = o["devices"]
		}
		out := map[string]bool{}
		var walk func(any)
		walk = func(v any) {
			switch v := v.(type) {
			case []any:
				for _, x := range v {
					walk(x)
				}
			case map[string]any:
				for k, x := range v {
					out[k] = true
					walk(x)
				}
			}
		}
		walk(v)
		return out
	}
	js, err := os.ReadFile("../../console/js/live.js")
	if err != nil {
		t.Fatal(err)
	}
	drawn, left := names("/devices?view=console"), 0
	others := map[string]bool{"u": true, "protocol": true} // read of the layout's devices and of an event's request
	for f := range names("/devices?select=**") {
		if drawn[f] || others[f] {
			continue
		}
		left++
		if m := regexp.MustCompile(`.*(\.|\[')` + regexp.QuoteMeta(f) + `\b.*`).Find(js); m != nil {
			t.Errorf("live.js reads %q, which view=console leaves out: add it to consoleDevice, or to others here if it is no device's:%s", f, m)
		}
	}
	if left == 0 {
		t.Error("nothing is left out: the lists were not compared")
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
	// and so is one it opens from then on
	if code, lines := openStream(t, srv, "?client=a&page=1"); code != http.StatusOK || nextLine(t, lines) != ": crowded" {
		t.Errorf("a crowded client's next stream: %d, or it was not told", code)
	}
	if code, lines := openStream(t, srv, "?client=b&page=new"); code != http.StatusOK {
		t.Errorf("another client's stream: %d", code)
	} else if id := eng.Commit(schema.Event{Kind: "twin", Message: "for all"}); nextLine(t, lines) != fmt.Sprintf("id: %d", id) {
		t.Error("another client was told something")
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
