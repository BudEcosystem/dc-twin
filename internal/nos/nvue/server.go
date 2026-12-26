package nvue

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// APIPort is where NVUE's REST API listens on a Cumulus switch.
const APIPort = 8765

// User is the account the twin's NVUE authenticates (Cumulus Linux's default user).
const User = "cumulus"

// bodyTime is how long a client has to send a request's body, from its headers' arrival: at the
// largest body a change takes (1 MiB) some 18 KB/s. It bounds a client that stalls or dribbles,
// whose request otherwise stays open for as long as its connection does.
const bodyTime = time.Minute

// Applier takes a switch to rendered files: write them, run ifreload and frr-reload.py, restart
// the relay. It returns what they printed, and an error when one of them failed.
type Applier func(ctx context.Context, f Files) (output string, err error)

// Runner runs a command in the switch and returns its standard output: how NVUE reads the
// switch's operational state (FRR's BGP sessions, the bridge's MAC table). Nil: NVUE serves its
// configuration only.
type Runner func(ctx context.Context, args ...string) (string, error)

// Event is one NVUE write a client made, for the twin's event log (D71, I-07): what it did (the
// revision's state change, or a change made in it), the revision, the client, and the result.
type Event struct {
	// revision.create, revision.change, revision.refuse (a change the schema refused, Issue
	// saying why), revision.delete, revision.apply, revision.detach, config.save, lldp.read
	Op       string
	Revision string
	Path     string
	// Client is <user>@<address>: the user the request authenticated as (by HTTP Basic, or the
	// invoking user of the switch's own `nv` over the local trust path) and where it came from.
	Client string
	User   string
	// Via is how the client reached NVUE: rest, or nv (the switch's `nv` CLI, D76).
	Via   string
	State string // the revision's state after it
	Issue string
	// Spelling, for a change: how its switches were spelt as sent and as the switch holds them
	// ("enable" or "state", "enable->state" when the release's own replaced the other, Q30)
	Spelling string `json:",omitempty"`
}

// revision states, as NVUE names them
const (
	statePending   = "pending"
	stateApplying  = "applying"
	stateApplied   = "applied"
	stateApplyFail = "apply_fail"
	stateInvalid   = "invalid"
)

// change is one PATCH (v, a JSON merge) or DELETE (del) made in a revision.
type change struct {
	path []string
	v    any
	del  bool
}

// revision is the applied configuration it was created from with its changes (tree, what a GET
// at it reads) and the changes themselves, which applying replays onto the configuration applied
// then, as NVUE applies a revision's changes and not the snapshot it started from.
type revision struct {
	tree    Tree
	changes []change
	state   string
	issue   string
	output  string
	// confirm is a commit-confirm's window (actions.go), running while the state is ays
	confirm *time.Timer
	// user is who created it, created and applied when (applied zero: never), for `nv config
	// history`
	user             string
	created, applied time.Time
}

// Server is one switch's NVUE: its revisions and the applied configuration.
type Server struct {
	sw nos.Switch
	// build, when set, is the release the switch runs since an ONIE install of another (SetBuild)
	build_   atomic.Pointer[string]
	password string
	apply    Applier

	run       Runner
	actions   Actions
	img       images // the switch's image partitions and image actions (image.go)
	started   time.Time
	notify    func(Event)
	onApplied func()
	bodyTime  time.Duration

	// auth checks a request's HTTP Basic credentials against the switch's accounts; nil: the
	// single password of User (a switch the twin configures, D56)
	auth    Authenticator
	authSet bool
	// authForget forgets the authenticator's cached successes (shadowAuthenticator), after an apply
	authForget func()
	// token is the local trust path's secret (SetLocalToken); "" refuses the path
	token     string
	groupsMu  sync.Mutex
	groupSeen map[string]groupsAt

	applyMu sync.Mutex // one apply at a time, as NVUE serialises them
	// mu guards the state below; it is never held while the switch applies, nor while a client
	// sends its request's body or takes its response, so a slow client holds up only itself
	mu      sync.Mutex
	startup Tree
	applied Tree
	files   Files // the applied configuration's
	revs    map[string]*revision
	next    int
	// pending is each user's pending revision, the one `nv set` and `nv unset` stage changes in
	// and `nv config apply` applies, as NVUE keeps one per user (vendor facts C.2)
	pending map[string]string
}

// NewServer makes a switch's NVUE. Its applied configuration is empty until ApplyStartup.
func NewServer(sw nos.Switch, password string, apply Applier) *Server {
	return &Server{sw: sw, password: password, apply: apply, applied: Tree{}, revs: map[string]*revision{}, next: 1, started: time.Now(), bodyTime: bodyTime,
		pending: map[string]string{}, groupSeen: map[string]groupsAt{}}
}

// ApplyStartup applies the configuration the model gives the switch (Startup) as its first
// revision, the startup configuration a switch boots with.
func (s *Server) ApplyStartup(ctx context.Context) error {
	t, err := Startup(s.swNow())
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.startup = Clone(t)
	r := &revision{tree: Clone(t), changes: []change{{v: t}}, state: statePending, user: "system", created: time.Now()}
	s.revs[s.newID()] = r
	s.mu.Unlock()
	s.applyRevision(ctx, r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.state != stateApplied {
		return fmt.Errorf("the startup configuration: %s: %s", r.state, r.issue)
	}
	return nil
}

func (s *Server) newID() string {
	id := strconv.Itoa(s.next)
	s.next++
	return id
}

// SetRunner gives NVUE the switch's operational state, read by running commands in it. On a
// factory switch (D72) it also makes the switch's own accounts what the REST API authenticates
// against (ShadowAuthenticator), unless SetAuthenticator chose otherwise, as Cumulus's NVUE
// authenticates through PAM.
func (s *Server) SetRunner(r Runner) {
	s.run = r
	if s.sw.Factory != nil && !s.authSet && r != nil {
		s.auth, s.authForget = shadowAuthenticator(r)
	}
}

// OnWrite makes every write a client makes an Event.
func (s *Server) OnWrite(f func(Event)) { s.notify = f }

// OnApplied is called after every revision NVUE applies (applied or apply_fail: what the switch
// now runs changed), outside NVUE's locks: where the substrate learns that the API's listening
// addresses (ListeningAddresses) may have changed.
func (s *Server) OnApplied(f func()) { s.onApplied = f }

// ListeningAddresses are the addresses the applied configuration has NVUE's REST API listen at
// (`nv set system api listening-address <ip>`, vendor facts B and C), sorted; none: every
// address, as Cumulus's nginx "listens on all addresses for the target port" then (5.14).
func (s *Server) ListeningAddresses() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return keys(sub(s.applied, "system", "api", "listening-address"))
}

func (s *Server) emit(r *http.Request, e Event) {
	if s.notify == nil {
		return
	}
	if r == nil {
		// the switch's own doing (a commit-confirm's rollback, an action's outcome)
		e.Client, e.User, e.Via = "system", "system", "rest"
		s.notify(e)
		return
	}
	who := principalOf(r)
	e.User, e.Via = who.user, who.via
	if e.User != "" {
		e.Client = e.User + "@" + r.RemoteAddr
	} else {
		e.Client = r.RemoteAddr
	}
	s.notify(e)
}

// Applied is a copy of the applied configuration.
func (s *Server) Applied() Tree {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Clone(s.applied)
}

// applyRevision replays a revision's changes onto the configuration applied now and takes the
// switch there, one apply at a time, without holding the state lock while the switch works, so
// reads (a client polling the revision's state) are answered meanwhile. A configuration that
// cannot render is invalid and the switch is untouched; one the switch's tools fail on is
// apply_fail, and since its files are then what the switch has, it is the applied configuration,
// so later revisions build on what the switch runs.
func (s *Server) applyRevision(ctx context.Context, r *revision) {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.mu.Lock()
	t := Clone(s.applied)
	for _, c := range r.changes {
		if c.del {
			Delete(t, c.path)
		} else {
			Patch(t, c.path, c.v)
		}
	}
	r.state = stateApplying
	s.mu.Unlock()

	files, rerr := Render(t, s.swNow())
	var out string
	var aerr error
	if rerr == nil {
		s.mu.Lock()
		files.Recreate = recreate(s.files, files)
		s.mu.Unlock()
		out, aerr = s.apply(ctx, files)
	}
	if rerr == nil && aerr == nil && s.run != nil {
		// without the state lock: clients read on while it runs (applyMu keeps s.applied the
		// configuration before this revision)
		s.mu.Lock()
		prev := s.applied
		s.mu.Unlock()
		out += s.reimport(ctx, prev, t)
	}
	s.mu.Lock()
	r.tree, r.output = t, out
	switch {
	case rerr != nil:
		r.state, r.issue = stateInvalid, rerr.Error()
	case aerr != nil:
		r.state, r.issue = stateApplyFail, aerr.Error()
		s.applied, s.files = Clone(t), files
		r.applied = time.Now()
	default:
		r.state, r.issue = stateApplied, ""
		s.applied, s.files = Clone(t), files
		r.applied = time.Now()
	}
	changed := rerr == nil
	s.mu.Unlock()
	if changed && s.authForget != nil {
		s.authForget()
	}
	if changed && s.onApplied != nil {
		s.onApplied()
	}
}

// ServeHTTP serves NVUE's REST API under /nvue_v1: GET of any path at a revision (`?rev=`,
// applied by default, startup, or a revision's id), PATCH (a JSON merge: null unsets) and DELETE
// of a path in a pending revision, and the revisions themselves: POST /nvue_v1/revision creates
// one from the applied configuration, PATCH /nvue_v1/revision/<id> {"state":"apply"} applies it,
// GET reads its state. Every request authenticates (auth.go): on a switch the twin configures as
// User, by HTTP Basic, with the switch's one password; on a factory switch as any of its
// accounts, as Cumulus's NVUE authenticates through PAM; and from the switch's own `nv` by the
// local trust path. The twin's own endpoints for `nv` are under /nvue_v1/dctwin (cliEndpoint).
//
// The response is sent once the handler has returned, and so with no lock held: handlers write it
// under the state lock, and one larger than the connection's buffers waits for its client.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		// the body's alone: net/http lifts it once the body is in, so an apply may outlast it. A
		// writer without deadlines (a test's recorder) has no slow client either
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTime))
	}
	h := &held{ResponseWriter: w, code: http.StatusOK}
	s.serve(h, r)
	h.send()
}

// held is a response kept in memory until send. Its headers go straight to the writer's.
type held struct {
	http.ResponseWriter
	code int
	body bytes.Buffer
}

func (h *held) WriteHeader(code int)        { h.code = code }
func (h *held) Write(b []byte) (int, error) { return h.body.Write(b) }

func (h *held) send() {
	h.ResponseWriter.WriteHeader(h.code)
	_, _ = h.ResponseWriter.Write(h.body.Bytes())
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	who, code, why := s.authenticate(r)
	if code != 0 {
		if code == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="nvue"`)
			problem(w, code, "Unauthorized", why)
		} else {
			problem(w, code, "Forbidden", why)
		}
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), principalKey{}, who))
	if code, why := s.authorize(r, who); code != 0 {
		problem(w, code, "Forbidden", why)
		return
	}
	// the escaped path, so a segment holding a slash (an address with its prefix length,
	// 10.0.0.0%2F24) stays one segment
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/nvue_v1")
	if !ok {
		problem(w, http.StatusNotFound, "Not Found", r.URL.Path)
		return
	}
	var path []string
	for _, seg := range strings.Split(strings.Trim(rest, "/"), "/") {
		if seg == "" {
			continue
		}
		if dec, err := url.PathUnescape(seg); err == nil {
			seg = dec
		}
		path = append(path, seg)
	}
	if len(path) > 0 && path[0] == "revision" {
		s.revision(w, r, path[1:])
		return
	}
	if len(path) == 2 && path[0] == "action" && r.Method == http.MethodGet {
		s.actionStatus(w, path[1])
		return
	}
	if len(path) > 0 && path[0] == "dctwin" {
		s.cliEndpoint(w, r, path[1:])
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.get(w, r, path)
	case http.MethodPatch, http.MethodDelete:
		s.change(w, r, path)
	case http.MethodPost:
		s.action(w, r, path)
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE, POST")
		problem(w, http.StatusMethodNotAllowed, "Method Not Allowed", r.Method)
	}
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, path []string) {
	if v, ok, err := s.operational(r, path); ok {
		if err != nil {
			problem(w, http.StatusServiceUnavailable, "Service Unavailable", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, v)
		return
	}
	if base := r.URL.Query().Get("diff"); base != "" {
		s.diff(w, r, base, path)
		return
	}
	s.mu.Lock()
	var t Tree
	switch rev := r.URL.Query().Get("rev"); rev {
	case "", "applied", "operational":
		t = s.applied
	case "startup":
		t = s.startup
	default:
		rv := s.revs[rev]
		if rv == nil {
			s.mu.Unlock()
			problem(w, http.StatusNotFound, "Not Found", "no revision "+rev)
			return
		}
		t = rv.tree
	}
	v, found := Get(t, path)
	if found {
		b, _ := json.Marshal(v)
		var out any
		_ = json.Unmarshal(b, &out)
		v = out
	}
	s.mu.Unlock()
	if !found {
		if err := ValidateAt(s.Version(), path, nil); err != nil {
			problem(w, http.StatusNotFound, "Not Found", err.Error())
			return
		}
		v = map[string]any{}
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) change(w http.ResponseWriter, r *http.Request, path []string) {
	id := r.URL.Query().Get("rev")
	// the body is read before the lock, and what is wrong with it said after what is wrong with
	// the revision
	var v any
	var bodyErr error
	if r.Method == http.MethodPatch {
		v, bodyErr = readChange(r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// refused is the schema's refusal of the change, by name (a path the twin does not emulate,
	// or not in this release): reported apart, as a gap on the twin's side, not the client's
	var refused error
	var spelling string
	defer func() {
		if rv := s.revs[id]; rv != nil {
			op, issue := "revision.change", ""
			if refused != nil {
				op, issue = "revision.refuse", refused.Error()
			}
			s.emit(r, Event{Op: op, Revision: id, Path: "/" + strings.Join(path, "/"), State: rv.state, Issue: issue, Spelling: spelling})
		}
	}()
	rv := s.revs[id]
	switch {
	case id == "":
		problem(w, http.StatusBadRequest, "Bad Request", "a change names its revision (?rev=<id>, from POST /nvue_v1/revision)")
		return
	case rv == nil:
		problem(w, http.StatusNotFound, "Not Found", "no revision "+id)
		return
	case rv.state != statePending:
		problem(w, http.StatusConflict, "Conflict", "revision "+id+" is "+rv.state)
		return
	}
	if r.Method == http.MethodDelete {
		if err := ValidateAt(s.Version(), path, nil); err != nil {
			refused = err
			problem(w, http.StatusBadRequest, "Bad Request", err.Error())
			return
		}
		Delete(rv.tree, path)
		rv.changes = append(rv.changes, change{path: path, del: true})
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if bodyErr != nil {
		problem(w, http.StatusBadRequest, "Bad Request", bodyErr.Error())
		return
	}
	if len(path) == 0 {
		if _, ok := v.(map[string]any); !ok {
			problem(w, http.StatusBadRequest, "Bad Request", "the root takes an object")
			return
		}
	}
	if err := ValidateAt(s.Version(), path, v); err != nil {
		refused = err
		problem(w, http.StatusBadRequest, "Bad Request", err.Error())
		return
	}
	sent := v
	v = spelled(s.Version(), path, v)
	spelling = spellingOf(sent, v)
	path, v = withChoices(path, v)
	path, v = hashPasswords(path, v)
	Patch(rv.tree, path, v)
	rv.changes = append(rv.changes, change{path: path, v: v})
	out, _ := Get(rv.tree, path)
	writeJSON(w, http.StatusOK, out)
}

// readChange is a change's body, a JSON value of at most 1 MiB.
func readChange(r *http.Request) (v any, err error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("the body is not JSON: %w", err)
	}
	return v, nil
}

func status(rv *revision) map[string]any {
	issue := map[string]any{}
	if rv.issue != "" {
		issue["0"] = map[string]any{"message": rv.issue, "severity": "error"}
	}
	st := map[string]any{"state": rv.state, "transition": map[string]any{"issue": issue, "progress": rv.output}}
	return st
}

func (s *Server) revision(w http.ResponseWriter, r *http.Request, rest []string) {
	// the body is read before the lock, and what is wrong with it said after what is wrong with
	// the revision
	var body revisionPatch
	var bodyErr error
	if r.Method == http.MethodPatch && len(rest) > 0 {
		bodyErr = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(rest) == 0 {
		switch r.Method {
		case http.MethodGet:
			out := map[string]any{}
			for id, rv := range s.revs {
				out[id] = status(rv)
			}
			writeJSON(w, http.StatusOK, out)
		case http.MethodPost:
			id := s.newID()
			rv := &revision{tree: Clone(s.applied), state: statePending, user: principalOf(r).user, created: time.Now()}
			s.revs[id] = rv
			s.emit(r, Event{Op: "revision.create", Revision: id, State: rv.state})
			writeJSON(w, http.StatusOK, map[string]any{id: status(rv)})
		default:
			w.Header().Set("Allow", "GET, POST")
			problem(w, http.StatusMethodNotAllowed, "Method Not Allowed", r.Method)
		}
		return
	}
	id := strings.Join(rest, "/")
	if id == "applied" {
		s.appliedRevision(w, r, body, bodyErr)
		return
	}
	rv := s.revs[id]
	if rv == nil {
		problem(w, http.StatusNotFound, "Not Found", "no revision "+id)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, status(rv))
	case http.MethodDelete:
		if rv.state != statePending {
			problem(w, http.StatusConflict, "Conflict", "revision "+id+" is "+rv.state)
			return
		}
		delete(s.revs, id)
		s.emit(r, Event{Op: "revision.delete", Revision: id})
		writeJSON(w, http.StatusOK, map[string]any{})
	case http.MethodPatch:
		// NICo's client also sends "auto-prompt" (ays_yes, ignore_fail_no): the twin's NVUE
		// never prompts, and fails a revision whose apply fails, which is what it asks
		if bodyErr != nil || body.State != "apply" {
			problem(w, http.StatusBadRequest, "Bad Request", `apply a revision with {"state": "apply"}`)
			return
		}
		if rv.state == stateAwaiting {
			// commit-confirm's yes: the revision stays
			rv.confirm.Stop()
			rv.state = stateApplied
			s.emit(r, Event{Op: "revision.confirm", Revision: id, State: rv.state})
			writeJSON(w, http.StatusOK, status(rv))
			return
		}
		var window time.Duration
		if c := body.Controls.Confirm.String(); c != "" {
			n, err := body.Controls.Confirm.Int64()
			if err != nil || n < 1 {
				problem(w, http.StatusBadRequest, "Bad Request", "state-controls confirm is a number of seconds")
				return
			}
			window = time.Duration(n) * time.Second
		}
		if rv.state != statePending {
			problem(w, http.StatusConflict, "Conflict", "revision "+id+" is "+rv.state)
			return
		}
		// one commit-confirm at a time: while a revision awaits its confirmation no other applies,
		// so its rollback restores what was there before it and undoes nothing applied since
		// (UNCONFIRMED as NVUE's own refusal; Cumulus documents the window, not what it blocks)
		for other, x := range s.revs {
			if x.state == stateAwaiting {
				problem(w, http.StatusConflict, "Conflict", "revision "+other+" awaits its confirmation (nv config confirm), or its rollback")
				return
			}
		}
		// applying: no second apply of it, and the state lock is free while the switch works
		rv.state = stateApplying
		prev := Clone(s.applied)
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		s.applyRevision(ctx, rv)
		cancel()
		s.mu.Lock()
		if window > 0 && rv.state == stateApplied {
			s.confirmWindow(rv, prev, window)
		}
		s.emit(r, Event{Op: "revision.apply", Revision: id, State: rv.state, Issue: rv.issue})
		writeJSON(w, http.StatusOK, status(rv))
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE")
		problem(w, http.StatusMethodNotAllowed, "Method Not Allowed", r.Method)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, code int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": code, "title": title, "detail": detail})
}

// reimport makes bgpd import its EVPN routes again into each VRF whose L3 VNI a revision made or
// changed, by taking the VRF's import route targets away and giving them back: bgpd imports the
// routes it holds into a new VRF as soon as the VRF's BGP exists, and when that is before zebra
// has the new L3 VNI up (the fabric's sessions already established, unlike at a switch's first
// configuration), it never gives zebra their router MACs and the VRF routes into a black hole
// (FRR 8.4). It runs after the switch's tools have applied, without the state lock.
func (s *Server) reimport(ctx context.Context, prev, next Tree) string {
	prev, next = normalize(prev), normalize(next)
	var out strings.Builder
	asn := str(next, "router", "bgp", "autonomous-system")
	for _, v := range keys(sub(next, "vrf")) {
		if v == "default" {
			continue
		}
		vni := keys(sub(next, "vrf", v, "evpn", "vni"))
		if len(vni) == 0 || fmt.Sprint(keys(sub(prev, "vrf", v, "evpn", "vni"))) == fmt.Sprint(vni) {
			continue
		}
		bgp := sub(next, "vrf", v, "router", "bgp")
		if !on(bgp, "enable") {
			continue
		}
		a := asn
		if x := str(bgp, "autonomous-system"); x != "" {
			a = x
		}
		var rts []string
		for _, rt := range keys(sub(bgp, "route-import", "from-evpn", "route-target")) {
			if rt != "auto" {
				rts = append(rts, rt)
			}
		}
		if len(rts) == 0 || a == "" {
			continue
		}
		select { // zebra takes the new devices in
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return out.String()
		}
		args := []string{"vtysh", "-c", "configure terminal", "-c", "router bgp " + a + " vrf " + v, "-c", "address-family l2vpn evpn"}
		for _, rt := range rts {
			args = append(args, "-c", "no route-target import "+rt)
		}
		for _, rt := range rts {
			args = append(args, "-c", "route-target import "+rt)
		}
		o, err := s.run(ctx, args...)
		fmt.Fprintf(&out, "== vrf %s: EVPN routes imported again (its L3 VNI is new)\n%s", v, o)
		if err != nil {
			fmt.Fprintf(&out, "%v\n", err)
		}
	}
	return out.String()
}
