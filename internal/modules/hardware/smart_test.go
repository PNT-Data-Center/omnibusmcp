package hardware

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// testdata/smart holds smartctl 7.4 JSON of disks behind Dell PERC
// controllers (serial numbers and WWNs replaced) and a synthetic NVMe disk.
const smartDir = "testdata/smart"

// fakeSmartctl answers smartctl from fixtures; replace overrides a device
// ("megaraid,36" or "/dev/nvme0") with other JSON and exit status.
type fakeSmartctl struct {
	t       *testing.T
	replace map[string]fixture
	calls   int
}

type fixture struct {
	json string
	exit int
}

var smartFixtures = map[string]fixture{
	"/dev/sda":    {"raid-volume.json", 2},
	"megaraid,36": {"hgst-sata-hdd.json", 68},
	"megaraid,2":  {"samsung-sata-ssd.json", 4},
	"megaraid,0":  {"sandisk-sas-ssd.json", 4},
	"nvme":        {"nvme-synthetic.json", 0},
}

func (f *fakeSmartctl) run(_ context.Context, _ *registry.Env, _ time.Duration, args []string) (string, int, error) {
	f.calls++
	if strings.Join(args, " ") == "--scan -j" {
		return read(f.t, smartDir, "scan.json"), 0, nil
	}
	if len(args) < 5 || args[0] != "-j" || args[1] != "-x" || args[2] != "-n" || args[3] != "standby" {
		f.t.Errorf("unexpected smartctl %q", args)
		return "", 0, errors.New("unexpected")
	}
	key := args[len(args)-1]
	if len(args) == 7 && args[4] == "-d" {
		key = args[5]
	}
	fx, ok := f.replace[key]
	if !ok {
		fx, ok = smartFixtures[key]
	}
	if !ok {
		f.t.Errorf("no fixture for %q", args)
		return "", 0, errors.New("no fixture")
	}
	if strings.HasPrefix(fx.json, "{") {
		return fx.json, fx.exit, nil
	}
	return read(f.t, smartDir, fx.json), fx.exit, nil
}

// setupSmart installs the fake smartctl and a capability set; sysAdmin
// says whether the process has CAP_SYS_ADMIN.
func setupSmart(t *testing.T, replace map[string]fixture, sysAdmin bool) (*Module, *registry.Env, *fakeSmartctl) {
	t.Helper()
	f := &fakeSmartctl{t: t, replace: replace}
	old, oldStatus := runSmartctl, procStatus
	runSmartctl = f.run
	procStatus = filepath.Join(t.TempDir(), "status")
	capBnd := "000001ffffffffff"
	if !sysAdmin {
		capBnd = "0000000000000000"
	}
	os.WriteFile(procStatus, []byte("Name:\tomnibusmcp\nCapBnd:\t"+capBnd+"\n"), 0o644)
	smartCache = nil
	t.Cleanup(func() {
		runSmartctl, procStatus = old, oldStatus
		smartCache = nil
	})
	m := &Module{}
	m.once.Do(func() {})
	m.s = site{SmartEnabled: true, SysAdmin: true, SmartTool: true,
		Disks: hwdetect.Disks{MegaRAID: true, NVMe: []string{"nvme0"}, RAIDVolumes: map[string][]string{"megaraid_sas": {"sda"}}}}
	return m, &registry.Env{Cfg: config.Default()}, f
}

func diskByID(t *testing.T, set *diskSet, id string) *disk {
	t.Helper()
	for _, d := range set.disks {
		if d.ID == id {
			return d
		}
	}
	t.Fatalf("no disk %s in %s", id, diskIDs(set))
	return nil
}

func TestReadDisks(t *testing.T) {
	_, env, f := setupSmart(t, nil, true)
	set, err := readDisks(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if got := diskIDs(set); got != "nvme0, megaraid,2, megaraid,0, megaraid,36" {
		t.Errorf("disks %q", got)
	}
	if strings.Join(set.volumes, ",") != "sda" || set.version != "7.4" {
		t.Errorf("volumes %q, version %q", set.volumes, set.version)
	}

	hdd := diskByID(t, set, "megaraid,36")
	if hdd.Model != "HGST HUH721010ALE600" || hdd.Serial == "" || hdd.kind() != "HDD SATA" || hdd.Hours != 62784 ||
		hdd.Temp != 27 || hdd.TempLimit != 60 || hdd.ErrorLog != 7 || hdd.Wear != -1 || verdict(hdd) != "PASSED" {
		t.Errorf("HDD: %+v", hdd)
	}
	st, probs, notes := hdd.evaluate()
	if st != registry.OK || len(probs) != 0 || !strings.Contains(strings.Join(notes, ";"), "UDMA CRC errors: 7 (usually a cable") {
		t.Errorf("HDD rated %s %q %q", st, probs, notes)
	}

	ssd := diskByID(t, set, "megaraid,2")
	if ssd.kind() != "SSD SATA" || ssd.Wear != 6 || ssd.TempLimit != 70 {
		t.Errorf("SATA SSD: kind %s wear %d limit %d", ssd.kind(), ssd.Wear, ssd.TempLimit)
	}
	sas := diskByID(t, set, "megaraid,0")
	if sas.kind() != "SSD SAS" || sas.Wear != 1 || sas.Hours != 55422 || sas.Temp != 31 || sas.TempLimit != 60 || !strings.Contains(sas.SelfTest, "Background long: Completed") {
		t.Errorf("SAS SSD: %+v", sas)
	}
	if st, p, _ := sas.evaluate(); st != registry.OK || len(p) != 0 {
		t.Errorf("SAS SSD rated %s %q", st, p)
	}
	nvme := diskByID(t, set, "nvme0")
	if st, p, n := nvme.evaluate(); st != registry.Warn || strings.Join(p, ";") != "endurance used 92%" || !strings.Contains(strings.Join(n, ";"), "NVMe error log entries (often harmless: rejected admin commands): 3") {
		t.Errorf("NVMe rated %s %q %q", st, p, n)
	}

	// A second reading within the lifetime runs nothing.
	n := f.calls
	if _, err := readDisks(context.Background(), env); err != nil || f.calls != n {
		t.Errorf("cached reading ran smartctl %d times (%v)", f.calls-n, err)
	}
}

// patch changes a fixture's JSON.
func patch(t *testing.T, name string, exit int, change func(map[string]any)) fixture {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(read(t, smartDir, name)), &m); err != nil {
		t.Fatal(err)
	}
	change(m)
	b, _ := json.Marshal(m)
	return fixture{string(b), exit}
}

func attr(m map[string]any, id int) map[string]any {
	for _, a := range m["ata_smart_attributes"].(map[string]any)["table"].([]any) {
		if a := a.(map[string]any); int(a["id"].(float64)) == id {
			return a
		}
	}
	return nil
}

func TestDiskProblems(t *testing.T) {
	cases := map[string]struct {
		key  string
		fx   fixture
		want registry.Status
		text string
	}{
		"failed verdict": {"megaraid,36", patch(t, "hgst-sata-hdd.json", 76, func(m map[string]any) {
			m["smart_status"] = map[string]any{"passed": false}
		}), registry.Crit, "SMART overall health: FAILED"},
		"reallocated": {"megaraid,36", patch(t, "hgst-sata-hdd.json", 68, func(m map[string]any) {
			attr(m, 5)["raw"] = map[string]any{"value": 8, "string": "8"}
		}), registry.Warn, "reallocated sectors: 8"},
		"pending": {"megaraid,36", patch(t, "hgst-sata-hdd.json", 68, func(m map[string]any) {
			attr(m, 197)["raw"] = map[string]any{"value": 2, "string": "2"}
		}), registry.Warn, "pending sectors: 2"},
		"failing attribute": {"megaraid,36", patch(t, "hgst-sata-hdd.json", 84, func(m map[string]any) {
			a := attr(m, 5)
			a["value"], a["when_failed"] = 3, "now"
		}), registry.Crit, "attribute failing now: Reallocated_Sector_Ct (value 3, threshold 5)"},
		"hot": {"megaraid,36", patch(t, "hgst-sata-hdd.json", 68, func(m map[string]any) {
			m["temperature"].(map[string]any)["current"] = 63
		}), registry.Warn, "temperature 63 °C above limit 60 °C"},
		"self-test failed": {"megaraid,36", patch(t, "hgst-sata-hdd.json", 196, func(m map[string]any) {
			m["ata_smart_self_test_log"] = map[string]any{"extended": map[string]any{"count": 1, "table": []any{map[string]any{
				"type": map[string]any{"string": "Extended offline"}, "status": map[string]any{"value": 121, "string": "Completed: read failure", "passed": false}, "lifetime_hours": 62000}}}}
		}), registry.Warn, "last self-test failed: Extended offline: Completed: read failure at 62000 h"},
		"SSD worn out": {"megaraid,2", patch(t, "samsung-sata-ssd.json", 4, func(m map[string]any) {
			for _, p := range m["ata_device_statistics"].(map[string]any)["pages"].([]any) {
				for _, e := range p.(map[string]any)["table"].([]any) {
					if e := e.(map[string]any); e["name"] == "Percentage Used Endurance Indicator" {
						e["value"] = 97
					}
				}
			}
		}), registry.Warn, "endurance used 97%"},
		"SAS grown defects": {"megaraid,0", patch(t, "sandisk-sas-ssd.json", 4, func(m map[string]any) {
			m["scsi_grown_defect_list"] = 3
		}), registry.Warn, "grown defects: 3"},
		"NVMe critical warning": {"nvme", patch(t, "nvme-synthetic.json", 0, func(m map[string]any) {
			l := m["nvme_smart_health_information_log"].(map[string]any)
			l["critical_warning"], l["available_spare"] = 5, 4
		}), registry.Crit, "NVMe critical warning 0x05: available spare below threshold, reliability degraded"},
		"NVMe media errors": {"nvme", patch(t, "nvme-synthetic.json", 0, func(m map[string]any) {
			l := m["nvme_smart_health_information_log"].(map[string]any)
			l["media_errors"], l["percentage_used"] = 2, 10
		}), registry.Warn, "media errors: 2"},
		"denied": {"megaraid,36", fixture{"megaraid-denied.json", 2}, registry.Warn, "not read: Smartctl open device: /dev/bus/7 [megaraid_disk_36] failed: cannot open /dev/megaraid_sas_ioctl_node"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, env, _ := setupSmart(t, map[string]fixture{c.key: c.fx}, true)
			set, err := readDisks(context.Background(), env)
			if err != nil {
				t.Fatal(err)
			}
			id := c.key
			if id == "nvme" {
				id = "nvme0"
			}
			st, probs, _ := diskByID(t, set, id).evaluate()
			if st != c.want || !strings.Contains(strings.Join(probs, "; "), c.text) {
				t.Errorf("rated %s %q, want %s with %q", st, probs, c.want, c.text)
			}
		})
	}
}

func TestStandbyDisk(t *testing.T) {
	standby := `{"smartctl": {"exit_status": 2, "messages": [{"string": "Device is in STANDBY mode, exit(2)", "severity": "information"}]},
		"device": {"name": "/dev/bus/7", "type": "sat+megaraid,36", "protocol": "ATA"}}`
	_, env, _ := setupSmart(t, map[string]fixture{"megaraid,36": {standby, 2}}, true)
	set, _ := readDisks(context.Background(), env)
	d := diskByID(t, set, "megaraid,36")
	if st, p, n := d.evaluate(); !d.Standby || st != registry.OK || len(p) != 0 || n[0] != "in standby, not woken up" {
		t.Errorf("standby: %v %s %q %q", d.Standby, st, p, n)
	}
}

func TestDisksTools(t *testing.T) {
	m, env, _ := setupSmart(t, nil, true)
	out, err := m.disksTool(context.Background(), env, disksInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"4 disks (smartctl 7.4), 3 of them behind a MegaRAID/PERC controller; RAID volumes skipped (not physical disks): sda",
		"WARN nvme0 (Example NVMe SSD 1.92TB): endurance used 92%",
		"megaraid,36: UDMA CRC errors: 7",
		"DISK  ",
		"megaraid,36  HGST HUH721010ALE600",
		"10.0 TB", "HDD SATA", "PASSED", "27 °C", "62784",
		"SSD SAS",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("hardware_disks lacks %q:\n%s", want, out)
		}
	}
	out, _ = m.disksTool(context.Background(), env, disksInput{State: "problems"})
	if strings.Contains(out, "megaraid,0  ") || !strings.Contains(out, "nvme0  ") {
		t.Errorf("problems only:\n%s", out)
	}
	if _, err := m.disksTool(context.Background(), env, disksInput{State: "bad"}); err == nil {
		t.Error("state bad accepted")
	}

	out, err = m.diskTool(context.Background(), env, diskInput{Disk: "megaraid,36"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Disk megaraid,36: HGST HUH721010ALE600", "Device: /dev/bus/7 -d megaraid,36",
		"UDMA_CRC_Error_Count", "ATA error log: 7 errors", "ICRC", "Self-tests: none logged"} {
		if !strings.Contains(out, want) {
			t.Errorf("hardware_disk lacks %q:\n%s", want, out)
		}
	}
	set, _ := readDisks(context.Background(), env)
	serial := diskByID(t, set, "megaraid,0").Serial
	if out, err := m.diskTool(context.Background(), env, diskInput{Disk: serial}); err != nil || !strings.Contains(out, "SanDisk LT0800MO") || !strings.Contains(out, "Background long: Completed") {
		t.Errorf("by serial (%v):\n%s", err, out)
	}
	if out, err := m.diskTool(context.Background(), env, diskInput{Disk: "/dev/nvme0"}); err != nil || !strings.Contains(out, "NVMe health log: critical warning 0x00") {
		t.Errorf("nvme (%v):\n%s", err, out)
	}
	for _, bad := range []string{"", "sda", "/etc/passwd", "megaraid,99"} {
		if _, err := m.diskTool(context.Background(), env, diskInput{Disk: bad}); err == nil || !strings.Contains(err.Error(), "megaraid,36") {
			t.Errorf("disk %q: %v", bad, err)
		}
	}
}

func TestDisksHealth(t *testing.T) {
	m, env, _ := setupSmart(t, nil, true)
	var disks *registry.Check
	for _, c := range m.Health(context.Background(), env) {
		if c.Name == "bmc" {
			t.Errorf("BMC check on a host without BMC: %+v", c)
		}
		if c.Name == "disks" {
			disks = &c
		}
	}
	if disks == nil || disks.Status != registry.Warn || !strings.Contains(disks.Detail, "4 disks read, 4 SMART PASSED") ||
		!strings.Contains(disks.Detail, "nvme0 endurance used 92%") || !strings.Contains(disks.Detail, "UDMA CRC") {
		t.Errorf("disks check: %+v", disks)
	}
	out := m.overviewTool(context.Background(), env)
	if !strings.Contains(out, "BMC: none detected") || !strings.Contains(out, "Disks (SMART): 4 disks read") {
		t.Errorf("overview:\n%s", out)
	}
	if tools := m.Tools(env); len(tools) != 3 {
		t.Errorf("%d tools with SMART and no BMC, want overview and two disk tools", len(tools))
	}

	m.s.SmartTool = false
	if c := m.Health(context.Background(), env); len(c) != 1 || c[0].Status != registry.Warn || !strings.Contains(c[0].Detail, "smartctl is not installed") {
		t.Errorf("without smartctl: %+v", c)
	}
	if tools := m.Tools(env); len(tools) != 1 {
		t.Errorf("%d tools without smartctl", len(tools))
	}
	m.s.SmartTool, m.s.SmartEnabled = true, false
	if c := m.Health(context.Background(), env); len(c) != 1 || c[0].Status != registry.OK || !strings.Contains(c[0].Detail, "hardware.smart: false") {
		t.Errorf("SMART disabled: %+v", c)
	}
	m.s.Virtual = true
	if c := m.Health(context.Background(), env); len(c) != 0 {
		t.Errorf("virtual machine: %+v", c)
	}
}

func TestMegaRAIDNotRead(t *testing.T) {
	scanNoMegaraid := `{"smartctl": {"version": [7, 4]}, "devices": [{"name": "/dev/sda", "type": "scsi", "protocol": "SCSI"}]}`
	for name, c := range map[string]struct {
		sysAdmin, hasCap bool
		want             registry.Status
		text             string
	}{
		"not granted":         {true, false, registry.Warn, "rerun omnibusmcp install"},
		"disabled in config":  {false, false, registry.OK, "hardware.smart_sys_admin: false"},
		"granted, none found": {true, true, registry.Warn, "smartctl listed none"},
	} {
		t.Run(name, func(t *testing.T) {
			m, env, f := setupSmart(t, nil, c.hasCap)
			m.s.SysAdmin = c.sysAdmin
			old := runSmartctl
			runSmartctl = func(ctx context.Context, env *registry.Env, d time.Duration, args []string) (string, int, error) {
				if args[0] == "--scan" {
					return scanNoMegaraid, 0, nil
				}
				return old(ctx, env, d, args)
			}
			_ = f
			set, err := readDisks(context.Background(), env)
			if err != nil {
				t.Fatal(err)
			}
			chk := evalDisks(set, m.s, m)
			if chk.Status != c.want || !strings.Contains(chk.Detail, c.text) || !strings.Contains(chk.Detail, "MegaRAID/PERC controller is present") {
				t.Errorf("check: %+v", chk)
			}
		})
	}
}
