package control

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"time"
)

// A client may read or send slowly, or stop, for as long as its connection lives. It holds up only
// itself: its request's body is read before the lock the twin is used under, and its response is
// held until that lock is released, so an apply never waits for it.

// stallTime is how long a client may take nothing of its response, or send nothing of its
// request's body, before its connection is closed. It is not a limit on the whole of either, so a
// slow client that keeps going is served. The system wakes a waiting write only when a good part of
// the socket's buffers has drained, about a megabyte at worst, so it is minutes, not seconds: a
// client on a long response may be as slow as some 10 KB/s.
const stallTime = 2 * time.Minute

// writeSize is the most written to a client at once, so that each part has a stallTime of its own.
const writeSize = 64 << 10

// client is a response's writer whose every write has the stall time to be taken.
type client struct {
	http.ResponseWriter
	ctl   *http.ResponseController
	stall time.Duration
}

func newClient(w http.ResponseWriter, stall time.Duration) *client {
	return &client{ResponseWriter: w, ctl: http.NewResponseController(w), stall: stall}
}

// extend starts the stall time again. A writer without deadlines (a test's recorder) has no slow
// client either. net/http lifts the deadline once the response is out.
func (c *client) extend() { _ = c.ctl.SetWriteDeadline(time.Now().Add(c.stall)) }

func (c *client) WriteHeader(code int) {
	c.extend()
	c.ResponseWriter.WriteHeader(code)
}

func (c *client) Write(b []byte) (n int, err error) {
	for {
		part := b[n:min(n+writeSize, len(b))]
		c.extend()
		m, err := c.ResponseWriter.Write(part)
		n += m
		if err != nil || n == len(b) {
			return n, err
		}
	}
}

func (c *client) Flush() {
	c.extend()
	_ = c.ctl.Flush()
}

// slowBody is a request's body whose every read has the stall time to bring something. net/http
// lifts the deadline once the body is in, so the request itself may outlast it.
type slowBody struct {
	io.ReadCloser
	c *client
}

func (b slowBody) Read(p []byte) (int, error) {
	_ = b.c.ctl.SetReadDeadline(time.Now().Add(b.c.stall))
	return b.ReadCloser.Read(p)
}

// maxPlain is how much of an uncompressed response is held as it is. Beyond it the response is
// held compressed, and expanded as the client takes it: the cabling of a large estate is 55 MB of
// JSON, too much to keep for each of many slow clients.
const maxPlain = 1 << 20

// held is a response kept in memory until send. Its headers go straight to the writer's.
type held struct {
	http.ResponseWriter
	code int
	body bytes.Buffer
	gz   *gzip.Writer // set once the body is held compressed
}

func (h *held) WriteHeader(code int) {
	if h.code == 0 {
		h.code = code
	}
}

func (h *held) Write(b []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	if h.gz == nil && h.body.Len()+len(b) > maxPlain && h.Header().Get("Content-Encoding") == "" {
		plain := h.body.Bytes()
		h.body = bytes.Buffer{}
		h.gz, _ = gzip.NewWriterLevel(&h.body, gzip.BestSpeed)
		if _, err := h.gz.Write(plain); err != nil {
			return 0, err
		}
	}
	if h.gz != nil {
		return h.gz.Write(b)
	}
	return h.body.Write(b)
}

func (h *held) send() {
	if h.code != 0 {
		h.ResponseWriter.WriteHeader(h.code)
	}
	if h.gz == nil {
		_, _ = h.ResponseWriter.Write(h.body.Bytes())
		return
	}
	_ = h.gz.Close()
	h.gz = nil // its tables are as large as what it wrote
	zr, err := gzip.NewReader(&h.body)
	if err != nil {
		panic(http.ErrAbortHandler) // cannot happen: it was written just above
	}
	_, _ = io.Copy(h.ResponseWriter, zr)
}
