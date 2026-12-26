package bms

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// A Start that waits for ConnectWait on a broker that is not there never returns within a test.
func init() {
	twin.Register("bms-patient", func() adapter.Adapter { return NewWithConfig(Config{ConnectWait: time.Hour}) })
}

// slowBroker is a stack's broker that is up but takes its time, or refuses the login.
type slowBroker struct {
	allowAll
	connect, subscribe time.Duration
	password           string
}

func (h *slowBroker) Provides(b byte) bool { return h.allowAll.Provides(b) || b == mqtt.OnSubscribe }

func (h *slowBroker) OnConnectAuthenticate(_ *mqtt.Client, pk packets.Packet) bool {
	time.Sleep(h.connect)
	return h.password == "" || string(pk.Connect.Password) == h.password
}

func (h *slowBroker) OnSubscribe(_ *mqtt.Client, pk packets.Packet) packets.Packet {
	time.Sleep(h.subscribe)
	return pk
}

func stackBroker(t *testing.T, addr string, h *slowBroker) string {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := mqtt.New(&mqtt.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := srv.AddHook(h, nil); err != nil {
		t.Fatal(err)
	}
	if err := srv.AddListener(listeners.NewNet("stack", l)); err != nil {
		t.Fatal(err)
	}
	if err := srv.Serve(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return l.Addr().String()
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// upWithBroker brings the lab estate up on a stack's broker, failing if up does not return.
func upWithBroker(t *testing.T, broker string, outputs map[string]string) (*twin.Twin, *Adapter, *logBuffer) {
	t.Helper()
	est, reg := loadLab(t)
	est.Spec.Facility.BMS.Broker = broker
	logs := &logBuffer{}
	type result struct {
		tw  *twin.Twin
		err error
	}
	done := make(chan result, 1)
	dir := t.TempDir()
	go func() {
		tw, err := twin.UpEstate(est, labEstate, reg, twin.Options{StateDir: dir, Adapters: []string{"bms-patient"},
			Log: slog.New(slog.NewTextHandler(logs, nil)), Outputs: outputs})
		done <- result{tw, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		t.Cleanup(r.tw.Down)
		return r.tw, r.tw.Adapter("bms").(*Adapter), logs
	case <-time.After(30 * time.Second):
		t.Fatal("up is waiting for the broker")
	}
	return nil, nil, nil
}

func isReady(a *Adapter) bool {
	select {
	case <-a.Ready():
		return true
	default:
		return false
	}
}

func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// Up does not wait for a stack's broker that is not there, says why it is not connected, and
// goes down while the client is still trying.
func TestUpDoesNotWaitForAnAbsentBroker(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0") // the kernel accepts, nothing answers
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	locked := stackBroker(t, "127.0.0.1:0", &slowBroker{password: "right"})
	for _, c := range []struct{ name, broker, why string }{
		{"refused", closedAddr(t), "connection refused"},
		{"silent", silent.Addr().String(), "no answer within 1s"},
		{"no such name", "broker.invalid:1883", "broker.invalid"},
		{"wrong password", locked, "not authorized"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tw, a, logs := upWithBroker(t, c.broker, map[string]string{"exchangeUsername": "twin", "exchangePassword": "wrong-secret"})
			if isReady(a) || len(a.Published("#", time.Time{})) != 0 {
				t.Error("something was published with no broker")
			}
			got := logs.String()
			if !strings.Contains(got, "not connected yet") || !strings.Contains(strings.ToLower(got), c.why) || strings.Contains(got, "wrong-secret") {
				t.Errorf("the log should say why it is not connected (%s) and no password:\n%s", c.why, got)
			}
			if r := strings.Join(a.Report().Lines, "\n"); !strings.Contains(r, "0 connection(s)") {
				t.Errorf("report:\n%s", r)
			}
			down := make(chan struct{})
			go func() { tw.Down(); close(down) }()
			select {
			case <-down:
			case <-time.After(5 * time.Second):
				t.Fatal("Down hung while the client was retrying")
			}
		})
	}
}

// A stack's broker that is up has everything when up returns, as before, also when it is slow to
// accept the login or takes longer than brokerAnswer over the publication.
func TestUpWaitsForABrokerThatAnswers(t *testing.T) {
	addr := stackBroker(t, "127.0.0.1:0", &slowBroker{connect: brokerAnswer / 4, subscribe: brokerAnswer * 3 / 2})
	_, a, logs := upWithBroker(t, addr, nil)
	if !isReady(a) {
		t.Fatal("up returned before the initial publication")
	}
	if s := logs.String(); strings.Contains(s, "not connected yet") {
		t.Errorf("a connected broker was reported missing:\n%s", s)
	}
}

// A stack's broker that is up but takes longer than brokerAnswer over the login does not hold up,
// and is connected by the same first attempt a moment later, with everything published.
func TestSlowBrokerIsConnectedAfterUp(t *testing.T) {
	addr := stackBroker(t, "127.0.0.1:0", &slowBroker{connect: brokerAnswer * 5 / 2})
	_, a, logs := upWithBroker(t, addr, nil)
	if isReady(a) {
		t.Fatal("up waited for a broker slower than brokerAnswer")
	}
	select {
	case <-a.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("the slow broker was never connected")
	}
	if len(a.Published("BMS/v1/PUB/Metadata/#", time.Time{})) == 0 || len(a.Published("BMS/v1/PUB/Value/#", time.Time{})) == 0 {
		t.Error("the first publication is not complete")
	}
	if s := logs.String(); strings.Count(s, "not connected yet") != 1 || !strings.Contains(s, "no answer within 1s") {
		t.Errorf("log:\n%s", s)
	}
}

// A broker that comes after up gets the same first publications, in the same order, as one that
// was there, with the state of that moment; and the log says the connection came.
func TestLateBrokerGetsTheSamePublications(t *testing.T) {
	sequence := func(a *Adapter) []string {
		var out []string
		for _, p := range a.Published("#", time.Time{}) {
			s := fmt.Sprintf("%s %s retained=%v", p.Kind, p.Topic, p.Retained)
			if p.Kind == "metadata" {
				s += " " + string(p.Payload)
			}
			out = append(out, s)
			if p.Kind == "heartbeat" { // the last of the initial publication
				break
			}
		}
		return out
	}
	_, early, _ := upWithBroker(t, stackBroker(t, "127.0.0.1:0", &slowBroker{}), nil)
	want := sequence(early)

	addr := closedAddr(t)
	tw, late, logs := upWithBroker(t, addr, nil)
	if _, err := tw.Engine.Inject("a01/leak-point-01", "generic/leak/rack-point", nil, "late", userSrc); err != nil {
		t.Fatal(err)
	}
	stackBroker(t, addr, &slowBroker{})
	select {
	case <-late.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("the late broker was never connected")
	}
	got := sequence(late)
	if len(want) < 10 || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("a late broker got %d publications, one that was there %d, or in another order\ngot:\n%s\nwant:\n%s",
			len(got), len(want), strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !hasValue(late.Published("BMS/v1/PUB/Value/Rack/RackLeakDetect/#", time.Time{}), 1) {
		t.Error("the leak from before the connection was not published")
	}
	waitFor(t, 5*time.Second, "the log to say the broker is connected", func() bool {
		return strings.Contains(logs.String(), "bms: connected")
	})
}
