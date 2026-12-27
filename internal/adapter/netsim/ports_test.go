package netsim

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
)

// Another twin on this host may hold thousands of ports in a row: the search goes on past them,
// and tries each once.
func TestPortSearchPassesThousandsTaken(t *testing.T) {
	n := &Net{BindIP: "127.0.0.1", base: 24000, next: 24000}
	tried := 0
	bind := func(addr string) error {
		tried++
		if tried <= 5000 {
			return &net.OpError{Op: "listen", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
		}
		return nil
	}
	for i, want := range []string{"127.0.0.1:29000", "127.0.0.1:29001"} {
		if addr, err := n.bindNext(bind); err != nil || addr != want || tried != 5001+i {
			t.Fatalf("got %s after %d tries: %v, want %s", addr, tried, err, want)
		}
	}
}

// With no port left the error says why the last could not be bound; what would fail on every port
// ends the search at once.
func TestPortSearchSaysWhyItFailed(t *testing.T) {
	for _, p := range []string{"65534", "65535"} { // taken by this test, or already by somebody
		if l, err := net.Listen("tcp", "127.0.0.1:"+p); err == nil {
			defer l.Close()
		}
	}
	n := &Net{BindIP: "127.0.0.1", base: 65534, next: 65534, Endpoints: map[string]map[string]string{}}
	for range 2 { // the second finds nothing left to try
		_, err := n.Listen("site-1/hall-a/r01/server-01", "redfish")
		if !errors.Is(err, syscall.EADDRINUSE) || !strings.Contains(err.Error(), "site-1/hall-a/r01/server-01 redfish: no free port left from 65534") {
			t.Errorf("no port left: %v", err)
		}
	}
	n = &Net{BindIP: "127.0.0.1", base: 24000, next: 24000}
	tried := 0
	if _, err := n.bindNext(func(string) error { tried++; return syscall.EMFILE }); !errors.Is(err, syscall.EMFILE) || tried != 1 {
		t.Errorf("no file descriptor left: %v after %d tries", err, tried)
	}
}
