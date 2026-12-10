package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
	"github.com/PNT-Data-Center/omnibusmcp/internal/ui"
)

// Device access for the hardware module. The service runs with
// PrivateDevices=yes, which gives it a /dev without hardware devices. A unit
// drop-in grants what this host needs: the BMC device for IPMI, and for
// SMART the disks or the RAID controller, with the capabilities the kernel
// requires for them.
const (
	DropInDir      = "/etc/systemd/system/" + UnitName + ".d"
	HardwareDropIn = DropInDir + "/hardware.conf"
	// IPMIModulesLoad keeps ipmi_devintf loaded at boot when install had to
	// load it: no udev rule loads it, unlike the interface drivers.
	IPMIModulesLoad = "/etc/modules-load.d/omnibusmcp-ipmi.conf"
)

// hardwareModule is the name of the hardware module in the configuration.
const hardwareModule = "hardware"

// Host probes, replaced in tests.
var (
	bmcPresent     = hwdetect.BMC
	ipmiRegistered = hwdetect.Registered
	isVirtual      = hwdetect.Virtual
	scanDisks      = hwdetect.ScanDisks
	lookPath       = exec.LookPath
	runCommand     = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = append(os.Environ(), env...)
		return cmd.CombinedOutput()
	}
)

// dropIn is the device access the hardware module gets on this host.
type dropIn struct {
	IPMI     bool // /dev/ipmi0
	MegaRAID bool // the MegaRAID/PERC ioctl device and CAP_SYS_ADMIN
	Direct   bool // directly attached SATA/SAS disks: read, CAP_SYS_RAWIO
	NVMe     bool // NVMe controllers: read
	SysAdmin bool // CAP_SYS_ADMIN for NVMe
}

func (d dropIn) empty() bool { return !d.IPMI && !d.MegaRAID && !d.Direct && !d.NVMe }

// render produces the drop-in; every grant carries its reason.
func (d dropIn) render() string {
	var b strings.Builder
	b.WriteString(`# Managed by "omnibusmcp install"; changes are overwritten on reinstall.
# Device access of the hardware module on this host, from the detected
# hardware and the hardware: section of config.yaml. "omnibusmcp install"
# removes this file when nothing is needed.
[Service]
`)
	if d.IPMI {
		b.WriteString(`
# IPMI: ipmitool reads the BMC through /dev/ipmi0.
BindPaths=-/dev/ipmi0
DeviceAllow=/dev/ipmi0 rw
`)
	}
	if d.MegaRAID {
		b.WriteString(`
# SMART of the disks behind a MegaRAID/PERC controller (smartctl -d megaraid,N):
# commands pass through the controller's ioctl device, which takes read-write
# access and CAP_SYS_ADMIN. CAP_SYS_ADMIN would also allow commands that change
# the RAID configuration; the module sends only SMART reads.
BindPaths=-/dev/megaraid_sas_ioctl_node
DeviceAllow=/dev/megaraid_sas_ioctl_node rw
`)
	}
	if d.Direct || d.NVMe {
		b.WriteString(`
# SMART of directly attached disks: disks come and go, so the service sees the
# host's /dev (PrivateDevices=yes would also drop CAP_SYS_RAWIO); the device
# policy still allows only the devices listed in this unit.
PrivateDevices=no
DevicePolicy=closed
`)
	}
	if d.Direct {
		b.WriteString(`# SATA/SAS disks, read-only; ATA commands through SCSI (SG_IO) need CAP_SYS_RAWIO.
DeviceAllow=block-sd r
`)
	}
	if d.NVMe {
		b.WriteString("# NVMe controllers, read-only")
		if d.SysAdmin {
			b.WriteString("; the kernel returns the SMART/health log only with CAP_SYS_ADMIN.\nDeviceAllow=char-nvme r\n")
		} else {
			b.WriteString(" (identity only: hardware.smart_sys_admin is false).\nDeviceAllow=char-nvme r\n")
		}
	}
	if caps := d.caps(); len(caps) > 0 {
		b.WriteString(`
# The service's capabilities plus those named above. The whole set is listed,
# so the result does not depend on how this line combines with the unit's.
CapabilityBoundingSet=` + serviceCaps + " " + strings.Join(caps, " ") + "\n")
	}
	return b.String()
}

// caps are the capabilities the drop-in adds to the service's set.
func (d dropIn) caps() []string {
	var c []string
	if d.Direct {
		c = append(c, "CAP_SYS_RAWIO")
	}
	if d.MegaRAID || d.NVMe && d.SysAdmin {
		c = append(c, "CAP_SYS_ADMIN")
	}
	return c
}

// grants summarizes the drop-in for the install output.
func (d dropIn) grants() string {
	var g []string
	if d.IPMI {
		g = append(g, "/dev/ipmi0")
	}
	if d.MegaRAID {
		g = append(g, "MegaRAID controller + CAP_SYS_ADMIN")
	}
	if d.Direct {
		g = append(g, "disks read-only + CAP_SYS_RAWIO")
	}
	if d.NVMe {
		n := "NVMe read-only"
		if d.SysAdmin {
			n += " + CAP_SYS_ADMIN"
		}
		g = append(g, n)
	}
	return strings.Join(g, "; ")
}

// setupHardware prepares the hardware module once the config is in place:
// packages (ipmitool, smartmontools), the ipmi_devintf driver and the unit
// drop-in. Failures are warnings: the service runs without the part that
// failed and the hardware tools say what is missing.
func setupHardware(p Paths, o Options) error {
	out := o.Out
	cfg, _, err := config.Load(ConfigPath(p))
	if err != nil {
		warn(out, "hardware", fmt.Sprintf("config not readable (%v); device access left as it is", err))
		return nil
	}
	if !cfg.AutoModules() && !slices.Contains(cfg.Modules, hardwareModule) {
		fmt.Fprintf(out, "%s%s\n", ui.Label("hardware", 9), ui.Dim("module not enabled in config.yaml, skipped"))
		return removeDropIn(p, out)
	}

	d := dropIn{}
	switch {
	case !bmcPresent():
		fmt.Fprintf(out, "%s%s\n", ui.Label("ipmi", 9), ui.Dim("no BMC on this host, skipped"))
	case !cfg.Hardware.IPMIEnabled():
		fmt.Fprintf(out, "%s%s\n", ui.Label("ipmi", 9), ui.Dim("disabled in config.yaml (hardware.ipmi: false), skipped"))
	default:
		d.IPMI = true
	}
	disks := scanDisks()
	smart := false
	switch {
	case isVirtual() || !disks.Any():
		fmt.Fprintf(out, "%s%s\n", ui.Label("smart", 9), ui.Dim("no physical disks, skipped"))
	case !cfg.Hardware.SMARTEnabled():
		fmt.Fprintf(out, "%s%s\n", ui.Label("smart", 9), ui.Dim("disabled in config.yaml (hardware.smart: false), skipped"))
	default:
		smart = true
		d.SysAdmin = cfg.Hardware.SMARTSysAdminEnabled()
		d.MegaRAID = disks.MegaRAID && d.SysAdmin
		d.Direct = len(disks.Direct) > 0
		d.NVMe = len(disks.NVMe) > 0
		if disks.MegaRAID && !d.SysAdmin {
			warn(out, "smart", "disks behind the MegaRAID/PERC controller will not be read: they need CAP_SYS_ADMIN (hardware.smart_sys_admin: false)")
		}
	}
	if d.empty() {
		return removeDropIn(p, out)
	}

	if d.IPMI {
		ensurePackage(out, o, "ipmitool", "ipmitool", "")
	}
	if smart {
		ensurePackage(out, o, "smartctl", "smartmontools", "the package also enables smartd, which checks the disks every 30 minutes and mails root about problems")
	}
	if d.IPMI && !ipmiRegistered() {
		loadIPMIDriver(p, out)
	}

	if err := os.MkdirAll(filepath.Dir(p.DropIn), 0o755); err != nil {
		return err
	}
	if err := writeAtomic(p.DropIn, []byte(d.render()), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s%s %s\n", ui.Label("drop-in", 9), p.DropIn, ui.Green("written")+ui.Dim(" ("+d.grants()+")"))
	return nil
}

// ensurePackage installs pkg when command is missing, unless --no-packages.
func ensurePackage(out io.Writer, o Options, command, pkg, note string) {
	switch _, err := lookPath(command); {
	case err == nil:
		fmt.Fprintf(out, "%s%s %s\n", ui.Label("package", 9), pkg, ui.Dim("present"))
	case o.NoPackages:
		warn(out, "package", pkg+" not installed (--no-packages): install it for the hardware tools, then restart omnibusmcp")
	default:
		fmt.Fprintf(out, "%s%s %s\n", ui.Label("package", 9), pkg, ui.Dim("installing..."))
		if err := installPackages(pkg); err != nil {
			warn(out, "package", fmt.Sprintf("%v; install %s yourself (after apt-get update, if the package is not found) and restart omnibusmcp", err, pkg))
			return
		}
		msg := ui.Green("installed")
		if note != "" {
			msg += ui.Dim(" (" + note + ")")
		}
		fmt.Fprintf(out, "%s%s %s\n", ui.Label("package", 9), pkg, msg)
	}
}

// loadIPMIDriver loads ipmi_devintf, which creates /dev/ipmi0, and keeps it
// loaded at boot.
func loadIPMIDriver(p Paths, out io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if b, err := runCommand(ctx, nil, "modprobe", "ipmi_devintf"); err != nil {
		warn(out, "ipmi", fmt.Sprintf("modprobe ipmi_devintf: %v: %s", err, lastLines(b, 2)))
		return
	}
	if !ipmiRegistered() {
		warn(out, "ipmi", "ipmi_devintf loaded, but no IPMI interface registered: the BMC is not reachable from the OS (BMC/BIOS setting or the ipmi_si driver; see dmesg)")
		return
	}
	if err := os.MkdirAll(filepath.Dir(p.ModulesLoad), 0o755); err != nil {
		warn(out, "ipmi", fmt.Sprintf("driver loaded, but not kept at boot: %v", err))
		return
	}
	if err := writeAtomic(p.ModulesLoad, []byte("# Added by \"omnibusmcp install\": creates /dev/ipmi0 for the hardware module.\nipmi_devintf\n"), 0o644); err != nil {
		warn(out, "ipmi", fmt.Sprintf("driver loaded, but not kept at boot: %v", err))
		return
	}
	fmt.Fprintf(out, "%s%s %s\n", ui.Label("ipmi", 9), "ipmi_devintf", ui.Green("loaded")+ui.Dim(" (kept at boot: "+p.ModulesLoad+")"))
}

// removeDropIn takes IPMI access away from the service.
func removeDropIn(p Paths, out io.Writer) error {
	if _, err := os.Stat(p.DropIn); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := removeReport(out, p.DropIn, os.Remove); err != nil {
		return err
	}
	os.Remove(filepath.Dir(p.DropIn)) // only when empty
	return nil
}

// installPackages installs distribution packages without prompts and
// without recommended extras (Debian's ipmitool recommends openipmi, which
// adds a service; smartmontools recommends a mail client).
func installPackages(pkgs ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var (
		name string
		args []string
		env  []string
	)
	switch {
	case has("apt-get"):
		name, args = "apt-get", []string{"install", "-y", "--no-install-recommends", "-o", "DPkg::Lock::Timeout=120"}
		env = []string{"DEBIAN_FRONTEND=noninteractive"}
	case has("dnf"):
		name, args = "dnf", []string{"install", "-y", "--setopt=install_weak_deps=False"}
	case has("zypper"):
		name, args = "zypper", []string{"--non-interactive", "install", "--no-recommends"}
	default:
		return errors.New("no supported package manager (apt-get, dnf, zypper)")
	}
	b, err := runCommand(ctx, env, name, append(args, pkgs...)...)
	if err != nil {
		return fmt.Errorf("%s install %s: %v: %s", name, strings.Join(pkgs, " "), err, lastLines(b, 3))
	}
	return nil
}

func has(name string) bool {
	_, err := lookPath(name)
	return err == nil
}

// lastLines returns the last n non-empty lines of command output, joined.
func lastLines(b []byte, n int) string {
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " / ")
}

func warn(out io.Writer, label, msg string) {
	fmt.Fprintf(out, "%s%s %s\n", ui.Label(label, 9), ui.Yellow("warning:"), msg)
}
