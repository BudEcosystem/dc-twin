package inhost

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
)

// The twin asks the agent to run a script in lines short enough for the tty's line buffer, and
// takes of its answer only what arrived as it was sent.
func TestExecLines(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	l := ExecLines(7, "ip -br addr")
	if len(l) != 1 || l[0] != "@@dc-twin exec 7 "+md5Hex("ip -br addr")+" "+enc("ip -br addr")+"\n" {
		t.Fatalf("ExecLines = %q", l)
	}
	long := strings.Repeat("x", 5000)
	if l = ExecLines(8, long); len(l) != 3 || l[0] != "@@dc-twin exec-part 8 "+enc(long[:2048])+"\n" || l[2] != "@@dc-twin exec 8 "+md5Hex(long)+" "+enc(long[4096:])+"\n" {
		t.Fatalf("a long script's lines: %q", l)
	}
	for _, x := range l {
		if len(x) > 4095 {
			t.Fatalf("a line of %d bytes", len(x))
		}
	}
	f, ok := ParseFrame("[    5.1] a message@@dc-twin exec-out " + sealed("7 1 aGk="))
	if !ok || f.Kind != "exec-out" || f.Fields["id"] != "7" || f.Fields["piece"] != "1" || f.Record != "aGk=" {
		t.Fatalf("exec-out frame %+v, %v", f, ok)
	}
	f, ok = ParseFrame("@@dc-twin exec-done " + sealed("7 3 1"))
	if !ok || f.Kind != "exec-done" || f.Fields["id"] != "7" || f.Fields["rc"] != "3" || f.Fields["pieces"] != "1" {
		t.Fatalf("exec-done frame %+v, %v", f, ok)
	}
	for _, x := range []string{
		"@@dc-twin exec-out " + sealed("7 1 aGk=")[:40],          // cut
		"@@dc-twin exec-done " + sealed("7 3 1") + "[    5.1] x", // another's text after it
		"@@dc-twin exec-done " + sealed("7 3"),
		strings.TrimSpace(ExecLines(7, "ip")[0]), // the twin's own line, echoed
	} {
		if f, ok := ParseFrame(x); ok {
			t.Errorf("%q read as %+v", x, f)
		}
	}
	if l := execAgainLine(9, make([]int, 5000)); len(l) > 4095 {
		t.Errorf("a request of %d bytes", len(l))
	}
}

func sealed(body string) string { return md5Hex(body) + " " + body }

// agentOn is an attached agent at the far end of a console: it answers each exec with what run
// returns.
func agentOn(t *testing.T, run func(script string) (string, int)) (*Adapter, *guest) {
	t.Helper()
	twinEnd, guestEnd := net.Pipe()
	t.Cleanup(func() { twinEnd.Close(); guestEnd.Close() })
	a, g := guestOn(t, twinEnd)
	g.attached = true
	go g.read(twinEnd)
	go func() {
		rd := bufio.NewReader(guestEnd)
		for {
			s, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			rest, ok := strings.CutPrefix(strings.TrimSpace(s), Marker+"exec ")
			if !ok {
				continue
			}
			id, rest, _ := strings.Cut(rest, " ")
			_, enc, _ := strings.Cut(rest, " ")
			script, _ := base64.StdEncoding.DecodeString(enc)
			out, rc := run(string(script))
			_, _ = guestEnd.Write([]byte(Marker + "exec-out " + sealed(id+" 1 "+base64.StdEncoding.EncodeToString([]byte(out))) + "\n" +
				Marker + "exec-done " + sealed(id+" "+strconv.Itoa(rc)+" 1") + "\n"))
		}
	}()
	return a, g
}

// guestOn is an adapter following one guest, whose console is c.
func guestOn(t *testing.T, c net.Conn) (*Adapter, *guest) {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../test/linuxnet/testdata/tap-vm-nos.yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: "x86_64"})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	a := New()
	a.rt = &adapter.Runtime{Engine: eng, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	g := &guest{a: a, d: res.Model.DeviceBy["site-1/hall-a/r01/server-01"], conn: c}
	a.guests, a.byPath[g.d.Path] = []*guest{g}, g
	return a, g
}

func TestExecRunsInTheGuest(t *testing.T) {
	a, _ := agentOn(t, func(script string) (string, int) {
		if script == "echo hi; exit 3" {
			return "hi\n", 3
		}
		return "", 127
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, rc, err := a.Exec(ctx, "site-1/hall-a/r01/server-01", "echo hi; exit 3")
	if err != nil || out != "hi\n" || rc != 3 {
		t.Fatalf("Exec = %q, %d, %v", out, rc, err)
	}
	if _, _, err := a.Exec(ctx, "site-1/hall-a/r02/server-01", "true"); err == nil {
		t.Error("an exec on a host with no agent succeeded")
	}
}

// An exec is refused while the agent is not attached, and one waiting when it detaches (the
// guest rebooted) fails rather than waiting for an answer that will not come.
func TestExecWithoutAnAgent(t *testing.T) {
	block := make(chan struct{})
	a, g := agentOn(t, func(string) (string, int) { <-block; return "", 0 })
	defer close(block)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, err := a.Exec(ctx, g.d.Path, "sleep 60"); done <- err }()
	time.Sleep(100 * time.Millisecond)
	g.detach("the guest's kernel is starting")
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "detached") {
			t.Errorf("a pending exec ended with %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a pending exec did not end when the agent detached")
	}
	if _, _, err := a.Exec(ctx, g.d.Path, "true"); err == nil || !strings.Contains(err.Error(), "not attached") {
		t.Errorf("an exec with the agent detached: %v", err)
	}
}
