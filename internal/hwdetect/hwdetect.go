// Package hwdetect finds the server management controller (BMC) and the
// disks of the host. The hardware module and the installer share it: the
// module decides whether it applies, the installer which devices the
// service needs access to.
package hwdetect

import (
	"os"
	"path/filepath"
)

// Locations, variables so tests can point them elsewhere.
var (
	// SMBIOSEntries holds the firmware's SMBIOS records; type 38 is an
	// "IPMI Device Information" record.
	SMBIOSEntries = "/sys/firmware/dmi/entries"
	// IPMIClass lists the interfaces registered by the kernel IPMI driver.
	IPMIClass = "/sys/class/ipmi"
	// DeviceNodes are the character devices of the first interface, in the
	// naming of different udev setups.
	DeviceNodes = []string{"/dev/ipmi0", "/dev/ipmi/0", "/dev/ipmidev/0"}
)

// BMC reports whether the host announces an IPMI controller: an SMBIOS type
// 38 record, an interface registered by the kernel driver or a device node.
// Virtual machines usually have none of these.
func BMC() bool {
	if m, _ := filepath.Glob(filepath.Join(SMBIOSEntries, "38-*")); len(m) > 0 {
		return true
	}
	if m, _ := filepath.Glob(filepath.Join(IPMIClass, "ipmi*")); len(m) > 0 {
		return true
	}
	return Device() != ""
}

// Registered reports whether the kernel created the device of an interface
// (class "ipmi" comes from ipmi_devintf), i.e. /dev/ipmi0 exists on the host
// even when this process cannot see it. Sysfs stays visible inside the
// service sandbox, unlike /dev.
func Registered() bool {
	m, _ := filepath.Glob(filepath.Join(IPMIClass, "ipmi*"))
	return len(m) > 0
}

// Device returns the IPMI character device visible to this process, or "".
func Device() string {
	for _, d := range DeviceNodes {
		if st, err := os.Stat(d); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			return d
		}
	}
	return ""
}
