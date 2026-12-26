package critic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// life is what one life of a twin commits: sequence numbers from 1, polls between the markers.
type life struct {
	seq uint64
	evs []schema.Event
	tag string
}

func (l *life) add(e schema.Event) uint64 {
	l.seq++
	e.Seq, e.Wall = l.seq, l.tag
	l.evs = append(l.evs, e)
	return l.seq
}

func (l *life) polls(n int) {
	for i := 0; i < n; i++ {
		l.add(schema.Event{Kind: "request", Source: schema.EventSource{Class: "stack"}, Path: tray(1 + i%18),
			Request: &schema.EventRequest{Protocol: "redfish", Method: "GET", Canonical: "health.read", Status: 200}})
	}
}

func (l *life) start(id string) {
	l.add(schema.Event{Kind: "run", Path: "site-1", Data: map[string]any{"run": id, "phase": "start", "runKind": "session"}})
}

// session opens a session as StartSession does, its id minted from the next sequence number.
func (l *life) session() string {
	id := fmt.Sprintf("session-%d", l.seq+1)
	l.start(id)
	return id
}

func (l *life) end(id string) {
	l.add(schema.Event{Kind: "run", Path: "site-1", Data: map[string]any{"run": id, "phase": "end"}})
}

func encode(evs []schema.Event) []byte {
	var b bytes.Buffer
	for _, e := range evs {
		line, _ := json.Marshal(e)
		b.Write(append(line, '\n'))
	}
	return b.Bytes()
}

// write puts events in a state directory as the engine does: segments of per events, the last
// ones in the active file.
func (l *life) write(t *testing.T, dir string, per int, active string) {
	t.Helper()
	evs := l.evs
	for len(evs) > per {
		put(t, dir, fmt.Sprintf("events.%012d-%012d.jsonl", evs[0].Seq, evs[per-1].Seq), encode(evs[:per]))
		evs = evs[per:]
	}
	put(t, dir, active, encode(evs))
}

func put(t *testing.T, dir, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sameAsWhole checks ReadRun and LastRun against the whole log decoded and then cut, for every
// run the log holds, the last one, and one it does not hold.
func sameAsWhole(t *testing.T, p string, ids ...string) {
	t.Helper()
	all, err := ReadLog(p)
	if err != nil {
		t.Fatal(err)
	}
	runs := RunsIn(all)
	last := ""
	if len(runs) > 0 {
		last = runs[len(runs)-1]
	}
	if got, err := LastRun(p); err != nil || got != last {
		t.Errorf("last run %q (%v), want %q", got, err, last)
	}
	for _, id := range append(append(ids, runs...), "", "session-3-none", "none") {
		want := EventsOfRun(all, id)
		if id == "" {
			want = EventsOfRun(all, last)
		}
		got, err := ReadRun(p, id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("run %q: %d events, the whole log gives %d", id, len(got), len(want))
		}
	}
}

func TestReadRunIsTheWholeLogsTail(t *testing.T) {
	// a run that ended, one inside it, an unfinished one, with polls around them
	session := func(l *life) *life {
		l.polls(40)
		a := l.session()
		l.polls(130) // spans segments
		b := l.session()
		l.polls(5)
		l.end(b)
		l.end(a)
		l.polls(60)
		l.session()
		l.polls(25)
		return l
	}
	cases := map[string]func(t *testing.T, dir string){
		"one file": func(t *testing.T, dir string) { session(&life{}).write(t, dir, 1000, "events.jsonl") },
		"segments": func(t *testing.T, dir string) { session(&life{}).write(t, dir, 50, "events.jsonl") },
		"a marker at each edge of a segment": func(t *testing.T, dir string) {
			l := &life{}
			l.session()
			l.polls(48)
			l.session()
			l.session()
			l.polls(60)
			l.write(t, dir, 50, "events.jsonl")
		},
		"no marker": func(t *testing.T, dir string) {
			l := &life{}
			l.polls(120)
			l.write(t, dir, 50, "events.jsonl")
		},
		"no files": func(t *testing.T, dir string) {},
		"the start pruned": func(t *testing.T, dir string) {
			l := &life{}
			l.end(l.session())
			l.polls(120)
			l.write(t, dir, 50, "events.jsonl")
			os.Remove(filepath.Join(dir, "events.000000000001-000000000050.jsonl"))
		},
		"no active file": func(t *testing.T, dir string) {
			session(&life{}).write(t, dir, 50, "events.jsonl")
			os.Remove(filepath.Join(dir, "events.jsonl"))
		},
		// the twin was killed and started again on the same state directory: its new segments
		// and those of its earlier life number their events alike
		"two lives": func(t *testing.T, dir string) {
			session(&life{tag: "old"}).write(t, dir, 50, "events.jsonl")
			l := &life{tag: "new"}
			l.polls(10)
			session(l).write(t, dir, 70, "events.jsonl")
		},
		"two lives, a shorter second": func(t *testing.T, dir string) {
			session(&life{tag: "old"}).write(t, dir, 50, "events.jsonl")
			l := &life{tag: "new"}
			l.polls(40)
			l.session() // the id and the sequence number of the old life's first session
			l.polls(5)
			l.write(t, dir, 50, "events.jsonl")
		},
		"an estate restart": func(t *testing.T, dir string) {
			session(&life{tag: "old"}).write(t, dir, 50, "events.20261224T101500.jsonl")
			session(&life{tag: "new"}).write(t, dir, 60, "events.jsonl")
		},
		"two sessions of one id": func(t *testing.T, dir string) {
			l := &life{}
			l.polls(48)
			id := l.session()
			l.polls(3)
			l.start(id)
			l.polls(70)
			l.write(t, dir, 50, "events.jsonl")
		},
		"a run id of another form, twice": func(t *testing.T, dir string) {
			l := &life{}
			l.polls(10)
			l.start("mine")
			l.polls(100)
			l.start("mine")
			l.polls(10)
			l.write(t, dir, 50, "events.jsonl")
		},
		"markers in payloads": func(t *testing.T, dir string) {
			l := &life{}
			l.polls(20)
			id := l.session()
			l.polls(20)
			marker := map[string]any{"kind": "run", "data": map[string]any{"run": id, "phase": "start"}, "run": id, "phase": "start"}
			l.add(schema.Event{Kind: "observe", Data: marker})
			l.add(schema.Event{Kind: "observe", Data: map[string]any{"value": []any{marker, marker}}})
			l.add(schema.Event{Kind: "act", Message: `{"seq":1,"kind":"run","data":{"run":"x","phase":"start"}}`})
			l.polls(5)
			l.write(t, dir, 1000, "events.jsonl")
		},
		"torn and foreign lines": func(t *testing.T, dir string) {
			l := session(&life{})
			b := encode(l.evs)
			first := bytes.IndexByte(b, '\n') + 1
			b = append(append(append([]byte{}, b[:first]...), "\n\nnot an event\n{\"seq\":\n"...), b[first:]...)
			torn := encode([]schema.Event{{Seq: l.seq + 1, Kind: "run", Data: map[string]any{"run": "torn", "phase": "start"}}})
			put(t, dir, "events.jsonl", append(b, torn[:len(torn)-4]...))
		},
		"no newline at the end": func(t *testing.T, dir string) {
			l := session(&life{})
			l.session()
			put(t, dir, "events.jsonl", bytes.TrimSuffix(encode(l.evs), []byte("\n")))
		},
		"lines longer than the window": func(t *testing.T, dir string) {
			l := &life{}
			long := map[string]any{"value": strings.Repeat("x", 3*logWindow+17)}
			l.polls(5)
			l.add(schema.Event{Kind: "observe", Data: long})
			l.add(schema.Event{Kind: "run", Data: map[string]any{"run": "session-7", "phase": "start", "snapshot": long}})
			l.add(schema.Event{Kind: "observe", Data: long})
			l.polls(5)
			l.session()
			l.add(schema.Event{Kind: "observe", Data: long})
			l.write(t, dir, 1000, "events.jsonl")
		},
		"many windows": func(t *testing.T, dir string) {
			l := &life{}
			for i := 0; i < 5; i++ {
				l.polls(6000)
				l.session()
			}
			l.polls(3000)
			l.write(t, dir, 14000, "events.jsonl")
		},
		// not the engine's file: its events may be in any order
		"a segment of another name, out of order": func(t *testing.T, dir string) {
			l := session(&life{})
			put(t, dir, "events.old-1.jsonl", append(encode(l.evs[100:]), encode(l.evs[:100])...))
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			build(t, dir)
			sameAsWhole(t, dir)
			files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
			for _, f := range files {
				sameAsWhole(t, f)
			}
		})
	}
	t.Run("a file of another name, out of order", func(t *testing.T) {
		dir := t.TempDir()
		l := session(&life{})
		put(t, dir, "saved.jsonl", append(encode(l.evs[100:]), encode(l.evs[:100])...))
		sameAsWhole(t, filepath.Join(dir, "saved.jsonl"))
	})
	if _, err := ReadRun(filepath.Join(t.TempDir(), "none"), ""); !os.IsNotExist(err) {
		t.Errorf("a log that is not there: %v", err)
	}
}

// The judgement of a run read from its marker on is the whole log's, byte for byte.
func TestJudgementOfTheTailIsTheWholeLogs(t *testing.T) {
	b := newLog("refstack")
	trayLeak(b, func(b *logBuilder, f uint64) {})
	b.end("passed", 0)
	l := &life{}
	l.polls(200)
	for _, e := range b.evs {
		l.add(e)
	}
	l.polls(20)
	dir := t.TempDir()
	l.write(t, dir, 90, "events.jsonl")
	all, err := ReadLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := ReadRun(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	var got [2][]byte
	for i, evs := range [][]schema.Event{EventsOfRun(all, "r1"), tail} {
		j, err := Judge(evs, refPolicy(t), Options{})
		if err != nil {
			t.Fatal(err)
		}
		got[i], _ = json.Marshal(j)
	}
	if !bytes.Equal(got[0], got[1]) {
		t.Errorf("judgements differ:\n%s\n%s", got[0], got[1])
	}
}

// A run's reading costs what the run holds, not what the log holds before it.
func TestReadRunDecodesOnlyTheRun(t *testing.T) {
	work := func(before int, find func(dir, id string)) float64 {
		dir := t.TempDir()
		l := &life{}
		l.polls(before)
		id := l.session()
		l.polls(100)
		l.write(t, dir, 5000, "events.jsonl")
		return testing.AllocsPerRun(5, func() { find(dir, id) })
	}
	for name, find := range map[string]func(dir, id string){
		"the last run": func(dir, _ string) { ReadRun(dir, "") },
		"a named run":  func(dir, id string) { ReadRun(dir, id) },
		"its name":     func(dir, _ string) { LastRun(dir) },
	} {
		small, large := work(1000, find), work(31000, find)
		// decoding an event takes several allocations; opening and naming six more segments, few
		if large > small+1000 {
			t.Errorf("%s: %.0f allocations after 1,000 events, %.0f after 31,000", name, small, large)
		}
	}
}

// A segment the retention removes, or the active file closed into one, while the log is read is
// still read whole.
func TestLogReadWhileItRollsAndIsPruned(t *testing.T) {
	dir := t.TempDir()
	l := &life{}
	l.polls(10)
	id := l.session()
	l.polls(100)
	l.write(t, dir, 50, "events.jsonl")
	files, err := openLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.close()
	active := filepath.Join(dir, "events.jsonl")
	if err := os.Rename(active, filepath.Join(dir, "events.000000000101-000000000111.jsonl")); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "events.000000000001-000000000050.jsonl"))
	at, _, seq, err := files.findStart(id)
	if err != nil || at != 0 || seq != 11 {
		t.Errorf("start marker in file %d at %d (%v), want file 0 at 11", at, seq, err)
	}
	evs, err := files.all()
	if err != nil || !reflect.DeepEqual(encode(evs), encode(l.evs)) {
		t.Errorf("%d events (%v), want %d", len(evs), err, len(l.evs))
	}

	// the active file met again under its segment's name is read once
	if err := os.Link(filepath.Join(dir, "events.000000000101-000000000111.jsonl"), active); err != nil {
		t.Fatal(err)
	}
	if evs, _ := ReadLog(dir); len(evs) != 61 {
		t.Errorf("%d events, want 61", len(evs))
	}
}
