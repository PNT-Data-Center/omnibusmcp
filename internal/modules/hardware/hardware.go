// Package hardware is the server hardware module: what the management
// controller (BMC) knows about the machine through IPMI (sensors, the
// hardware event log, chassis and power state, FRU inventory), the health
// of the physical disks through SMART, the identity from DMI and the
// memory modules from the SMBIOS tables.
//
// ipmitool talks to the local BMC through /dev/ipmi0, smartctl to the disks
// and to a MegaRAID/PERC controller. The service sandbox hides devices, so
// "omnibusmcp install" adds a unit drop-in that grants access to the devices
// this host needs. Through them the tools could also change the hardware
// (BMC power and users, RAID configuration); this module only runs fixed
// read commands. All tools are read-only (tier 1).
package hardware

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
	"github.com/PNT-Data-Center/omnibusmcp/internal/tier"
)

// Name is the module identifier used in configuration.
const Name = "hardware"

// dmiDir holds the firmware's identity strings; tests point it elsewhere.
var dmiDir = "/sys/class/dmi/id"

// Module implements registry.Module.
type Module struct {
	once sync.Once
	s    site
}

// New returns the hardware module.
func New() *Module { return &Module{} }

func (*Module) Name() string { return Name }

func (*Module) Description() string {
	return "Server hardware: BMC through IPMI (sensors, hardware event log, chassis and power, FRU), disk health through SMART (also behind MegaRAID/PERC), identity from DMI, memory modules from SMBIOS"
}

// Detect reports a host with a BMC (SMBIOS record or kernel IPMI
// interface) or a physical machine with disks; virtual machines have
// neither.
func (*Module) Detect(context.Context, *registry.Env) bool {
	return hwdetect.BMC() || !hwdetect.Virtual() && hwdetect.ScanDisks().Any()
}

// site is what this host offers, decided once at start: the tools depend
// on it, so installing ipmitool takes effect after a restart.
type site struct {
	// IPMI
	BMC        bool   // the host announces a BMC
	Enabled    bool   // hardware.ipmi is not false
	Tool       bool   // ipmitool is installed
	Device     string // IPMI device visible to this process
	Registered bool   // the kernel created /dev/ipmi0 (maybe hidden from us)

	// SMART
	Virtual      bool
	Disks        hwdetect.Disks
	SmartEnabled bool // hardware.smart is not false
	SysAdmin     bool // hardware.smart_sys_admin is not false
	SmartTool    bool // smartctl is installed

	Memory bool // SMBIOS describes the memory slots
}

func (s site) usable() bool { return s.Enabled && s.Tool && s.Device != "" }

// hasDisks: a physical host with disks whose health can be read.
func (s site) hasDisks() bool { return !s.Virtual && s.Disks.Any() }

func (s site) smartUsable() bool { return s.hasDisks() && s.SmartEnabled && s.SmartTool }

// smartReason explains why disk health cannot be read.
func (s site) smartReason() string {
	switch {
	case !s.hasDisks():
		return "no physical disks (virtual machine or no SATA/SAS/NVMe disks)"
	case !s.SmartEnabled:
		return "SMART disabled in the configuration (hardware.smart: false)"
	case !s.SmartTool:
		return "smartctl is not installed: install smartmontools (apt install smartmontools / dnf install smartmontools, or rerun omnibusmcp install) and restart omnibusmcp"
	}
	return ""
}

// reason explains why the BMC cannot be queried.
func (s site) reason() string {
	switch {
	case !s.Enabled:
		return "IPMI disabled in the configuration (hardware.ipmi: false)"
	case !s.Tool:
		return "ipmitool is not installed: install it (apt install ipmitool / dnf install ipmitool, or rerun omnibusmcp install) and restart omnibusmcp"
	case s.Device == "" && s.Registered:
		return "the service has no access to /dev/ipmi0: rerun omnibusmcp install (it grants the service access to the device) or restart omnibusmcp"
	case s.Device == "":
		return "no IPMI device: the driver is not loaded (modprobe ipmi_devintf; omnibusmcp install loads it and keeps it loaded at boot)"
	}
	return ""
}

func (m *Module) site(env *registry.Env) site {
	m.once.Do(func() {
		_, ipmiErr := exec.LookPath("ipmitool")
		_, smartErr := exec.LookPath("smartctl")
		m.s = site{
			BMC:          hwdetect.BMC(),
			Enabled:      env.Cfg.Hardware.IPMIEnabled(),
			Tool:         ipmiErr == nil,
			Device:       hwdetect.Device(),
			Registered:   hwdetect.Registered(),
			Virtual:      hwdetect.Virtual(),
			Disks:        hwdetect.ScanDisks(),
			SmartEnabled: env.Cfg.Hardware.SMARTEnabled(),
			SysAdmin:     env.Cfg.Hardware.SMARTSysAdminEnabled(),
			SmartTool:    smartErr == nil,
			Memory:       hasMemoryRecords(),
		}
	})
	return m.s
}

type noInput struct{}

// Tools returns the overview always (DMI identity at least), the memory
// tool when SMBIOS describes the slots, the BMC tools when the BMC can be
// queried and the disk tools when smartctl can run.
func (m *Module) Tools(env *registry.Env) []registry.Tool {
	ro := tier.ReadOnly
	limit := func(s string) string { return truncate(s, env.Cfg.Limits.MaxOutputBytes) }
	tools := []registry.Tool{
		registry.NewTool("hardware_overview", "Server hardware overview",
			"The machine from its management controller (BMC): vendor, model, serial number (service tag) and BIOS; BMC firmware, self-test and network address; chassis power state, faults, intrusion and last restart cause; power draw; sensor and event log summary; power supplies and other FRU parts; installed memory summary; disk health summary (SMART). Start here for hardware questions.",
			ro, true, func(ctx context.Context, _ noInput) (string, error) {
				return limit(m.overviewTool(ctx, env)), nil
			}),
	}
	s := m.site(env)
	if s.Memory {
		tools = append(tools,
			registry.NewTool("hardware_memory", "Memory modules (RAM)",
				"Installed memory modules from the firmware's SMBIOS tables: for every populated slot the size, type (DDR4/DDR5, RDIMM/LRDIMM), speed (configured and rated), rank, manufacturer, part number and serial number; empty slots; maximum capacity and error correction; how much memory the operating system sees. Notes point out mixed modules, modules running below their rated speed and installed memory the system does not see. Memory errors (ECC) are in hardware_events.",
				ro, true, func(ctx context.Context, _ noInput) (string, error) {
					out, err := m.memoryTool(env)
					return limit(out), err
				}),
		)
	}
	if s.smartUsable() {
		tools = append(tools,
			registry.NewTool("hardware_disks", "Disk health (SMART)",
				"Health of every physical disk from SMART, including disks behind a MegaRAID/PERC RAID controller: model, serial number, size, type, overall SMART verdict, temperature, power-on hours, SSD endurance used, and error counters (reallocated/pending/uncorrectable sectors, CRC errors, SAS grown defects, NVMe media errors). Problems first. Sleeping disks are not woken. Filter: state (all, problems).",
				ro, true, func(ctx context.Context, in disksInput) (string, error) {
					out, err := m.disksTool(ctx, env, in)
					return limit(out), err
				}),
			registry.NewTool("hardware_disk", "One disk in detail (SMART)",
				"Full SMART detail of one disk from hardware_disks: identity, health verdict and problems, ATA attributes with thresholds, NVMe health log or SAS error counters, self-test log, error log. Argument disk: the DISK column (e.g. sda, nvme0, megaraid,36) or the serial number.",
				ro, true, func(ctx context.Context, in diskInput) (string, error) {
					out, err := m.diskTool(ctx, env, in)
					return limit(out), err
				}),
		)
	}
	if !s.usable() {
		return tools
	}
	return append(tools,
		registry.NewTool("hardware_sensors", "Hardware sensors",
			"BMC sensors: temperatures, fans, voltages, currents, power, power supplies and redundancy, drive slots, memory, processors, with readings, thresholds and asserted states. Problems (outside thresholds or a fault state) are listed first. Filters: type (temperature, fan, voltage, current, power, drive, memory, processor, battery, other), state (all, problems).",
			ro, true, func(ctx context.Context, in sensorsInput) (string, error) {
				out, err := m.sensorsTool(ctx, env, in)
				return limit(out), err
			}),
		registry.NewTool("hardware_events", "Hardware event log",
			"The BMC's System Event Log (SEL), newest first: hardware faults recorded by the server itself (power supply input lost, fan or temperature thresholds, memory ECC errors, drive faults, intrusion...), with severity; how full the log is. Filters: since (e.g. 24h, 7d), problems (only faults), limit.",
			ro, true, func(ctx context.Context, in eventsInput) (string, error) {
				out, err := m.eventsTool(ctx, env, in)
				return limit(out), err
			}),
	)
}

// dmi reads one identity string ("" when missing or unreadable).
func dmi(name string) string {
	b, err := os.ReadFile(filepath.Join(dmiDir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// truncate bounds tool output to max bytes on a line boundary.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := s[:max]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	}
	return cut + "... [output truncated: use filters or a lower limit]\n"
}
