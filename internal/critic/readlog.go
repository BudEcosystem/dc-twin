package critic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// Reading the committed log (D27) back from disk. A log is up to 2 GiB and the run to judge is
// most often its tail, so a run is read from its start marker on: the marker is looked for as
// bytes, from the end of the log back, and only what follows it is decoded.

// logFile is one file of a log, held open while the log is read: a segment the twin's retention
// removes meanwhile is still read whole.
type logFile struct {
	*os.File
	last   uint64 // no event in the file has a higher sequence number
	engine bool   // named as the engine names its files, so its events are in sequence order
}

// engineLog matches the names the engine writes (engine/eventlog.go): the active file, a closed
// segment by its first and last sequence number, and what an estate restart sets aside.
var engineLog = regexp.MustCompile(`^events(?:\.\d+-(\d+)|\.\d{8}T\d{6})?\.jsonl$`)

type logFiles []logFile

// openLog opens a log's files in the order they are read: a state directory's closed segments by
// name, then its active file; or the one file p names.
func openLog(p string) (logFiles, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	var files logFiles
	if !st.IsDir() {
		err := files.open(p)
		return files, err
	}
	// The active file is opened before the segments are listed: if the twin closes it into a
	// segment in between, it is met twice (and kept once) rather than missed.
	var active logFiles
	if err := active.open(filepath.Join(p, "events.jsonl")); err != nil {
		return nil, err
	}
	segs, _ := filepath.Glob(filepath.Join(p, "events.*-*.jsonl"))
	sort.Strings(segs)
	for _, s := range segs {
		if err := files.open(s); err != nil {
			files.close()
			active.close()
			return nil, err
		}
		if n := len(files) - 1; n >= 0 && len(active) > 0 && sameFile(files[n].File, active[0].File) {
			files[n].Close()
			files = files[:n]
		}
	}
	return append(files, active...), nil
}

// open adds a file; one that is gone (never written, or removed by the retention) is passed over.
func (l *logFiles) open(p string) error {
	fh, err := os.Open(p)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	f := logFile{File: fh, last: math.MaxUint64}
	if m := engineLog.FindStringSubmatch(filepath.Base(p)); m != nil {
		f.engine = true
		if n, err := strconv.ParseUint(m[1], 10, 64); err == nil {
			f.last = n
		}
	}
	*l = append(*l, f)
	return nil
}

func (l logFiles) close() {
	for _, f := range l {
		f.Close()
	}
}

func sameFile(a, b *os.File) bool {
	x, err1 := a.Stat()
	y, err2 := b.Stat()
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// decode appends a file's events from an offset on. A line that is no event (the torn last line
// of a twin that was killed) is passed over.
func (f logFile) decode(out []schema.Event, off int64) ([]schema.Event, error) {
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e schema.Event
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

// sortLog puts events in sequence order. Files of one twin's life already are; the segments an
// earlier life left in the state directory number their events from 1 again.
func sortLog(evs []schema.Event) {
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].Seq < evs[j].Seq })
}

// ReadLog reads a committed log: a state directory (its closed segments in order, then the
// active file) or one JSONL file.
func ReadLog(p string) ([]schema.Event, error) {
	files, err := openLog(p)
	if err != nil {
		return nil, err
	}
	defer files.close()
	return files.all()
}

// all decodes every event of the log.
func (l logFiles) all() (out []schema.Event, err error) {
	for _, f := range l {
		if out, err = f.decode(out, 0); err != nil {
			return nil, err
		}
	}
	sortLog(out)
	return out, nil
}

// engine reports whether every file is one the engine named, and so in sequence order.
func (l logFiles) engine() bool {
	for _, f := range l {
		if !f.engine {
			return false
		}
	}
	return true
}

// ReadRun reads a run's events, from its start marker to the end of the log: what EventsOfRun
// gives of the whole log, without decoding what comes before. An empty runID is the last run. It
// gives none when the log holds no such start marker. Files not named as the engine names them
// may be in any order, so a log with one of those is decoded whole.
func ReadRun(p, runID string) ([]schema.Event, error) {
	files, err := openLog(p)
	if err != nil {
		return nil, err
	}
	defer files.close()
	if runID == "" {
		var ok bool
		if runID, ok, err = files.lastRun(); err != nil || !ok {
			return nil, err
		}
	}
	if !files.engine() {
		evs, err := files.all()
		return EventsOfRun(evs, runID), err
	}
	at, off, seq, err := files.findStart(runID)
	if err != nil || at < 0 {
		return nil, err
	}
	var out []schema.Event
	for i, f := range files {
		if f.last < seq {
			continue
		}
		from := int64(0)
		if i == at {
			from = off
		}
		if out, err = f.decode(out, from); err != nil {
			return nil, err
		}
	}
	sortLog(out)
	return EventsOfRun(out, runID), nil
}

// LastRun is the last run a log holds the start marker of, "" when it holds none.
func LastRun(p string) (string, error) {
	files, err := openLog(p)
	if err != nil {
		return "", err
	}
	defer files.close()
	id, _, err := files.lastRun()
	return id, err
}

// lastRun is the run whose start marker has the highest sequence number (of equal ones, the one
// read last).
func (l logFiles) lastRun() (id string, ok bool, err error) {
	if !l.engine() {
		evs, err := l.all()
		if runs := RunsIn(evs); len(runs) > 0 {
			return runs[len(runs)-1], true, nil
		}
		return "", false, err
	}
	var seq uint64
	for i := len(l) - 1; i >= 0; i-- {
		if l[i].last < seq {
			continue
		}
		err := l[i].starts(seq, func(_ int64, e schema.Event) bool {
			if !ok || e.Seq > seq {
				id, seq, ok = str(e.Data["run"]), e.Seq, true
			}
			return false
		})
		if err != nil {
			return "", false, err
		}
	}
	return id, ok, nil
}

// mintedAt matches the ids runs are given (session-<n>, run-<n>-<scenario>): n is the sequence
// number the start marker was expected to get, so no marker of the run is before it.
var mintedAt = regexp.MustCompile(`^(?:session|run)-(\d+)(?:-|$)`)

// findStart finds a run's start marker: its file (-1 when there is none), its line's offset and
// its sequence number. Of several (sessions opened at the same moment, or by two lives of the
// twin, can share an id) it is the first in sequence order.
func (l logFiles) findStart(runID string) (at int, off int64, seq uint64, err error) {
	var since uint64
	if m := mintedAt.FindStringSubmatch(runID); m != nil {
		since, _ = strconv.ParseUint(m[1], 10, 64)
	}
	at = -1
	for i, f := range l {
		if f.last < since {
			continue
		}
		err := f.starts(since, func(o int64, e schema.Event) bool {
			if str(e.Data["run"]) == runID && (at < 0 || e.Seq < seq || e.Seq == seq && i == at) {
				at, off, seq = i, o, e.Seq
			}
			return true
		})
		if err != nil {
			return -1, 0, 0, err
		}
	}
	return at, off, seq, nil
}

// runKind is how the engine encodes the kind of a run's markers. Inside a string the quotes are
// escaped, so only a marker or an object nested in an event's data matches.
var runKind = []byte(`"kind":"run"`)

const logWindow = 1 << 20

// starts calls visit with the start markers in a file and their lines' offsets, last first, until
// visit returns false or the events are before since. Only lines that hold runKind are decoded.
func (f logFile) starts(since uint64, visit func(off int64, e schema.Event) bool) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var buf []byte
	var lines []int // where the lines that hold runKind start
	window := int64(logWindow)
	for end := st.Size(); end > 0; { // end is the end of the file or the start of a line
		from := max(0, end-window)
		if n := int(end - from); cap(buf) < n {
			buf = make([]byte, n)
		} else {
			buf = buf[:n]
		}
		if _, err := f.ReadAt(buf, from); err != nil {
			return err
		}
		first := 0
		if from > 0 {
			// the window begins inside a line, which the next window reads whole
			if first = bytes.IndexByte(buf, '\n') + 1; first == 0 || first == len(buf) {
				window *= 2 // one line longer than the window
				continue
			}
		}
		lines = lines[:0]
		for i := first; i < len(buf); {
			n := bytes.Index(buf[i:], runKind)
			if n < 0 {
				break
			}
			lines = append(lines, i+bytes.LastIndexByte(buf[i:i+n], '\n')+1)
			if i += n; bytes.IndexByte(buf[i:], '\n') < 0 {
				break
			}
			i += bytes.IndexByte(buf[i:], '\n') + 1
		}
		for k := len(lines) - 1; k >= 0; k-- {
			line, _, _ := bytes.Cut(buf[lines[k]:], []byte{'\n'})
			var e schema.Event
			if json.Unmarshal(line, &e) == nil && e.Kind == "run" && e.Data["phase"] == "start" && !visit(from+int64(lines[k]), e) {
				return nil
			}
		}
		if seq, ok := lineSeq(buf[first:]); ok && seq < since {
			return nil
		}
		end, window = from+int64(first), logWindow
	}
	return nil
}

// lineSeq is the sequence number a line of the log begins with.
func lineSeq(b []byte) (seq uint64, ok bool) {
	b, ok = bytes.CutPrefix(b, []byte(`{"seq":`))
	if n := bytes.IndexByte(b[:min(len(b), 32)], ','); ok && n > 0 {
		seq, err := strconv.ParseUint(string(b[:n]), 10, 64)
		return seq, err == nil
	}
	return 0, false
}
