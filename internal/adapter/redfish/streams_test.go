package redfish

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// openStream opens a BMC's event stream as a client does.
func openStream(t *testing.T, b *bmc) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", "https://"+b.addr+b.sseURI(), nil)
	req.SetBasicAuth(b.dev.Identity.BMCUser, b.dev.Identity.BMCPassword)
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != 200 {
		t.Fatalf("the event stream of %s: %s", b.dev.Path, resp.Status)
	}
	return resp
}

// Every BMC's stream carries the events at its device and at what is under it (its components, its
// ports, a DPU in it), in the log's order and once, and none of another's or of requests: through
// both feeds' loss, with streams opening and closing meanwhile and one whose client does not read.
func TestEveryStreamCarriesItsOwnBMCsEvents(t *testing.T) {
	tw := upLab(t, "redfish")
	a, e := tw.Adapter("redfish").(*Adapter), tw.Engine
	streams := map[*bmc]*http.Response{}
	var one *bmc
	nested := ""
	for _, b := range a.bmcs {
		if b.sseURI() == "" {
			continue
		}
		streams[b], one = openStream(t, b), b
		for _, o := range a.bmcs {
			if strings.HasPrefix(o.dev.Path, b.dev.Path+"/") {
				nested = o.dev.Path
			}
		}
	}
	if len(streams) < 2 || nested == "" {
		t.Fatalf("%d streams, a BMC in another %q: this needs several, and one", len(streams), nested)
	}
	openStream(t, one)                 // nobody reads it
	time.Sleep(300 * time.Millisecond) // a stream subscribes just after its headers
	since := e.Seq()

	stop := make(chan struct{})
	var churn sync.WaitGroup
	churn.Add(1)
	go func() {
		defer churn.Done()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		for {
			select {
			case <-stop:
				return
			default:
			}
			req, _ := http.NewRequest("GET", "https://"+one.addr+one.sseURI(), nil)
			req.SetBasicAuth(one.dev.Identity.BMCUser, one.dev.Identity.BMCPassword)
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}()
	for _, up := range []bool{false, true} {
		for f := range e.M.Feeds {
			if err := e.SetFeed(f, up, testSrc); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, d := range e.M.Devices {
		for _, p := range []string{d.Path, d.Path + "/part", d.Path + ":port", d.Path + "0", path.Dir(d.Path)} {
			e.Commit(schema.Event{Kind: "observe", Path: p, Message: "at " + p})
			e.Commit(schema.Event{Kind: "request", Path: p, Request: &schema.EventRequest{Canonical: "inventory.read"}})
		}
	}
	close(stop)
	churn.Wait()
	for b := range streams {
		e.Commit(schema.Event{Kind: "observe", Path: b.dev.Path, Message: "the end of " + b.dev.Path + "."})
	}

	seen := false // a DPU's event on its host's stream
	for b, resp := range streams {
		p, end := b.dev.Path, "the end of "+b.dev.Path+"."
		var want, got []string
		for _, ev := range e.Events(since, func(ev schema.Event) bool {
			return ev.Kind != "request" && (ev.Path == p || strings.HasPrefix(ev.Path, p+"/") || strings.HasPrefix(ev.Path, p+":"))
		}) {
			want = append(want, fmt.Sprint(ev.Seq))
			seen = seen || p != nested && ev.Path == nested
			if ev.Message == end {
				break
			}
		}
		timeout := time.AfterFunc(20*time.Second, func() { resp.Body.Close() })
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if id, ok := strings.CutPrefix(sc.Text(), "id: "); ok {
				got = append(got, id)
			}
			if strings.Contains(sc.Text(), end) {
				break
			}
		}
		timeout.Stop()
		if !slices.Equal(got, want) {
			t.Errorf("%s: the stream carried %d events, want the log's %d for it, in order", p, len(got), len(want))
		}
	}
	if !seen {
		t.Error("no event of a DPU was wanted on its host's stream, so nesting was not tested")
	}
}
