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

// upVirtual brings the lab up on a clock the test moves.
func upVirtual(t *testing.T) (*twin.Twin, *Adapter) {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	est.Spec.Clock = "virtual"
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

// Every BMC's sessions last as long as it advertises, counted from their last use.
func TestSessionsExpireAsAdvertised(t *testing.T) {
	tw, a := upVirtual(t)
	advertised := map[time.Duration]bool{}
	for _, b := range a.bmcs {
		if acct, ok := a.eng.Authenticate(b.dev, b.dev.Identity.BMCUser, b.dev.Identity.BMCPassword); !ok || acct.PasswordChangeRequired {
			continue
		}
		tok, uri := b.login(t)
		_, _, doc := b.call("GET", engine.SessionServicePath, tok, "")
		s, ok := doc["SessionTimeout"].(float64)
		if !ok {
			t.Fatalf("%s advertises %v", b.dev.Path, doc["SessionTimeout"])
		}
		timeout := time.Duration(s) * time.Second
		if advertised[timeout] {
			continue // another BMC of this kind has shown it
		}
		advertised[timeout] = true
		advance := func(d time.Duration) {
			t.Helper()
			if err := tw.Engine.Advance(d); err != nil {
				t.Fatal(err)
			}
		}
		// used just in time, over and over, it lasts well past its timeout
		for range 5 {
			advance(timeout)
			if code, _, _ := b.call("GET", uri, tok, ""); code != 200 {
				t.Fatalf("%s: %d after %s unused, which is what it advertises", b.dev.Path, code, timeout)
			}
		}
		other, _ := b.login(t)
		advance(timeout / 2)
		if code, _, _ := b.call("GET", uri, other, ""); code != 200 { // reading a session is no use of it
			t.Fatalf("%s: its session is gone at half its timeout: %d", b.dev.Path, code)
		}
		advance(timeout/2 + time.Second)
		if code, _, _ := b.call("GET", "/redfish/v1/Systems", tok, ""); code != http.StatusUnauthorized {
			t.Errorf("%s: %d with a session unused for over %s, want 401", b.dev.Path, code, timeout)
		}
		if code, _, _ := b.call("GET", uri, other, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d for the expired session, want 404", b.dev.Path, code)
		}
		if code, _, _ := b.call("DELETE", uri, other, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d logging out of the expired session, want 404", b.dev.Path, code)
		}
		if _, _, doc := b.call("GET", sessionsPath, other, ""); doc["Members@odata.count"] != 1.0 {
			t.Errorf("%s lists %v sessions, want the live one", b.dev.Path, doc["Members@odata.count"])
		}
	}
	if len(advertised) == 0 {
		t.Fatal("no BMC to log in to")
	}
	t.Logf("timeouts advertised: %v", advertised)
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

// A client that logs in again and again and never out leaves no more sessions than a timeout and a
// minute hold.
func TestLeakedSessionsAreForgotten(t *testing.T) {
	tw, a := upVirtual(t)
	b := anyBMC(t, a, false)
	if code, _, _ := b.call("GET", engine.SessionServicePath, "", ""); code != http.StatusUnauthorized {
		t.Fatalf("%d without a session", code)
	}
	tok, _ := b.login(t)
	if code, _, _ := b.call("PATCH", engine.SessionServicePath, tok, `{"SessionTimeout": 60}`); code >= 300 {
		t.Fatalf("PATCH SessionTimeout: %d", code)
	}
	for range 100 {
		b.login(t)
		_ = tw.Engine.Advance(10 * time.Second)
	}
	held := 0
	a.eng.Read(func(*model.Model) { held = len(b.dev.State.Sessions) })
	if held > 13 {
		t.Errorf("%d sessions kept of 101, with a login every 10 s and a timeout of 60 s", held)
	}
}

// The timeout is the client's to set, within what the schema allows, and holds at once.
func TestASetSessionTimeoutHolds(t *testing.T) {
	tw, a := upVirtual(t)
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
	set(60)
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
	tw, a := upVirtual(t)
	b := anyBMC(t, a, true)
	srv := httptest.NewServer(b)
	defer srv.Close()
	tok, uri := b.login(t)
	_, _, doc := b.call("GET", engine.SessionServicePath, tok, "")
	timeout := time.Duration(doc["SessionTimeout"].(float64)) * time.Second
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
	_, a := upVirtual(t)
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
