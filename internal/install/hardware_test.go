package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
)

// fakeHost replaces the host probes: a BMC, installed commands and the
// commands run.
type fakeHost struct {
	bmc, registered bool
	virtual         bool
	disks           hwdetect.Disks
	installed       map[string]bool
	ran             []string
	fail            map[string]error
	modprobeLoads   bool // modprobe ipmi_devintf registers the interface
}

func (h *fakeHost) install(t *testing.T) {
	old := []any{bmcPresent, ipmiRegistered, lookPath, runCommand, isVirtual, scanDisks}
	t.Cleanup(func() {
		bmcPresent, ipmiRegistered = old[0].(func() bool), old[1].(func() bool)
		lookPath = old[2].(func(string) (string, error))
		runCommand = old[3].(func(context.Context, []string, string, ...string) ([]byte, error))
		isVirtual, scanDisks = old[4].(func() bool), old[5].(func() hwdetect.Disks)
	})
	isVirtual = func() bool { return h.virtual }
	scanDisks = func() hwdetect.Disks { return h.disks }
	bmcPresent = func() bool { return h.bmc }
	ipmiRegistered = func() bool { return h.registered }
	lookPath = func(name string) (string, error) {
		if h.installed[name] {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	runCommand = func(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
		line := strings.TrimSpace(strings.Join(env, " ") + " " + name + " " + strings.Join(args, " "))
		h.ran = append(h.ran, line)
		if err := h.fail[name]; err != nil {
			return []byte("E: Unable to locate package ipmitool\n"), err
		}
		if name == "modprobe" && h.modprobeLoads {
			h.registered = true
		}
		return nil, nil
	}
}

func installedConfig(t *testing.T, p Paths, body string) {
	t.Helper()
	if err := os.MkdirAll(p.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ConfigPath(p), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetupHardwareInstallsAndGrants(t *testing.T) {
	p := testPaths(t)
	installedConfig(t, p, "modules: [auto]\n")
	h := &fakeHost{bmc: true, installed: map[string]bool{"apt-get": true}, modprobeLoads: true}
	h.install(t)
	var out bytes.Buffer
	if err := setupHardware(p, Options{Out: &out}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends -o DPkg::Lock::Timeout=120 ipmitool",
		"modprobe ipmi_devintf",
	}
	if !slices.Equal(h.ran, want) {
		t.Errorf("ran %q, want %q", h.ran, want)
	}
	drop, err := os.ReadFile(p.DropIn)
	if err != nil || !strings.Contains(string(drop), "BindPaths=-/dev/ipmi0\n") || !strings.Contains(string(drop), "DeviceAllow=/dev/ipmi0 rw\n") {
		t.Errorf("drop-in (%v):\n%s", err, drop)
	}
	if b, err := os.ReadFile(p.ModulesLoad); err != nil || !strings.Contains(string(b), "\nipmi_devintf\n") {
		t.Errorf("modules-load (%v): %s", err, b)
	}
	if !strings.Contains(out.String(), "ipmitool") || strings.Contains(out.String(), "warning") {
		t.Errorf("output:\n%s", out.String())
	}

	// Second run: everything in place, nothing to run.
	h.ran, h.installed["ipmitool"] = nil, true
	out.Reset()
	if err := setupHardware(p, Options{Out: &out}); err != nil || len(h.ran) != 0 {
		t.Errorf("rerun ran %q (%v)", h.ran, err)
	}
}

func TestSetupHardwareWarnings(t *testing.T) {
	p := testPaths(t)
	installedConfig(t, p, "modules: [linux, hardware]\n")
	h := &fakeHost{bmc: true, registered: true, installed: map[string]bool{"apt-get": true},
		fail: map[string]error{"apt-get": errors.New("exit status 100")}}
	h.install(t)
	var out bytes.Buffer
	if err := setupHardware(p, Options{Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "warning:") || !strings.Contains(out.String(), "Unable to locate package") {
		t.Errorf("failed package install not reported:\n%s", out.String())
	}
	// The device is granted anyway: ipmitool may be installed later.
	if _, err := os.Stat(p.DropIn); err != nil {
		t.Errorf("drop-in: %v", err)
	}
	if _, err := os.Stat(p.ModulesLoad); err == nil {
		t.Error("modules-load written though the driver was loaded already")
	}

	h.ran = nil
	out.Reset()
	if err := setupHardware(p, Options{Out: &out, NoPackages: true}); err != nil || len(h.ran) != 0 || !strings.Contains(out.String(), "--no-packages") {
		t.Errorf("--no-packages ran %q (%v):\n%s", h.ran, err, out.String())
	}
}

func TestSetupHardwareRemovesAccess(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		bmc  bool
	}{
		"ipmi off":       {"hardware:\n  ipmi: false\n", true},
		"module not set": {"modules: [linux, containers]\n", true},
		"no BMC":         {"modules: [auto]\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPaths(t)
			installedConfig(t, p, c.body)
			os.MkdirAll(filepath.Dir(p.DropIn), 0o755)
			os.WriteFile(p.DropIn, []byte(dropIn{IPMI: true}.render()), 0o644)
			h := &fakeHost{bmc: c.bmc, installed: map[string]bool{"apt-get": true}}
			h.install(t)
			var out bytes.Buffer
			if err := setupHardware(p, Options{Out: &out}); err != nil {
				t.Fatal(err)
			}
			if len(h.ran) != 0 {
				t.Errorf("ran %q", h.ran)
			}
			if _, err := os.Stat(filepath.Dir(p.DropIn)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("drop-in directory kept: %v\n%s", err, out.String())
			}
		})
	}
}

func TestRenderedConfigHardware(t *testing.T) {
	p := testPaths(t)
	data, err := RenderConfig(Options{}, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "hardware:\n  ipmi: auto\n") {
		t.Errorf("no hardware section:\n%s", data)
	}
	installedConfig(t, p, string(data))
	cfg, _, err := config.Load(ConfigPath(p))
	if err != nil || !cfg.Hardware.IPMIEnabled() {
		t.Errorf("rendered config: %v %+v", err, cfg.Hardware)
	}
}

func TestSetupHardwareSMART(t *testing.T) {
	megaraid := hwdetect.Disks{MegaRAID: true, RAIDVolumes: map[string][]string{"megaraid_sas": {"sda"}}}
	direct := hwdetect.Disks{Direct: []string{"sda", "sdb"}, NVMe: []string{"nvme0"}}
	for name, c := range map[string]struct {
		config  string
		virtual bool
		disks   hwdetect.Disks
		want    []string // lines in the drop-in
		absent  []string
		pkg     bool // smartmontools installed
	}{
		"PERC": {"modules: [auto]\n", false, megaraid,
			[]string{"BindPaths=-/dev/ipmi0", "DeviceAllow=/dev/megaraid_sas_ioctl_node rw", "BindPaths=-/dev/megaraid_sas_ioctl_node", "\nCapabilityBoundingSet=" + serviceCaps + " CAP_SYS_ADMIN\n"},
			[]string{"PrivateDevices=no", "block-sd", "CAP_SYS_RAWIO"}, true},
		"direct and NVMe": {"modules: [auto]\n", false, direct,
			[]string{"PrivateDevices=no", "DevicePolicy=closed", "DeviceAllow=block-sd r", "DeviceAllow=char-nvme r", "\nCapabilityBoundingSet=" + serviceCaps + " CAP_SYS_RAWIO CAP_SYS_ADMIN\n"},
			[]string{"megaraid"}, true},
		"no sys_admin": {"hardware:\n  smart_sys_admin: false\n", false, hwdetect.Disks{MegaRAID: true, Direct: []string{"sdb"}, NVMe: []string{"nvme0"}},
			[]string{"DeviceAllow=block-sd r", "\nCapabilityBoundingSet=" + serviceCaps + " CAP_SYS_RAWIO\n", "DeviceAllow=char-nvme r", "identity only"},
			[]string{"CAP_SYS_ADMIN", "megaraid"}, true},
		"SMART off": {"hardware:\n  smart: false\n", false, direct,
			[]string{"DeviceAllow=/dev/ipmi0 rw"}, []string{"PrivateDevices=no", "block-sd", "nvme", "CAP_"}, false},
		"virtual": {"modules: [auto]\n", true, direct,
			[]string{"DeviceAllow=/dev/ipmi0 rw"}, []string{"PrivateDevices=no", "block-sd", "CAP_"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPaths(t)
			installedConfig(t, p, c.config)
			h := &fakeHost{bmc: true, registered: true, virtual: c.virtual, disks: c.disks, installed: map[string]bool{"apt-get": true, "ipmitool": true}}
			h.install(t)
			var out bytes.Buffer
			if err := setupHardware(p, Options{Out: &out}); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(p.DropIn)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !strings.Contains(string(b), w) {
					t.Errorf("drop-in lacks %q:\n%s", w, b)
				}
			}
			for _, a := range c.absent {
				if strings.Contains(string(b), a) {
					t.Errorf("drop-in has %q:\n%s", a, b)
				}
			}
			installed := slices.ContainsFunc(h.ran, func(s string) bool { return strings.HasSuffix(s, " smartmontools") })
			if installed != c.pkg {
				t.Errorf("smartmontools installed %v, want %v (ran %q)", installed, c.pkg, h.ran)
			}
			if c.pkg && !strings.Contains(out.String(), "smartd") {
				t.Errorf("no smartd note:\n%s", out.String())
			}
		})
	}
}
