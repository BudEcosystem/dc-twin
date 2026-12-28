//go:build linux

package tap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/nos"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// One twin of an estate on an engine (D111). The switches' containers are named by the estate, and
// a start removes any of those names it finds, so two starts take each other's. A twin holds the
// names by listening on an abstract unix socket named by the engine and the estate. The kernel has
// one listener by a name, and drops it with the process, killed or not; no file is left. A child
// process does not get it (Go opens sockets close-on-exec).
//
// The engine is its socket file: the same device and inode are the same socket, whatever path or
// mount it is reached by, so another engine's or another user's is never taken for this one. An
// abstract name is seen within a network namespace only. Two twins that share an engine from two
// network namespaces, or through two sockets, are not told apart from two engines, and collide as
// they did before this.

func init() { twin.RegisterNetworkHold("tap", holdEstate) }

var (
	// a holder that does not answer is on its way out of a kill, or frozen
	silentGrace = 10 * time.Second
	// a holder that says it is stopping removes its containers, which Close gives 5 minutes
	stoppingGrace = 6 * time.Minute
)

// holdAnswer is what a holder tells a twin that asks.
type holdAnswer struct {
	StateDir string `json:"stateDir"`
	Stopping bool   `json:"stopping"`
}

// hold is a held name; refs are its holders in this process (an apply's two twins).
type hold struct {
	name     string
	stateDir string
	l        *net.UnixListener
	refs     int
}

var (
	holdsMu sync.Mutex
	holds   = map[string]*hold{}
)

// holdEstate holds the estate's container names, when it has real switches.
func holdEstate(m *model.Model, est *schema.Estate, stateDir string, log *slog.Logger) (twin.Hold, error) {
	if len(twin.NOSSwitches(m)) == 0 || os.Geteuid() != 0 {
		return nil, nil // without root the substrate refuses the estate
	}
	sock, err := nos.EngineSocket()
	if err != nil {
		return nil, nil // the substrate says so
	}
	var st unix.Stat_t
	if err := unix.Stat(sock, &st); err != nil {
		return nil, nil
	}
	h, err := takeHold(holdName(st.Dev, st.Ino, est.Metadata.Name), stateDir, log)
	if h == nil || err != nil { // not a nil *hold in a twin.Hold
		var busy *heldError
		if errors.As(err, &busy) {
			return nil, fmt.Errorf("estate %s is already running on the container engine at %s, held by %w: two twins of one estate would remove each other's switch containers (%s-*). Stop that one first, or give this estate another metadata.name",
				est.Metadata.Name, sock, busy, unsafeName.ReplaceAllString("dctwin-"+est.Metadata.Name, "-"))
		}
		return nil, err
	}
	return h, nil
}

// holdName is the abstract socket of an estate's containers on an engine. The names collide as the
// containers' do, after unsafeName; an abstract name is at most 107 bytes.
func holdName(dev, ino uint64, estate string) string {
	sum := sha256.Sum256([]byte(unsafeName.ReplaceAllString(estate, "-")))
	return fmt.Sprintf("@dctwin/%x-%x/%s", dev, ino, hex.EncodeToString(sum[:16]))
}

// heldError is another twin holding the name.
type heldError struct {
	pid      int32 // 0 when it is not in a pid namespace this process sees
	stateDir string
	state    string
}

func (e *heldError) Error() string {
	s := "another twin"
	if e.pid != 0 {
		s = fmt.Sprintf("pid %d", e.pid)
	}
	if e.stateDir != "" {
		s += " with state directory " + e.stateDir
	}
	return s + e.state
}

// takeHold listens on the name. While another twin does: one that says it runs is an error at
// once; one that is stopping, or does not answer, is waited for. It returns nil without an error
// when the name cannot be used at all, and the twin then runs without it.
func takeHold(name, stateDir string, log *slog.Logger) (*hold, error) {
	holdsMu.Lock()
	if h := holds[name]; h != nil {
		h.refs++
		holdsMu.Unlock()
		return h, nil
	}
	holdsMu.Unlock()
	began, said := time.Now(), false
	silent := began // since when the holder has not answered
	for {
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
		if err == nil {
			h := &hold{name: name, stateDir: stateDir, l: l, refs: 1}
			holdsMu.Lock()
			holds[name] = h
			holdsMu.Unlock()
			go h.answer()
			return h, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			log.Warn("tap: cannot tell whether this estate is already running on this engine", "err", err)
			return nil, nil
		}
		a, cred, err := askHolder(name)
		if cred != nil && cred.Uid != uint32(os.Geteuid()) {
			// any local user can take a name; the twin's own engine is root's
			log.Warn("tap: the name that marks this estate as running is taken by another user's process", "uid", cred.Uid, "pid", cred.Pid)
			return nil, nil
		}
		held := &heldError{}
		if cred != nil {
			held.pid = cred.Pid
		}
		if a != nil {
			held.stateDir, silent = a.StateDir, time.Now()
		}
		switch {
		case a != nil && !a.Stopping:
			return nil, held
		case a != nil && time.Since(began) > stoppingGrace:
			held.state = fmt.Sprintf(", which is still stopping after %s", stoppingGrace)
			return nil, held
		case a == nil && time.Since(silent) > silentGrace:
			held.state = fmt.Sprintf(", which has not answered for %s (%v)", silentGrace, err)
			return nil, held
		}
		if a != nil && !said {
			said = true
			log.Info("tap: waiting for this estate's running twin to stop", "pid", held.pid, "state", a.StateDir)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// askHolder asks who holds the name. The credentials come from the kernel, so they are there for a
// holder that does not answer too.
func askHolder(name string) (*holdAnswer, *unix.Ucred, error) {
	c, err := net.DialTimeout("unix", name, time.Second)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	var cred *unix.Ucred
	if rc, err := c.(*net.UnixConn).SyscallConn(); err == nil {
		_ = rc.Control(func(fd uintptr) { cred, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) })
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	var a holdAnswer
	if err := json.NewDecoder(c).Decode(&a); err != nil {
		return nil, cred, err
	}
	return &a, cred, nil
}

// answer tells each twin that asks what this one is, until the name is released.
func (h *hold) answer() {
	for {
		c, err := h.l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(20 * time.Millisecond) // no file descriptor free, say
			continue
		}
		a := holdAnswer{StateDir: h.stateDir, Stopping: twin.Leaving()}
		_ = c.SetWriteDeadline(time.Now().Add(time.Second))
		_ = json.NewEncoder(c).Encode(a)
		_ = c.Close()
	}
}

// Keep implements twin.Hold.
func (h *hold) Keep() {
	holdsMu.Lock()
	defer holdsMu.Unlock()
	h.refs++
}

// Release implements twin.Hold.
func (h *hold) Release() {
	holdsMu.Lock()
	defer holdsMu.Unlock()
	if h.refs--; h.refs == 0 {
		delete(holds, h.name)
		_ = h.l.Close()
	}
}
