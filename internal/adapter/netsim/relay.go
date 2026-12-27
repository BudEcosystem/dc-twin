package netsim

import (
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"
)

// halfClosedIdle is how long the site gateway keeps a tunnel one side of which has finished
// sending, while the other side sends nothing. Without a limit, an endpoint that never answers
// would hold the tunnel for good after its client has gone, which looks the same.
const halfClosedIdle = 2 * time.Minute

// relayBothWays relays between a and b until both directions have ended, and closes them.
func relayBothWays(a, b net.Conn, idle time.Duration) {
	var half atomic.Bool // one direction has ended
	sent := make(chan struct{})
	go func() { defer close(sent); relayOneWay(b, a, &half, idle) }()
	relayOneWay(a, b, &half, idle)
	<-sent
	a.Close()
	b.Close()
}

// relayOneWay copies src to dst until src ends. An end of stream is passed on as one, and dst can
// still answer: a client may finish sending before it reads (nc -N, a TLS close_notify and FIN),
// and closing dst then would lose the answer. The answer's direction then ends too once it
// carries nothing for idle (at most twice that, for the limit is looked at once per idle). After
// an error the connection is of no more use, and closing dst ends the other direction too.
func relayOneWay(dst, src net.Conn, half *atomic.Bool, idle time.Duration) {
	for {
		n, err := io.Copy(dst, src)
		if n > 0 && half.Load() && errors.Is(err, os.ErrDeadlineExceeded) {
			src.SetReadDeadline(time.Now().Add(idle))
			continue
		}
		if err == nil {
			if c, ok := dst.(interface{ CloseWrite() error }); ok && c.CloseWrite() == nil {
				half.Store(true)
				dst.SetReadDeadline(time.Now().Add(idle)) // the other direction reads dst
				return
			}
		}
		dst.Close()
		return
	}
}
