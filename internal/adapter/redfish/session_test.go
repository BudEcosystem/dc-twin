package redfish

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

const sessionsPath = engine.SessionServicePath + "/Sessions"

// upVirtual brings an example estate up on a clock the test moves.
func upVirtual(t *testing.T, estate string) (*twin.Twin, *Adapter) {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/" + estate + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	est.Spec.Clock, est.Spec.Adapters.Redfish.Auth = "virtual", ""
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	return tw, tw.Adapter("redfish").(*Adapter)
}

// call makes one request with a session's token, or none.
func (b *bmc) call(method, path, token, body string) (int, http.Header, map[string]any) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("X-Auth-Token", token)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	var doc map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &doc)
	return w.Code, w.Header(), doc
}

func (b *bmc) login(t *testing.T) (token, uri string) {
	t.Helper()
	code, h, _ := b.call("POST", sessionsPath, "", fmt.Sprintf(`{"UserName":%q,"Password":%q}`, b.dev.Identity.BMCUser, b.dev.Identity.BMCPassword))
	if code != http.StatusCreated {
		t.Fatalf("%s: login: %d", b.dev.Path, code)
	}
	return h.Get("X-Auth-Token"), h.Get("Location")
}

// Every BMC's sessions last as long as it advertises and half an hour at least, counted from their
// last use. It advertises what was captured: 30 s on an HPE, which nothing shows it enforces.
func TestSessionsExpireUnused(t *testing.T) {
	tw, a := upVirtual(t, "oracle-libredfish")
	advertised := map[float64]bool{} // in seconds
	for _, d := range tw.Engine.M.Devices {
		b := a.bmcs[d.Path]
		if b == nil {
			continue
		}
		if acct, ok := a.eng.Authenticate(d, d.Identity.BMCUser, d.Identity.BMCPassword); !ok || acct.PasswordChangeRequired {
			continue
		}
		tok, uri := b.login(t)
		_, _, doc := b.call("GET", engine.SessionServicePath, tok, "")
		s, ok := doc["SessionTimeout"].(float64)
		if !ok {
			t.Fatalf("%s advertises %v", d.Path, doc["SessionTimeout"])
		}
		if advertised[s] {
			continue // another BMC of this kind has shown it
		}
		advertised[s] = true
		idle := func(d time.Duration) {
			t.Helper()
			if err := tw.Engine.Advance(d); err != nil {
				t.Fatal(err)
			}
		}
		lasts := max(time.Duration(s)*time.Second, 30*time.Minute)
		// each request is a use, so it outlasts them all
		for _, unused := range []time.Duration{40 * time.Second, lasts - time.Minute, lasts, lasts} {
			idle(unused)
			if code, _, _ := b.call("GET", uri, tok, ""); code != 200 {
				t.Fatalf("%s advertises %v s: %d after %s unused", d.Path, s, code, unused)
			}
		}
		other, _ := b.login(t)
		idle(lasts / 2)
		if code, _, _ := b.call("GET", uri, other, ""); code != 200 { // reading a session is no use of it
			t.Fatalf("%s: its session is gone at half its time: %d", d.Path, code)
		}
		idle(lasts/2 + time.Second)
		if code, _, _ := b.call("GET", "/redfish/v1/Systems", tok, ""); code != http.StatusUnauthorized {
			t.Errorf("%s advertises %v s: %d with a session unused for over %s, want 401", d.Path, s, code, lasts)
		}
		if code, _, _ := b.call("GET", uri, other, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d for the expired session, want 404", d.Path, code)
		}
		if code, _, _ := b.call("DELETE", uri, other, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d logging out of the expired session, want 404", d.Path, code)
		}
		if _, _, doc := b.call("GET", sessionsPath, other, ""); doc["Members@odata.count"] != 1.0 {
			t.Errorf("%s lists %v sessions, want the live one", d.Path, doc["Members@odata.count"])
		}
	}
	for _, s := range []float64{30, 1800, 3600} { // an HPE, a generated tree, a Delta shelf
		if !advertised[s] {
			t.Errorf("no BMC advertises %v s: this test no longer looks at what it should", s)
		}
	}
	t.Logf("advertised, in seconds: %v", advertised)
}

// anyBMC is a BMC that takes its factory password, with an event stream if asked for.
func anyBMC(t *testing.T, a *Adapter, stream bool) *bmc {
	t.Helper()
	for _, d := range a.eng.M.Devices {
		b := a.bmcs[d.Path]
		if b == nil || stream && b.sseURI() == "" {
			continue
		}
		if acct, ok := a.eng.Authenticate(d, d.Identity.BMCUser, d.Identity.BMCPassword); ok && !acct.PasswordChangeRequired {
			return b
		}
	}
	t.Skip("no such BMC in the lab")
	return nil
}

// A client that logs in every second and never out leaves no more sessions than half an hour and the
// minute between two clean-ups hold, however long it goes on, and a GET costs no more for them.
func TestLeakedSessionsAreForgotten(t *testing.T) {
	tw, a := upVirtual(t, "lab-model")
	b := anyBMC(t, a, false)
	tok, _ := b.login(t)
	most := 0
	for range 2 * 3600 {
		if _, err := a.eng.CreateSession(engine.Request{Path: b.dev.Path, Canonical: "session.create", Source: testSrc},
			b.dev.Identity.BMCUser, b.dev.Identity.BMCPassword); err != nil {
			t.Fatal(err)
		}
		_ = tw.Engine.Advance(time.Second)
		if _, ok := a.eng.SessionByToken(b.dev, tok); !ok {
			t.Fatal("the session in use was dropped")
		}
		a.eng.Read(func(*model.Model) { most = max(most, len(b.dev.State.Sessions)) })
	}
	if most > 1+31*60+1 {
		t.Errorf("up to %d sessions kept, with a login a second for two hours", most)
	}
	t.Logf("up to %d sessions kept", most)
}

// The timeout is the client's to set, within what the schema allows, and holds at once.
func TestASetSessionTimeoutHolds(t *testing.T) {
	tw, a := upVirtual(t, "lab-model")
	b := anyBMC(t, a, false)
	tok, _ := b.login(t)
	for _, bad := range []string{"0", "29", "86401", "60.5", `"60"`} {
		if code, _, _ := b.call("PATCH", engine.SessionServicePath, tok, `{"SessionTimeout": `+bad+`}`); code != http.StatusBadRequest {
			t.Errorf("SessionTimeout %s: %d, want 400", bad, code)
		}
	}
	set := func(s int) {
		t.Helper()
		if code, _, _ := b.call("PATCH", engine.SessionServicePath, tok, fmt.Sprintf(`{"SessionTimeout": %d}`, s)); code >= 300 {
			t.Fatalf("SessionTimeout %d: %d", s, code)
		}
		if _, _, doc := b.call("GET", engine.SessionServicePath, tok, ""); doc["SessionTimeout"] != float64(s) {
			t.Fatalf("advertises %v, want %d", doc["SessionTimeout"], s)
		}
	}
	set(60) // shorter than what a captured number is held to: this one the client asked for
	brief, _ := b.login(t)
	for _, tc := range []struct {
		idle time.Duration
		want int
	}{{time.Minute, 200}, {61 * time.Second, http.StatusUnauthorized}} {
		_ = tw.Engine.Advance(tc.idle)
		if code, _, _ := b.call("GET", "/redfish/v1/Systems", brief, ""); code != tc.want {
			t.Errorf("SessionTimeout 60: %d after %s unused, want %d", code, tc.idle, tc.want)
		}
	}
	tok, _ = b.login(t)
	old, _ := b.login(t)
	for range 3 {
		_ = tw.Engine.Advance(40 * time.Second)
		if code, _, _ := b.call("GET", "/redfish/v1/Systems", tok, ""); code != 200 {
			t.Fatalf("%d after 40 s of 60", code)
		}
	}
	set(3600) // longer, but no session that expired comes back
	if code, _, _ := b.call("GET", "/redfish/v1/Systems", old, ""); code != http.StatusUnauthorized {
		t.Errorf("%d with a session that had expired before the timeout was raised", code)
	}
	_ = tw.Engine.Advance(50 * time.Minute)
	if code, _, _ := b.call("GET", "/redfish/v1/Systems", tok, ""); code != 200 {
		t.Errorf("%d after 50 min of 60", code)
	}
}

// A session holds as long as its event stream is open, and its timeout counts from the stream's end.
func TestAnOpenEventStreamKeepsItsSession(t *testing.T) {
	tw, a := upVirtual(t, "lab-model")
	b := anyBMC(t, a, true)
	srv := httptest.NewServer(b)
	defer srv.Close()
	tok, uri := b.login(t)
	_, _, doc := b.call("GET", engine.SessionServicePath, tok, "")
	timeout := max(time.Duration(doc["SessionTimeout"].(float64))*time.Second, 30*time.Minute)
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+b.sseURI(), nil)
	req.Header.Set("X-Auth-Token", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", resp, err)
	}
	defer resp.Body.Close()
	streams := func() (n int32) {
		a.eng.Read(func(*model.Model) {
			for _, s := range b.dev.State.Sessions {
				if s.Token == tok {
					n = s.Use.Streams.Load()
				}
			}
		})
		return n
	}
	eventually(t, "the stream to hold its session", func() bool { return streams() == 1 })
	_ = tw.Engine.Advance(10 * timeout)
	other, _ := b.login(t) // which forgets the sessions that expired
	if code, _, _ := b.call("GET", uri, other, ""); code != 200 {
		t.Fatalf("the session of an open stream: %d after ten timeouts", code)
	}
	tw.Engine.Seed(b.dev.Path, "still streaming", func(*model.Device) {})
	for sc := bufio.NewReader(resp.Body); ; {
		line, err := sc.ReadString('\n')
		if err == io.EOF || err != nil {
			t.Fatalf("the stream ended: %v", err)
		}
		if strings.Contains(line, "still streaming") {
			break
		}
	}
	hangUp()
	eventually(t, "the stream to let go", func() bool { return streams() == 0 })
	_ = tw.Engine.Advance(timeout)
	if code, _, _ := b.call("GET", "/redfish/v1/Systems", tok, ""); code != 200 {
		t.Errorf("%d a timeout after the stream closed", code)
	}
	_ = tw.Engine.Advance(timeout + time.Second)
	if code, _, _ := b.call("GET", "/redfish/v1/Systems", tok, ""); code != http.StatusUnauthorized {
		t.Errorf("%d over a timeout after its last use, want 401", code)
	}
}

// Work, not time: a GET copies the BMC's sessions only to show them, and then once. Before, every
// GET copied and sorted them all.
func TestAGetCopiesTheSessionsOnlyToShowThem(t *testing.T) {
	_, a := upVirtual(t, "lab-model")
	b := anyBMC(t, a, false)
	copies := 0
	a.sessions = func(d *model.Device) []model.Session { copies++; return a.eng.Sessions(d) }
	tok, uri := b.login(t)
	for range 9 {
		b.login(t)
	}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/redfish/v1", 0}, {"/redfish/v1/Systems", 0}, {"/redfish/v1/Chassis", 0}, {engine.SessionServicePath, 0},
		{sessionsPath, 1}, {uri, 1}, {sessionsPath + "?$expand=.", 1},
	} {
		copies = 0
		code, _, doc := b.call("GET", tc.path, tok, "")
		if code != 200 || copies != tc.want {
			t.Errorf("GET %s: %d, %d copies of the sessions, want %d", tc.path, code, copies, tc.want)
		}
		if strings.HasPrefix(tc.path, sessionsPath) && tc.path != uri && doc["Members@odata.count"] != 10.0 {
			t.Errorf("GET %s shows %v sessions, want 10", tc.path, doc["Members@odata.count"])
		}
	}
}
