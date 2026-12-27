package control

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"sync/atomic"
)

// A client may send or read slowly, or stop, for as long as its connection lives. It holds up only
// itself: its request's body is read before the lock the twin is used under, and its response is
// held until that lock is released, so an apply never waits for it.

// maxPlain is how much is held uncompressed, over all the clients, of the responses larger than
// largePlain that are not compressed for their clients. Past it such a response is held compressed
// and expanded as its client takes it: the cabling of a large estate is 55 MB of JSON, too much to
// keep for each of many slow clients, but not worth compressing for the usual one that reads it now.
const (
	maxPlain   = 128 << 20
	largePlain = 1 << 20
)

// held is a response kept in memory until send. Its headers go straight to the writer's.
type held struct {
	http.ResponseWriter
	code  int
	body  bytes.Buffer
	gz    *gzip.Writer  // set once the body is held compressed
	plain *atomic.Int64 // what all the responses count towards maxPlain
	count int64         // this one's part of it
}

func (h *held) WriteHeader(code int) {
	if h.code == 0 {
		h.code = code
	}
}

func (h *held) Write(b []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	if h.gz != nil {
		return h.gz.Write(b)
	}
	if size := int64(h.body.Len() + len(b)); size > largePlain && h.Header().Get("Content-Encoding") == "" {
		more := size - h.count
		h.count = size
		if h.plain.Add(more) > maxPlain {
			h.release()
			plain := h.body.Bytes()
			h.body = bytes.Buffer{}
			h.gz, _ = gzip.NewWriterLevel(&h.body, gzip.BestSpeed)
			_, _ = h.gz.Write(plain)
			return h.gz.Write(b)
		}
	}
	return h.body.Write(b)
}

// release takes the response off what is held uncompressed.
func (h *held) release() {
	h.plain.Add(-h.count)
	h.count = 0
}

func (h *held) send() {
	if h.code == 0 {
		return // nothing was written: net/http answers
	}
	h.ResponseWriter.WriteHeader(h.code)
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
