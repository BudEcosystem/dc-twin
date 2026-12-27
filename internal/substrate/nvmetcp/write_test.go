package nvmetcp

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// controller is an NVMe/TCP controller with one namespace in memory that takes writes as Linux's
// target does: one whose data fits the capsule and does not come in it is never answered.
type controller struct {
	inline int // the in-capsule data size IOCCSZ reports
	mu     sync.Mutex
	disk   []byte
	inCaps int // writes whose data came in the capsule
	byR2T  int
}

func (k *controller) dial(context.Context, string) (net.Conn, error) {
	host, ctrl := net.Pipe()
	go func() { defer ctrl.Close(); _ = k.serve(ctrl) }()
	return host, nil
}

func readPDU(c net.Conn) (h, data []byte, err error) {
	ch := make([]byte, 8)
	if _, err = io.ReadFull(c, ch); err != nil {
		return nil, nil, err
	}
	p := make([]byte, binary.LittleEndian.Uint32(ch[4:]))
	copy(p, ch)
	if _, err = io.ReadFull(c, p[8:]); err != nil {
		return nil, nil, err
	}
	return p[:ch[2]], p[ch[2]:], nil
}

func (k *controller) serve(c net.Conn) error {
	le := binary.LittleEndian
	for {
		h, data, err := readPDU(c)
		if err != nil {
			return err
		}
		if h[0] == pduICReq {
			resp := make([]byte, 128)
			resp[0], resp[2] = pduICResp, 128
			le.PutUint32(resp[4:], 128)
			le.PutUint32(resp[12:], 8192) // MAXH2CDATA: a large write's data comes in pieces
			if _, err := c.Write(resp); err != nil {
				return err
			}
			continue
		}
		sqe := h[8:72]
		cid := le.Uint16(sqe[2:])
		done := make([]byte, 24)
		done[0], done[2] = pduCapsuleResp, 24
		le.PutUint32(done[4:], 24)
		le.PutUint16(done[20:], cid)
		send := func(b []byte) error { // C2H data
			d := make([]byte, 24, 24+len(b))
			d[0], d[1], d[2], d[3] = pduC2HData, flagLastPDU, 24, 24
			le.PutUint32(d[4:], uint32(24+len(b)))
			le.PutUint16(d[8:], cid)
			le.PutUint32(d[16:], uint32(len(b)))
			_, err := c.Write(append(d, b...))
			return err
		}
		off, n := int(le.Uint64(sqe[40:]))*512, (int(le.Uint16(sqe[48:]))+1)*512
		switch {
		case sqe[0] == 0x7f: // Fabrics: Connect, Property Set, Property Get (CSTS.RDY)
			le.PutUint16(done[8:], 1)
		case sqe[0] == 0x06:
			id := make([]byte, 4096)
			if sqe[40] == 1 {
				le.PutUint32(id[1792:], uint32(64+k.inline)/16)
			} else {
				le.PutUint64(id, uint64(len(k.disk)/512))
				id[130] = 9
			}
			if err := send(id); err != nil {
				return err
			}
		case sqe[0] == 0x02:
			k.mu.Lock()
			b := bytes.Clone(k.disk[off : off+n])
			k.mu.Unlock()
			if err := send(b); err != nil {
				return err
			}
		case sqe[0] == 0x01:
			byR2T := len(data) == 0
			if byR2T {
				if n <= k.inline {
					continue // as Linux's target: it waits for data in the capsule
				}
				r := make([]byte, 24)
				r[0], r[2] = pduR2T, 24
				le.PutUint32(r[4:], 24)
				le.PutUint16(r[8:], cid)
				le.PutUint32(r[16:], uint32(n))
				if _, err := c.Write(r); err != nil {
					return err
				}
				for len(data) < n {
					h, d, err := readPDU(c)
					if err != nil {
						return err
					}
					if h[0] != pduH2CData || int(le.Uint32(h[12:])) != len(data) {
						return fmt.Errorf("H2C data %x", h)
					}
					data = append(data, d...)
				}
			}
			if len(data) != n || le.Uint32(sqe[32:]) != uint32(n) || (!byR2T && (n > k.inline || sqe[39] != 0x01)) {
				le.PutUint16(done[22:], 0x02<<1) // Invalid Field
				break
			}
			k.mu.Lock()
			copy(k.disk[off:], data)
			if byR2T {
				k.byR2T++
			} else {
				k.inCaps++
			}
			k.mu.Unlock()
		}
		if _, err := c.Write(done); err != nil {
			return err
		}
	}
}

// A write goes in its command's capsule up to the size the controller reports, and by R2T above
// it; whichever way it went, it reads back.
func TestWriteInCapsuleUpToIOCCSZ(t *testing.T) {
	for _, tc := range []struct{ inline, inCaps, byR2T int }{
		{16 << 10, 4, 3}, // Linux's target as it is shipped
		{4 << 10, 2, 5},
		{0, 0, 7}, // no data in capsules
	} {
		t.Run(fmt.Sprint(tc.inline), func(t *testing.T) {
			k := &controller{inline: tc.inline, disk: make([]byte, 1<<20)}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			s, err := Dial(ctx, "", "nqn.test", "nqn.host", k.dial)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.io.until = time.Now().Add(5 * time.Second) // a write that hangs fails soon
			want := make([]byte, 1<<20)
			off := 512
			for i, n := range []int{512, 4 << 10, 8 << 10, 16 << 10, 16<<10 + 512, 20 << 10, 128 << 10} {
				for j := range n {
					want[off+j] = byte(i + 1 + j%251)
				}
				if _, err := s.WriteAt(want[off:off+n], int64(off)); err != nil {
					t.Fatalf("a write of %d bytes: %v", n, err)
				}
				off += n + 512
			}
			got := make([]byte, len(want))
			if _, err := s.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("what was written does not read back (%v)", err)
			}
			if k.inCaps != tc.inCaps || k.byR2T != tc.byR2T {
				t.Errorf("%d writes in capsules and %d by R2T, want %d and %d", k.inCaps, k.byR2T, tc.inCaps, tc.byR2T)
			}
		})
	}
}

func TestInlineSize(t *testing.T) {
	for _, tc := range []struct {
		ioccsz uint32
		icdoff uint16
		want   int
	}{{0, 0, 0}, {4, 0, 0}, {5, 0, 16}, {(64 + 16<<10) / 16, 0, 16 << 10}, {(64 + 16<<10) / 16, 1, 0}, {1<<32 - 1, 0, 1 << 20}} {
		id := make([]byte, 4096)
		binary.LittleEndian.PutUint32(id[1792:], tc.ioccsz)
		binary.LittleEndian.PutUint16(id[1800:], tc.icdoff)
		if got := inlineSize(id); got != tc.want {
			t.Errorf("IOCCSZ %d, ICDOFF %d: %d, want %d", tc.ioccsz, tc.icdoff, got, tc.want)
		}
	}
}
