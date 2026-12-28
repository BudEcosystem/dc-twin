//go:build linux

package tap

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/nos"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// TestMain runs the test binary as another twin's process when a test starts it so.
func TestMain(m *testing.M) {
	if name := os.Getenv("DCTWIN_TEST_HOLD"); name != "" {
		holdAsAnother(name)
	}
	os.Exit(m.Run())
}

// holdAsAnother holds a name as a running twin does, and does what its standard input says.
func holdAsAnother(name string) {
	h, err := takeHold(name, "/state/first", slog.New(slog.DiscardHandler))
	if err != nil || h == nil {
		fmt.Println("no hold:", err)
		os.Exit(1)
	}
	fmt.Println("held")
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		switch in.Text() {
		case "child": // as a guest's QEMU, one that outlives the twin
			c := exec.Command("sleep", "30")
			if err := c.Start(); err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
			fmt.Println(c.Process.Pid)
		case "stopping":
			twin.Leave()
			fmt.Println("stopping")
		case "release":
			h.Release()
			fmt.Println("released")
		}
	}
	os.Exit(0)
}

type anotherTwin struct {
	t   *testing.T
	cmd *exec.Cmd
	in  interface{ Write([]byte) (int, error) }
	out *bufio.Scanner
}

func startAnother(t *testing.T, name string) *anotherTwin {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "DCTWIN_TEST_HOLD="+name)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	a := &anotherTwin{t: t, cmd: cmd, in: in, out: bufio.NewScanner(out)}
	if got := a.next(); got != "held" {
		t.Fatalf("the other twin: %s", got)
	}
	return a
}

func (a *anotherTwin) next() string { a.t.Helper(); a.out.Scan(); return a.out.Text() }
func (a *anotherTwin) tell(s string) string {
	a.t.Helper()
	fmt.Fprintln(a.in, s)
	return a.next()
}

func testHoldName(t *testing.T, estate string) string {
	return holdName(uint64(os.Getpid()), uint64(time.Now().UnixNano()), t.Name()+estate)
}

func mustHold(t *testing.T, name string, within time.Duration) {
	t.Helper()
	began := time.Now()
	h, err := takeHold(name, "/state/second", slog.New(slog.DiscardHandler))
	if err != nil || h == nil {
		t.Fatalf("refused: %v", err)
	}
	if took := time.Since(began); took > within {
		t.Errorf("held after %s, want within %s", took, within)
	}
	h.Release()
}

// A second start of a running estate is refused at once, and told who runs it; it takes nothing
// from the first. The estate can be started as soon as the first is gone.
func TestHoldRunning(t *testing.T) {
	name := testHoldName(t, "")
	a := startAnother(t, name)
	for range 3 {
		began := time.Now()
		_, err := takeHold(name, "/state/second", slog.New(slog.DiscardHandler))
		var held *heldError
		if !errors.As(err, &held) || !strings.Contains(err.Error(), fmt.Sprintf("pid %d with state directory /state/first", a.cmd.Process.Pid)) {
			t.Fatalf("%v, want the holder's pid and state directory", err)
		}
		if took := time.Since(began); took > 3*time.Second {
			t.Errorf("refused after %s, want at once", took)
		}
	}
	if got := a.tell("release"); got != "released" {
		t.Fatal(got)
	}
	mustHold(t, name, 3*time.Second)
}

// What does not collide is not refused: another estate, another engine, the names of which differ.
func TestHoldScope(t *testing.T) {
	startAnother(t, holdName(5, 1<<40+uint64(os.Getpid()), "e"))
	mustHold(t, holdName(5, 1<<40+uint64(os.Getpid()), "e2"), time.Second)
	mustHold(t, holdName(5, 1<<41+uint64(os.Getpid()), "e"), time.Second)
	mustHold(t, holdName(6, 1<<40+uint64(os.Getpid()), "e"), time.Second)
	if holdName(1, 2, "a b") != holdName(1, 2, "a-b") {
		t.Error("two estates whose containers have the same names do not share a hold")
	}
	if n := holdName(1<<63, 1<<63, strings.Repeat("e", 300)); len(n) > 107 {
		t.Errorf("%d bytes", len(n))
	}
}

// A twin that is killed leaves nothing that refuses the next start, even one that begins before the
// kernel is done with it, and even with a child of the killed twin still running.
func TestHoldKilled(t *testing.T) {
	name := testHoldName(t, "")
	for range 20 {
		a := startAnother(t, name)
		var child int
		if _, err := fmt.Sscan(a.tell("child"), &child); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Kill(child, unix.SIGKILL) }()
		if err := a.cmd.Process.Kill(); err != nil { // not waited for
			t.Fatal(err)
		}
		mustHold(t, name, 5*time.Second)
		if err := unix.Kill(child, 0); err != nil {
			t.Fatalf("the child did not outlive the twin: %v", err)
		}
	}
}

// A twin on its way down is waited for, not refused.
func TestHoldStopping(t *testing.T) {
	name := testHoldName(t, "")
	a := startAnother(t, name)
	if got := a.tell("stopping"); got != "stopping" {
		t.Fatal(got)
	}
	began := time.Now()
	time.AfterFunc(500*time.Millisecond, func() { fmt.Fprintln(a.in, "release") })
	mustHold(t, name, 10*time.Second)
	if took := time.Since(began); took < 500*time.Millisecond {
		t.Errorf("held after %s, while the first was still stopping", took)
	}
}

// A holder that does not answer is alive all the same: the start gives up in bounded time.
func TestHoldSilent(t *testing.T) {
	defer func(d time.Duration) { silentGrace = d }(silentGrace)
	silentGrace = 300 * time.Millisecond
	name := testHoldName(t, "")
	a := startAnother(t, name)
	if err := a.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	_, err := takeHold(name, "/state/second", slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pid %d, which has not answered", a.cmd.Process.Pid)) {
		t.Errorf("%v, want the silent holder's pid", err)
	}
}

// An apply takes the estate down and up in one process: kept from one to the other, it is never
// free between them and never said to be stopping.
func TestHoldKept(t *testing.T) {
	name := testHoldName(t, "")
	log := slog.New(slog.DiscardHandler)
	first, err := takeHold(name, "/state/first", log)
	if err != nil {
		t.Fatal(err)
	}
	first.Keep()
	first.Release() // the old twin's Down
	if a, _, err := askHolder(name); err != nil || a.Stopping {
		t.Fatalf("between the two twins: %+v, %v; want it running", a, err)
	}
	second, err := takeHold(name, "/state/first", log)
	if err != nil {
		t.Fatal(err)
	}
	first.Release() // the end of the restart
	if a, _, err := askHolder(name); err != nil || a.Stopping {
		t.Fatalf("after the restart: %+v, %v; want it running", a, err)
	}
	second.Release()
	if _, _, err := askHolder(name); err == nil {
		t.Error("still held after the last release")
	}
}

// An estate with real switches is held on its engine, whatever path the engine's socket is reached
// by, and only there; one without is not held.
func TestHoldEstate(t *testing.T) {
	needsRoot(t)
	log := slog.New(slog.DiscardHandler)
	dir, err := os.MkdirTemp("", "hold")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, n := range []string{"/a", "/b"} {
		l, err := net.Listen("unix", dir+n)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
	if err := os.Link(dir+"/a", dir+"/a-too"); err != nil {
		t.Fatal(err)
	}
	est := loadDay0Estate(t, nos.NVUEFRR, "preinstalled")
	m := compileModel(t, est)
	var st unix.Stat_t
	if err := unix.Stat(dir+"/a", &st); err != nil {
		t.Fatal(err)
	}
	a := startAnother(t, holdName(st.Dev, st.Ino, est.Metadata.Name))
	for sock, held := range map[string]bool{"/a": true, "/a-too": true, "/b": false, "/none": false} {
		t.Setenv("DOCKER_HOST", "unix://"+dir+sock)
		h, err := holdEstate(m, est, "/state/second", log)
		if held != (err != nil) {
			t.Errorf("%s: %v, want it refused: %v", sock, err, held)
		}
		if held && (!strings.Contains(err.Error(), fmt.Sprintf("estate %s is already running", est.Metadata.Name)) || !strings.Contains(err.Error(), fmt.Sprintf("pid %d", a.cmd.Process.Pid))) {
			t.Errorf("%s: %v, want the estate and the holder", sock, err)
		}
		if h != nil {
			h.Release()
		}
	}
	t.Setenv("DOCKER_HOST", "unix://"+dir+"/a")
	if h, err := holdEstate(&model.Model{}, est, "/state/second", log); h != nil || err != nil {
		t.Errorf("an estate without real switches: %v, %v", h, err)
	}
}
