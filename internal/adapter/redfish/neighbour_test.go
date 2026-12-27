package redfish

import (
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/identity"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A port's LLDP says two things: what it hears is the switch's and stays, what it announces is
// the machine's own and is rewritten. (No capture has a port that hears a neighbour.)
func TestAnLLDPNeighbourIsNotTheMachines(t *testing.T) {
	const mac = "B8:3F:D2:D7:F7:4C"
	doc := map[string]any{"Ethernet": map[string]any{
		"LLDPReceive":  map[string]any{"ChassisId": mac, "PortId": "swp7", "ManagementAddressMAC": mac},
		"LLDPTransmit": map[string]any{"ChassisId": mac},
	}}
	b := &bmc{a: &Adapter{id: identity.New(7)}, dev: &model.Device{Path: "site/h/r/d"}, dialect: &schema.RedfishDialect{}}
	(&renderer{b: b}).scrub(doc, "/redfish/v1/Chassis/1/NetworkAdapters/1/Ports/1")
	eth := doc["Ethernet"].(map[string]any)
	if rx := eth["LLDPReceive"].(map[string]any); rx["ChassisId"] != mac || rx["PortId"] != "swp7" || rx["ManagementAddressMAC"] != mac {
		t.Errorf("the neighbour is served as %v", rx)
	}
	if tx := eth["LLDPTransmit"].(map[string]any); tx["ChassisId"] == mac {
		t.Error("the port announces the captured machine's MAC")
	}
}
