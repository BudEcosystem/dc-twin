package redfish

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// wholeBody is readBody as it was when it held every body whole, kept as what it must agree with.
func wholeBody(r *http.Request) map[string]any {
	body := map[string]any{}
	if r.Body == nil {
		return body
	}
	data, _ := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		body["__multipart__"] = len(data)
		return body
	}
	_ = json.Unmarshal(data, &body)
	return body
}

// TestBodyReadAsBefore compares readBody with the whole-buffer reading it replaced: uploads of any
// length, those of a client that stops part way, and bodies that are no upload.
func TestBodyReadAsBefore(t *testing.T) {
	const form, plain = "multipart/form-data; boundary=B", "application/json"
	gone := iotest.ErrReader(errors.New("the client went away"))
	bodies := map[string]func() io.Reader{
		"none":               nil,
		"empty":              func() io.Reader { return strings.NewReader("") },
		"an object":          func() io.Reader { return strings.NewReader(`{"ImageURI": "http://a/b.fwpkg", "Targets": ["x"]}`) },
		"null":               func() io.Reader { return strings.NewReader("null") },
		"cut short":          func() io.Reader { return io.MultiReader(strings.NewReader(`{"ImageURI": "http`), gone) },
		"an image":           func() io.Reader { return io.LimitReader(zeroReader{}, 1<<20) },
		"by the byte":        func() io.Reader { return iotest.OneByteReader(strings.NewReader(`{"ResetType": "On"}`)) },
		"at the limit":       func() io.Reader { return io.LimitReader(zeroReader{}, maxBody) },
		"over the limit":     func() io.Reader { return io.LimitReader(zeroReader{}, maxBody+1) },
		"far over the limit": func() io.Reader { return io.LimitReader(zeroReader{}, 2*maxBody) },
		"over the limit and cut short": func() io.Reader {
			return io.MultiReader(io.LimitReader(zeroReader{}, maxBody+5), gone)
		},
	}
	for _, contentType := range []string{form, plain, "application/octet-stream", ""} {
		for name, body := range bodies {
			if large := strings.Contains(name, "limit"); large && contentType != form && !(contentType == "application/octet-stream" && name == "over the limit") {
				continue // 64 MB and more each: all as forms, one as any other upload
			}
			req := func() *http.Request {
				r := &http.Request{Method: http.MethodPost, Header: http.Header{"Content-Type": {contentType}}}
				if body != nil {
					r.Body = io.NopCloser(body())
				}
				return r
			}
			if got, want := readBody(req()), wholeBody(req()); !reflect.DeepEqual(got, want) {
				t.Errorf("%s as %q: %v, before %v", name, contentType, got, want)
			}
			raw, data := readBodyRaw(req())
			if want := wholeBody(req()); !reflect.DeepEqual(raw, want) {
				t.Errorf("%s as %q, for a PATCH: %v, before %v", name, contentType, raw, want)
			}
			if body != nil {
				if want, _ := io.ReadAll(io.LimitReader(body(), maxBody)); !bytes.Equal(data, want) {
					t.Errorf("%s as %q, for a PATCH: %d bytes kept, before %d", name, contentType, len(data), len(want))
				}
			}
		}
	}
}

// TestUploadIsNotHeld reads a large upload to its end. What is allocated must not grow with it.
func TestUploadIsNotHeld(t *testing.T) {
	image := io.LimitReader(zeroReader{}, 200<<20).(*io.LimitedReader)
	r := &http.Request{Method: http.MethodPost, Header: http.Header{"Content-Type": {"multipart/form-data; boundary=B"}}, Body: io.NopCloser(image)}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	body := readBody(r)
	runtime.ReadMemStats(&after)
	if image.N != 0 || body["__multipart__"] != maxBody {
		t.Fatalf("%d bytes left unread, body %v", image.N, body)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("%d KB allocated to read the upload", n>>10)
	}
}
