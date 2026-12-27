// Package control is the control API (docs/spec/09-runtime.md — Control API): the only way into
// the engine for the CLI, the console and scripts. It binds to loopback, requires the estate's
// token, and is on no network the software under test can reach (15); `up --allow-remote-control`
// serves it beyond loopback, for a twin behind a Kubernetes Ingress (D54).
package control

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/BudEcosystem/dc-twin/internal/day0"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/storage"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/report"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/selector"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// Info is what `up` writes to the state directory for clients.
type Info struct {
	Addr     string `json:"addr"`
	Token    string `json:"token"`
	Estate   string `json:"estate"`
	StateDir string `json:"stateDir"`
	PID      int    `json:"pid"`
	Gateway  string `json:"gateway"`
}

type Server struct {
	T      *twin.Twin
	Info   Info
	srv    *http.Server
	Static http.Handler // the console bundle, when served
	// Down is closed when a client asks the estate to come down.
	Down chan struct{}
	// Restart, when set, lets POST /v1/estate/apply bring the estate down and up again on a
	// changed file. T is swapped under mu; requests hold mu for reading, but never while their
	// client sends or takes anything (held.go).
	Restart Restarter
	mu      sync.RWMutex
	plain   atomic.Int64 // bytes of large responses held uncompressed

	crit       criticState
	genMu      sync.Mutex
	gen        chan struct{}   // closed when a restart begins: event streams end
	closing    <-chan struct{} // closed when the server shuts down: event streams end
	restarting bool
	lastApply  *ApplyResult
	scenarios  int    // scenario runs under way: an apply waits for them, and meanwhile the API answers
	waiting    func() // begins the restart of the apply that waits, called with genMu held

	streamsMu sync.Mutex
	streams   map[string]*clientStreams // event streams open, by the client that named itself
}

// Twin is the running twin (it changes when an apply restarts the estate).
func (s *Server) Twin() *twin.Twin {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.T
}

// Serve starts the API on addr (loopback) and writes control.json to the state directory.
func Serve(t *twin.Twin, addr string, static http.Handler) (*Server, error) {
	return ServeWith(t, addr, static, ServeOptions{})
}

// ServeOptions change how the control API is served.
type ServeOptions struct {
	// Token is the estate token, for a token the operator keeps (a Kubernetes Secret); empty
	// makes a new one.
	Token string
	// Remote lets the API listen on an address other than loopback (D54): a twin in a cluster,
	// reached through an Ingress, where the token is the only authentication.
	Remote bool
}

func ServeWith(t *twin.Twin, addr string, static http.Handler, o ServeOptions) (*Server, error) {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	if !o.Remote && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("the control API binds to loopback only (15); %s is not (--allow-remote-control serves it there, D54)", addr)
	}
	token := o.Token
	if token == "" {
		tok := make([]byte, 16)
		_, _ = rand.Read(tok)
		token = hex.EncodeToString(tok)
	} else if len(token) < 16 || strings.ContainsAny(token, " \t\r\n") {
		return nil, fmt.Errorf("the estate token must be at least 16 characters, without spaces")
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	// clients on this host (the CLI, a probe) reach an API on every address at its loopback
	at := l.Addr().String()
	if host == "" || (ip != nil && ip.IsUnspecified()) {
		_, port, _ := net.SplitHostPort(at)
		at = net.JoinHostPort("127.0.0.1", port)
	}
	s := &Server{T: t, Static: static, Info: Info{Addr: at, Token: token, Estate: t.Estate.Metadata.Name,
		StateDir: t.Runtime.StateDir, PID: os.Getpid(), Gateway: t.Net.Gateway}, Down: make(chan struct{}), gen: make(chan struct{})}
	b, _ := json.MarshalIndent(s.Info, "", "  ")
	if err := os.WriteFile(filepath.Join(t.Runtime.StateDir, "control.json"), b, 0o600); err != nil {
		return nil, err
	}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	// an event stream never ends by itself, and Shutdown waits for every response
	closing, end := context.WithCancel(context.Background())
	s.closing = closing.Done()
	s.srv.RegisterOnShutdown(end)
	go s.srv.Serve(l)
	return s, nil
}

func (s *Server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.srv.Shutdown(ctx)
}

// ServeHTTP answers a request of the control API or for the console's files. An API response is sent
// once serve has returned, and so with no lock held; the event stream and the files are written as
// they come, under none.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/v1/") || r.URL.Path == "/v1/events/stream" && r.Method == http.MethodGet {
		s.serve(w, r)
		return
	}
	h := &held{ResponseWriter: w, plain: &s.plain}
	defer h.release()
	s.serve(h, r)
	h.send()
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	// compressed for a client that accepts it, but the event stream, which flushes event by event
	if r.URL.Path != "/v1/events/stream" && r.Header.Get("Range") == "" && acceptsGzip(r) {
		gw := &gzipResponse{ResponseWriter: w}
		defer gw.Close()
		w = gw
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		if s.Static != nil {
			// revalidate on every load (a 304 when nothing changed), so an edited console is
			// never served stale from the browser's cache
			w.Header().Set("Cache-Control", "no-cache")
			s.Static.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		tok = r.URL.Query().Get("token")
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(s.Info.Token)) != 1 {
		jsonErr(w, http.StatusUnauthorized, "a valid estate token is required")
		return
	}
	// the body is read before the lock, and before asking whether the estate is restarting, which it
	// may have begun to while the body came
	var body map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		data, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if strings.Contains(r.Header.Get("Content-Type"), "yaml") {
			body = map[string]any{"_raw": string(data)}
		} else {
			_ = json.Unmarshal(data, &body)
		}
		if body == nil {
			body = map[string]any{}
		}
	}
	s.genMu.Lock()
	restarting, gen, last := s.restarting, s.gen, s.lastApply
	isRun, waiting := r.URL.Path == "/v1/scenarios/run" && r.Method == http.MethodPost, s.waiting != nil
	if isRun && !restarting && !waiting {
		s.scenarios++
		defer s.scenarioEnded() // after mu is released
	}
	s.genMu.Unlock()
	if restarting {
		if r.URL.Path == "/v1/status" {
			writeJSON(w, map[string]any{"restarting": true, "apply": last})
			return
		}
		jsonErr(w, http.StatusServiceUnavailable, "the estate is restarting to apply a change")
		return
	}
	if isRun && waiting { // or one scenario after another could keep the apply waiting
		jsonErr(w, http.StatusConflict, "an apply is waiting for a running scenario to end and then restarts the estate: run this one after it")
		return
	}
	if r.URL.Path == "/v1/events/stream" && r.Method == http.MethodGet {
		s.stream(w, r, s.Twin(), gen, eventFilter(r.URL.Query()))
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	eng := s.T.Engine
	user := schema.EventSource{Class: "user", Principal: "control-api"}
	p := strings.TrimPrefix(r.URL.Path, "/v1")
	q := r.URL.Query()
	str := func(k string) string { v, _ := body[k].(string); return v }
	switch {
	case p == "/down" && r.Method == http.MethodPost:
		writeJSON(w, map[string]any{"down": true})
		select {
		case <-s.Down:
		default:
			close(s.Down)
		}
	case p == "/status" && r.Method == http.MethodGet:
		st := eng.Status()
		st["gateway"] = s.T.Net.Gateway
		st["warnings"] = s.T.Warnings
		var adapters []string
		for _, a := range s.T.Adapters {
			adapters = append(adapters, a.Name())
		}
		st["adapters"] = adapters
		st["estateFile"] = s.T.File
		st["etag"] = fileEtag(s.T)
		st["canApply"] = s.Restart != nil && s.T.File != ""
		if last != nil {
			st["apply"] = last
		}
		writeJSON(w, st)
	case (p == "/devices" || p == "/links") && r.Method == http.MethodGet && q.Get("view") == "console":
		// what the console draws, and with since only what changed after that version (09)
		if sel := q.Get("select"); sel != "" && sel != "**" {
			jsonErr(w, 400, "view=console is of the whole estate: select ** or nothing")
			return
		}
		if p == "/links" {
			writeCompact(w, eng.ConsoleLinks(q.Get("since")))
		} else {
			writeCompact(w, eng.ConsoleDevices(q.Get("since")))
		}
	case p == "/devices" && r.Method == http.MethodGet:
		views, err := eng.Select(q.Get("select"))
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, views)
	case strings.HasPrefix(p, "/devices/") && r.Method == http.MethodGet:
		path := strings.TrimPrefix(p, "/devices/")
		ds, err := eng.SelectDevices(path)
		if err != nil || len(ds) == 0 {
			jsonErr(w, 404, "no device matches "+path)
			return
		}
		writeJSON(w, eng.DeviceView(ds[0]))
	case p == "/events" && r.Method == http.MethodGet:
		writeJSON(w, eventsSince(eng, q))
	case p == "/estate" && r.Method == http.MethodGet:
		// the file the running estate came from: as text, or with ?format=json as a tree
		b, err := os.ReadFile(s.T.File)
		if err != nil {
			jsonErr(w, 404, "the running estate has no file: "+err.Error())
			return
		}
		w.Header().Set("ETag", etagOf(b))
		if q.Get("format") == "json" {
			var tree any
			if err := schema.DecodeAny(b, &tree); err != nil {
				jsonErr(w, 500, err.Error())
				return
			}
			writeJSON(w, map[string]any{"etag": etagOf(b), "file": s.T.File, "tree": tree})
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(b)
	case (p == "/estate/plan" || p == "/estate/apply") && r.Method == http.MethodPost:
		// a draft: ops on the estate file (or, from the first API, racks to add and remove)
		var req struct {
			Etag   string    `json:"etag"`
			Ops    []Op      `json:"ops"`
			Racks  []RackAdd `json:"racks"`
			Remove []string  `json:"remove"`
			DryRun bool      `json:"dryRun"`
		}
		b, _ := json.Marshal(body)
		if err := json.Unmarshal(b, &req); err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		ops := req.Ops
		if len(ops) == 0 {
			ops = legacyOps(req.Racks, req.Remove)
		}
		res, code := s.apply(ops, req.Etag, req.DryRun || p == "/estate/plan")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(res)
	case p == "/host" && r.Method == http.MethodGet:
		writeJSON(w, hostInfo())
	case p == "/power" && r.Method == http.MethodPost:
		ds, err := eng.SelectDevices(str("select"))
		if err != nil || len(ds) == 0 {
			jsonErr(w, 400, "select matches no device")
			return
		}
		canonical := map[string]string{"on": "power.on", "off": "power.off.force", "graceful": "power.off.graceful",
			"restart": "power.restart", "cycle": "power.cycle", "ac-cycle": "ac.cycle"}[str("action")]
		if canonical == "" {
			jsonErr(w, 400, "action: on, off, graceful, restart, cycle or ac-cycle")
			return
		}
		var errs []string
		for _, d := range ds {
			if err := eng.Power(engine.Request{Path: d.Path, Canonical: canonical, Source: user, Protocol: "control", Method: "POST", Target: "/v1/power"}); err != nil {
				errs = append(errs, d.Path+": "+err.Error())
			}
		}
		writeJSON(w, map[string]any{"devices": len(ds), "canonical": canonical, "errors": errs})
	case p == "/faults" && r.Method == http.MethodGet:
		writeJSON(w, eng.Faults(q.Get("select")))
	case p == "/faults" && r.Method == http.MethodPost:
		params, _ := body["params"].(map[string]any)
		fs, err := eng.Inject(str("select"), str("fault"), params, str("id"), user)
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, fs)
	case p == "/faults/clear" && r.Method == http.MethodPost:
		n, err := eng.Clear(str("target"), str("fault"), user)
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]any{"cleared": n})
	case p == "/chaos" && r.Method == http.MethodPost:
		rate, _ := body["rate"].(float64)
		var faults []string
		if fl, ok := body["faults"].([]any); ok {
			for _, f := range fl {
				faults = append(faults, fmt.Sprint(f))
			}
		}
		eng.SetChaos(rate, faults)
		writeJSON(w, map[string]any{"rate": rate})
	case p == "/clock/advance" && r.Method == http.MethodPost:
		d, err := time.ParseDuration(str("duration"))
		if err == nil {
			err = eng.Advance(d)
		}
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]any{"now": eng.Now()})
	case p == "/feeds" && r.Method == http.MethodPost:
		up, _ := body["up"].(bool)
		if err := eng.SetFeed(str("feed"), up, user); err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]any{"feed": str("feed"), "up": up})
	case p == "/cable" && r.Method == http.MethodPost:
		if err := eng.SetLink(str("link"), str("state") == "replace", user); err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]any{"link": str("link"), "state": str("state")})
	case p == "/drives" && r.Method == http.MethodPost:
		n, err := eng.DriveAct(str("select"), str("act"), user)
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]any{"drives": n, "act": str("act")})
	case p == "/storage" && r.Method == http.MethodGet:
		if sys := q.Get("system"); sys != "" {
			v, err := eng.StorageSystem(sys)
			if err != nil {
				jsonErr(w, 404, err.Error())
				return
			}
			writeJSON(w, v)
			return
		}
		writeJSON(w, eng.StorageSystems())
	case p == "/storage/credentials" && r.Method == http.MethodGet:
		a, ok := s.T.Adapter(storage.Name).(*storage.Adapter)
		if !ok {
			jsonErr(w, 400, "the storage adapter is not running (--adapters storage)")
			return
		}
		writeJSON(w, a.Credentials())
	case p == "/storage" && r.Method == http.MethodPost:
		s.storageOp(w, r, body, user)
	case p == "/dpu/emulation" && r.Method == http.MethodGet:
		// the device is a selector, as the POST takes it
		ds, err := eng.SelectDevices(q.Get("device"))
		if err != nil || len(ds) != 1 {
			jsonErr(w, 400, fmt.Sprintf("device %q names %d devices, not one", q.Get("device"), len(ds)))
			return
		}
		v, err := eng.Emulation(ds[0].Path)
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, v)
	case p == "/dpu/emulation" && r.Method == http.MethodPost:
		s.emulationOp(w, body, user)
	case p == "/reseat" && r.Method == http.MethodPost:
		ds, _ := eng.SelectDevices(str("select"))
		for _, d := range ds {
			_ = eng.Reseat(d.Path, user)
		}
		writeJSON(w, map[string]any{"devices": len(ds)})
	case p == "/bmc/reset" && r.Method == http.MethodPost:
		// a technician's BMC reset: the management controller reboots, the host keeps running
		ds, err := eng.SelectDevices(str("select"))
		if err != nil || len(ds) == 0 {
			jsonErr(w, 400, "select matches no device")
			return
		}
		var errs []string
		n := 0
		for _, d := range ds {
			if !d.HasBMC() {
				continue
			}
			n++
			if err := eng.ResetBMC(engine.Request{Path: d.Path, Canonical: "bmc.reset", Source: user, Protocol: "control", Method: "POST", Target: "/v1/bmc/reset"}); err != nil {
				errs = append(errs, d.Path+": "+err.Error())
			}
		}
		writeJSON(w, map[string]any{"devices": n, "errors": errs})
	case p == "/utilisation" && r.Method == http.MethodPost:
		v, _ := body["value"].(float64)
		ds, _ := eng.SelectDevices(str("select"))
		for _, d := range ds {
			_ = eng.SetUtilisation(d.Path, v, user)
		}
		writeJSON(w, map[string]any{"devices": len(ds), "value": v})
	case p == "/layout" && r.Method == http.MethodGet:
		writeJSON(w, s.layout())
	case p == "/links" && r.Method == http.MethodGet:
		links, err := eng.Links(q.Get("select"))
		if err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, links)
	case p == "/facility" && r.Method == http.MethodGet:
		writeJSON(w, eng.Facility())
	case p == "/fabric/day0" && r.Method == http.MethodGet:
		// the day-0 observer's view of every factory switch (18 — Converged): its phase, its
		// difference from the design, and what it was observed to be
		src, ok := s.T.Net.L2.(day0Source)
		if !ok {
			writeJSON(w, map[string]any{"factory": false, "switches": []any{}})
			break
		}
		v, obs := src.Day0()
		d := src.Design()
		writeJSON(w, map[string]any{"factory": src.Factory() && len(d.Switches) > 0, "plan": d.Plan, "switches": v, "observed": obs})
	case p == "/switch/factory-reset" && r.Method == http.MethodPost:
		// a factory switch back to its NOS's factory state, its ZTP armed again (18)
		src, ok := s.T.Net.L2.(factoryResetter)
		if !ok {
			jsonErr(w, http.StatusConflict, "the substrate runs no factory switches")
			break
		}
		reset := src.FactoryReset
		if u, _ := body["uninstall"].(bool); u {
			// ONIE's uninstall as well: the switch back to ONIE, its NOS installed again
			reset = src.FactoryUninstall
		}
		if err := reset(r.Context(), str("path")); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			break
		}
		writeJSON(w, map[string]any{"reset": str("path")})
	case p == "/domains" && r.Method == http.MethodGet:
		writeJSON(w, eng.Domains())
	case p == "/endpoints" && r.Method == http.MethodGet:
		writeJSON(w, map[string]any{"gateway": s.T.Net.Gateway, "endpoints": s.T.Net.Endpoints, "routes": s.T.Net.Routes()})
	case p == "/report" && r.Method == http.MethodGet:
		rep := report.Build(s.T, nil)
		if q.Get("format") == "text" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			io.WriteString(w, rep.Text())
			return
		}
		writeJSON(w, rep)
	case p == "/scenarios/run" && r.Method == http.MethodPost:
		s.runScenario(w, r, body)
	case strings.HasPrefix(p, "/critic/") && s.criticRoute(w, r, p, body):
	case p == "/catalogue" && r.Method == http.MethodGet:
		if q.Get("detail") == "full" {
			writeJSON(w, s.catalogueFull())
			return
		}
		writeJSON(w, s.catalogue())
	case p == "/credentials" && r.Method == http.MethodGet:
		// the BMC credentials of devices, for the operator's own tools (redacted from events): the
		// account that logs in now, which a stack may have changed (NICo rotates every BMC's
		// password), and the factory account when it differs (what a site's inventory holds)
		ds, _ := eng.SelectDevices(q.Get("select"))
		out := []map[string]string{}
		eng.Read(func(*model.Model) {
			for _, d := range ds {
				if !d.HasBMC() {
					continue
				}
				user, pass := currentAccount(d)
				c := map[string]string{"path": d.Path, "user": user, "password": pass, "redfish": d.Endpoint.ListenTLS, "siteIP": d.Endpoint.SiteIP}
				if user != d.Identity.BMCUser || pass != d.Identity.BMCPassword {
					c["factoryUser"], c["factoryPassword"] = d.Identity.BMCUser, d.Identity.BMCPassword
				}
				out = append(out, c)
			}
		})
		writeJSON(w, out)
	case p == "/inspect/redfish" && r.Method == http.MethodGet:
		s.inspectRedfish(w, q.Get("device"), q.Get("path"))
	case p == "/console" && r.Method == http.MethodGet:
		// a device's console: a vm's serial port, the stand-in for Serial over LAN (05)
		ds, err := eng.SelectDevices(q.Get("device"))
		if err != nil || len(ds) != 1 {
			jsonErr(w, 400, "device must select exactly one device")
			return
		}
		from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
		for _, a := range s.T.Adapters {
			if c, ok := a.(adapter.Console); ok {
				if b, next, err := c.ConsoleLog(ds[0].Path, from); err == nil {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.Header().Set("X-Console-Next", strconv.FormatInt(next, 10))
					w.Write(b)
					return
				}
			}
		}
		jsonErr(w, 404, ds[0].Path+" has no console here: only vm devices have one")
	default:
		jsonErr(w, 404, "no such operation: "+r.Method+" "+r.URL.Path)
	}
}

// selectedPathsKept bounds the answers an eventFilter remembers: an event stream's filter lives as
// long as its client, and storage objects come and go under paths of their own.
const selectedPathsKept = 1 << 16

// eventFilter is the filter a request's parameters ask for. It is for one goroutine at a time.
func eventFilter(q map[string][]string) func(schema.Event) bool {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	var sel *selector.Selector
	if s := get("select"); s != "" {
		sel, _ = selector.Parse(s)
	}
	kind, source, canonical := get("kind"), get("source"), get("canonical")
	hideReads := get("reads") == "false"
	// matching a selector costs far more than the other tests, and a long log names few paths:
	// it goes last, and its answer for each path is kept
	selected := map[string]bool{}
	onPath := func(path string) bool {
		ok, seen := selected[path]
		if !seen {
			if len(selected) >= selectedPathsKept {
				clear(selected)
			}
			ok = sel.MatchPath(path) || sel.MatchPort(path)
			selected[path] = ok
		}
		return ok
	}
	return func(e schema.Event) bool {
		if kind != "" && e.Kind != kind {
			return false
		}
		if source != "" && e.Source.Class != source {
			return false
		}
		if canonical != "" && (e.Request == nil || e.Request.Canonical != canonical) {
			return false
		}
		if hideReads && e.Request != nil && strings.HasSuffix(e.Request.Canonical, ".read") {
			return false
		}
		return sel == nil || onPath(e.Path)
	}
}

// eventsSince are the events after ?since= that pass the filter, the newest ?limit= of them.
func eventsSince(eng *engine.Engine, q url.Values) []schema.Event {
	since, _ := strconv.ParseUint(q.Get("since"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit")) // missing, 0 or negative: no limit
	return eng.LastEvents(since, limit, eventFilter(q))
}

// streamKeepAlive is how often a quiet event stream sends a comment line.
var streamKeepAlive = 20 * time.Second

// streamsPerClient is how many event streams a client that names itself (?client=) may hold. The
// console names its browser, which opens six HTTP/1.1 connections to a host for all its windows
// together: a stream keeps one, and a sixth would leave none for anything else.
const streamsPerClient = 5

// clientStreams are the streams of a client that names itself. Once it has asked for one too many
// it is crowded, until it has none: each of its streams is told, so a window that can do without
// one (it is hidden) gives it up.
type clientStreams struct {
	open    []*clientStream
	crowded bool
}

type clientStream struct {
	page string
	told chan struct{} // the client is crowded
	end  chan struct{} // the same page has another
}

func (c *clientStreams) remove(st *clientStream) {
	c.open = slices.DeleteFunc(c.open, func(o *clientStream) bool { return o == st })
}

// takeStream is a place for a stream of client, or nil when all are taken. A page has one: its
// next takes the place of the one before, whose connection may have been cut off without a word.
func (s *Server) takeStream(client, page string) *clientStream {
	s.streamsMu.Lock()
	defer s.streamsMu.Unlock()
	c := s.streams[client]
	if c == nil {
		c = &clientStreams{}
		if s.streams == nil {
			s.streams = map[string]*clientStreams{}
		}
		s.streams[client] = c
	}
	for _, o := range slices.Clone(c.open) {
		if page != "" && o.page == page {
			close(o.end)
			c.remove(o)
		}
	}
	if len(c.open) >= streamsPerClient {
		c.crowded = true
		for _, o := range c.open {
			o.tell()
		}
		return nil
	}
	st := &clientStream{page: page, told: make(chan struct{}, 1), end: make(chan struct{})}
	if c.crowded {
		st.tell()
	}
	c.open = append(c.open, st)
	return st
}

func (st *clientStream) tell() {
	select {
	case st.told <- struct{}{}:
	default:
	}
}

func (s *Server) leaveStream(client string, st *clientStream) {
	s.streamsMu.Lock()
	defer s.streamsMu.Unlock()
	if c := s.streams[client]; c != nil {
		if c.remove(st); len(c.open) == 0 {
			delete(s.streams, client)
		}
	}
}

// stream sends the twin's events as server-sent events until the client goes, or until an apply
// restarts the estate (the client reconnects to the new one) or the server shuts down.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, t *twin.Twin, gen chan struct{}, filter func(schema.Event) bool) {
	fl, ok := w.(http.Flusher)
	if !ok {
		jsonErr(w, 500, "streaming unsupported")
		return
	}
	mine := &clientStream{} // of a client that does not name itself: never told, never ended
	if q := r.URL.Query(); q.Get("client") != "" {
		if mine = s.takeStream(q.Get("client"), q.Get("page")); mine == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "this client has its share of event streams: its events since ?since= come with this", "events": eventsSince(t.Engine, q)})
			return
		}
		defer s.leaveStream(q.Get("client"), mine)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // a proxy in front (an Ingress) passes each event on as it comes
	id, ch := t.Engine.Subscribe(4096)
	defer func() { t.Engine.Unsubscribe(id) }()
	var last uint64
	fl.Flush()
	// a comment line now and then keeps a quiet stream open through a proxy's idle timeout
	keep := time.NewTicker(streamKeepAlive)
	defer keep.Stop()
	send := func(ev schema.Event) {
		if !filter(ev) {
			return
		}
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.Seq, b)
		fl.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.closing:
			// what is already queued still goes out: the last events are why someone follows
			for n := len(ch); n > 0; n-- {
				send(<-ch)
			}
			return
		case <-gen:
			return
		case <-mine.end:
			return
		case <-mine.told:
			fmt.Fprint(w, ": crowded\n\n")
			fl.Flush()
		case <-keep.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			fl.Flush()
		case ev, ok := <-ch:
			if !ok { // dropped for falling behind the log
				var lost bool
				if id, ch, lost = t.Engine.Resubscribe("control", last, 4096); lost {
					return // the client connects again, and knows it must read the state again
				}
				continue
			}
			last = ev.Seq
			send(ev)
		}
	}
}

// layout is what the console draws from (12, D18): halls, rows with their positions, racks with
// their format's height, and every device's slot, U and state.
func (s *Server) layout() map[string]any {
	var out map[string]any
	s.T.Engine.Read(func(m *model.Model) { out = layoutOf(m, s.T.Estate.Metadata.Name) })
	return out
}

func (s *Server) catalogue() map[string]any {
	reg := s.T.Reg
	profiles, formats, faults, dialects := []any{}, []any{}, []any{}, []any{}
	for n, p := range reg.Profiles {
		profiles = append(profiles, map[string]any{"name": n, "class": p.Spec.Class, "units": p.Spec.Form.Units})
	}
	for n, f := range reg.Formats {
		formats = append(formats, map[string]any{"name": n, "archetype": f.Spec.Archetype, "params": f.Spec.Params})
	}
	for n, f := range reg.Faults {
		faults = append(faults, map[string]any{"id": n, "title": f.Spec.Title, "target": f.Spec.Target, "params": f.Spec.Params, "clears": f.Spec.Clears})
	}
	for n, d := range reg.Redfish {
		dialects = append(dialects, map[string]any{"name": n, "backend": d.Spec.Backend, "mockup": d.Spec.Mockup})
	}
	return map[string]any{"profiles": profiles, "formats": formats, "faults": faults, "dialects": dialects}
}

// inspectRedfish reads a device's Redfish resource as the stack sees it, through the adapter.
func (s *Server) inspectRedfish(w http.ResponseWriter, device, path string) {
	ds, _ := s.T.Engine.SelectDevices(device)
	if len(ds) == 0 || !ds[0].HasBMC() {
		jsonErr(w, 404, "no BMC device matches "+device)
		return
	}
	d := ds[0]
	if path == "" {
		path = "/redfish/v1"
	}
	// render in-process, as the scenario runner observes: the console's reads are not requests
	// from the software under test and must not appear in the device's request log
	for _, a := range s.T.Adapters {
		if g, ok := a.(interface {
			Get(devicePath, resourcePath string) (map[string]any, bool)
		}); ok {
			doc, found := g.Get(d.Path, path)
			if !found || doc == nil {
				jsonErr(w, 404, "no resource "+path+" on "+d.Path)
				return
			}
			writeJSON(w, doc)
			return
		}
	}
	jsonErr(w, 503, "no Redfish adapter is running")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// writeCompact is writeJSON for what only a program reads.
func writeCompact(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// currentAccount is the BMC account that logs in now: the factory user's, as it stands (a stack
// may have changed its password), else the first enabled administrator, else the factory account.
func currentAccount(d *model.Device) (user, pass string) {
	var admin *model.Account
	for i := range d.State.Accounts {
		a := &d.State.Accounts[i]
		if !a.Enabled || a.Locked || a.User == "" {
			continue
		}
		if a.User == d.Identity.BMCUser {
			return a.User, a.Password
		}
		if admin == nil && a.Role == "Administrator" {
			admin = a
		}
	}
	if admin != nil {
		return admin.User, admin.Password
	}
	return d.Identity.BMCUser, d.Identity.BMCPassword
}

// day0Source is a substrate that runs factory switches and holds them against the design (the
// TAP substrate, 18).
type day0Source interface {
	Day0() ([]day0.Verdict, map[string]day0.Observed)
	Design() day0.Design
	Factory() bool
}

// factoryResetter is a substrate that can return a factory switch to its factory state (18).
type factoryResetter interface {
	FactoryReset(ctx context.Context, path string) error
	FactoryUninstall(ctx context.Context, path string) error
}
