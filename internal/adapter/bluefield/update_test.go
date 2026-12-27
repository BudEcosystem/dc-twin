package bluefield

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

const updateEstate = `apiVersion: dc-twin/v1alpha1
kind: Estate
metadata: { name: bluefield-update-test }
spec:
  seed: 31
  clock: wall
  timeScale: 0.01
  packs: [generic@0.1.0, nvidia@0.1.0]
  sites:
    - name: site-1
      halls:
        - name: hall-a
          rows:
            - name: a
              positions: 1
              racks:
                - { name: w01, position: 1, format: generic/cpu-rack, params: { server: nvidia/gh200-server, servers: 1 } }
  networks:
    oob: { role: management, dhcp: twin, cidr: 10.30.0.0/20, fabric: oob }
  fabrics:
    - { name: oob, template: oob-flat, nos: none }
  facility:
    power: { feeds: [{ name: A, capacityW: 60000 }] }
  stacks: []
`

// updateBMC is a BlueField BMC of its own twin, served by handler over plain HTTP.
type updateBMC struct {
	f       *front
	srv     *httptest.Server
	waiting sync.Map // a sender's address: the channel closed once its request's handler has returned
	auth    string
}

func newUpdateBMC(t *testing.T, handler func(*front, http.ResponseWriter, *http.Request)) *updateBMC {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, tree := range []string{"libredfish/nvidia_dpu", "libredfish/nvidia_gh200"} {
		if _, err := twin.AssetPath(reg, tree); err != nil {
			t.Skipf("captured tree not present (dctwin assets fetch): %v", err)
		}
	}
	file := filepath.Join(t.TempDir(), "estate.yaml")
	if err := os.WriteFile(file, []byte(updateEstate), 0o644); err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate(file)
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish", "bluefield"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	b := &updateBMC{f: tw.Adapter("bluefield").(*Adapter).fronts["site-1/hall-a/w01/server-01/bf3-0"]}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done, ok := b.waiting.LoadAndDelete(r.RemoteAddr)
		if !ok { // another program's: the BMC would log it
			http.Error(w, "not the test's", http.StatusNotFound)
			return
		}
		defer close(done.(chan struct{}))
		handler(b.f, w, r)
	}))
	t.Cleanup(b.srv.Close)
	id := b.f.dev.Identity
	b.auth = base64.StdEncoding.EncodeToString([]byte(id.BMCUser + ":" + id.BMCPassword))
	return b
}

// A request that no send waits for, such as another program's that finds the port, neither holds
// the server open nor reaches the BMC, whose log is compared.
func TestUpdateBMCIsNotHeldByOtherRequests(t *testing.T) {
	b := newUpdateBMC(t, func(f *front, w http.ResponseWriter, r *http.Request) { f.ServeHTTP(w, r) })
	seq := b.f.a.eng.Seq()
	c := &http.Client{Timeout: 10 * time.Second}
	for i := 0; i < 3; i++ {
		resp, err := c.Get(b.srv.URL + "/redfish/v1/Systems")
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		resp.Body.Close()
	}
	if requests, _ := b.events(t, seq); len(requests) != 0 {
		t.Errorf("the BMC logged %v", requests)
	}
}

// push is one request as a client sends it.
type push struct {
	name, path, contentType string
	body                    func() io.Reader
	size                    int64 // of the body
	send                    int64 // the client stops after this many bytes; -1 for all of them
	chunked, disconnect     bool
}

// send sends p and returns the answer as it came, without its Date.
func (b *updateBMC) send(t *testing.T, p push) string {
	t.Helper()
	c, err := net.Dial("tcp", b.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	done := make(chan struct{})
	b.waiting.Store(c.LocalAddr().String(), done)
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: bmc\r\nConnection: close\r\nAuthorization: Basic %s\r\nContent-Type: %s\r\n", p.path, b.auth, p.contentType)
	body, all := p.body(), p.send < 0
	if !all {
		body = io.LimitReader(body, p.send)
	}
	// a write fails once the BMC has answered an image that is too large; the answer still counts
	if p.chunked {
		fmt.Fprint(c, "Transfer-Encoding: chunked\r\n\r\n")
		buf := make([]byte, 1000)
		if p.size > 1<<20 {
			buf = make([]byte, 1<<20)
		}
		for {
			n, err := body.Read(buf)
			if n > 0 {
				if _, werr := fmt.Fprintf(c, "%x\r\n%s\r\n", n, buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		if all {
			fmt.Fprint(c, "0\r\n\r\n")
		}
	} else {
		fmt.Fprintf(c, "Content-Length: %d\r\n\r\n", p.size)
		_, _ = io.Copy(c, body)
	}
	if p.disconnect {
		c.Close()
		<-done
		return "disconnected"
	}
	if !all {
		_ = c.(*net.TCPConn).CloseWrite()
	}
	answer, err := io.ReadAll(c)
	if len(answer) == 0 {
		t.Fatalf("%s: no answer: %v", p.name, err)
	}
	<-done
	return regexp.MustCompile(`Date: .*\r\n`).ReplaceAllString(string(answer), "")
}

// events are the BMC's events since seq that say what it was asked and what it staged, without
// what differs between two twins: the times, and the client's port.
func (b *updateBMC) events(t *testing.T, since uint64) (requests, staged []string) {
	t.Helper()
	for _, ev := range b.f.a.eng.Events(since, func(ev schema.Event) bool { return ev.Path == b.f.dev.Path }) {
		isStaged := ev.State != nil && ev.State.Field == "firmware.staged"
		if ev.Request == nil && !isStaged {
			continue
		}
		ev.Seq, ev.Cause, ev.T, ev.Wall, ev.Source.Address = 0, 0, "", "", ""
		j, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if isStaged {
			staged = append(staged, string(j))
		} else {
			requests = append(requests, string(j))
		}
	}
	return requests, staged
}

func fixed(b []byte) func() io.Reader { return func() io.Reader { return bytes.NewReader(b) } }

type part struct {
	name string
	data []byte
}

const boundary = "twin-boundary"

func form(parts ...part) []byte {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	_ = mw.SetBoundary(boundary)
	for _, p := range parts {
		w, _ := mw.CreateFormFile(p.name, p.name)
		_, _ = w.Write(p.data)
	}
	_ = mw.Close()
	return b.Bytes()
}

// TestPushAnswersAsBefore sends the same pushes to a BMC that reads images as they arrive and to
// one that reads them whole, as this package did (wholePush and wholeMultipart below), and compares
// each answer byte for byte, the requests logged, and the versions staged.
func TestPushAnswersAsBefore(t *testing.T) {
	const pushPath, formPath = "/redfish/v1/UpdateService", "/redfish/v1/UpdateService/update-multipart"
	const formType = "multipart/form-data; boundary=" + boundary
	var pushes []push
	add := func(name, path, contentType string, b []byte) {
		n := int64(len(b))
		pushes = append(pushes,
			push{name: name, path: path, contentType: contentType, body: fixed(b), size: n, send: -1},
			push{name: name + ", chunked", path: path, contentType: contentType, body: fixed(b), size: n, send: -1, chunked: true})
	}
	cutShort := func(name, path, contentType string, b []byte) {
		n := int64(len(b))
		for _, at := range []int64{0, 20, n / 2, n - 1} {
			for _, chunked := range []bool{false, true} {
				for _, gone := range []bool{false, true} {
					pushes = append(pushes, push{name: fmt.Sprintf("%s, %d of %d bytes sent (chunked %v, disconnects %v)", name, at, n, chunked, gone),
						path: path, contentType: contentType, body: fixed(b), size: n, send: at, chunked: chunked, disconnect: gone})
				}
			}
		}
	}
	params := part{"UpdateParameters", []byte(`{"Targets":[]}`)}
	for _, p := range testPackages() {
		add(p.name, pushPath, "application/octet-stream", p.b)
		add(p.name+", as a form", formPath, formType, form(params, part{"UpdateFile", p.b}))
	}
	good := pldmPkg(0, "pkg-1", nil, component{data: join(fill(2*pldmWindow), "BF-24.10-17", fill(20))})
	other := pldmPkg(1, "pkg-2", nil, component{data: join("BF-25.01-3")})
	cutShort("a package", pushPath, "application/octet-stream", good)
	cutShort("a file that is no package", pushPath, "application/octet-stream", fill(3*pldmWindow))
	cutShort("a form", formPath, formType, form(params, part{"UpdateFile", good}))
	add("the other push path", pushPath+"/update", "application/octet-stream", good)
	add("the file first", formPath, formType, form(part{"UpdateFile", good}, params))
	add("the file between others", formPath, formType, form(params, part{"UpdateFile", good}, part{"OemParameters", fill(pldmWindow)}))
	add("two files", formPath, formType, form(part{"UpdateFile", good}, part{"UpdateFile", other}))
	add("two files, the last refused", formPath, formType, form(part{"UpdateFile", good}, part{"UpdateFile", nil}))
	add("two files, the first refused", formPath, formType, form(part{"UpdateFile", fill(99)}, part{"UpdateFile", other}))
	add("no file", formPath, formType, form(params))
	add("no parts", formPath, formType, form())
	add("an empty body", formPath, formType, nil)
	add("no closing boundary", formPath, formType, bytes.TrimSuffix(form(part{"UpdateFile", good}), []byte("--\r\n")))
	add("another boundary", formPath, "multipart/form-data; boundary=x", form(part{"UpdateFile", good}))
	add("no boundary", formPath, "multipart/form-data", form(part{"UpdateFile", good}))
	add("not a form", formPath, "application/octet-stream", good)
	if os.Getenv("DCTWIN_LARGE_IMAGES") != "" { // the old way holds each in memory, 0.5 GB and more
		head := pldmPkg(0, "pkg-1", nil, component{size: 1000})
		open, end, _ := bytes.Cut(form(params, part{"UpdateFile", []byte("FILE")}, part{"UpdateFile2", nil}), []byte("FILE"))
		_, again, _ := bytes.Cut(form(part{"x", nil}, part{"UpdateFile", other}), []byte("\r\n\r\n"))
		for _, over := range []int64{-1, 0, 1, 5 << 20} {
			for _, start := range [][]byte{head, fill(len(head))} {
				size := maxImageBytes + over
				file := func() io.Reader { return io.MultiReader(bytes.NewReader(start), zeros(size-int64(len(start)))) }
				name := fmt.Sprintf("%+d bytes from the limit, starting %x", over, start[:2])
				pushes = append(pushes,
					push{name: name, path: pushPath, contentType: "application/octet-stream", size: size, send: -1, body: file},
					push{name: name + ", chunked", path: pushPath, contentType: "application/octet-stream", size: size, send: -1, body: file, chunked: true})
				for how, rest := range map[string][]byte{"": end, ", then a file that fits": again} {
					pushes = append(pushes, push{name: name + ", as a form" + how, path: formPath, contentType: formType, size: int64(len(open)+len(rest)) + size, send: -1,
						body: func() io.Reader { return io.MultiReader(bytes.NewReader(open), file(), bytes.NewReader(rest)) }})
				}
			}
		}
	}

	now := newUpdateBMC(t, func(f *front, w http.ResponseWriter, r *http.Request) { f.ServeHTTP(w, r) })
	before := newUpdateBMC(t, func(f *front, w http.ResponseWriter, r *http.Request) {
		if f.down(w) {
			return
		}
		if path := normalise(r.URL.Path); path == formPath {
			f.wholeMultipart(w, r, path, f.identify(r))
		} else {
			f.wholePush(w, r, path, f.identify(r))
		}
	})
	nowSeq, beforeSeq := now.f.a.eng.Seq(), before.f.a.eng.Seq()
	statuses := map[string]int{}
	for _, p := range pushes {
		got, want := now.send(t, p), before.send(t, p)
		if got != want {
			t.Errorf("%s: answered\n%.1500s\nand before\n%.1500s", p.name, got, want)
		}
		status, _, _ := strings.Cut(got, "\r\n")
		statuses[status]++
	}
	t.Logf("%d pushes: %v", len(pushes), statuses)
	accepted := statuses["HTTP/1.1 202 Accepted"]
	if accepted == 0 || statuses["HTTP/1.1 400 Bad Request"] == 0 || statuses["disconnected"] == 0 {
		t.Fatalf("the pushes do not cover the answers: %v", statuses)
	}
	var nowReqs, nowStaged, beforeReqs, beforeStaged []string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		nowReqs, nowStaged = now.events(t, nowSeq)
		beforeReqs, beforeStaged = before.events(t, beforeSeq)
		if len(nowStaged) >= accepted && len(beforeStaged) >= accepted {
			break
		}
	}
	if len(nowStaged) != accepted {
		t.Errorf("%d versions staged by %d accepted pushes", len(nowStaged), accepted)
	}
	if got, want := strings.Join(nowReqs, "\n"), strings.Join(beforeReqs, "\n"); got != want {
		t.Errorf("logged\n%.3000s\nand before\n%.3000s", got, want)
	}
	if got, want := strings.Join(nowStaged, "\n"), strings.Join(beforeStaged, "\n"); got != want {
		t.Errorf("staged\n%.3000s\nand before\n%.3000s", got, want)
	}
}

// TestPushOfTheLargestImage pushes an image of MaxImageSizeBytes, and one a byte larger.
func TestPushOfTheLargestImage(t *testing.T) {
	b := newUpdateBMC(t, func(f *front, w http.ResponseWriter, r *http.Request) { f.ServeHTTP(w, r) })
	head := pldmPkg(0, "pkg-1", nil, component{size: 1000})
	for over, want := range map[int64]string{0: "202", 1: "413"} {
		size := maxImageBytes + over
		got := b.send(t, push{name: want, path: "/redfish/v1/UpdateService", contentType: "application/octet-stream", size: size, send: -1,
			body: func() io.Reader { return io.MultiReader(bytes.NewReader(head), zeros(size-int64(len(head)))) }})
		if !strings.HasPrefix(got, "HTTP/1.1 "+want) {
			t.Errorf("%d bytes: answered %.300s, want %s", size, got, want)
		}
	}
}

// wholePush, wholeMultipart and wholeUpdate are the handlers as they were when they read an image
// whole, kept as what the ones that read it as it arrives must agree with.
func (f *front) wholePush(w http.ResponseWriter, r *http.Request, path string, p principal) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxImageBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "Base.1.15.GeneralError", err.Error())
		return
	}
	f.wholeUpdate(w, r, path, p, "firmware.update.push", b)
}

func (f *front) wholeMultipart(w http.ResponseWriter, r *http.Request, path string, p principal) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		f.log(r, p, path, "firmware.update.multipart", http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "Base.1.15.MalformedJSON", "A multipart/form-data body is required.")
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	var file []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "Base.1.15.GeneralError", err.Error())
			return
		}
		if part.FormName() == "UpdateFile" {
			file, err = io.ReadAll(io.LimitReader(part, maxImageBytes+1))
			if err != nil {
				writeError(w, http.StatusBadRequest, "Base.1.15.GeneralError", err.Error())
				return
			}
		}
	}
	if file == nil {
		f.log(r, p, path, "firmware.update.multipart", http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "Base.1.15.ActionParameterMissing", "UpdateFile is required.")
		return
	}
	f.wholeUpdate(w, r, path, p, "firmware.update.multipart", file)
}

func (f *front) wholeUpdate(w http.ResponseWriter, r *http.Request, path string, p principal, canonical string, b []byte) {
	if len(b) > maxImageBytes {
		f.log(r, p, path, canonical, http.StatusRequestEntityTooLarge)
		writeError(w, http.StatusRequestEntityTooLarge, "Base.1.15.PayloadTooLarge", "The image exceeds MaxImageSizeBytes.")
		return
	}
	pkg, err := wholePLDM(b)
	if err != nil {
		f.log(r, p, path, canonical, http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "Base.1.15.ActionParameterValueFormatError", "The image is not a firmware package this BMC accepts: "+err.Error())
		return
	}
	version := pkg.bmcVersion
	if version == "" {
		version = pkg.version
	}
	// an upload still arriving when the BMC goes down is cut off with it: DPF resets the BMC when
	// its task completes, reads the version again before the BMC has gone down, finds it old and
	// pushes again (found by a run, compat/dpf)
	if f.down(w) {
		return
	}
	f.mu.Lock()
	busy := f.busy
	f.mu.Unlock()
	if busy {
		f.log(r, p, path, canonical, http.StatusBadRequest)
		anotherUpdate(w)
		return
	}
	f.stageFirmware(w, r, path, p, canonical, []string{"bmc"}, version)
}
