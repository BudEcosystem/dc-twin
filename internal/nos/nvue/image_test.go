package nvue

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// An image upgrade over NVUE's REST API, as a Cumulus switch takes one (optimized image upgrade,
// D89): the image fetched by the switch, installed into its other partition, chosen for the next
// boot, then booted by @reboot. The switch then reports the new release; its serial, MAC,
// hostname and configuration are what they were (CNP08-05).
func TestImageUpgradeKeepsIdentity(t *testing.T) {
	sw := nvcmSwitch(Tree{}, Version{5, 12, 0})
	sw.Factory.Identity = nos.Identity{Serial: "MT2411X01234", BaseMAC: "1C:34:DA:00:00:10", Model: "SN5600"}
	srv := NewServer(sw, FactoryPassword, func(context.Context, Files) (string, error) { return "ok", nil })
	fake := &fakeSwitch{shadow: map[string]string{"cumulus": "cumulus:" + sha512Crypt("cumulus", "s", 5000, false) + ":19000:0:99999:7:::"},
		groups: map[string]string{"cumulus": "cumulus sudo nvshow nvset nvapply"}}
	var mu sync.Mutex
	var scripts []string
	srv.SetRunner(func(ctx context.Context, args ...string) (string, error) {
		if len(args) >= 3 && args[0] == "sh" {
			mu.Lock()
			scripts = append(scripts, args[2])
			mu.Unlock()
		}
		return fake.run(ctx, args...)
	})
	var events []Event
	srv.OnWrite(func(e Event) { mu.Lock(); events = append(events, e); mu.Unlock() })
	srv.SetActions(Actions{Reboot: func(ctx context.Context) error { srv.BootImage(ctx); return nil }})
	if err := srv.ApplyFactory(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c := caller{t, ts}
	auth := basic("cumulus", "cumulus")

	// the hostname a day-0 tool set and saved
	st, out := c.do("POST", "/nvue_v1/revision", nil, auth)
	var rev string
	for k := range out {
		rev = k
	}
	if st != 200 || rev == "" {
		t.Fatalf("revision: %d %v", st, out)
	}
	if st, out := c.do("PATCH", "/nvue_v1/system?rev="+rev, Tree{"hostname": "leaf-7"}, auth); st != 200 {
		t.Fatalf("hostname: %d %v", st, out)
	}
	if st, out := c.do("PATCH", "/nvue_v1/revision/"+rev, map[string]any{"state": "apply", "auto-prompt": map[string]any{"ays": "ays_yes"}}, auth); st != 200 {
		t.Fatalf("apply: %d %v", st, out)
	}
	waitApplied(t, c, rev, auth)

	before := identityOf(t, c, auth)
	if before["release"] != "5.12.0" || before["serial"] != "MT2411X01234" || before["hostname"] != "leaf-7" {
		t.Fatalf("before: %v", before)
	}

	action := func(path string, body any) map[string]any {
		t.Helper()
		id := postAction(t, ts, path, body)
		deadline := time.Now().Add(5 * time.Second)
		for {
			st, out := c.do("GET", "/nvue_v1/action/"+id, nil, auth)
			if st != 200 {
				t.Fatalf("action/%s: %d %v", id, st, out)
			}
			if out["state"] != "running" {
				return out
			}
			if time.Now().After(deadline) {
				t.Fatalf("action %s still running", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	start := func(verb string, params map[string]any) map[string]any {
		return map[string]any{verb: map[string]any{"state": "start", "parameters": params}}
	}
	const img = "cumulus-linux-5.14.0-mlx-amd64.bin"

	// installing what was never fetched fails, as does fetching what is not a Cumulus image
	if out := action("/nvue_v1/system/image/files/"+img, start("@install", nil)); out["state"] != "action_error" {
		t.Errorf("install before fetch: %v", out)
	}
	if out := action("/nvue_v1/system/image", start("@fetch", map[string]any{"remote-url": "http://10.0.1.251/notes.txt"})); out["state"] != "action_error" {
		t.Errorf("fetching a non-image: %v", out)
	}
	if out := action("/nvue_v1/system/image", start("@fetch", map[string]any{"remote-url": "http://10.0.1.251/images/" + img})); out["state"] != "action_success" {
		t.Fatalf("fetch: %v", out)
	}
	mu.Lock()
	fetched := false
	for _, s := range scripts {
		fetched = fetched || strings.Contains(s, "curl") && strings.Contains(s, "http://10.0.1.251/images/"+img) && strings.Contains(s, ImageDir+"/"+img)
	}
	mu.Unlock()
	if !fetched {
		t.Errorf("the switch did not fetch the image with curl: %q", scripts)
	}
	if st, out := c.do("GET", "/nvue_v1/system/image/files", nil, auth); st != 200 || out[img] == nil {
		t.Errorf("image files: %d %v", st, out)
	}
	if out := action("/nvue_v1/system/image/files/"+img, start("@install", map[string]any{"force": false})); out["state"] != "action_success" {
		t.Fatalf("install: %v", out)
	}
	st, out = c.do("GET", "/nvue_v1/system/image", nil, auth)
	p2, _ := out["partition2"].(map[string]any)
	if st != 200 || out["current"] != "1" || out["next"] != "1" || p2["release"] != "5.14.0" {
		t.Fatalf("after install: %d %v", st, out)
	}
	// rebooting before boot-next boots the running partition again
	if st, _ := c.do("POST", "/nvue_v1/system", start("@reboot", map[string]any{"no-confirm": true}), auth); st != 200 {
		t.Fatal("reboot")
	}
	time.Sleep(400 * time.Millisecond)
	if id := identityOf(t, c, auth); id["release"] != "5.12.0" {
		t.Errorf("a reboot without boot-next changed the release: %v", id)
	}
	if out := action("/nvue_v1/system/image", start("@boot-next", map[string]any{"partition": "other"})); out["state"] != "action_success" {
		t.Fatalf("boot-next: %v", out)
	}
	if st, _ := c.do("POST", "/nvue_v1/system", start("@reboot", map[string]any{"no-confirm": true}), auth); st != 200 {
		t.Fatal("reboot")
	}
	time.Sleep(400 * time.Millisecond)

	after := identityOf(t, c, auth)
	if after["release"] != "5.14.0" {
		t.Errorf("the release after the upgrade: %v", after)
	}
	for _, k := range []string{"serial", "mac", "hostname"} {
		if after[k] != before[k] {
			t.Errorf("%s changed across the upgrade: %v -> %v", k, before[k], after[k])
		}
	}
	if st, out := c.do("GET", "/nvue_v1/system/image", nil, auth); st != 200 || out["current"] != "2" || out["next"] != "2" {
		t.Errorf("after the upgrade: %d %v", st, out)
	}
	mu.Lock()
	wrote := false
	for _, s := range scripts {
		wrote = wrote || strings.Contains(s, "printf")
	}
	booted := false
	for _, e := range events {
		booted = booted || e.Op == "image.boot" && e.State == "5.14.0"
	}
	mu.Unlock()
	if !wrote || !booted {
		t.Errorf("the boot was not recorded (status file %v, event %v)", wrote, booted)
	}
	// and back: boot-next other rollback, reboot
	if out := action("/nvue_v1/system/image", start("@boot-next", map[string]any{"partition": "other", "rollback": true})); out["state"] != "action_success" {
		t.Fatalf("rollback: %v", out)
	}
	srv.BootImage(context.Background())
	if id := identityOf(t, c, auth); id["release"] != "5.12.0" || id["serial"] != before["serial"] || id["hostname"] != "leaf-7" {
		t.Errorf("after the rollback: %v", id)
	}
}

func waitApplied(t *testing.T, c caller, rev string, auth func(*http.Request)) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, out := c.do("GET", "/nvue_v1/revision/"+rev, nil, auth)
		if out["state"] == "applied" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("revision %s: %v", rev, out)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// identityOf is what CNP08-05 compares: the release, serial, MAC and hostname.
func identityOf(t *testing.T, c caller, auth func(*http.Request)) map[string]any {
	t.Helper()
	_, sys := c.do("GET", "/nvue_v1/system", nil, auth)
	_, plat := c.do("GET", "/nvue_v1/platform", nil, auth)
	return map[string]any{"release": sys["product-release"], "hostname": sys["hostname"], "serial": plat["serial-number"], "mac": plat["base-mac"]}
}

// postAction POSTs an action and returns the id NVUE answers with.
func postAction(t *testing.T, ts *httptest.Server, path string, body any) string {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(string(b)))
	req.SetBasicAuth("cumulus", "cumulus")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var id json.Number
	if res.StatusCode != 200 || json.Unmarshal(raw, &id) != nil {
		t.Fatalf("POST %s: %d %s", path, res.StatusCode, raw)
	}
	return id.String()
}
