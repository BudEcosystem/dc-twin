//go:build linux

package tap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
)

// A shared port (D95). A BlueField's out-of-band port carries its BMC and its Arm, each with
// its own MAC (D52). On the TAP substrate a BMC's port is one TAP whose device is the switch
// port; for a BlueField's BMC on a real NOS, the NIC behind it reads and writes the TAP itself
// rather than through gVisor's fdbased link, and sorts what it reads by destination: frames to
// the BMC's MAC go to the BMC's stack, frames to the sharing client's MAC to the client (NICo's
// DPU stand-in, D58), group frames to both. The switch sees two MACs on its port, as it would.

// demux is a NIC's own reading and writing of its TAP.
type demux struct {
	n    *nic
	f    *os.File
	link *channel.Endpoint
	stop context.CancelFunc

	mu    sync.Mutex
	share *share
}

// share is a second client's share of the port.
type share struct {
	d    *demux
	mac  net.HardwareAddr
	in   chan []byte
	done chan struct{}
	once sync.Once
}

// startDemux pumps frames between the NIC's TAP and its gVisor link.
func (n *nic) startDemux(link *channel.Endpoint) {
	ctx, cancel := context.WithCancel(context.Background())
	d := &demux{n: n, f: os.NewFile(uintptr(n.fd), n.ifname), link: link, stop: cancel}
	n.dm = d
	go d.fromTAP(ctx)
	go d.toTAP(ctx)
}

// deliverTo says where a frame read from the port goes: the port's own stack, the share.
func deliverTo(f []byte, own, shared net.HardwareAddr) (toOwn, toShare bool) {
	if len(f) < 14 {
		return false, false
	}
	dst := f[:6]
	if dst[0]&1 == 1 { // broadcast, multicast
		return true, len(shared) == 6
	}
	return bytes.Equal(dst, own), len(shared) == 6 && bytes.Equal(dst, shared)
}

func (d *demux) fromTAP(ctx context.Context) {
	buf := make([]byte, 65536)
	for {
		k, err := d.f.Read(buf)
		if err != nil {
			if s := d.n.s; ctx.Err() == nil && !s.closed.Load() {
				s.log.Error("tap: a NIC stopped reading its TAP", "tap", d.n.ifname, "err", err)
				s.eng.Incident("tap", fmt.Sprintf("the NIC on TAP %s stopped reading it: %v", d.n.ifname, err))
			}
			return
		}
		f := buf[:k]
		d.mu.Lock()
		sh := d.share
		d.mu.Unlock()
		var smac net.HardwareAddr
		if sh != nil {
			smac = sh.mac
		}
		toOwn, toShare := deliverTo(f, d.n.mac, smac)
		if toShare {
			sh.deliver(append([]byte(nil), f...))
		}
		if toOwn {
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), f...))})
			d.link.InjectInbound(0, pkt)
			pkt.DecRef()
		}
	}
}

func (d *demux) toTAP(ctx context.Context) {
	for {
		pkt := d.link.ReadContext(ctx)
		if pkt == nil {
			return
		}
		var b []byte
		for _, s := range pkt.AsSlices() {
			b = append(b, s...)
		}
		pkt.DecRef()
		_, _ = d.f.Write(b)
	}
}

func (d *demux) close() {
	d.stop()
	d.mu.Lock()
	sh := d.share
	d.mu.Unlock()
	if sh != nil {
		sh.Close()
	}
	d.link.Close()
	d.f.Close()
}

// SharePort gives client a share of a BMC port's NIC (netsim.PortSharer).
func (s *Substrate) SharePort(ref string, client net.HardwareAddr) (netsim.SharedCable, error) {
	s.mu.Lock()
	p := s.ports[ref]
	s.mu.Unlock()
	if p == nil {
		return nil, fmt.Errorf("tap: no endpoint at %s", ref)
	}
	d := p.dm
	if d == nil {
		return nil, fmt.Errorf("tap: the NIC at %s is not shared (only a BlueField's BMC port on a real NOS is)", ref)
	}
	if len(client) != 6 {
		return nil, fmt.Errorf("tap: %s is not a MAC", client)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.share != nil {
		return nil, fmt.Errorf("tap: %s already shares %s", d.share.mac, ref)
	}
	if err := macFilter(p.fd, p.mac, client); err != nil {
		return nil, err
	}
	sh := &share{d: d, mac: append(net.HardwareAddr(nil), client...), in: make(chan []byte, 256), done: make(chan struct{})}
	d.share = sh
	return sh, nil
}

func (sh *share) deliver(f []byte) {
	select {
	case sh.in <- f:
	case <-sh.done:
	default: // a full ring drops the frame
	}
}

func (sh *share) ReadFrame(b []byte) (int, error) {
	select {
	case f := <-sh.in:
		return copy(b, f), nil
	case <-sh.done:
		return 0, netsim.ErrClosed
	}
}

var errShareClosed = errors.New("tap: the port share is closed")

func (sh *share) WriteFrame(b []byte) error {
	select {
	case <-sh.done:
		return errShareClosed
	default:
	}
	_, err := sh.d.f.Write(b)
	return err
}

func (sh *share) Close() error {
	sh.once.Do(func() {
		close(sh.done)
		d := sh.d
		d.mu.Lock()
		if d.share == sh {
			d.share = nil
			_ = macFilter(d.n.fd, d.n.mac)
		}
		d.mu.Unlock()
	})
	return nil
}
