package redfish

import (
	"fmt"
	"math"
	"strings"

	"github.com/BudEcosystem/dc-twin/internal/identity"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/mokka"
)

// A captured tree whose host has NVIDIA GPUs the capture does not list (the Supermicro HGX
// capture's Processors are its two CPUs) serves them from the model (D109), as an HGX BMC that
// aggregates its baseboard does:
//
//   - <system>/Processors/GPU_SXM_<n>: ProcessorType GPU, the board's serial and UUID (what the
//     guest's nvidia-smi reports, mokka.HostOf), its firmware, health and state, and a
//     #Processor.Reset action (gpuReset);
//   - /redfish/v1/Chassis/HGX_GPU_SXM_<n>, with Sensors HGX_GPU_SXM_<n>_TEMP_0 and
//     HGX_GPU_SXM_<n>_Power_0: the GPU's temperature (the host's accelerator-max sensor) and
//     power (the dcgm exporter's: its share of the host's utilisation), none while the host is off
//     or the GPU is offline;
//
// and a captured CPU without a serial gets the model's. n counts from 1.

const gpuPrefix = "GPU_SXM_"

// modelGPUs are the host's NVIDIA GPUs the capture does not list, in index order; nil when it lists
// GPUs of its own or the host has none.
func (b *bmc) modelGPUs() []*model.Component {
	b.gpuOnce.Do(func() {
		if b.generated() {
			return
		}
		if _, ok := b.tree.get(b.systemPath() + "/Processors"); !ok {
			return
		}
		// under any system: a DGX's or a GB tray's capture lists its GPUs under HGX_Baseboard_0
		for p := range b.tree.docs {
			if ok, _ := matchPath("/redfish/v1/Systems/*/Processors/*", p); !ok {
				continue
			}
			if doc, ok := b.tree.get(p); ok && doc["ProcessorType"] == "GPU" {
				return
			}
		}
		for _, c := range b.dev.Components {
			if c.Kind == "accelerator" && c.Vendor == "nvidia" {
				b.gpus = append(b.gpus, c)
			}
		}
		var h mokka.Host
		var ok bool
		b.a.eng.Read(func(m *model.Model) { h, ok = mokka.HostOf(m, b.dev) })
		if ok {
			b.gpuIDs = map[string]mokka.GPU{}
			for _, g := range h.GPUs {
				b.gpuIDs[g.Path] = g
			}
		}
	})
	return b.gpus
}

// gpuByID is the model GPU a GPU_SXM_<n> id names.
func (b *bmc) gpuByID(id string) *model.Component {
	for _, c := range b.modelGPUs() {
		if gpuPrefix+fmt.Sprint(c.Index+1) == id {
			return c
		}
	}
	return nil
}

// gpuOfReset is the model GPU whose Processor.Reset action path is, nil for any other path.
func (b *bmc) gpuOfReset(path string) *model.Component {
	res, ok := strings.CutSuffix(path, "/Actions/Processor.Reset")
	if !ok {
		return nil
	}
	id, ok := strings.CutPrefix(res, b.systemPath()+"/Processors/")
	if !ok {
		return nil
	}
	return b.gpuByID(id)
}

// gpuReadings are a GPU's temperature and power, ok false while it has none (host off, GPU
// offline).
func (r *renderer) gpuReadings(c *model.Component) (temp, watts float64, hasTemp, hasWatts bool) {
	b, e := r.b, r.b.a.eng
	_, st := componentStatus(r.snap, c)
	if r.snap.power != model.On || !r.snap.ac || st == "UnavailableOffline" {
		return
	}
	for _, sp := range b.dev.Profile.Spec.Sensors {
		if sp.Source == "accelerator-max" {
			temp, hasTemp = r.snap.sensors[sp.Name], true
		}
	}
	var util float64
	e.Read(func(*model.Model) { util = b.dev.State.Utilisation })
	if c.MaxW > 0 {
		idle := 0.0
		if p := b.dev.Profile.Spec.Power; p.MaxW > 0 {
			idle = p.IdleW / p.MaxW
		}
		watts, hasWatts = math.Round(c.MaxW*(idle+(1-idle)*util)*100)/100, true
	}
	if v, ok := e.ComponentSets(c)["power.watts"].(float64); ok {
		watts, hasWatts = v, true
	}
	return
}

// gpuDoc renders the model GPUs' resources, ok false for any other path.
func (r *renderer) gpuDoc(path string) (map[string]any, bool) {
	b := r.b
	if len(b.modelGPUs()) == 0 {
		return nil, false
	}
	procs := b.systemPath() + "/Processors/"
	if strings.HasPrefix(path, procs) {
		id, sub, _ := strings.Cut(strings.TrimPrefix(path, procs), "/")
		c := b.gpuByID(id)
		if c == nil || sub != "" {
			return nil, false
		}
		g := b.gpuIDs[c.Path]
		h, st := componentStatus(r.snap, c)
		doc := odata(path, "#Processor.v1_18_0.Processor")
		doc["Id"], doc["Name"], doc["ProcessorType"], doc["Manufacturer"], doc["Model"] = id, "GPU "+id, "GPU", "NVIDIA", c.Model
		doc["SerialNumber"], doc["UUID"], doc["Status"] = g.Serial, strings.TrimPrefix(g.UUID, "GPU-"), status(h, st)
		doc["FirmwareVersion"] = r.snap.firmware["gpu"]
		doc["Links"] = map[string]any{"Chassis": ref("/redfish/v1/Chassis/HGX_" + id)}
		doc["Actions"] = map[string]any{"#Processor.Reset": map[string]any{"target": path + "/Actions/Processor.Reset",
			"ResetType@Redfish.AllowableValues": []any{"ForceRestart"}}}
		return doc, true
	}
	const chassis = "/redfish/v1/Chassis/HGX_" + gpuPrefix
	if !strings.HasPrefix(path, chassis) {
		return nil, false
	}
	n, sub, _ := strings.Cut(strings.TrimPrefix(path, chassis), "/")
	id := gpuPrefix + n
	c := b.gpuByID(id)
	if c == nil {
		return nil, false
	}
	ch := "/redfish/v1/Chassis/HGX_" + id
	h, st := componentStatus(r.snap, c)
	temp, watts, hasTemp, hasWatts := r.gpuReadings(c)
	sensor := func(name, typ, unit string, v float64, has bool) map[string]any {
		doc := odata(ch+"/Sensors/"+name, "#Sensor.v1_7_0.Sensor")
		doc["Id"], doc["Name"], doc["ReadingType"], doc["ReadingUnits"] = name, strings.ReplaceAll(name, "_", " "), typ, unit
		doc["Reading"] = nil
		state := "UnavailableOffline"
		if has {
			doc["Reading"], state = v, "Enabled"
		}
		doc["Status"] = status(h, state)
		doc["PhysicalContext"] = "GPU"
		return doc
	}
	tempID, powerID := "HGX_"+id+"_TEMP_0", "HGX_"+id+"_Power_0"
	switch sub {
	case "":
		doc := odata(path, "#Chassis.v1_23_0.Chassis")
		doc["Id"], doc["Name"], doc["ChassisType"], doc["Manufacturer"], doc["Model"] = "HGX_"+id, "GPU "+id, "Component", "NVIDIA", c.Model
		doc["SerialNumber"], doc["Status"] = b.gpuIDs[c.Path].Serial, status(h, st)
		doc["Sensors"] = ref(ch + "/Sensors")
		doc["Links"] = map[string]any{"ContainedBy": ref(b.dialect.Spec.Chassis),
			"Processors": []any{ref(b.systemPath() + "/Processors/" + id)}}
		return doc, true
	case "Sensors":
		return collection(path, "#SensorCollection.SensorCollection", "Sensors", []string{ch + "/Sensors/" + tempID, ch + "/Sensors/" + powerID}), true
	case "Sensors/" + tempID:
		doc := sensor(tempID, "Temperature", "Cel", temp, hasTemp)
		for _, sp := range b.dev.Profile.Spec.Sensors {
			if sp.Source == "accelerator-max" {
				th := map[string]any{}
				if sp.Warn != nil {
					th["UpperCaution"] = map[string]any{"Reading": *sp.Warn}
				}
				if sp.Crit != nil {
					th["UpperCritical"] = map[string]any{"Reading": *sp.Crit}
				}
				doc["Thresholds"] = th
			}
		}
		return doc, true
	case "Sensors/" + powerID:
		doc := sensor(powerID, "Power", "W", watts, hasWatts)
		if c.MaxW > 0 {
			doc["ReadingRangeMax"] = c.MaxW
		}
		return doc, true
	}
	return nil, false
}

// gpuMembers adds the model GPUs to the captured Processors and Chassis collections, and the
// model's serial to a captured CPU that has none.
func (r *renderer) gpuMembers(path string, doc map[string]any) {
	b := r.b
	gpus := b.modelGPUs()
	add := func(ids []string) {
		ms, _ := doc["Members"].([]any)
		for _, id := range ids {
			ms = append(ms, ref(id))
		}
		doc["Members"], doc["Members@odata.count"] = ms, len(ms)
	}
	procs := b.systemPath() + "/Processors"
	switch {
	case len(gpus) > 0 && path == procs:
		var ids []string
		for _, c := range gpus {
			ids = append(ids, procs+"/"+gpuPrefix+fmt.Sprint(c.Index+1))
		}
		add(ids)
	case len(gpus) > 0 && path == "/redfish/v1/Chassis":
		var ids []string
		for _, c := range gpus {
			ids = append(ids, "/redfish/v1/Chassis/HGX_"+gpuPrefix+fmt.Sprint(c.Index+1))
		}
		add(ids)
	case strings.HasPrefix(path, procs+"/") && doc["ProcessorType"] == "CPU" && doc["SerialNumber"] == nil:
		// the capture's CPU n (from 1) is the model's cpu n-1
		id := strings.TrimPrefix(path, procs+"/")
		for _, c := range b.dev.Components {
			if c.Kind == "cpu" && fmt.Sprint(c.Index+1) == id {
				src := model.SerialSource(c)
				doc["SerialNumber"] = identity.New(b.a.eng.M.Seed).Serial(src.Path, b.dev.Identity.ProfileMajor, "{hex:16}", src.Index)
			}
		}
	}
}
