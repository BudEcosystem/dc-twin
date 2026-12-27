package ipmi

// Serial over LAN (IPMI 2.0, sections 15 and 26; D105): payload type 1 on an RMCP+ session,
// one instance per BMC, bridged to the host's serial console. A `vm` host's console is QEMU's
// serial socket, the one `ipmitool sol activate` (and NICo's ssh-console, which runs it) reads
// and types into; a host at `model` has no guest, so its SOL is a console that prints nothing.

import (
	"context"
	"net"
	"os"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
)

// ConsoleSocket locates a `vm` device's serial console socket (QEMU's, server side) while its
// machine runs. The vm adapter, which owns the machine, sets it; nil when it is not linked in.
var ConsoleSocket func(stateDir, devicePath string) string

const (
	netFnTransport = 0x0C

	cmdActivatePayload       = 0x48
	cmdDeactivatePayload     = 0x49
	cmdGetPayloadStatus      = 0x4A
	cmdGetChannelPayloadSupp = 0x4E
	cmdSetSOLConfig          = 0x21
	cmdGetSOLConfig          = 0x22
	solParamRevision         = 0x11
	solInstance              = 1
	solChunk                 = 200 // characters per outbound packet
	solRetryAfter            = time.Second
	solRetries               = 7
	solBufferMax             = 64 << 10 // console output held while the console is slow
	solMaxPayload            = 0xFF     // the payload sizes Activate Payload reports
	ccPayloadActive          = 0x80     // Activate: already active; Deactivate: already inactive
	ccPayloadDisabled        = 0x81
	solStatusDeactivating    = 0x10
	solStatusNACK            = 0x40
	solBitRate115200         = 0x0A
)

// solState is one active SOL payload: its session, the console it is bridged to, and the
// character transfer in each direction (IPMI's 4-bit packet sequence, acknowledged per packet).
type solState struct {
	owner  *session
	from   *net.UDPAddr
	via    net.PacketConn // the socket its session speaks on
	cancel context.CancelFunc
	conn   net.Conn // the serial console, while it is reachable

	seq            byte   // the last outbound packet's sequence number (1-15)
	pending        []byte // its characters, until the console acknowledges them
	sentAt         time.Time
	tries          int
	buf            []byte // console output not yet sent
	lastIn, lastAc byte   // the last inbound packet's sequence number and accepted count
}

func init() {
	handlers[cmdKey{netFnApp, cmdActivatePayload}] = handler{"Activate Payload", "console.sol", privUser, activatePayload}
	handlers[cmdKey{netFnApp, cmdDeactivatePayload}] = handler{"Deactivate Payload", "console.sol", privUser, deactivatePayload}
	handlers[cmdKey{netFnApp, cmdGetPayloadStatus}] = handler{"Get Payload Activation Status", "console.sol", privUser, getPayloadStatus}
	handlers[cmdKey{netFnApp, cmdGetChannelPayloadSupp}] = handler{"Get Channel Payload Support", "other", privUser, getChannelPayloadSupport}
	handlers[cmdKey{netFnTransport, cmdGetSOLConfig}] = handler{"Get SOL Configuration Parameters", "console.setup", privUser, getSOLConfig}
	handlers[cmdKey{netFnTransport, cmdSetSOLConfig}] = handler{"Set SOL Configuration Parameters", "console.setup", privAdmin, setSOLConfig}
}

// solSocket is the host's serial console socket, or "" when it has none the BMC may take: a
// host at `model` has no guest, and an `os: twin` guest's console is the in-host agent's.
func (b *bmc) solSocket() string {
	if ConsoleSocket == nil || b.d.Fidelity != "vm" || b.d.OS == "twin" || b.a.rt == nil {
		return ""
	}
	return ConsoleSocket(b.a.rt.StateDir, b.d.Path)
}

// solPort is the UDP port of the socket the request arrived on: the port Activate Payload names
// must be the session's own, or ipmitool refuses it.
func (b *bmc) solPort() uint16 {
	c := net.PacketConn(b.conn)
	if b.cur != nil {
		c = b.cur
	}
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return uint16(a.Port)
	}
	return 623
}

func activatePayload(c *call) (byte, []byte) {
	d := c.r.data
	if c.s == nil {
		return ccInsufficientPrivilege, nil
	}
	if len(d) < 6 {
		return ccReqDataLengthInvalid, nil
	}
	if d[0]&payloadTypeMask != payloadSOL {
		c.target = "payload type not offered"
		return ccInvalidDataField, nil
	}
	if d[1] != solInstance {
		return ccParamOutOfRange, nil
	}
	b := c.b
	if con := b.d.Profile.Spec.BMC.Console; con == "none" || con == "ssh" {
		c.target = "the profile's BMC console is " + con
		return ccPayloadDisabled, nil
	}
	if b.d.Fidelity == "vm" && b.d.OS == "twin" {
		c.target = "the console is the in-host agent's"
		return ccPayloadDisabled, nil
	}
	if b.sol != nil {
		c.target = "already active"
		return ccPayloadActive, nil
	}
	ctx, cancel := context.WithCancel(b.ctx)
	st := &solState{owner: c.s, from: c.from, via: b.cur, cancel: cancel}
	if st.via == nil {
		st.via = b.conn
	}
	b.sol = st
	go b.solPump(ctx, st)
	port := b.solPort()
	out := []byte{0, 0, 0, 0, solMaxPayload, 0, solMaxPayload, 0, byte(port), byte(port >> 8), 0xFF, 0xFF}
	return ccOK, out
}

func deactivatePayload(c *call) (byte, []byte) {
	d := c.r.data
	if len(d) < 2 {
		return ccReqDataLengthInvalid, nil
	}
	if d[0]&payloadTypeMask != payloadSOL || d[1] != solInstance {
		return ccInvalidDataField, nil
	}
	b := c.b
	if b.sol == nil {
		c.target = "not active"
		return ccPayloadActive, nil
	}
	// another session may end it (as NICo's ssh-console does before it activates): its owner
	// is told the BMC is deactivating
	b.endSOL(b.sol.owner != c.s)
	return ccOK, nil
}

func getPayloadStatus(c *call) (byte, []byte) {
	if len(c.r.data) < 1 {
		return ccReqDataLengthInvalid, nil
	}
	if c.r.data[0]&payloadTypeMask != payloadSOL {
		return ccOK, []byte{0, 0, 0}
	}
	var active byte
	if c.b.sol != nil {
		active = 1
	}
	return ccOK, []byte{1, active, 0}
}

func getChannelPayloadSupport(c *call) (byte, []byte) {
	// standard payloads: IPMI and SOL; session set-up payloads: open session and RAKP 1-4
	return ccOK, []byte{0x03, 0x00, 0x3F, 0x00, 0x00, 0x00, 0x00, 0x00}
}

func getSOLConfig(c *call) (byte, []byte) {
	d := c.r.data
	if len(d) < 4 {
		return ccReqDataLengthInvalid, nil
	}
	if d[0]&0x80 != 0 { // the parameter revision only
		return ccOK, []byte{solParamRevision}
	}
	var v []byte
	switch d[1] {
	case 0: // set in progress
		v = []byte{0}
	case 1: // SOL enable
		v = []byte{1}
	case 2: // authentication: neither forced, user privilege
		v = []byte{privUser}
	case 3: // character accumulate interval (5 ms units) and send threshold
		v = []byte{12, 96}
	case 4: // retry count and interval (10 ms units)
		v = []byte{solRetries, byte(solRetryAfter / (10 * time.Millisecond))}
	case 5, 6: // non-volatile and volatile bit rate
		v = []byte{solBitRate115200}
	case 7: // payload channel
		v = []byte{1}
	case 8: // payload port
		p := c.b.solPort()
		v = []byte{byte(p), byte(p >> 8)}
	default:
		return ccParamNotSupported, nil
	}
	return ccOK, append([]byte{solParamRevision}, v...)
}

// setSOLConfig accepts what a stack sets and keeps none of it: the twin's SOL is always enabled
// at 115200 on the session's own port.
func setSOLConfig(c *call) (byte, []byte) {
	if len(c.r.data) < 2 {
		return ccReqDataLengthInvalid, nil
	}
	c.target = "accepted, not kept"
	return ccOK, nil
}

// solIn takes one inbound SOL packet of the owning session: characters typed at the console,
// an acknowledgement of the BMC's last packet, or both. It returns the acknowledgement to send.
func (b *bmc) solIn(s *session, p []byte) []byte {
	st := b.sol
	if st == nil || st.owner != s || len(p) < 4 {
		return nil
	}
	seq, ack, accepted, op, data := p[0]&0x0F, p[1]&0x0F, int(p[2]), p[3], p[4:]
	if ack != 0 && st.pending != nil && ack == st.seq {
		if op&solStatusNACK != 0 && accepted == 0 {
			st.sentAt = time.Time{} // resend at the next tick
		} else {
			if accepted > 0 && accepted < len(st.pending) {
				st.buf = append(append([]byte(nil), st.pending[accepted:]...), st.buf...)
			}
			st.pending = nil
		}
		b.flushSOL(st)
	}
	if seq == 0 {
		return nil
	}
	if seq != st.lastIn {
		st.lastIn, st.lastAc = seq, byte(len(data))
		if len(data) > 0 && st.conn != nil {
			_ = st.conn.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = st.conn.Write(data)
		}
	}
	return []byte{0, seq, st.lastAc, 0}
}

// solPump follows the host's serial console while the payload is active: its output is sent to
// the console in acknowledged packets, retried as SOL's retry parameters say.
func (b *bmc) solPump(ctx context.Context, st *solState) {
	chunks := make(chan []byte, 64)
	go b.solReader(ctx, st, chunks)
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-chunks:
			b.mu.Lock()
			if b.sol == st {
				st.buf = append(st.buf, c...)
				if over := len(st.buf) - solBufferMax; over > 0 {
					st.buf = st.buf[over:]
				}
				b.flushSOL(st)
			}
			b.mu.Unlock()
		case <-t.C:
			b.mu.Lock()
			if b.sol == st {
				if b.sessions[st.owner.bmcID] != st.owner || st.owner.closing {
					b.endSOL(false) // its session closed, expired or was lost to a BMC reboot
				} else {
					b.flushSOL(st)
				}
			}
			b.mu.Unlock()
		}
	}
}

// solReader holds the serial console socket while the payload is active, reconnecting while
// the machine is off or restarting, and passes what the host prints to solPump.
func (b *bmc) solReader(ctx context.Context, st *solState, chunks chan<- []byte) {
	path := b.solSocket()
	if path == "" {
		return
	}
	buf := make([]byte, 4096)
	var wait time.Duration
	for ctx.Err() == nil {
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err != nil {
			if _, serr := os.Stat(path); serr != nil || err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
			continue
		}
		b.mu.Lock()
		if b.sol != st {
			b.mu.Unlock()
			conn.Close()
			return
		}
		st.conn = conn
		b.mu.Unlock()
		opened := time.Now()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				select {
				case chunks <- append([]byte(nil), buf[:n]...):
				case <-ctx.Done():
				}
			}
			if err != nil {
				break
			}
		}
		stop()
		conn.Close()
		b.mu.Lock()
		if st.conn == conn {
			st.conn = nil
		}
		b.mu.Unlock()
		// a socket that accepts and closes at once is not dialled as fast as it answers
		wait = netsim.RedialWait(wait, time.Since(opened))
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// flushSOL sends the next packet of console output, or resends the unacknowledged one.
func (b *bmc) flushSOL(st *solState) {
	if st.pending != nil {
		if time.Since(st.sentAt) < solRetryAfter {
			return
		}
		if st.tries >= solRetries {
			st.pending = nil // the console never acknowledged it: dropped, as a BMC drops it
		} else {
			st.tries++
			b.sendSOL(st, st.seq, st.pending, 0)
			return
		}
	}
	if len(st.buf) == 0 {
		return
	}
	n := min(len(st.buf), solChunk)
	st.pending = append([]byte(nil), st.buf[:n]...)
	st.buf = st.buf[n:]
	st.seq = st.seq%15 + 1
	st.tries = 0
	b.sendSOL(st, st.seq, st.pending, 0)
}

func (b *bmc) sendSOL(st *solState, seq byte, data []byte, status byte) {
	s := st.owner
	if s == nil || s.keys == nil || st.from == nil {
		return
	}
	s.outSeq++
	if s.outSeq == 0 {
		s.outSeq = 1
	}
	pkt := append([]byte{seq, 0, 0, status}, data...)
	_, _ = st.via.WriteTo(v2Packet(payloadSOL, s.consoleID, s.outSeq, pkt, s.keys), st.from)
	st.sentAt = time.Now()
}

// endSOL deactivates the payload; notify tells its console first that the BMC is ending it.
func (b *bmc) endSOL(notify bool) {
	st := b.sol
	if st == nil {
		return
	}
	if notify {
		st.seq = st.seq%15 + 1
		b.sendSOL(st, st.seq, nil, solStatusDeactivating)
	}
	b.sol = nil
	st.cancel()
	if st.conn != nil {
		st.conn.Close()
	}
}
