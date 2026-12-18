package hardware

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// testdata/dell-r740 holds ipmitool output of a Dell PowerEdge R740
// (iDRAC 9, ipmitool 1.8.19) with addresses and serial numbers replaced.
const r740 = "testdata/dell-r740"

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeBMC answers ipmitool commands from files in dir; overrides replace
// single files. It counts BMC calls.
type fakeBMC struct {
	t         *testing.T
	dir       string
	overrides map[string]string
	calls     atomic.Int32
	sdrCached atomic.Int32 // calls that used the SDR copy
}

func (f *fakeBMC) file(name string) string {
	if v, ok := f.overrides[name]; ok {
		return v
	}
	return read(f.t, f.dir, name)
}

func (f *fakeBMC) run(_ context.Context, _ *registry.Env, _ time.Duration, args []string) (string, error) {
	f.calls.Add(1)
	if len(args) > 1 && args[0] == "-S" {
		if _, err := os.Stat(args[1]); err != nil {
			return "", errors.New("missing SDR cache " + args[1])
		}
		f.sdrCached.Add(1)
		args = args[2:]
	}
	switch cmd := strings.Join(args, " "); {
	case cmd == "-v sdr elist":
		return f.file("sdr-verbose.txt"), nil
	case strings.HasPrefix(cmd, "sdr dump "):
		return "Dumping Sensor Data Repository to '" + args[2] + "'\n", os.WriteFile(args[2], []byte("sdr"), 0o600)
	case cmd == "sel info":
		return f.file("sel-info.txt"), nil
	case strings.HasPrefix(cmd, "sel elist last "):
		return f.file("sel-elist.txt"), nil
	case cmd == "chassis status":
		return f.file("chassis-status.txt"), nil
	case cmd == "chassis restart_cause":
		return f.file("chassis-restart-cause.txt"), nil
	case cmd == "mc info":
		return f.file("mc-info.txt"), nil
	case cmd == "mc selftest":
		return f.file("mc-selftest.txt"), nil
	case cmd == "lan print":
		return f.file("lan-print.txt"), nil
	case cmd == "fru print":
		// Some FRU devices time out: ipmitool prints the rest and exits 1.
		return f.file("fru-print.txt"), errors.New("ipmitool fru print exited with status 1")
	case cmd == "dcmi power reading":
		return f.file("dcmi-power.txt"), nil
	}
	f.t.Errorf("unexpected ipmitool %q", args)
	return "", errors.New("unexpected command")
}

// setup installs a fake BMC and DMI data and returns a module that can
// query the BMC.
func setup(t *testing.T, overrides map[string]string) (*Module, *registry.Env, *fakeBMC) {
	t.Helper()
	f := &fakeBMC{t: t, dir: r740, overrides: overrides}
	oldRun, oldDMI, oldSMBIOS := runIPMI, dmiDir, smbiosDir
	runIPMI = f.run
	dmiDir = t.TempDir()
	smbiosDir = t.TempDir() // no memory records unless a test adds them
	for name, v := range map[string]string{"sys_vendor": "Dell Inc.", "product_name": "PowerEdge R740",
		"product_serial": "SERIAL001", "bios_version": "2.21.2", "bios_date": "02/19/2024"} {
		os.WriteFile(filepath.Join(dmiDir, name), []byte(v+"\n"), 0o644)
	}
	resetCache(t)
	t.Cleanup(func() {
		runIPMI, dmiDir, smbiosDir = oldRun, oldDMI, oldSMBIOS
		resetCache(t)
	})
	m := &Module{}
	m.once.Do(func() {})
	m.s = site{BMC: true, Enabled: true, Tool: true, Device: "/dev/ipmi0", Registered: true}
	return m, &registry.Env{Cfg: config.Default()}, f
}

func resetCache(t *testing.T) {
	cacheMu.Lock()
	cache = map[string]cacheEntry{}
	cacheMu.Unlock()
	sdrMu.Lock()
	sdrDir = ""
	sdrMu.Unlock()
	t.Setenv("TMPDIR", t.TempDir())
}

func find(t *testing.T, list []sensor, name, entity string) sensor {
	t.Helper()
	for _, s := range list {
		if s.Name == name && (entity == "" || s.Entity == entity) {
			return s
		}
	}
	t.Fatalf("sensor %q (%s) not found", name, entity)
	return sensor{}
}

func TestParseSDR(t *testing.T) {
	list := parseSDR(read(t, r740, "sdr-verbose.txt"))
	if len(list) != 226 {
		t.Fatalf("got %d sensors, want 226", len(list))
	}
	inlet := find(t, list, "Inlet Temp", "")
	if !inlet.Threshold || !inlet.HasValue || inlet.Unit != "degrees C" || inlet.Status != "ok" ||
		inlet.Number == "" || inlet.EntityName != "System Board" || inlet.Limits["ucr"] == 0 || classOf(inlet) != "temperature" {
		t.Errorf("inlet: %+v", inlet)
	}
	// Typed "Current" by the BMC but measured in Watts.
	if pwr := find(t, list, "Pwr Consumption", ""); classOf(pwr) != "power" || pwr.Unit != "Watts" || !pwr.HasValue {
		t.Errorf("power consumption: %+v", pwr)
	}
	ps := find(t, list, "Status", "10.1")
	if ps.Threshold || ps.EntityName != "Power Supply" || len(ps.States) == 0 || ps.States[0] != "Presence detected" {
		t.Errorf("PS1 status: %+v", ps)
	}
	if st, why := ps.rate(); st != registry.OK {
		t.Errorf("PS1 status rated %s (%s)", st, why)
	}
	// Absent hardware has no reading and is never a problem.
	absent := 0
	for _, s := range list {
		if !s.available() {
			absent++
		}
	}
	if absent == 0 || absent == len(list) {
		t.Errorf("%d of %d sensors unavailable", absent, len(list))
	}
	if p := problems(list); len(p) != 0 {
		t.Errorf("healthy R740 has problems: %+v", p)
	}
}

func TestParseSEL(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	list := parseSEL(read(t, r740, "sel-elist.txt"), loc)
	if len(list) != 5 {
		t.Fatalf("got %d entries: %+v", len(list), list)
	}
	var lost, back int
	for _, e := range list {
		if strings.Contains(e.Event, "AC lost") {
			if e.Asserted {
				lost++
				if rateEvent(e) != registry.Warn {
					t.Errorf("AC lost rated %s", rateEvent(e))
				}
			} else {
				back++
				if rateEvent(e) != registry.OK {
					t.Errorf("deasserted AC lost rated %s", rateEvent(e))
				}
			}
			if e.Time.IsZero() || e.Time.Year() != 2026 {
				t.Errorf("time of %+v", e)
			}
		}
	}
	if lost != 2 || back != 2 {
		t.Errorf("AC lost asserted %d, deasserted %d", lost, back)
	}
	e := parseSEL("   7 | 11/26/26 | 10:00:53 CET | Temperature Inlet Temp | Upper Critical going high | Asserted | Reading 48 > Threshold 47 degrees C\n", loc)
	if len(e) != 1 || e[0].Detail != "Reading 48 > Threshold 47 degrees C" || rateEvent(e[0]) != registry.Crit {
		t.Errorf("threshold event: %+v", e)
	}
	if e[0].When != "2026-11-26 10:00:53 CET" || isoTime("Pre-Init 0000000000") != "Pre-Init 0000000000" || isoTime("") != "" {
		t.Errorf("ISO time: %q", e[0].When)
	}
	if e := parseSEL("   1 | Pre-Init  | 0000000000 | System Event #0x00 | Timestamp Clock Sync | Asserted\n", loc); len(e) != 1 || !e[0].Time.IsZero() {
		t.Errorf("pre-init entry: %+v", e)
	}
}

func TestRateText(t *testing.T) {
	for _, c := range []struct {
		typ, text string
		want      registry.Status
	}{
		{"Power Supply", "Presence detected", registry.OK},
		{"Power Supply", "Failure detected", registry.Crit},
		{"Power Supply", "Predictive failure", registry.Warn},
		{"Power Supply", "Power Supply AC lost", registry.Warn},
		{"Power Supply", "Fully Redundant", registry.OK},
		{"Power Supply", "Redundancy Lost", registry.Crit},
		{"Power Supply", "Non-Redundant: Sufficient from Redundant", registry.Warn},
		{"Power Supply", "Non-Redundant: Insufficient Resources", registry.Crit},
		{"Drive Slot / Bay", "Drive Present", registry.OK},
		{"Drive Slot / Bay", "Drive Fault", registry.Crit},
		{"Drive Slot / Bay", "In Critical Array", registry.Warn},
		{"Memory", "Correctable ECC", registry.Warn},
		{"Memory", "Uncorrectable ECC", registry.Crit},
		{"Processor", "IERR", registry.Crit},
		{"Processor", "Thermal Trip", registry.Crit},
		{"Physical Security", "General Chassis intrusion", registry.Warn},
		{"Battery", "Low", registry.Warn},
		{"Battery", "Presence Detected", registry.OK},
		{"Event Logging Disabled", "Log area reset/cleared", registry.OK},
		{"", "Upper Non-critical going high", registry.Warn},
		{"", "Lower Critical going low", registry.Crit},
		{"", "Upper Non-recoverable going high", registry.Crit},
	} {
		if got := rateText(c.typ, c.text); got != c.want {
			t.Errorf("%s %q: %s, want %s", c.typ, c.text, got, c.want)
		}
	}
	for st, want := range map[string]registry.Status{"ok": registry.OK, "nc": registry.Warn, "cr": registry.Crit,
		"nr": registry.Crit, "Upper Non-critical": registry.Warn, "Lower Critical": registry.Crit, "Not Available": registry.OK} {
		if got := rateThreshold(st); got != want {
			t.Errorf("threshold %q: %s, want %s", st, got, want)
		}
	}
	// Dell power-good lines: asserted is a fault only where the name says so.
	pg := sensor{Name: "PS1 PG FAIL", Type: "Voltage", Reading: "0h", States: []string{"State Asserted"}}
	if st, _ := pg.rate(); st != registry.Warn {
		t.Errorf("asserted PG FAIL rated %s", st)
	}
	pg.States = []string{"State Deasserted"}
	if st, _ := pg.rate(); st != registry.OK {
		t.Errorf("deasserted PG FAIL rated %s", st)
	}
}

func TestHealthHealthy(t *testing.T) {
	m, env, _ := setup(t, nil)
	checks := m.Health(context.Background(), env)
	got := map[string]registry.Check{}
	for _, c := range checks {
		if c.Module != Name {
			t.Errorf("check without module: %+v", c)
		}
		got[c.Name] = c
	}
	for _, n := range []string{"bmc", "sensors", "chassis", "events"} {
		// The SEL entries of the test data are older than 24 h.
		if c, ok := got[n]; !ok || c.Status != registry.OK {
			t.Errorf("%s: %+v", n, c)
		}
	}
	if !strings.Contains(got["bmc"].Detail, "self-test passed") || !strings.Contains(got["sensors"].Detail, "within thresholds") {
		t.Errorf("details: %+v", got)
	}
}

func TestHealthProblems(t *testing.T) {
	sdr := read(t, r740, "sdr-verbose.txt")
	// Raise the inlet temperature over its upper critical threshold.
	i := strings.Index(sdr, "Sensor ID              : Inlet Temp")
	if i < 0 {
		t.Fatal("no inlet record in test data")
	}
	rec := sdr[i:]
	end := strings.Index(rec[1:], "Sensor ID")
	rec = rec[:end+1]
	hot := regexp.MustCompile(`(?m)^ Status\s*: ok$`).ReplaceAllString(rec, " Status                : Upper Critical")
	if hot == rec {
		t.Fatal("status line not found in the inlet record")
	}
	chassis := strings.Replace(read(t, r740, "chassis-status.txt"), "Cooling/Fan Fault    : false", "Cooling/Fan Fault    : true", 1)
	m, env, _ := setup(t, map[string]string{"sdr-verbose.txt": strings.Replace(sdr, rec, hot, 1), "chassis-status.txt": chassis})
	got := map[string]registry.Check{}
	for _, c := range m.Health(context.Background(), env) {
		got[c.Name] = c
	}
	if c := got["sensors"]; c.Status != registry.Crit || !strings.Contains(c.Detail, "Inlet Temp") {
		t.Errorf("sensors: %+v", c)
	}
	if c := got["chassis"]; c.Status != registry.Warn || !strings.Contains(c.Detail, "cooling/fan fault") {
		t.Errorf("chassis: %+v", c)
	}
}

func TestEvalEvents(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	entries := parseSEL(read(t, r740, "sel-elist.txt"), loc)
	info := parseKV(read(t, r740, "sel-info.txt"))
	last := entries[len(entries)-1].Time
	if c := evalEvents(info, entries, last.Add(time.Hour)); c.Status != registry.Warn || !strings.Contains(c.Detail, "AC lost") {
		t.Errorf("within 24 h: %+v", c)
	}
	if c := evalEvents(info, entries, last.Add(48*time.Hour)); c.Status != registry.OK {
		t.Errorf("after 48 h: %+v", c)
	}
	full := map[string]string{"Entries": "1000", "Percent Used": "95%", "Overflow": "false"}
	if c := evalEvents(full, nil, last); c.Status != registry.Warn || !strings.Contains(c.Detail, "95%") {
		t.Errorf("full log: %+v", c)
	}
}

func TestOverview(t *testing.T) {
	m, env, _ := setup(t, nil)
	out := m.overviewTool(context.Background(), env)
	for _, want := range []string{
		"Server: Dell Inc. PowerEdge R740, serial number SERIAL001, BIOS 2.21.2",
		"BMC: Dell Inc., firmware 7.00, IPMI 2.0, self-test passed",
		"BMC network: static 192.0.2.10/255.255.254.0",
		"Chassis: power on", "last restart cause: chassis power control command",
		"Power draw:",
		"Sensors: ", "problems: none",
		"Temperatures: Inlet Temp", "Fans: ",
		"Event log (SEL): 5 entries",
		"FRU parts: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("overview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Builtin FRU") || strings.Contains(out, "SERIAL00") && strings.Count(out, "SERIAL00") > 1 {
		t.Errorf("overview shows FRU internals or serials:\n%s", out)
	}
}

func TestOverviewWithoutBMC(t *testing.T) {
	m, env, f := setup(t, nil)
	m.s = site{BMC: true, Enabled: true, Tool: false, Registered: true}
	out := m.overviewTool(context.Background(), env)
	if !strings.Contains(out, "PowerEdge R740") || !strings.Contains(out, "ipmitool is not installed") || f.calls.Load() != 0 {
		t.Errorf("overview without ipmitool (%d calls):\n%s", f.calls.Load(), out)
	}
	if tools := m.Tools(env); len(tools) != 1 {
		t.Errorf("%d tools without a usable BMC, want the overview only", len(tools))
	}
	c := m.Health(context.Background(), env)
	if len(c) != 1 || c[0].Status != registry.Warn || c[0].Name != "bmc" {
		t.Errorf("health without ipmitool: %+v", c)
	}
	m.s = site{BMC: true, Enabled: false}
	if c := m.Health(context.Background(), env); len(c) != 1 || c[0].Status != registry.OK || !strings.Contains(c[0].Detail, "hardware.ipmi: false") {
		t.Errorf("health with IPMI disabled: %+v", c)
	}
	m.s = site{BMC: true, Enabled: true, Tool: true, Registered: true}
	if r := m.s.reason(); !strings.Contains(r, "no access to /dev/ipmi0") {
		t.Errorf("hidden device: %s", r)
	}
	m.s = site{BMC: true, Enabled: true, Tool: true}
	if r := m.s.reason(); !strings.Contains(r, "modprobe ipmi_devintf") {
		t.Errorf("no driver: %s", r)
	}
}

func TestSensorsTool(t *testing.T) {
	m, env, _ := setup(t, nil)
	if tools := m.Tools(env); len(tools) != 3 {
		t.Fatalf("%d tools with a usable BMC", len(tools))
	}
	out, err := m.sensorsTool(context.Background(), env, sensorsInput{Type: "temperature"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Inlet Temp [System Board") || !strings.Contains(out, "°C") || strings.Contains(out, " RPM") || !strings.Contains(out, "ucr ") {
		t.Errorf("temperature sensors:\n%s", out)
	}
	out, err = m.sensorsTool(context.Background(), env, sensorsInput{Type: "power"})
	if err != nil || !strings.Contains(out, "Pwr Consumption") || !strings.Contains(out, "Presence detected") {
		t.Errorf("power sensors (%v):\n%s", err, out)
	}
	out, err = m.sensorsTool(context.Background(), env, sensorsInput{State: "problems"})
	if err != nil || !strings.Contains(out, "Problems: none") || strings.Contains(out, "SENSOR") {
		t.Errorf("problems only (%v):\n%s", err, out)
	}
	for _, in := range []sensorsInput{{Type: "disks"}, {State: "bad"}} {
		if _, err := m.sensorsTool(context.Background(), env, in); err == nil {
			t.Errorf("%+v accepted", in)
		}
	}
}

func TestEventsTool(t *testing.T) {
	m, env, _ := setup(t, nil)
	out, err := m.eventsTool(context.Background(), env, eventsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "5 entries") || !strings.Contains(out, "WARN") || !strings.Contains(out, "recovered") || !strings.Contains(out, "(deasserted)") {
		t.Errorf("events:\n%s", out)
	}
	// Newest first.
	if strings.Index(out, "Log area reset") > 0 && strings.Index(out, "AC lost") > strings.Index(out, "Log area reset") {
		t.Errorf("events not newest first:\n%s", out)
	}
	out, err = m.eventsTool(context.Background(), env, eventsInput{Problems: true, Limit: 1})
	if err != nil || strings.Count(out, "AC lost") != 1 || !strings.Contains(out, "1 more") {
		t.Errorf("problems, limit 1 (%v):\n%s", err, out)
	}
	out, err = m.eventsTool(context.Background(), env, eventsInput{Since: "1h"})
	if err != nil || !strings.Contains(out, "No entries match") {
		t.Errorf("since 1h (%v):\n%s", err, out)
	}
	if _, err := m.eventsTool(context.Background(), env, eventsInput{Since: "yesterday"}); err == nil {
		t.Error("since yesterday accepted")
	}
}

func TestCacheAndSDRCopy(t *testing.T) {
	m, env, f := setup(t, nil)
	ctx := context.Background()
	if _, err := readSensors(ctx, env); err != nil {
		t.Fatal(err)
	}
	if f.sdrCached.Load() != 1 {
		t.Errorf("sensors not read through the SDR copy (%d)", f.sdrCached.Load())
	}
	m.Health(ctx, env)
	n := f.calls.Load()
	m.Health(ctx, env)
	if extra := f.calls.Load() - n; extra != 0 {
		t.Errorf("repeated health: %d BMC calls within the cache lifetime", extra)
	}
	n = f.calls.Load()
	m.overviewTool(ctx, env)
	// Only lan print, restart_cause, dcmi and fru are new to the overview.
	if extra := f.calls.Load() - n; extra != 4 {
		t.Errorf("overview after health: %d BMC calls, want 4", extra)
	}
	// A copy the BMC rejects is dropped and the BMC is read directly.
	sdrMu.Lock()
	p := filepath.Join(sdrDir, "sdr.cache")
	sdrMu.Unlock()
	cacheMu.Lock()
	cache = map[string]cacheEntry{}
	cacheMu.Unlock()
	old := runIPMI
	runIPMI = func(ctx context.Context, env *registry.Env, d time.Duration, args []string) (string, error) {
		if args[0] == "-S" {
			return "", errors.New("SDR cache mismatch")
		}
		return old(ctx, env, d, args)
	}
	list, err := readSensors(ctx, env)
	if err != nil || len(list) != 226 {
		t.Errorf("fallback to the BMC: %d sensors, %v", len(list), err)
	}
	if _, err := os.Stat(p); err == nil {
		// Recreated by sdrCache on the next call only.
		t.Errorf("rejected SDR copy kept")
	}
}

func TestDetect(t *testing.T) {
	old := []any{hwdetect.SMBIOSEntries, hwdetect.IPMIClass, hwdetect.DeviceNodes}
	t.Cleanup(func() {
		hwdetect.SMBIOSEntries, hwdetect.IPMIClass, hwdetect.DeviceNodes = old[0].(string), old[1].(string), old[2].([]string)
	})
	dir := t.TempDir()
	hwdetect.SMBIOSEntries = filepath.Join(dir, "entries")
	hwdetect.IPMIClass = filepath.Join(dir, "ipmi")
	hwdetect.DeviceNodes = []string{filepath.Join(dir, "ipmi0")}
	m := New()
	if m.Detect(context.Background(), nil) {
		t.Error("detected without a BMC")
	}
	os.MkdirAll(filepath.Join(hwdetect.SMBIOSEntries, "38-0"), 0o755)
	if !m.Detect(context.Background(), nil) || hwdetect.Registered() {
		t.Error("SMBIOS type 38 record not detected")
	}
	os.MkdirAll(filepath.Join(hwdetect.IPMIClass, "ipmi0"), 0o755)
	if !hwdetect.Registered() || hwdetect.Device() != "" {
		t.Error("registered interface")
	}
}
