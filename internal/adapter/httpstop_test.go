package adapter

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// serve starts n HTTPS servers, as an adapter has one per BMC, all with the same handler.
func serve(t *testing.T, n int, h http.HandlerFunc) (servers []*http.Server, addrs []string) {
	t.Helper()
	for range n {
		s := httptest.NewTLSServer(h)
		t.Cleanup(s.Close)
		servers, addrs = append(servers, s.Config), append(addrs, s.Listener.Addr().String())
	}
	return servers, addrs
}

var insecure = &tls.Config{InsecureSkipVerify: true}

// Every server stops taking connections while every other still has a request in flight (one
// after another, only the first would), and those requests are answered in full.
func TestStopServersTogetherAndRequestsFinish(t *testing.T) {
	const n = 5
	entered, release := make(chan struct{}, n), make(chan struct{})
	servers, addrs := serve(t, n, func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		io.WriteString(w, "done")
	})
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: insecure}}
	answers := make(chan string, n)
	for _, a := range addrs {
		go func() {
			resp, err := client.Get("https://" + a)
			if err != nil {
				answers <- err.Error()
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			answers <- string(b)
		}()
	}
	for range n {
		<-entered
	}
	stopped := make(chan struct{})
	go func() { StopServers(servers, time.Minute); close(stopped) }()
	for _, a := range addrs {
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			c, err := net.Dial("tcp", a)
			if err != nil {
				break
			}
			c.Close()
			if time.Now().After(deadline) {
				t.Fatal("a server still listens while another's request is in flight")
			}
		}
	}
	select {
	case <-stopped:
		t.Fatal("stopped with requests in flight and grace left")
	default:
	}
	close(release)
	for range n {
		if got := <-answers; got != "done" {
			t.Errorf("a request in flight got %q, want its whole answer", got)
		}
	}
	<-stopped
}

// A client that stopped reading holds its handler in a write no shutdown can end: at the deadline
// its connection is closed and the handler returns. There are more such servers than are shut down
// at a time, so the deadline has to be one for all of them.
func TestStopServersCutsWhatOutlastsTheGrace(t *testing.T) {
	const n = stopParallel + 8
	const grace = 300 * time.Millisecond
	entered, left := make(chan struct{}, n), make(chan struct{}, n)
	servers, addrs := serve(t, n, func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		defer func() { left <- struct{}{} }()
		for buf := make([]byte, 1<<20); ; {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	for _, a := range addrs {
		c, err := tls.Dial("tcp", a, insecure)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		io.WriteString(c, "GET / HTTP/1.1\r\nHost: bmc\r\n\r\n")
		if _, err := c.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	for range n {
		<-entered
	}
	start := time.Now()
	StopServers(servers, grace)
	if d := time.Since(start); d > n*grace/4 {
		t.Errorf("stopping %d servers with a grace of %v took %v", n, grace, d)
	}
	for range n {
		select {
		case <-left:
		case <-time.After(20 * time.Second):
			t.Fatal("a handler outlived StopServers")
		}
	}
}
