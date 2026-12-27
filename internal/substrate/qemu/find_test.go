package qemu

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeQEMU is an installation whose binary notes each run in a file; ran counts them.
func fakeQEMU(t *testing.T) (dir string, install func(body string), ran func() int) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "bin")
	runs := filepath.Join(root, "runs")
	for _, d := range []string{dir, filepath.Join(root, "share", "qemu")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"edk2-x86_64-code.fd", "edk2-i386-vars.fd"} {
		if err := os.WriteFile(filepath.Join(root, "share", "qemu", f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// installed by rename, as a package manager does
	install = func(body string) {
		t.Helper()
		p := filepath.Join(dir, "qemu-system-x86_64")
		if err := os.WriteFile(p+".new", []byte("#!/bin/sh\necho run >> "+runs+"\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p+".new", p); err != nil {
			t.Fatal(err)
		}
	}
	ran = func() int {
		b, _ := os.ReadFile(runs)
		return strings.Count(string(b), "\n")
	}
	return dir, install, ran
}

func says(version string) string {
	return fmt.Sprintf("echo 'QEMU emulator version %s (a build)'", version)
}

// A Finder answers what Find does, running the binary once however many machines ask and however
// many ask at once, and again when it is replaced.
func TestFinderRunsQEMUOnce(t *testing.T) {
	dir, install, ran := fakeQEMU(t)
	install(says("8.2.2"))
	want, err := Find("x86_64", dir, true)
	if err != nil || want.Version != "8.2.2" {
		t.Fatalf("%+v %v", want, err)
	}
	var f Finder
	before := ran()
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if in, err := f.Find("x86_64", dir, true); err != nil || !reflect.DeepEqual(in, want) {
				t.Errorf("%+v %v, want %+v", in, err, want)
			}
		})
	}
	wg.Wait()
	if n := ran() - before; n != 1 {
		t.Fatalf("40 machines ran QEMU %d times for its version", n)
	}

	// another build of the same size and modification time is another file
	p := filepath.Join(dir, "qemu-system-x86_64")
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	install(says("9.0.1"))
	if err := os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if in, err := f.Find("x86_64", dir, true); err != nil || in.Version != "9.0.1" {
		t.Fatalf("after an upgrade: %+v %v", in, err)
	}
	// and so is one written over in place
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+says("9.0.2")+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, time.Now(), st.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if in, err := f.Find("x86_64", dir, true); err != nil || in.Version != "9.0.2" {
		t.Fatalf("after a change in place: %+v %v", in, err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	_, wantErr := Find("x86_64", dir, false)
	if _, err := f.Find("x86_64", dir, false); fmt.Sprint(err) != fmt.Sprint(wantErr) {
		t.Fatalf("after its removal: %v, want %v", err, wantErr)
	}
}

// A binary that did not say its version is asked again.
func TestFinderKeepsNoFailure(t *testing.T) {
	dir, install, ran := fakeQEMU(t)
	ready := filepath.Join(t.TempDir(), "ready")
	install("[ -e " + ready + " ] || exit 1\n" + says("8.2.2"))
	var f Finder
	for range 2 {
		if in, err := f.Find("x86_64", dir, true); err != nil || in.Version != "" {
			t.Fatalf("%+v %v", in, err)
		}
	}
	if n := ran(); n != 2 {
		t.Fatalf("a failing binary was run %d times for two machines", n)
	}
	if err := os.WriteFile(ready, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if in, err := f.Find("x86_64", dir, true); err != nil || in.Version != "8.2.2" {
		t.Fatalf("%+v %v", in, err)
	}
}
