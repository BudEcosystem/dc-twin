package ipmi

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// lockedBuffer collects a process's output while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Serial over LAN (D105) through the real ipmitool, as NICo's ssh-console runs it: `sol
// activate` bridges the host's serial console both ways; a second activation is refused while
// one is active; `sol deactivate` from another session ends it, and its ipmitool exits.
func TestIpmitoolSOL(t *testing.T) {
	bin := ipmitoolBinary(t)
	tw, a := lab(t)

	// the host's serial console: a socket in QEMU's place
	sock := filepath.Join(t.TempDir(), "console.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	prev := ConsoleSocket
	ConsoleSocket = func(_, path string) string {
		if path == dell {
			return sock
		}
		return ""
	}
	defer func() { ConsoleSocket = prev }()
	tw.Engine.Read(func(m *model.Model) { m.DeviceBy[dell].Fidelity = "vm" }) // its console is a guest's
	serial := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			serial <- c
		}
	}()

	for _, suite := range []string{"3", "17"} {
		t.Run("suite-"+suite, func(t *testing.T) {
			x := ipmitoolFor(t, bin, tw, a, dell, suite)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			// ipmitool's SOL wants a terminal, as ssh-console gives it: script(1) runs it on a pty
			scriptBin, err := exec.LookPath("script")
			if err != nil {
				t.Skip("script(1) is not on PATH: ipmitool's sol activate needs a terminal")
			}
			line := strings.Join([]string{x.bin, "-I", "lanplus", "-H", x.host, "-p", x.port, "-U", x.user, "-E", "-C", suite, "sol", "activate"}, " ")
			cmd := exec.CommandContext(ctx, scriptBin, "-qfec", line, "/dev/null")
			cmd.Env = append(os.Environ(), "IPMI_PASSWORD="+x.pass)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			var out lockedBuffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			if !waitUntil(15*time.Second, func() bool { return strings.Contains(out.String(), "SOL Session operational") }) {
				t.Fatalf("no SOL session:\n%s", out.String())
			}

			var con net.Conn
			select {
			case con = <-serial:
			case <-time.After(10 * time.Second):
				t.Fatal("the BMC never attached to the host's serial console")
			}
			defer con.Close()

			// the host prints: the console sees it
			msg := "dc-twin login: " + strings.Repeat("x", 300) + " end-of-output-" + suite
			if _, err := con.Write([]byte(msg)); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 15*time.Second, "the host's output at the console", func() bool { return strings.Contains(out.String(), "end-of-output-"+suite) })
			if !strings.Contains(out.String(), strings.Repeat("x", 300)) {
				t.Errorf("output split over packets arrived incomplete: %q", out.String())
			}

			// the console types: the host reads it
			if _, err := io.WriteString(stdin, "root\n"); err != nil {
				t.Fatal(err)
			}
			got := make(chan string, 1)
			go func() {
				_ = con.SetReadDeadline(time.Now().Add(15 * time.Second))
				line, _ := bufio.NewReader(con).ReadString('\n')
				got <- line
			}()
			if l := <-got; !strings.Contains(l, "root") {
				t.Fatalf("the host read %q from the console", l)
			}

			// one instance: a second session is refused while this one is active
			if o, err := x.run("sol", "activate"); err == nil || !strings.Contains(strings.ToLower(o), "already active") {
				t.Errorf("a second activation: %v\n%s", err, o)
			}
			if o := x.must("sol", "info"); !strings.Contains(o, "Enabled                         : true") {
				t.Errorf("sol info: %s", o)
			}

			// NICo's ssh-console deactivates a conflicting session from its own
			// ipmitool learns of it at its next keystroke, which the BMC no longer acknowledges
			x.must("sol", "deactivate")
			_, _ = io.WriteString(stdin, "x")
			select {
			case <-exited:
			case <-time.After(45 * time.Second):
				t.Fatalf("ipmitool did not exit after another session deactivated SOL:\n%s", out.String())
			}
			if !strings.Contains(out.String(), "SOL session closed by BMC") {
				t.Errorf("ipmitool's exit: %s", out.String())
			}
			if n := len(requests(tw, dell, "console.sol")); n == 0 {
				t.Error("no console.sol request logged")
			}
			// a BMC whose profile has no SOL console refuses the payload
			g := ipmitoolFor(t, bin, tw, a, generic, suite)
			if o, err := g.run("sol", "activate"); err == nil || !strings.Contains(strings.ToLower(o), "disabled") {
				t.Errorf("SOL on a console: none BMC: %v\n%s", err, o)
			}
		})
	}
}

func waitUntil(d time.Duration, ok func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return ok()
}
