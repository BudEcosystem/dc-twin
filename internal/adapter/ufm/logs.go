package ufm

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UFM's logs (D90): the event history (GET app/logs/history_events, UFM's events database, paged
// with page_number and rpp, newest first) and its text logs (GET app/logs/<type>?length=<n>, the
// last n lines of a log file as {"content": "<text>"}): Event (event.log, the same events as
// text), SM (the embedded OpenSM's opensm.log) and UFM (ufm.log, the UFM server's own). They are
// filled from what the twin's fabric does: a port's link going up or down (the engine's port
// state, so a pulled cable, a powered-off host and a port fault each show), the subnet manager
// coming up with the UFM, and every partition key change made through this UFM.
//
// What is not a capture's: the events' numeric types, their names and categories, and the
// SM's message texts are modelled on UFM's event list and OpenSM's log (log_notice's "GID in
// service"/"GID out of service", log_trap_info's link state change trap 128, "SUBNET UP"), not
// checked against a UFM's own files.

const (
	maxEvents  = 2000 // the event history kept
	maxLogLine = 5000 // lines kept per text log
)

// ufmEvent is one entry of the event history, with UFM's field names.
type ufmEvent struct {
	ID            int    `json:"id"`
	Name          string `json:"name"`
	EventType     int    `json:"event_type"`
	Severity      string `json:"severity"`
	Timestamp     string `json:"timestamp"`
	Counter       int    `json:"counter"`
	Category      string `json:"category"`
	ObjectName    string `json:"object_name"`
	ObjectPath    string `json:"object_path"`
	WriteToSyslog bool   `json:"write_to_syslog"`
	Description   string `json:"description"`
	Type          string `json:"type"`
}

// the events the twin raises: UFM's event type number, name, severity, category and object type
var (
	evLinkUp    = ufmEvent{EventType: 328, Name: "Link is Up", Severity: "Info", Category: "Fabric_Topology", Type: "Port"}
	evLinkDown  = ufmEvent{EventType: 329, Name: "Link is Down", Severity: "Critical", Category: "Fabric_Topology", Type: "Port"}
	evSMMaster  = ufmEvent{EventType: 64, Name: "SM state change", Severity: "Info", Category: "Fabric_Notification", Type: "Site"}
	evPKeyAdd   = ufmEvent{EventType: 1310, Name: "Partition Key Added", Severity: "Info", Category: "Logical_Model", Type: "PKey"}
	evPKeyMod   = ufmEvent{EventType: 1311, Name: "Partition Key Updated", Severity: "Info", Category: "Logical_Model", Type: "PKey"}
	evPKeyDel   = ufmEvent{EventType: 1312, Name: "Partition Key Removed", Severity: "Warning", Category: "Logical_Model", Type: "PKey"}
	evPKeyGUIDs = ufmEvent{EventType: 1313, Name: "Partition Key Membership Changed", Severity: "Info", Category: "Logical_Model", Type: "PKey"}
)

// now is the twin's clock, which a UFM's logs are stamped with.
func (s *server) now() time.Time { return s.a.rt.Engine.Now().UTC() }

// raiseLocked records an event in the history and event.log; callers hold s.mu.
func (s *server) raiseLocked(kind ufmEvent, object, path, desc string) {
	t := s.now()
	s.st.EventSeq++
	ev := kind
	ev.ID, ev.Counter, ev.Timestamp = s.st.EventSeq, 1, t.Format("2006-01-02 15:04:05")
	ev.ObjectName, ev.ObjectPath, ev.Description = object, path, desc
	ev.WriteToSyslog = ev.Severity != "Info"
	s.st.Events = append(s.st.Events, ev)
	if n := len(s.st.Events); n > maxEvents {
		s.st.Events = append([]ufmEvent(nil), s.st.Events[n-maxEvents:]...)
	}
	s.st.EventLog = appendLines(s.st.EventLog, fmt.Sprintf("%s [%d] [%d] %s [%s] %s [%s] : %s",
		t.Format("2006-01-02 15:04:05.000"), ev.ID, ev.EventType, strings.ToUpper(ev.Severity), ev.Category, ev.Type, path, desc))
}

// smLogLocked writes an OpenSM log line (opensm.log: syslog date, microseconds, thread, level).
func (s *server) smLogLocked(msg string) {
	t := s.now()
	s.st.SMLog = appendLines(s.st.SMLog, fmt.Sprintf("%s %06d [%08X] 0x02 -> %s", t.Format("Jan 02 15:04:05"), t.Nanosecond()/1000, smThread, msg))
}

// ufmLogLocked writes a ufm.log line.
func (s *server) ufmLogLocked(level, msg string) {
	s.st.UFMLog = appendLines(s.st.UFMLog, fmt.Sprintf("%s ufm %s %s", s.now().Format("2006-01-02 15:04:05.000"), level, msg))
}

// smThread is the SM's thread id in its log, fixed as one OpenSM process's is.
const smThread = 0x5E3B1700

func appendLines(lines []string, l string) []string {
	lines = append(lines, l)
	if n := len(lines); n > maxLogLine {
		lines = append([]string(nil), lines[n-maxLogLine:]...)
	}
	return lines
}

// portPath is a port's object path in UFM's events: the site, the system and the port.
func portPath(ip *ibPort) string {
	kind := "Computer"
	if ip.sw {
		kind = "Switch"
	}
	return fmt.Sprintf("default / %s: %s / %s", kind, ip.sys.hostname, ip.dname)
}

// startLogs is the UFM coming up: its server, then its subnet manager, master of the subnet.
func (s *server) startLogs(sn *snap) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ufmLogLocked("INFO", fmt.Sprintf("UFM %s started; fabric %s; managing %d ports", s.a.cfg.Version, s.fabric, len(sn.ports)))
	s.smLogLocked("OpenSM 5.21.0 MLNX")
	s.smLogLocked("Entering DISCOVERING state")
	s.smLogLocked(fmt.Sprintf("Entering MASTER state; subnet prefix %s", s.sm.SubnetPrefix))
	s.smLogLocked("SUBNET UP")
	s.raiseLocked(evSMMaster, hostname(s.dev), "default / Site", fmt.Sprintf("SM on %s is MASTER; subnet %s is up", hostname(s.dev), s.fabric))
	_ = s.saveLocked()
}

// watchFabric follows the fabric's ports through the engine's events: each change of a port's
// link is an event and the SM's notice of it. Engine events are many; the fabric is looked at
// again at most every fabricPoll, and only after an event.
func (s *server) watchFabric(ctx context.Context) {
	e := s.a.rt.Engine
	sn := s.snapshot()
	s.startLogs(sn)
	last := map[string]bool{}
	for ip, st := range s.states(sn) {
		last[ip.name] = st.up
	}
	tick := time.NewTicker(fabricPoll)
	defer tick.Stop()
	for ctx.Err() == nil {
		id, ch := e.Subscribe(1024)
		dirty := true
	loop:
		for {
			select {
			case <-ctx.Done():
				e.Unsubscribe(id)
				return
			case _, ok := <-ch:
				if !ok {
					break loop // dropped for falling behind: resubscribe, and look again
				}
				dirty = true
			case <-tick.C:
				if dirty {
					dirty = false
					s.diffPorts(last)
				}
			}
		}
	}
}

// fabricPoll is how often the watcher looks at the fabric after an engine event.
const fabricPoll = 200 * time.Millisecond

// diffPorts raises an event for every port whose link changed since last.
func (s *server) diffPorts(last map[string]bool) {
	sn := s.snapshot()
	states := s.states(sn)
	var changed []*ibPort
	for _, ip := range sn.ports {
		up := states[ip].up
		if was, ok := last[ip.name]; ok && was == up {
			continue
		}
		last[ip.name] = up
		changed = append(changed, ip)
	}
	if len(changed) == 0 {
		return
	}
	lids := s.lidTable(sn)
	s.mu.Lock()
	defer s.mu.Unlock()
	smLID := 0
	for _, ip := range sn.ports {
		if ip.sys.sm {
			smLID = lids[lidKey(ip)]
			break
		}
	}
	for _, ip := range changed {
		up := states[ip].up
		peer := "nothing"
		if pp := sn.byPort[ip.peer]; pp != nil {
			peer = portPath(pp)
		}
		if up {
			s.raiseLocked(evLinkUp, ip.name, portPath(ip), fmt.Sprintf("Link went up: (%s) %s - %s", ip.guid, portPath(ip), peer))
		} else {
			s.raiseLocked(evLinkDown, ip.name, portPath(ip), fmt.Sprintf("Link went down: (%s) %s - %s, %s", ip.guid, portPath(ip), peer, states[ip].physical))
		}
		switch {
		case ip.sw:
			s.smLogLocked(fmt.Sprintf("log_trap_info: Received Generic Notice type:1 num:128 (Link state change) Producer:2 (Switch) from LID:%d TID:0x%016x",
				lids[lidKey(ip)], s.st.EventSeq))
		case up:
			s.smLogLocked(fmt.Sprintf("log_notice: Reporting Generic Notice type:4 num:64 (GID in service) from LID:%d GID:fe80::%s", smLID, guidColons(ip.guid)))
		default:
			s.smLogLocked(fmt.Sprintf("log_notice: Reporting Generic Notice type:4 num:65 (GID out of service) from LID:%d GID:fe80::%s", smLID, guidColons(ip.guid)))
		}
	}
	s.smLogLocked("SUBNET UP")
	_ = s.saveLocked()
}

// guidColons writes a GUID (0x…) as the interface identifier half of a GID.
func guidColons(g string) string {
	h := strings.TrimPrefix(normGUID(g), "0x")
	h = strings.Repeat("0", max(0, 16-len(h))) + h
	var parts []string
	for i := 0; i+4 <= len(h); i += 4 {
		p := strings.TrimLeft(h[i:i+4], "0")
		if p == "" {
			p = "0"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ":")
}

// pkeyEventLocked records a partition key change: the event, and the SM taking the new
// partitions.conf the UFM writes for it.
func (s *server) pkeyEventLocked(kind ufmEvent, key, desc string) {
	s.raiseLocked(kind, key, "default / PKey: "+key, desc)
	s.ufmLogLocked("INFO", "PKey "+key+": "+desc)
	s.smLogLocked("osm_prtn_make_partitions: partitions.conf reread: " + desc)
}

// historyEvents is GET app/logs/history_events: the newest first, page page_number (from 1) of
// rpp entries.
func (s *server) historyEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, rpp := 1, 50
	if v := q.Get("page_number"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "page_number must be a positive integer")
			return
		}
		page = n
	}
	if v := q.Get("rpp"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "rpp must be a positive integer")
			return
		}
		rpp = n
	}
	s.mu.Lock()
	all := s.st.Events
	total := len(all)
	content := []ufmEvent{}
	for i := total - 1 - (page-1)*rpp; i >= 0 && len(content) < rpp; i-- {
		content = append(content, all[i])
	}
	s.mu.Unlock()
	pages := (total + rpp - 1) / rpp
	writeJSON(w, http.StatusOK, map[string]any{"content": content, "page_number": page, "rpp": rpp, "total_pages": pages, "total_records": total})
}

// textLog is GET app/logs/<type>?length=<n>: the last n lines (100 when not given, 1 to 10000).
func (s *server) textLog(w http.ResponseWriter, r *http.Request, typ string) {
	length := 100
	if v := r.URL.Query().Get("length"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 10000 {
			writeError(w, http.StatusBadRequest, "length must be between 1 and 10000")
			return
		}
		length = n
	}
	s.mu.Lock()
	var lines []string
	switch typ {
	case "Event":
		lines = s.st.EventLog
	case "SM":
		lines = s.st.SMLog
	case "UFM":
		lines = s.st.UFMLog
	}
	if len(lines) > length {
		lines = lines[len(lines)-length:]
	}
	text := strings.Join(lines, "\n")
	s.mu.Unlock()
	if text != "" {
		text += "\n"
	}
	writeJSON(w, http.StatusOK, map[string]string{"content": text})
}

// logTypes are the text logs served.
var logTypes = map[string]bool{"Event": true, "SM": true, "UFM": true}
