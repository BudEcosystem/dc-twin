package mokka

// What a `vm` host's guest is handed of its GPUs at power-on (D93): the twin's vm adapter
// (internal/adapter/vm/gpu.go) writes these through QEMU's fw_cfg, and dctwin-gpu in the guest
// reads them to render the guest's Mokka profile.

// fw_cfg names (QEMU requires the opt/ prefix; a guest reads them under
// /sys/firmware/qemu_fw_cfg/by_name/<name>/raw once qemu_fw_cfg is loaded).
const (
	FwCfgGPUHost      = "opt/dctwin/gpu/host"
	FwCfgGPUOverrides = "opt/dctwin/gpu/overrides"
)

// GPUHost is the document opt/dctwin/gpu/host carries.
type GPUHost struct {
	Format string `json:"format"` // dctwin-gpu-host/v1
	Host   Host   `json:"host"`
	// PCI is each GPU's function as the guest's PCI tree lists it, by GPU index.
	PCI []GPUFunction `json:"pci"`
	// NUMANodes is how many NUMA nodes the guest was given (0: none declared).
	NUMANodes int `json:"numaNodes"`
	// FabricManager is set when the host's GPUs form an NVLink domain of their own through the
	// baseboard's NVSwitches (an HGX), which the host's Fabric Manager configures; an NVL rack's
	// trays are configured by the rack's NMX instead.
	FabricManager bool `json:"fabricManager"`
}

// GPUFunction is one GPU's PCI function.
type GPUFunction struct {
	Index             int    `json:"index"`
	BusID             string `json:"busID"` // 0000:18:00.0
	Bus               int    `json:"-"`
	VendorID          uint16 `json:"vendorID"`
	DeviceID          uint16 `json:"deviceID"`
	SubsystemVendorID uint16 `json:"subsystemVendorID"`
	SubsystemID       uint16 `json:"subsystemID"`
	ClassCode         uint32 `json:"classCode"`
	Bar0, Bar1, Bar3  uint64 `json:"-"`
	DSN               uint64 `json:"dsn"`
	NUMANode          int    `json:"numaNode"` // -1: none
}
