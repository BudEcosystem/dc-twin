package nvue

// NMX-T: the NVLink telemetry NVOS's nmx-telemetry application exports (the app the cluster apps
// tree lists). It is a Prometheus text scrape at http://<NVOS address>:9352/xcset/
// nvlink_domain_telemetry, which NICo's health service reads with its NMX-T collector
// (crates/health/src/collectors/nmxt.rs: NMXT_PORT, NMXT_ENDPOINT) and from which a validation
// script reads NVSwitch port and fabric telemetry (TELEM08-01, OBS09-01).
//
// One series per NVLink port and family, labelled as NMX-T labels them: Port_Number, the ASIC's
// Node_GUID (the fabric GUID NMX-C reports as switch_uid, internal/adapter/nvl), the far end's
// GUID and port, the tray's serial and its NVOS release. The values are the model's: a port whose
// lane is up has no link-down and no loss of signal and an effective BER of zero; one that is
// down (pulled, failed, administratively down or a fault on either end) counts a link-down and
// loss of signal. Error counters beyond that (symbol errors, recoveries) are not modelled and
// read zero. The scrape is plain HTTP, as NMX-T serves it without an mTLS profile; NVOS answers
// it only while the tray is on, like NVUE.

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/BudEcosystem/dc-twin/internal/adapter/nvl"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// NMXTPort is NMX-T's port at NVOS's address.
const NMXTPort = 9352

// NMXTPath is the scrape NMX-T serves.
const NMXTPath = "/xcset/nvlink_domain_telemetry"

// nmxtFamilies are the numeric families served, in order, with their help text.
var nmxtFamilies = []struct{ name, help string }{
	{"Effective_BER", "Effective bit error rate after FEC"},
	{"Symbol_Errors", "Symbol errors"},
	{"Link_Down", "Link down events"},
	{"successful_recovery_events", "Successful link recovery events"},
	{"total_successful_recovery_events", "Successful link recovery events since boot"},
	{"tx_los", "Transmitter loss of signal"},
	{"rx_los", "Receiver loss of signal"},
}

type nmxtHandler struct{ s *server }

// nmxtPortRow is one port's labels and values.
type nmxtPortRow struct {
	labels string
	values map[string]float64
}

func (h nmxtHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := h.s
	e := s.a.rt.Engine
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		e.LogRead(engine.Request{Path: s.dev.Path, Canonical: "telemetry.read", Protocol: "nmx-t", Method: r.Method,
			Target: r.URL.RequestURI(), Source: schema.EventSource{Class: "stack", Address: r.RemoteAddr}}, rec.status)
	}()
	if !s.powered() {
		// NMX-T runs on NVOS: with the tray off nothing answers on its address
		rec.status = 0
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
				return
			}
		}
		rec.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path != NMXTPath {
		http.NotFound(rec, r)
		return
	}
	if r.Method != http.MethodGet {
		rec.Header().Set("Allow", "GET")
		rec.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rows := s.nmxtRows()
	var b strings.Builder
	for _, f := range nmxtFamilies {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", f.name, f.help, f.name)
		for _, row := range rows {
			fmt.Fprintf(&b, "%s{%s} %s\n", f.name, row.labels, strconv.FormatFloat(row.values[f.name], 'g', -1, 64))
		}
	}
	rec.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	rec.WriteHeader(http.StatusOK)
	_, _ = rec.Write([]byte(b.String()))
}

// nmxtRows is every NVLink port of the tray as NMX-T reports it.
func (s *server) nmxtRows() []nmxtPortRow {
	e := s.a.rt.Engine
	type port struct {
		p, peer  *model.Port
		asic     *model.Component
		num      int
		peerAsic *model.Component
	}
	var ports []port
	var seed int64
	var serial, release string
	tray := 0
	e.Read(func(m *model.Model) {
		seed = m.Seed
		d := s.dev
		serial = d.Identity.Serial
		if fw := d.State.Firmware["nvos"]; fw != nil {
			release = fw.Version
		}
		tray = int(nvl.TrayIndex(d))
		for _, c := range d.Components {
			if c.Kind != "asic" {
				continue
			}
			n := 0
			for _, p := range c.Ports {
				if p.Kind != "scale-up" {
					continue
				}
				n++
				pt := port{p: p, asic: c, num: n}
				if p.Link != nil {
					pt.peer = p.Link.Peer(p)
					if pt.peer != nil {
						pt.peerAsic = pt.peer.Component
					}
				}
				ports = append(ports, pt)
			}
		}
	})
	sort.SliceStable(ports, func(i, k int) bool {
		if ports[i].asic.Index != ports[k].asic.Index {
			return ports[i].asic.Index < ports[k].asic.Index
		}
		return ports[i].num < ports[k].num
	})
	out := make([]nmxtPortRow, 0, len(ports))
	for _, pt := range ports {
		up := pt.p.AdminUp && pt.peer != nil && e.PortUp(pt.p) && e.PortUp(pt.peer)
		labels := []string{
			kv("Port_Number", strconv.Itoa(pt.num)),
			kv("port_label", fmt.Sprintf("%d/%d", pt.asic.Index+1, pt.num)),
			kv("Node_GUID", fmt.Sprintf("0x%016x", nvl.FabricGUID(seed, pt.asic))),
			kv("device_num_on_tray", strconv.Itoa(pt.asic.Index)),
			kv("tray_index", strconv.Itoa(tray)),
			kv("sw_serial_number", serial),
			kv("FW_Version", release),
		}
		if pt.peerAsic != nil {
			labels = append(labels, kv("link_partner_node_guid", fmt.Sprintf("0x%016x", nvl.FabricGUID(seed, pt.peerAsic))))
		}
		v := map[string]float64{}
		if !up {
			v["Link_Down"], v["tx_los"], v["rx_los"] = 1, 1, 1
		}
		out = append(out, nmxtPortRow{labels: strings.Join(labels, ","), values: v})
	}
	return out
}

func kv(k, v string) string { return k + "=" + strconv.Quote(v) }
