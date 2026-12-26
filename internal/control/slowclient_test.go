package control

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// pipes is a listener of in-memory connections, which buffer nothing: a client that stops reading
// or sending stalls the server at once, whatever the size.
type pipes struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.done:
		return nil, net.ErrClosed
	}
}
func (p *pipes) Close() error   { p.once.Do(func() { close(p.done) }); return nil }
func (p *pipes) Addr() net.Addr { return &net.UnixAddr{Name: "pipe"} }

// slowServer is a control API over mixed-hall that can also be reached through pipes.
func slowServer(t *testing.T) (*Server, *pipes) {
	t.Helper()
	srv, err := Serve(upMixedHall(t), "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	p := &pipes{conns: make(chan net.Conn), done: make(chan struct{})}
	go srv.srv.Serve(p)
	return srv, p
}

// open sends a request's head, and as much of a body as sent, on a connection of its own.
func open(t *testing.T, s *Server, p *pipes, method, path, sent string, length int, hdr ...string) net.Conn {
	t.Helper()
	c, served := net.Pipe()
	t.Cleanup(func() { c.Close() })
	p.conns <- served
	h := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: twin\r\nAuthorization: Bearer %s\r\n", method, path, s.Info.Token)
	if length > 0 {
		h += fmt.Sprintf("Content-Length: %d\r\n", length)
	}
	for _, x := range hdr {
		h += x + "\r\n"
	}
	if _, err := io.WriteString(c, h+"\r\n"+sent); err != nil {
		t.Fatal(err)
	}
	return c
}

func answer(t *testing.T, r io.Reader) (int, []byte) {
	t.Helper()
	resp, err := http.ReadResponse(bufio.NewReader(r), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b
}

func within(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", d, what)
		}
	}
}

// Clients that stop reading their response, or stop sending their request's body, hold up neither
// other calls nor an apply; when they go on, they are served.
func TestStalledClientsHoldUpNothing(t *testing.T) {
	s, p := slowServer(t)
	var restarts atomic.Int32
	s.Restart = func(old *twin.Twin, _ *schema.Estate, _ string) (*twin.Twin, error) {
		restarts.Add(1)
		return old, nil
	}
	var readers []io.Reader
	for _, path := range []string{"/v1/devices", "/v1/links", "/v1/estate"} {
		c := open(t, s, p, "GET", path, "", 0)
		first := make([]byte, 1)
		if _, err := io.ReadFull(c, first); err != nil {
			t.Fatal(err)
		}
		readers = append(readers, io.MultiReader(bytes.NewReader(first), c)) // the rest is left waiting
	}
	const fault = `{"select":"a01/compute-tray-07/gpu-2","fault":"nvidia/xid/xid-79","id":"slow"}`
	sender := open(t, s, p, "POST", "/v1/faults", fault[:20], len(fault))
	stream := get(t, "http://"+s.Info.Addr+"/v1/events/stream", s.Info.Token)
	defer stream.Body.Close()
	ended := make(chan struct{})
	go func() { io.Copy(io.Discard, stream.Body); close(ended) }()
	time.Sleep(50 * time.Millisecond) // the sender's request is under way

	cl := &http.Client{Timeout: 20 * time.Second}
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+s.Info.Addr+"/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.Info.Token)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, _ := call("GET", "/facility", ""); code != 200 {
		t.Fatalf("an ordinary call beside stalled clients: %d", code)
	}
	if code, out := call("POST", "/estate/apply", `{"ops":[{"op":"rack.remove","name":"b03"}]}`); code != 202 {
		t.Fatalf("apply: %d %v", code, out)
	}
	within(t, 20*time.Second, "the apply, beside stalled clients", func() bool {
		_, st := call("GET", "/status", "")
		return st["restarting"] == nil && restarts.Load() == 1
	})
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the event stream did not end on the apply")
	}
	if code, _ := call("GET", "/facility", ""); code != 200 {
		t.Fatalf("a call after the apply: %d", code)
	}
	for i, r := range readers {
		if code, b := answer(t, r); code != 200 || len(b) == 0 || i < 2 && !json.Valid(b) {
			t.Errorf("reader %d goes on: %d, %d bytes", i, code, len(b))
		}
	}
	if n := len(s.Twin().Engine.Faults("")); n != 0 {
		t.Fatalf("%d faults before the request asking for one was in", n)
	}
	if _, err := io.WriteString(sender, fault[20:]); err != nil {
		t.Fatal(err)
	}
	if code, b := answer(t, sender); code != 200 || len(s.Twin().Engine.Faults("")) != 1 {
		t.Errorf("the sender goes on: %d %s", code, b)
	}
}

// lastUse notes a request's answer being written, the last it does under the lock.
type lastUse struct {
	*httptest.ResponseRecorder
	running *atomic.Bool
}

func (w lastUse) Write(b []byte) (int, error) {
	w.running.Store(false)
	return w.ResponseRecorder.Write(b)
}

// An apply takes the twin down only when no request is using it.
func TestAnApplyWaitsForRunningRequests(t *testing.T) {
	s, _ := slowServer(t)
	var running, torn atomic.Bool
	s.Restart = func(old *twin.Twin, _ *schema.Estate, _ string) (*twin.Twin, error) {
		torn.Store(running.Load())
		return old, nil
	}
	sc := `apiVersion: dc-twin/v1alpha1
kind: Scenario
metadata: { name: long }
spec: { estate: {}, stack: {}, timeout: 1m, steps: [ { act: { seconds: 1 } } ] }
`
	base := "http://" + s.Info.Addr + "/v1"
	running.Store(true)
	done := make(chan int)
	go func() {
		b, _ := json.Marshal(map[string]any{"scenario": sc})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/scenarios/run", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+s.Info.Token)
		s.serve(lastUse{rec, &running}, req)
		done <- rec.Code
	}()
	within(t, 10*time.Second, "the scenario starts", func() bool {
		return len(s.Twin().Engine.Events(0, func(e schema.Event) bool { return e.Kind == "run" })) > 0
	})
	if code, b := post(t, base+"/estate/apply", s.Info.Token, map[string]any{"ops": []any{map[string]any{"op": "rack.remove", "name": "b03"}}}); code != 202 {
		t.Fatalf("apply: %d %s", code, b)
	}
	if code := <-done; code != 200 {
		t.Fatalf("the running scenario: %d", code)
	}
	within(t, 10*time.Second, "the apply", func() bool {
		s.genMu.Lock()
		defer s.genMu.Unlock()
		return !s.restarting
	})
	if torn.Load() {
		t.Fatal("the estate went down under a running request")
	}
}

// A client that stalls for the stall time is let go; one that is only slow is not, however long
// the whole takes, and neither is a request that runs for longer than it once its body is in.
func TestOnlyAStalledClientIsCutOff(t *testing.T) {
	s, p := slowServer(t)
	s.stall = time.Second
	const fault = `{"select":"a01/compute-tray-07/gpu-2","fault":"nvidia/xid/xid-79","id":"slow"}`
	t.Run("stalled reader", func(t *testing.T) {
		t.Parallel()
		c := open(t, s, p, "GET", "/v1/devices", "", 0)
		_, _ = io.ReadFull(c, make([]byte, 1))
		time.Sleep(3 * time.Second)
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Fatal(err)
		}
		// the pipe is closed, so nothing is left at the server's end to write to
		if _, err := c.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("still connected: %v", err)
		}
	})
	t.Run("stalled sender", func(t *testing.T) {
		t.Parallel()
		c := open(t, s, p, "POST", "/v1/power", `{"action":"off",`, 100)
		if code, b := answer(t, c); code != http.StatusBadRequest || !bytes.Contains(b, []byte("did not arrive")) {
			t.Fatalf("%d %s", code, b)
		}
	})
	t.Run("stalled sender without the token", func(t *testing.T) {
		t.Parallel()
		c := open(t, &Server{Info: Info{Token: "another"}}, p, "POST", "/v1/power", "{", 100)
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
		if b, err := io.ReadAll(c); err != nil || !bytes.HasPrefix(b, []byte("HTTP/1.1 401 ")) {
			t.Fatalf("not refused and let go: %v %s", err, b)
		}
	})
	t.Run("stalled stream", func(t *testing.T) {
		t.Parallel()
		c := open(t, s, p, "GET", "/v1/events/stream", "", 0)
		_, _ = io.ReadFull(c, make([]byte, 1))
		time.Sleep(3 * time.Second)
		if _, err := c.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("still connected: %v", err)
		}
	})
	t.Run("slow reader", func(t *testing.T) {
		t.Parallel()
		c := open(t, s, p, "GET", "/v1/links", "", 0)
		t0 := time.Now()
		slow := readerFunc(func(b []byte) (int, error) {
			if time.Since(t0) < 3*time.Second {
				time.Sleep(50 * time.Millisecond)
				b = b[:min(len(b), 2048)]
			}
			return c.Read(b)
		})
		code, b := answer(t, slow)
		if code != 200 || !json.Valid(b) || time.Since(t0) < 3*time.Second {
			t.Fatalf("%d, %d bytes in %s", code, len(b), time.Since(t0))
		}
	})
	t.Run("slow sender", func(t *testing.T) {
		t.Parallel()
		c := open(t, s, p, "POST", "/v1/faults", "", len(fault))
		for i := range fault {
			time.Sleep(30 * time.Millisecond)
			if _, err := io.WriteString(c, fault[i:i+1]); err != nil {
				t.Fatal(err)
			}
		}
		if code, b := answer(t, c); code != 200 {
			t.Fatalf("%d %s", code, b)
		}
	})
	t.Run("long request", func(t *testing.T) {
		t.Parallel()
		sc := "apiVersion: dc-twin/v1alpha1\nkind: Scenario\nmetadata: { name: long }\nspec: { estate: {}, stack: {}, timeout: 1m, steps: [ { act: { seconds: 2.5 } } ] }\n"
		c := open(t, s, p, "POST", "/v1/scenarios/run", sc, len(sc), "Content-Type: application/yaml")
		if code, b := answer(t, c); code != 200 || !bytes.Contains(b, []byte(`"verdict": "passed"`)) {
			t.Fatalf("%d %s", code, b)
		}
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

// watched is a client that looks, at everything it sends or takes, whether the twin is locked.
type watched struct {
	*httptest.ResponseRecorder
	s    *Server
	body io.Reader
	io   int
	held int
}

func (c *watched) look() {
	c.io++
	if !c.s.mu.TryLock() {
		c.held++
		return
	}
	c.s.mu.Unlock()
}
func (c *watched) Write(b []byte) (int, error) { c.look(); return c.ResponseRecorder.Write(b) }
func (c *watched) Read(b []byte) (int, error)  { c.look(); return c.body.Read(b) }

// No client is read from or written to while the twin is locked, and the response is what the
// handler wrote, plain or compressed.
func TestNoClientIOUnderTheLock(t *testing.T) {
	s, _ := slowServer(t)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/v1/links", ""}, {"GET", "/v1/layout", ""}, {"GET", "/v1/estate", ""}, {"GET", "/v1/estate?format=json", ""},
		{"GET", "/v1/devices/none", ""}, {"GET", "/v1/links?select=[", ""}, {"GET", "/v1/report?format=text", ""}, {"GET", "/v1/nothing", ""},
		{"POST", "/v1/events/stream", ""}, {"POST", "/v1/power", `{"select":"none"}`}, {"POST", "/v1/power", `not JSON`},
		{"POST", "/v1/faults", `{"select":"a01/**","fault":"none"}`}, {"POST", "/v1/estate/plan", `{"ops":[]}`},
		{"POST", "/v1/storage", `{"op":"none"}`}, {"POST", "/v1/dpu/emulation", `{}`}, {"POST", "/v1/critic/judge", `{"run":"none"}`},
		{"POST", "/v1/scenarios/run", `{"scenario":"no"}`},
	} {
		for _, enc := range []string{"", "gzip"} {
			request := func(w http.ResponseWriter, body io.Reader, f http.HandlerFunc) {
				r := httptest.NewRequest(c.method, c.path, body)
				r.Header.Set("Authorization", "Bearer "+s.Info.Token)
				r.Header.Set("Accept-Encoding", enc)
				f(w, r)
			}
			w := &watched{ResponseRecorder: httptest.NewRecorder(), s: s, body: strings.NewReader(c.body)}
			request(w, w, s.ServeHTTP)
			if w.held > 0 || w.io == 0 {
				t.Errorf("%s %s (%s): %d of %d reads and writes under the lock", c.method, c.path, enc, w.held, w.io)
			}
			direct := httptest.NewRecorder()
			request(direct, strings.NewReader(c.body), s.serve)
			if strings.HasPrefix(c.path, "/v1/report") || c.path == "/v1/estate/plan" {
				continue // they tell the time
			}
			if w.Code != direct.Code || fmt.Sprint(w.Header()) != fmt.Sprint(direct.Header()) || !bytes.Equal(w.Body.Bytes(), direct.Body.Bytes()) {
				t.Errorf("%s %s (%s): %d %v %d bytes, written directly %d %v %d bytes", c.method, c.path, enc,
					w.Code, w.Header(), w.Body.Len(), direct.Code, direct.Header(), direct.Body.Len())
			}
		}
	}
}

// A large response is held compressed, whether or not its client takes it so, and arrives as it was.
func TestALargeResponseIsHeldCompressed(t *testing.T) {
	big := bytes.Repeat([]byte(`{"ref":"r001/tray-01:eth0","kind":"osfp","network":"backend"},`), 300_000) // 18 MB
	for _, parts := range []int{1, 7} {
		rec := httptest.NewRecorder()
		h := &held{ResponseWriter: rec}
		for i := range parts {
			if n, err := h.Write(big[len(big)*i/parts : len(big)*(i+1)/parts]); err != nil || n == 0 {
				t.Fatal(n, err)
			}
		}
		if h.body.Cap() > maxPlain {
			t.Errorf("%d bytes kept for a response of %d", h.body.Cap(), len(big))
		}
		h.send()
		if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), big) {
			t.Errorf("in %d parts: %d, %d bytes arrived of %d", parts, rec.Code, rec.Body.Len(), len(big))
		}
	}
	// one compressed for its client already is not compressed again
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Encoding", "gzip")
	h := &held{ResponseWriter: rec}
	var z bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&z, gzip.NoCompression)
	_, _ = zw.Write(big)
	_ = zw.Close()
	_, _ = h.Write(z.Bytes())
	h.send()
	if !bytes.Equal(rec.Body.Bytes(), z.Bytes()) {
		t.Error("a compressed response was changed")
	}
}
