package ufm

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// UFM's logs as NVIDIA's AI Cloud Validation reads them (OBS13-01: app/logs/history_events with
// page_number and rpp, a {"content": [...]} page; OBS12-01: app/logs/SM?length=n, a {"content":
// "<text>"}), filled by what the fabric does (D90): the SM coming up, a pulled InfiniBand cable's
// two ports going down and up again, and a partition key's life.
func TestLogsFollowTheFabric(t *testing.T) {
	tw := upLab(t, "ufm")
	a := tw.Adapter("ufm").(*Adapter)
	cred := a.Credentials()[0]
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, cred.URL+"/ufmRestV3/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Basic "+cred.Token)
		req.Header.Set("Content-Type", "application/json")
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return res.StatusCode, out
	}
	events := func(rpp int) []map[string]any {
		t.Helper()
		st, out := call("GET", "app/logs/history_events?page_number=1&rpp="+itoa(rpp), "")
		list, ok := out["content"].([]any)
		if st != 200 || !ok {
			t.Fatalf("history_events: %d %v", st, out)
		}
		var evs []map[string]any
		for _, e := range list {
			evs = append(evs, e.(map[string]any))
		}
		return evs
	}
	text := func(typ string) string {
		t.Helper()
		st, out := call("GET", "app/logs/"+typ+"?length=1000", "")
		s, ok := out["content"].(string)
		if st != 200 || !ok {
			t.Fatalf("app/logs/%s: %d %v", typ, st, out)
		}
		return s
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("never: %s", what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	count := func(name string) int {
		n := 0
		for _, e := range events(1000) {
			if e["name"] == name {
				n++
			}
		}
		return n
	}

	// the SM came up with the UFM
	evs := events(10)
	if len(evs) == 0 || evs[0]["name"] != "SM state change" || evs[0]["timestamp"] == "" {
		t.Fatalf("the first events: %v", evs)
	}
	if sm := text("SM"); !strings.Contains(sm, "SUBNET UP") || !strings.Contains(sm, "Entering MASTER state") {
		t.Fatalf("the SM log: %q", sm)
	}
	if ufm := text("UFM"); !strings.Contains(ufm, "UFM "+DefaultVersion+" started") {
		t.Fatalf("the UFM log: %q", ufm)
	}

	// a pulled cable: both of its ports down, the SM's notice; cleared, both up
	guid := guidOf(tw, "site-1/hall-a/a01/compute-tray-07:cx8-0")
	fv, err := tw.Engine.Inject("a01/compute-tray-07:cx8-0", "generic/link/cable-pulled", nil, "", actor)
	if err != nil {
		t.Fatal(err)
	}
	waitFor("two Link is Down events", func() bool { return count("Link is Down") == 2 })
	var down map[string]any
	for _, e := range events(10) {
		if e["name"] == "Link is Down" && strings.HasPrefix(e["object_name"].(string), guid+"_") {
			down = e
		}
	}
	if down == nil || down["severity"] != "Critical" || !strings.Contains(down["object_path"].(string), "Computer:") ||
		!strings.Contains(down["description"].(string), "Link went down") {
		t.Fatalf("the host port's event: %v", down)
	}
	if sm := text("SM"); !strings.Contains(sm, "num:65 (GID out of service)") || !strings.Contains(sm, "num:128 (Link state change)") {
		t.Fatalf("the SM log after the pull: %q", sm)
	}
	if ev := text("Event"); !strings.Contains(ev, "[329] CRITICAL [Fabric_Topology] Port") {
		t.Fatalf("event.log after the pull: %q", ev)
	}
	if _, err := tw.Engine.Clear(fv[0].ID, "", actor); err != nil {
		t.Fatal(err)
	}
	waitFor("two Link is Up events", func() bool { return count("Link is Up") == 2 })
	if !strings.Contains(text("SM"), "num:64 (GID in service)") {
		t.Fatal("no GID in service notice")
	}

	// a partition key's life
	if st, out := call("POST", "resources/pkeys/add", `{"pkey": "0x10", "index0": true, "ip_over_ib": true}`); st != 200 {
		t.Fatalf("pkeys/add: %d %v", st, out)
	}
	if st, out := call("POST", "resources/pkeys", `{"pkey": "0x10", "guids": ["`+strings.TrimPrefix(guid, "0x")+`"], "membership": "full"}`); st != 200 {
		t.Fatalf("pkeys guids: %d %v", st, out)
	}
	if st, out := call("DELETE", "resources/pkeys/0x10", ""); st != 200 {
		t.Fatalf("pkeys delete: %d %v", st, out)
	}
	for _, name := range []string{"Partition Key Added", "Partition Key Membership Changed", "Partition Key Removed"} {
		if count(name) != 1 {
			t.Errorf("%s: %d events", name, count(name))
		}
	}
	if !strings.Contains(text("SM"), "partitions.conf reread") {
		t.Error("the SM did not take the partition change")
	}

	// paging, newest first
	all := events(1000)
	p2 := func() []map[string]any {
		_, out := call("GET", "app/logs/history_events?page_number=2&rpp=2", "")
		var evs []map[string]any
		for _, e := range out["content"].([]any) {
			evs = append(evs, e.(map[string]any))
		}
		return evs
	}()
	if len(p2) != 2 || p2[0]["id"] != all[2]["id"] || all[0]["id"].(float64) <= all[1]["id"].(float64) {
		t.Fatalf("page 2: %v of %v", p2, all)
	}
	if st, _ := call("GET", "app/logs/SM?length=0", ""); st != 400 {
		t.Errorf("length 0: %d", st)
	}
	if st, _ := call("GET", "app/logs/Nope", ""); st != 404 {
		t.Errorf("an unknown log: %d", st)
	}
	t.Logf("SM log:\n%s", text("SM"))
	t.Logf("event.log:\n%s", text("Event"))
	t.Logf("newest event: %v", all[0])
	if n := strings.Count(text("SM"), "\n"); n < 5 {
		t.Errorf("SM log lines: %d", n)
	}
	if got := strings.Count(func() string { _, o := call("GET", "app/logs/SM?length=2", ""); return o["content"].(string) }(), "\n"); got != 2 {
		t.Errorf("length=2 gave %d lines", got)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
