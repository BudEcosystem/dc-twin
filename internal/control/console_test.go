package control

import (
	"encoding/json"
	"io"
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

// TestConsoleClientFollowsTheTwin runs the console's own client, console/js/live.js, against a
// twin (testdata/live_test.js): what it holds is the full lists after acts, a storm on a slow link,
// a hung connection, another client's apply, and against a twin from before versions.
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
	timer := time.AfterFunc(3*time.Minute, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
