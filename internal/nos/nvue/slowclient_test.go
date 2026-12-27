package nvue

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// slowServer is a switch's NVUE served over HTTP, and an open revision of it.
func slowServer(t *testing.T, apply Applier) (*Server, *httptest.Server, string) {
	t.Helper()
	if apply == nil {
		apply = func(context.Context, Files) (string, error) { return "ok", nil }
	}
	srv := NewServer(leaf(), "secret", apply)
	if err := srv.ApplyStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, ts, openRevision(t, srv)
}

func openRevision(t *testing.T, srv *Server) string {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/nvue_v1/revision", nil)
	r.SetBasicAuth(User, "secret")
	srv.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	for id := range out {
		return id
	}
	t.Fatalf("POST revision: %d %s", w.Code, w.Body)
	return ""
}

// startPatch sends a PATCH's headers, announcing a body of n bytes, and returns when the server
// has begun to read the body: it answers "100 Continue" then, and not before.
func startPatch(t *testing.T, ts *httptest.Server, path string, n int) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	fmt.Fprintf(c, "PATCH /nvue_v1%s HTTP/1.1\r\nHost: x\r\nAuthorization: Basic %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n",
		path, base64.StdEncoding.EncodeToString([]byte(User+":secret")), n)
	br := bufio.NewReader(c)
	if l, err := br.ReadString('\n'); err != nil || !strings.Contains(l, "100 Continue") {
		t.Fatalf("PATCH %s: %q %v", path, l, err)
	}
	_, _ = br.ReadString('\n')
	return c, br
}

func answer(t *testing.T, br *bufio.Reader) (int, string) {
	t.Helper()
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// getOK is another client's GET. Its timeout is a hang's, not a measure of speed.
func getOK(t *testing.T, ts *httptest.Server, path string) {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+"/nvue_v1"+path, nil)
	req.SetBasicAuth(User, "secret")
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("GET %s beside a slow client: %v", path, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("GET %s: %d", path, res.StatusCode)
	}
}

// untouched checks that a revision is as it was opened: pending, with no change in it.
func untouched(t *testing.T, srv *Server, id string) {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	rv := srv.revs[id]
	if rv.state != statePending || len(rv.changes) != 0 || !reflect.DeepEqual(rv.tree, srv.applied) {
		t.Errorf("revision %s: %s, %d changes", id, rv.state, len(rv.changes))
	}
}

// A client that stalls while it sends a body, wherever a PATCH takes one, holds up no other
// request; and one that then leaves has changed nothing.
func TestStalledBodyHoldsUpNoOther(t *testing.T) {
	srv, ts, id := slowServer(t, nil)
	var conns []net.Conn
	for _, path := range []string{"/system?rev=" + id, "/revision/" + id, "/revision/applied"} {
		c, _ := startPatch(t, ts, path, 100)
		fmt.Fprint(c, `{"hostname":"half`)
		conns = append(conns, c)
		getOK(t, ts, "/system/hostname")
		getOK(t, ts, "/interface?rev="+id)
		getOK(t, ts, "/revision")
	}
	for _, c := range conns {
		c.Close()
	}
	ts.Close() // waits for the requests in progress to end
	untouched(t, srv, id)
}

// A body that arrives a byte at a time is the body it is, and other requests are answered between.
func TestDribbledBody(t *testing.T) {
	srv, ts, id := slowServer(t, nil)
	body := `{"hostname": "slow"}`
	c, br := startPatch(t, ts, "/system?rev="+id, len(body))
	for i := range body {
		fmt.Fprint(c, body[i:i+1])
		getOK(t, ts, "/system/hostname")
	}
	if st, b := answer(t, br); st != http.StatusOK || !strings.Contains(b, `"hostname":"slow"`) {
		t.Errorf("a dribbled PATCH: %d %s", st, b)
	}
	if n := len(srv.revs[id].changes); n != 1 {
		t.Errorf("%d changes", n)
	}
}

// A body that has not arrived in the time it has is refused and changes nothing, however
// regularly its bytes come.
func TestBodyTime(t *testing.T) {
	srv, ts, id := slowServer(t, nil)
	srv.bodyTime = 300 * time.Millisecond
	for _, path := range []string{"/system?rev=" + id, "/revision/" + id} {
		c, br := startPatch(t, ts, path, 1<<20)
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
					_, _ = c.Write([]byte(" "))
				}
			}
		}()
		if st, b := answer(t, br); st != http.StatusBadRequest {
			t.Errorf("PATCH %s: %d %s", path, st, b)
		}
		close(stop)
	}
	untouched(t, srv, id)
}

// The time a body has is not the time an apply has: one that outlasts it is not cut short.
func TestApplyOutlastsBodyTime(t *testing.T) {
	var srv *Server
	starting := true
	srv, ts, id := slowServer(t, func(ctx context.Context, _ Files) (string, error) {
		if starting {
			starting = false
			return "ok", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * srv.bodyTime):
			return "ok", nil
		}
	})
	srv.bodyTime = 200 * time.Millisecond
	c := caller{t, ts}
	if st, out := c.do("PATCH", "/nvue_v1/revision/"+id, map[string]any{"state": "apply"}, basic(User, "secret")); st != http.StatusOK || out["state"] != stateApplied {
		t.Errorf("apply: %d %v", st, out)
	}
	// and the connection serves on
	if st, _ := c.do("GET", "/nvue_v1/system", nil, basic(User, "secret")); st != http.StatusOK {
		t.Errorf("GET after it: %d", st)
	}
}

// lockWatch is a client's two ends, its body and its response, noting any use of them while the
// server's state lock is held.
type lockWatch struct {
	*httptest.ResponseRecorder
	srv  *Server
	body io.Reader
	held []string
}

func (l *lockWatch) check(what string) {
	if !l.srv.mu.TryLock() {
		l.held = append(l.held, what)
		return
	}
	l.srv.mu.Unlock()
}
func (l *lockWatch) Read(b []byte) (int, error) { l.check("read"); return l.body.Read(b) }
func (l *lockWatch) Write(b []byte) (int, error) {
	l.check("write")
	return l.ResponseRecorder.Write(b)
}

// No endpoint waits for its client with the state lock held, neither to send nor to read.
func TestNoClientIOUnderTheLock(t *testing.T) {
	srv, _, id := slowServer(t, nil)
	for _, x := range []struct{ method, path, body string }{
		{"GET", "/", ""}, {"GET", "/system", ""}, {"GET", "/interface?rev=" + id, ""}, {"GET", "/interface?rev=none", ""},
		{"GET", "/?diff=applied&rev=" + id, ""}, {"GET", "/revision", ""}, {"GET", "/revision/" + id, ""}, {"GET", "/revision/none", ""},
		{"GET", "/revision/applied", ""}, {"PATCH", "/revision/applied", `{"state": "save"}`}, {"PATCH", "/revision/applied", `{`},
		{"PATCH", "/system?rev=" + id, `{"hostname": "a"}`}, {"PATCH", "/system?rev=" + id, `{`}, {"PATCH", "/?rev=" + id, `{}`},
		{"PATCH", "/system?rev=none", `{}`}, {"DELETE", "/system/hostname?rev=" + id, ""},
		{"GET", "/dctwin/pending", ""}, {"POST", "/dctwin/pending", ""}, {"POST", "/dctwin/detach", ""}, {"POST", "/dctwin/save", ""},
		{"GET", "/dctwin/history", ""}, {"POST", "/system", `{"@reboot": {}}`}, {"POST", "/revision", `{}`},
		{"PATCH", "/revision/" + id, `{"state": "apply"}`}, {"DELETE", "/revision/" + id, ""},
	} {
		w := &lockWatch{ResponseRecorder: httptest.NewRecorder(), srv: srv, body: strings.NewReader(x.body)}
		r := httptest.NewRequest(x.method, "/nvue_v1"+x.path, w)
		r.SetBasicAuth(User, "secret")
		srv.ServeHTTP(w, r)
		if len(w.held) > 0 {
			t.Errorf("%s %s: %v with the lock held", x.method, x.path, w.held)
		}
		if w.Body.Len() == 0 {
			t.Errorf("%s %s: no response", x.method, x.path)
		}
	}
}

// What is wrong with the revision is said before what is wrong with the body, in the words they
// have.
func TestRefusalPrecedence(t *testing.T) {
	srv, _, open := slowServer(t, nil)
	done := openRevision(t, srv)
	do := func(method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/nvue_v1"+path, strings.NewReader(body))
		r.SetBasicAuth(User, "secret")
		srv.ServeHTTP(w, r)
		var out struct{ Detail string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Detail
	}
	do("PATCH", "/revision/"+done, `{"state": "apply"}`)
	big := `{"hostname": "` + strings.Repeat("a", 1<<20) + `"}`
	const noRev = "a change names its revision (?rev=<id>, from POST /nvue_v1/revision)"
	const apply = `apply a revision with {"state": "apply"}`
	const save = `revision applied takes {"state": "save"}`
	for _, x := range []struct {
		method, path, body string
		code               int
		detail             string
	}{
		{"PATCH", "/system", `{`, 400, noRev},
		{"PATCH", "/system?rev=none", `{`, 404, "no revision none"},
		{"PATCH", "/system?rev=" + done, `{`, 409, "revision " + done + " is applied"},
		{"PATCH", "/nothing?rev=" + open, `{`, 400, "the body is not JSON: unexpected end of JSON input"},
		{"PATCH", "/system?rev=" + open, ``, 400, "the body is not JSON: unexpected end of JSON input"},
		{"PATCH", "/system?rev=" + open, `{} {}`, 400, "the body is not JSON: invalid character '{' after top-level value"},
		{"PATCH", "/system?rev=" + open, big, 400, "the body is not JSON: unexpected end of JSON input"},
		{"PATCH", "/?rev=" + open, `[]`, 400, "the root takes an object"},
		{"DELETE", "/system/hostname?rev=none", `{`, 404, "no revision none"},
		{"DELETE", "/system/hostname?rev=" + open, `{`, 200, ""},
		{"PATCH", "/revision", `{`, 405, "PATCH"},
		{"PATCH", "/revision/none", `{`, 404, "no revision none"},
		{"PATCH", "/revision/" + done, `{`, 400, apply},
		{"PATCH", "/revision/" + done, `{"state": "apply"}`, 409, "revision " + done + " is applied"},
		{"PATCH", "/revision/" + open, `{"state": "save"}`, 400, apply},
		{"PATCH", "/revision/" + open, `{"state": "apply", "state-controls": {"confirm": 0}}`, 400, "state-controls confirm is a number of seconds"},
		{"PATCH", "/revision/applied", `{`, 400, save},
		{"PATCH", "/revision/applied", `{"state": "apply"}`, 400, save},
		{"PATCH", "/revision/applied", `{"state": "save"} and more`, 200, ""},
		{"POST", "/system", `{`, 400, "the body is not JSON: unexpected EOF"},
	} {
		if code, detail := do(x.method, x.path, x.body); code != x.code || detail != x.detail {
			t.Errorf("%s %s %.40s: %d %q, want %d %q", x.method, x.path, x.body, code, detail, x.code, x.detail)
		}
	}
}
