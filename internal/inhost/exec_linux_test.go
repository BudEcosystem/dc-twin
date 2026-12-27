package inhost

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// noisy is a console on which another writer's text lands inside some of the guest's lines.
type noisy struct {
	net.Conn
	every int
	mu    sync.Mutex
	hit   int // lines spoilt
}

// carry copies the guest's lines to the twin, spoiling every n-th line of an exec's answer.
func (c *noisy) carry(from *os.File, to net.Conn) {
	rd := bufio.NewReader(from)
	for n := 0; ; {
		l, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		if strings.Contains(l, Marker+"exec-") {
			if n++; c.every > 0 && n%c.every == 0 {
				l = l[:len(l)/2] + "[   12.345678] a kernel message" + l[len(l)/2:]
				c.mu.Lock()
				c.hit++
				c.mu.Unlock()
			}
		}
		if _, err := to.Write([]byte(l)); err != nil {
			return
		}
	}
}

// realAgent runs the guest's half itself, under busybox as in the guest, on a tty.
func realAgent(t *testing.T, every int) (*Adapter, *guest, *noisy) {
	t.Helper()
	bb, err := exec.LookPath("busybox")
	if err != nil {
		t.Skip("needs busybox, the guest's shell")
	}
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("needs a pseudo-terminal: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("needs a pseudo-terminal: %v", err)
	}
	n, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skipf("needs a pseudo-terminal: %v", err)
	}
	tty := fmt.Sprintf("/dev/pts/%d", n)
	pts, err := os.OpenFile(tty, os.O_RDWR|unix.O_NOCTTY, 0) // kept open: a read of the far end fails while nobody has it open
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// the guest's own files are the test's: its console, its kernel log (quiet), its /tmp
	kmsg := filepath.Join(dir, "kmsg")
	if err := os.WriteFile(kmsg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := strings.NewReplacer("t=/dev/$(awk '{print $1; exit}' /sys/class/tty/console/active 2>/dev/null)", "t="+tty,
		"/dev/kmsg", kmsg, "/tmp", dir, "inhost_agent &", "inhost_agent").Replace(GuestAgent())
	p := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bb, "sh", p)
	cmd.Dir = dir
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	twinEnd, far := net.Pipe()
	con := &noisy{Conn: far, every: every}
	go con.carry(ptmx, far)
	go func() {
		rd := bufio.NewReader(far)
		for {
			l, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = ptmx.WriteString(l)
		}
	}()
	t.Cleanup(func() {
		_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		_ = cmd.Wait()
		twinEnd.Close()
		far.Close()
		pts.Close()
		ptmx.Close()
	})
	a, g := guestOn(t, twinEnd)
	go g.read(twinEnd)
	attached := func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.attached }
	for end := time.Now().Add(20 * time.Second); !attached(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the agent did not attach")
		}
		if b, _ := os.ReadFile(kmsg); strings.Contains(string(b), Listening) {
			g.send(AttachLine())
			time.Sleep(200 * time.Millisecond)
		}
	}
	return a, g, con
}

// What an exec's script prints arrives whole, however long it is and whatever the console does to
// some of its lines, from a script that itself takes many lines and runs once.
func TestExecIsWholeOverANoisyConsole(t *testing.T) {
	for _, every := range []int{0, 3} {
		t.Run(fmt.Sprintf("every %d", every), func(t *testing.T) {
			a, g, con := realAgent(t, every)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			want := ""
			for i := range 400 {
				want += fmt.Sprintf("nqn nqn.2026-11.io.dctwin:lab-fs:pvc-%08d-7d1f-4a51-9f6e-2b1d5b0a%04d\n", i, i)
			}
			ran := filepath.Join(t.TempDir(), "ran")
			script := "echo x >> " + ran + "\ncat <<'EOF'\n" + want + "EOF\nexit 3\n"
			var wg sync.WaitGroup
			for range 3 { // at once, as the twin's adapters do
				wg.Add(1)
				go func() {
					defer wg.Done()
					out, rc, err := a.Exec(ctx, g.d.Path, script)
					if err != nil || rc != 3 || out != want {
						t.Errorf("Exec = %d bytes of %d, exit %d, %v", len(out), len(want), rc, err)
					}
				}()
			}
			wg.Wait()
			if out, rc, err := a.Exec(ctx, g.d.Path, "true"); err != nil || rc != 0 || out != "" {
				t.Errorf("an exec that prints nothing = %q, %d, %v", out, rc, err)
			}
			if b, _ := os.ReadFile(ran); string(b) != "x\nx\nx\n" {
				t.Errorf("three scripts ran %d times", len(b)/2)
			}
			if con.mu.Lock(); every > 0 && con.hit < 10 {
				t.Errorf("only %d lines were spoilt", con.hit)
			}
			con.mu.Unlock()
			if out, _, err := a.Exec(ctx, g.d.Path, fmt.Sprintf("head -c %d /dev/zero", MaxExecOutput+1)); err == nil {
				t.Errorf("an output over the limit was given as %d bytes", len(out))
			}
		})
	}
}

// A script that did not arrive as it was sent is not run, and its exec fails soon.
func TestExecOfASpoiltScriptIsNotRun(t *testing.T) {
	a, g, _ := realAgent(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ran := filepath.Join(t.TempDir(), "ran")
	g.mu.Lock()
	g.nextExec = 100
	g.mu.Unlock()
	g.send(strings.Replace(ExecLines(101, "echo of the exec before")[0], "exec 101 "+md5Hex("echo of the exec before"), "exec-part 101", 1))
	if _, _, err := a.Exec(ctx, g.d.Path, "echo x > "+ran); err == nil || ctx.Err() != nil {
		t.Errorf("a script with another's text in it: %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("it was run")
	}
}
