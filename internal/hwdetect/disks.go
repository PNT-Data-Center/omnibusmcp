package hwdetect

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Locations of the disk probes, variables so tests can point them elsewhere.
var (
	SysBlock     = "/sys/block"
	SCSIHosts    = "/sys/class/scsi_host"
	ProcDevices  = "/proc/devices"
	ProcCPUInfo  = "/proc/cpuinfo"
	DMIDir       = "/sys/class/dmi/id"
	NVMeClass    = "/sys/class/nvme"
	megaraidNode = "megaraid_sas_ioctl"
)

// raidDrivers present logical volumes as /dev/sdX: the physical disks
// behind them are not reachable through the volume.
var raidDrivers = map[string]bool{
	"megaraid_sas": true, "hpsa": true, "aacraid": true, "arcmsr": true, "3w-9xxx": true, "3w-sas": true,
}

// virtualVendors mark disks emulated by a hypervisor.
var virtualVendors = []string{"QEMU", "VMWARE", "MSFT", "VBOX", "VIRTUAL", "XEN", "RED HAT", "GOOGLE", "AMAZON"}

// Disks describes the disks of the host as the kernel sees them.
type Disks struct {
	// Direct are SATA/SAS disks attached to a plain controller (AHCI, SAS
	// HBA), read through their /dev/sdX.
	Direct []string
	// NVMe are NVMe controllers (/dev/nvmeN).
	NVMe []string
	// RAIDVolumes are logical volumes of a RAID controller, by driver.
	RAIDVolumes map[string][]string
	// MegaRAID: a MegaRAID/PERC controller is present; its physical disks
	// are read through /dev/megaraid_sas_ioctl_node.
	MegaRAID bool
}

// Any reports whether the host has disks whose health can be read.
func (d Disks) Any() bool { return len(d.Direct) > 0 || len(d.NVMe) > 0 || d.MegaRAID }

var hostRe = regexp.MustCompile(`/host([0-9]+)/`)

// DiskKind says how a SCSI disk (/dev/sdX) is reached.
type DiskKind int

const (
	// DiskUnknown: sysfs does not describe the disk.
	DiskUnknown DiskKind = iota
	// DiskDirect: a disk on a plain controller (AHCI, SAS HBA); SMART is
	// read through its /dev/sdX.
	DiskDirect
	// DiskRAIDVolume: a logical volume of a RAID controller, not a
	// physical disk.
	DiskRAIDVolume
	// DiskIgnored: USB, removable or emulated by a hypervisor; not read.
	DiskIgnored
)

// ClassifySD tells what the block device name (sda, sdb...) is; for a RAID
// volume driver names the controller's driver. The installer and the
// hardware module use it, so they agree on which disks are read. It reads
// only sysfs, which stays visible inside the service sandbox.
func ClassifySD(name string) (kind DiskKind, driver string) {
	path, err := filepath.EvalSymlinks(filepath.Join(SysBlock, name))
	if err != nil {
		return DiskUnknown, ""
	}
	if strings.Contains(path, "/usb") || readTrim(filepath.Join(SysBlock, name, "removable")) == "1" {
		return DiskIgnored, ""
	}
	if anyPrefix(strings.ToUpper(readTrim(filepath.Join(SysBlock, name, "device", "vendor"))), virtualVendors) {
		return DiskIgnored, ""
	}
	if m := hostRe.FindStringSubmatch(path); m != nil {
		driver = readTrim(filepath.Join(SCSIHosts, "host"+m[1], "proc_name"))
	}
	if raidDrivers[driver] {
		return DiskRAIDVolume, driver
	}
	return DiskDirect, ""
}

// ScanDisks classifies the block devices of the host. It reads only sysfs
// and /proc, which stay visible inside the service sandbox.
func ScanDisks() Disks {
	d := Disks{RAIDVolumes: map[string][]string{}, MegaRAID: procDevice(megaraidNode)}
	entries, _ := os.ReadDir(SysBlock)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "sd") {
			continue
		}
		switch kind, driver := ClassifySD(name); kind {
		case DiskRAIDVolume:
			d.RAIDVolumes[driver] = append(d.RAIDVolumes[driver], name)
		case DiskDirect:
			d.Direct = append(d.Direct, name)
		}
	}
	ctrls, _ := os.ReadDir(NVMeClass)
	for _, c := range ctrls {
		if strings.HasPrefix(c.Name(), "nvme") && !strings.Contains(readTrim(filepath.Join(NVMeClass, c.Name(), "transport")), "fc") {
			d.NVMe = append(d.NVMe, c.Name())
		}
	}
	return d
}

// Virtual reports whether this is a virtual machine: the CPU announces a
// hypervisor, or the firmware names a virtualization product.
func Virtual() bool {
	if f, err := os.Open(ProcCPUInfo); err == nil {
		defer f.Close()
		s := bufio.NewScanner(f)
		for s.Scan() {
			line := s.Text()
			if strings.HasPrefix(line, "flags") {
				for _, fl := range strings.Fields(line) {
					if fl == "hypervisor" {
						return true
					}
				}
				break
			}
		}
	}
	id := strings.ToUpper(readTrim(filepath.Join(DMIDir, "sys_vendor")) + " " + readTrim(filepath.Join(DMIDir, "product_name")))
	for _, v := range []string{"QEMU", "VMWARE", "VIRTUALBOX", "VIRTUAL MACHINE", "KVM", "XEN", "BOCHS", "PARALLELS", "OPENSTACK"} {
		if strings.Contains(id, v) {
			return true
		}
	}
	return false
}

// procDevice reports whether a character or block device class is
// registered in /proc/devices.
func procDevice(name string) bool {
	b, err := os.ReadFile(ProcDevices)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == name {
			return true
		}
	}
	return false
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func anyPrefix(s string, list []string) bool {
	for _, p := range list {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
