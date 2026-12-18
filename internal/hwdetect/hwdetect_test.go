package hwdetect

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// fakeSys builds a sysfs/proc layout under a temporary directory and
// points the package at it.
func fakeSys(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	old := []string{SysBlock, SCSIHosts, ProcDevices, ProcCPUInfo, DMIDir, NVMeClass}
	t.Cleanup(func() {
		SysBlock, SCSIHosts, ProcDevices, ProcCPUInfo, DMIDir, NVMeClass = old[0], old[1], old[2], old[3], old[4], old[5]
	})
	SysBlock = filepath.Join(root, "sys/block")
	SCSIHosts = filepath.Join(root, "sys/class/scsi_host")
	ProcDevices = filepath.Join(root, "proc/devices")
	ProcCPUInfo = filepath.Join(root, "proc/cpuinfo")
	DMIDir = filepath.Join(root, "sys/class/dmi/id")
	NVMeClass = filepath.Join(root, "sys/class/nvme")
	for _, d := range []string{SysBlock, SCSIHosts, filepath.Dir(ProcDevices), DMIDir, NVMeClass} {
		os.MkdirAll(d, 0o755)
	}
	return root
}

// blockDev adds /sys/block/<name> linked to a device under host<host>.
func blockDev(t *testing.T, root, name, devPath, vendor, removable string) {
	t.Helper()
	dev := filepath.Join(root, "sys/devices", devPath, "block", name)
	os.MkdirAll(filepath.Join(dev, "device"), 0o755)
	os.WriteFile(filepath.Join(dev, "device", "vendor"), []byte(vendor+"\n"), 0o644)
	os.WriteFile(filepath.Join(dev, "removable"), []byte(removable+"\n"), 0o644)
	if err := os.Symlink(dev, filepath.Join(SysBlock, name)); err != nil {
		t.Fatal(err)
	}
}

func scsiHost(root string, n, driver string) {
	os.MkdirAll(filepath.Join(SCSIHosts, "host"+n), 0o755)
	os.WriteFile(filepath.Join(SCSIHosts, "host"+n, "proc_name"), []byte(driver+"\n"), 0o644)
}

func TestScanDisks(t *testing.T) {
	root := fakeSys(t)
	scsiHost(root, "0", "megaraid_sas")
	scsiHost(root, "5", "ahci")
	scsiHost(root, "9", "usb-storage")
	blockDev(t, root, "sda", "pci0000:00/0000:00:01.0/0000:03:00.0/host0/target0:2:0/0:2:0:0", "DELL", "0")
	blockDev(t, root, "sdb", "pci0000:00/0000:00:1f.2/ata1/host5/target5:0:0/5:0:0:0", "ATA", "0")
	blockDev(t, root, "sdc", "pci0000:00/0000:00:14.0/usb2/2-1/2-1:1.0/host9/target9:0:0/9:0:0:0", "Generic", "0")
	blockDev(t, root, "sdd", "pci0000:00/0000:00:1f.2/ata2/host5/target5:0:1/5:0:1:0", "ATA", "1")
	blockDev(t, root, "sde", "pci0000:00/0000:00:05.0/host5/target5:0:2/5:0:2:0", "QEMU", "0")
	os.MkdirAll(filepath.Join(NVMeClass, "nvme0"), 0o755)
	os.WriteFile(filepath.Join(NVMeClass, "nvme0", "transport"), []byte("pcie\n"), 0o644)
	os.WriteFile(ProcDevices, []byte("Character devices:\n  1 mem\n242 megaraid_sas_ioctl\n\nBlock devices:\n  8 sd\n"), 0o644)

	d := ScanDisks()
	if !slices.Equal(d.Direct, []string{"sdb"}) || !slices.Equal(d.NVMe, []string{"nvme0"}) || !d.MegaRAID ||
		!slices.Equal(d.RAIDVolumes["megaraid_sas"], []string{"sda"}) || !d.Any() {
		t.Errorf("disks: %+v", d)
	}

	os.WriteFile(ProcDevices, []byte("Character devices:\n  1 mem\n"), 0o644)
	if d := ScanDisks(); d.MegaRAID {
		t.Error("MegaRAID without the ioctl device")
	}
}

func TestClassifySD(t *testing.T) {
	// A Dell server with a PERC volume and a USB stick (sdb).
	root := fakeSys(t)
	scsiHost(root, "0", "megaraid_sas")
	scsiHost(root, "5", "ahci")
	scsiHost(root, "9", "usb-storage")
	blockDev(t, root, "sda", "pci0000:00/0000:00:01.0/0000:03:00.0/host0/target0:2:0/0:2:0:0", "DELL", "0")
	blockDev(t, root, "sdb", "pci0000:00/0000:00:14.0/usb1/1-3/1-3:1.0/host9/target9:0:0/9:0:0:0", "General", "1")
	blockDev(t, root, "sdc", "pci0000:00/0000:00:1f.2/ata1/host5/target5:0:0/5:0:0:0", "ATA", "0")
	for name, want := range map[string]struct {
		kind   DiskKind
		driver string
	}{
		"sda": {DiskRAIDVolume, "megaraid_sas"}, "sdb": {DiskIgnored, ""}, "sdc": {DiskDirect, ""}, "sdz": {DiskUnknown, ""},
	} {
		if k, d := ClassifySD(name); k != want.kind || d != want.driver {
			t.Errorf("%s: kind %d driver %q, want %d %q", name, k, d, want.kind, want.driver)
		}
	}
}

func TestVirtual(t *testing.T) {
	fakeSys(t)
	os.WriteFile(ProcCPUInfo, []byte("processor\t: 0\nflags\t\t: fpu vme sse2 hypervisor lahf_lm\n"), 0o644)
	if !Virtual() {
		t.Error("hypervisor flag not detected")
	}
	os.WriteFile(ProcCPUInfo, []byte("processor\t: 0\nflags\t\t: fpu vme sse2 lahf_lm\n"), 0o644)
	os.WriteFile(filepath.Join(DMIDir, "sys_vendor"), []byte("Dell Inc.\n"), 0o644)
	os.WriteFile(filepath.Join(DMIDir, "product_name"), []byte("PowerEdge R740\n"), 0o644)
	if Virtual() {
		t.Error("physical server detected as virtual")
	}
	os.WriteFile(filepath.Join(DMIDir, "sys_vendor"), []byte("QEMU\n"), 0o644)
	if !Virtual() {
		t.Error("QEMU firmware not detected")
	}
}
