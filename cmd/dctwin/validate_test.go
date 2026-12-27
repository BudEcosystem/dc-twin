package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// validated is what `dctwin validate --allow-tcg` prints for a file, and its error.
func validated(t *testing.T, file string) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	printed := make(chan string)
	go func() { b, _ := io.ReadAll(r); printed <- string(b) }()
	err = validate([]string{"--allow-tcg", file})
	os.Stdout = stdout
	w.Close()
	return <-printed, err
}

// validate says what up refuses an estate for, in the same words: as a warning where another
// host, substrate or set of adapters would start it, as an error where none would.
func TestValidateSaysWhatUpRefuses(t *testing.T) {
	const examples = "../../examples/estates/"
	day0 := []string{"day0Binaries: ./bin", "day0Binaries: /opt/dctwin"}
	for _, c := range []struct {
		name, estate string
		edits        []string // old, new, ...
		noAssets     bool
		refusal      string // part of it
		never        bool
	}{
		{name: "a real NOS on the loopback substrate", estate: "gb300-nvl72-rack", edits: []string{"level: vm, os: stack", "level: model"}, refusal: "fabric frontend runs nos sonic-vs: a real NOS needs"},
		{name: "an unknown substrate", estate: "dsx-day0", edits: []string{"bringUp: factory", "", "factory: { install", "# { install", "substrate: tap", "substrate: tun"},
			refusal: `substrate "tun": loopback or tap`, never: true},
		{name: "a relative path on the Docker host", estate: "dsx-day0", refusal: `day0Binaries "./bin": an absolute path`},
		{name: "no underlay", estate: "dsx-day0", edits: append([]string{"images: []", "images: []\n        underlay: ten"}, day0...),
			refusal: `the tap substrate: spec.adapters.network.nos.underlay "ten" is not an IPv4 prefix`, never: true},
		{name: "an attach to no switch", estate: "dsx-day0", edits: append([]string{"oob-agg-1:eth128", "oob-agg-9:eth128"}, day0...),
			refusal: "attach[0]: oob-agg-9 is not a switch", never: true},
		{name: "services at no address", estate: "nvl72-refstack", edits: []string{`outputs: { refstack:`, `outputs: { siteServices: "pxe@here=127.0.0.1:80", refstack:`},
			refusal: "the stack's siteServices output: ", never: true},
		{name: "a mirror the bms adapter does not have", estate: "nvl72-nico", edits: []string{"nico-legacy,nico-api", "nico-flow"},
			refusal: `adapter bms: bms: consumer mirror "nico-flow"`},
		{name: "captured trees not fetched", estate: "nvl72-refstack", noAssets: true, refusal: "adapter redfish: redfish dialects unavailable: "},
		{name: "no QEMU or guest image for a vm device", estate: "storage-vm", noAssets: true,
			refusal: "is at vm fidelity and cannot run here: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.noAssets {
				t.Setenv("DCTWIN_ASSETS", t.TempDir())
			}
			b, err := os.ReadFile(examples + c.estate + ".yaml")
			if err != nil {
				t.Fatal(err)
			}
			src := string(b)
			for i := 0; i < len(c.edits); i += 2 {
				if !strings.Contains(src, c.edits[i]) {
					t.Fatalf("%s has no %q to edit", c.estate, c.edits[i])
				}
				src = strings.Replace(src, c.edits[i], c.edits[i+1], 1)
			}
			file := filepath.Join(t.TempDir(), "estate.yaml")
			if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			tw, up := twin.Up(file, twin.Options{StateDir: t.TempDir(), AllowTCG: true})
			if up == nil {
				tw.Down()
				t.Fatal("up starts it")
			}
			if !strings.Contains(up.Error(), c.refusal) {
				t.Fatalf("up refuses it for something else: %v", up)
			}
			printed, err := validated(t, file)
			if c.never {
				if err == nil || !strings.Contains(err.Error(), up.Error()) {
					t.Fatalf("up: %v\nvalidate: %v\n%s", up, err, printed)
				}
				return
			}
			if err != nil || !strings.Contains(printed, "warning: up refuses this estate here: "+up.Error()+"\n") {
				t.Fatalf("up: %v\nvalidate: %v\n%s", up, err, printed)
			}
		})
	}
}

// Every shipped estate is valid, whatever this host lacks to start it.
func TestValidateTakesTheExamples(t *testing.T) {
	files, _ := filepath.Glob("../../examples/estates/*.yaml")
	if len(files) == 0 {
		t.Fatal("no examples")
	}
	t.Setenv("DCTWIN_ASSETS", t.TempDir())
	for _, f := range files {
		if _, err := validated(t, f); err != nil {
			t.Errorf("%s: %v", filepath.Base(f), err)
		}
	}
}
