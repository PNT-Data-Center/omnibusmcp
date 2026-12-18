package hardware

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// sensor classes, in display order; the type filter uses them.
var classOrder = []string{"temperature", "fan", "power", "voltage", "current", "drive", "memory", "processor", "battery", "other"}

// classOf groups a sensor by its unit, then by its type.
func classOf(s sensor) string {
	switch s.Unit {
	case "degrees C", "degrees F":
		return "temperature"
	case "RPM":
		return "fan"
	case "Volts":
		return "voltage"
	case "Amps":
		return "current"
	case "Watts":
		return "power"
	}
	switch s.Type {
	case "Temperature":
		return "temperature"
	case "Fan":
		return "fan"
	case "Voltage":
		return "voltage"
	case "Current":
		return "current"
	case "Power Supply", "Power Unit":
		return "power"
	case "Drive Slot / Bay":
		return "drive"
	case "Memory":
		return "memory"
	case "Processor":
		return "processor"
	case "Battery":
		return "battery"
	}
	return "other"
}

// matches reports whether s belongs to the type filter; "power" also takes
// the currents and voltages measured on the power supplies.
func matches(s sensor, class string) bool {
	return class == "" || classOf(s) == class || class == "power" && s.EntityName == "Power Supply"
}

// label names a sensor with its entity: names repeat ("Status", "Presence").
func label(s sensor) string {
	if s.EntityName == "" {
		return s.Name
	}
	inst := ""
	if _, i, ok := strings.Cut(s.Entity, "."); ok {
		inst = " " + i
	}
	return fmt.Sprintf("%s [%s%s]", s.Name, s.EntityName, inst)
}

var units = map[string]string{"degrees C": "°C", "degrees F": "°F", "Volts": "V", "Amps": "A", "Watts": "W", "percent": "%", "RPM": "RPM"}

// reading formats the value or the asserted states of a sensor.
func reading(s sensor) string {
	if s.HasValue {
		u := units[s.Unit]
		if u == "" {
			u = s.Unit
		}
		return strings.TrimSpace(num(s.Value) + " " + u)
	}
	if len(s.States) > 0 {
		return strings.Join(s.States, ", ")
	}
	if s.Reading == "" {
		return "-"
	}
	return s.Reading
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// thresholds formats the limits of a threshold sensor.
func thresholds(s sensor) string {
	var parts []string
	for _, k := range limitOrder {
		if v, ok := s.Limits[k]; ok {
			parts = append(parts, k+" "+num(v))
		}
	}
	return strings.Join(parts, ", ")
}

// --- hardware_overview -----------------------------------------------------

func (m *Module) overviewTool(ctx context.Context, env *registry.Env) string {
	var b strings.Builder
	server := strings.TrimSpace(dmi("sys_vendor") + " " + dmi("product_name"))
	if server == "" {
		server = "unknown model"
	}
	fmt.Fprintf(&b, "Server: %s", server)
	if v := dmi("product_serial"); v != "" {
		fmt.Fprintf(&b, ", serial number %s", v)
	}
	if v := dmi("bios_version"); v != "" {
		fmt.Fprintf(&b, ", BIOS %s", v)
		if d := dmi("bios_date"); d != "" {
			fmt.Fprintf(&b, " (%s)", d)
		}
	}
	b.WriteString("\n")
	writeMemorySummary(&b)

	s := m.site(env)
	switch {
	case !s.BMC && s.Device == "":
		b.WriteString("BMC: none detected\n")
	case !s.usable():
		fmt.Fprintf(&b, "BMC: not queried: %s\n", s.reason())
	default:
		m.writeBMC(ctx, env, &b)
	}
	m.writeDiskSummary(ctx, env, &b)
	return b.String()
}

// writeBMC is the BMC part of hardware_overview.
func (m *Module) writeBMC(ctx context.Context, env *registry.Env, b *strings.Builder) {
	mcOut, err := ipmi(ctx, env, cmdTimeout, "mc", "info")
	if err != nil {
		fmt.Fprintf(b, "BMC: does not answer: %v\n", err)
		return
	}
	mc := parseKV(mcOut)
	fmt.Fprintf(b, "BMC: %s, firmware %s, IPMI %s", or(mc["Manufacturer Name"], "unknown vendor"), or(mc["Firmware Revision"], "?"), or(mc["IPMI Version"], "?"))
	if st, err := ipmi(ctx, env, cmdTimeout, "mc", "selftest"); err == nil {
		fmt.Fprintf(b, ", self-test %s", strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(st), "Selftest:")))
	}
	b.WriteString("\n")

	if out, err := ipmi(ctx, env, cmdTimeout, "lan", "print"); err == nil {
		lan := parseKV(out)
		fmt.Fprintf(b, "BMC network: %s %s/%s, gateway %s, MAC %s, VLAN %s\n",
			strings.ToLower(strings.TrimSuffix(or(lan["IP Address Source"], "?"), " Address")), or(lan["IP Address"], "?"),
			or(lan["Subnet Mask"], "?"), or(lan["Default Gateway IP"], "?"), or(lan["MAC Address"], "?"), or(lan["802.1q VLAN ID"], "?"))
	}

	if out, err := ipmi(ctx, env, cmdTimeout, "chassis", "status"); err == nil {
		ch := parseKV(out)
		_, faults := chassisFaults(ch)
		fmt.Fprintf(b, "Chassis: power %s, power restore policy %s, intrusion %s, faults: %s",
			or(ch["System Power"], "?"), or(ch["Power Restore Policy"], "?"), or(ch["Chassis Intrusion"], "?"), or(strings.Join(faults, ", "), "none"))
		if ev := ch["Last Power Event"]; ev != "" {
			fmt.Fprintf(b, ", last power event %s", ev)
		}
		if rc, err := ipmi(ctx, env, cmdTimeout, "chassis", "restart_cause"); err == nil {
			if _, cause := splitKV(strings.TrimSpace(rc)); cause != "" {
				fmt.Fprintf(b, ", last restart cause: %s", cause)
			}
		}
		b.WriteString("\n")
	}

	if out, err := ipmi(ctx, env, cmdTimeout, "dcmi", "power", "reading"); err == nil {
		if p, ok := parseDCMI(out); ok {
			fmt.Fprintf(b, "Power draw: %d W now; over the BMC sampling period average %d W, min %d W, max %d W\n", p.Now, p.Avg, p.Min, p.Max)
		}
	}

	if list, err := readSensors(ctx, env); err != nil {
		fmt.Fprintf(b, "Sensors: cannot be read: %v\n", err)
	} else {
		writeSensorSummary(b, list)
	}

	if info, entries, err := readSEL(ctx, env, 200); err != nil {
		fmt.Fprintf(b, "Event log: cannot be read: %v\n", err)
	} else {
		recent := recentFaults(entries, time.Now())
		fmt.Fprintf(b, "Event log (SEL): %s entries, %s used, last added %s; faults in the last 24 h: %d (details: hardware_events)\n",
			or(info["Entries"], "?"), or(info["Percent Used"], "?"), or(isoTime(info["Last Add Time"]), "-"), len(recent))
	}

	if out, _ := ipmi(ctx, env, sdrTimeout, "fru", "print"); out != "" {
		var parts []string
		for _, d := range parseFRU(out) {
			name := or(d.Fields["Board Product"], d.Fields["Product Name"])
			if d.Err != "" || name == "" || strings.HasPrefix(d.Name, "Builtin FRU") {
				continue
			}
			if pn := d.Fields["Board Part Number"]; pn != "" {
				name += " (part " + pn + ")"
			}
			parts = append(parts, d.Name+": "+name)
		}
		if len(parts) > 0 {
			fmt.Fprintf(b, "FRU parts: %s\n", strings.Join(parts, "; "))
		}
	}
}

// writeSensorSummary condenses the sensors for the overview.
func writeSensorSummary(b *strings.Builder, list []sensor) {
	readable := 0
	var temps, fans []sensor
	for _, s := range list {
		if !s.available() {
			continue
		}
		readable++
		switch {
		case classOf(s) == "temperature" && s.HasValue:
			temps = append(temps, s)
		case classOf(s) == "fan" && s.HasValue:
			fans = append(fans, s)
		}
	}
	probs := problems(list)
	fmt.Fprintf(b, "Sensors: %d with a reading; problems: %s\n", readable, summarize(probs, 5))
	if len(temps) > 0 {
		hot := temps[0]
		var named []string
		for _, s := range temps {
			if s.Value > hot.Value {
				hot = s
			}
			if n := strings.ToLower(s.Name); strings.Contains(n, "inlet") || strings.Contains(n, "exhaust") || strings.Contains(n, "ambient") {
				named = append(named, s.Name+" "+reading(s))
			}
		}
		named = append(named, "highest "+reading(hot)+" ("+label(hot)+")")
		fmt.Fprintf(b, "Temperatures: %s\n", strings.Join(named, ", "))
	}
	if len(fans) > 0 {
		lo, hi := fans[0].Value, fans[0].Value
		for _, s := range fans {
			lo, hi = min(lo, s.Value), max(hi, s.Value)
		}
		rng := num(lo)
		if hi != lo {
			rng += "-" + num(hi)
		}
		fmt.Fprintf(b, "Fans: %d at %s RPM\n", len(fans), rng)
	}
	var psus []string
	for _, s := range list {
		if s.available() && classOf(s) == "power" && !s.Threshold && len(s.States) > 0 && s.EntityName == "Power Supply" {
			psus = append(psus, label(s)+": "+reading(s))
		}
	}
	for _, s := range list {
		if s.available() && classOf(s) == "power" && strings.Contains(strings.ToLower(s.Name), "redundancy") && len(s.States) > 0 {
			psus = append(psus, s.Name+": "+reading(s))
		}
	}
	if len(psus) > 0 {
		fmt.Fprintf(b, "Power supplies: %s\n", strings.Join(psus, "; "))
	}
}

// summarize lists up to max problems for a summary line.
func summarize(probs []problem, max int) string {
	if len(probs) == 0 {
		return "none"
	}
	crit, warn := 0, 0
	var parts []string
	for i, p := range probs {
		if p.status == registry.Crit {
			crit++
		} else {
			warn++
		}
		if i < max {
			parts = append(parts, p.describe())
		}
	}
	s := fmt.Sprintf("%d critical, %d warning: %s", crit, warn, strings.Join(parts, "; "))
	if len(probs) > max {
		s += fmt.Sprintf("; %d more (hardware_sensors)", len(probs)-max)
	}
	return s
}

// chassisFaults returns the worst status and the faults of "chassis status".
func chassisFaults(ch map[string]string) (registry.Status, []string) {
	worst := registry.OK
	var faults []string
	for _, f := range []struct {
		key, name string
		status    registry.Status
	}{
		{"Main Power Fault", "main power fault", registry.Crit},
		{"Power Overload", "power overload", registry.Crit},
		{"Power Control Fault", "power control fault", registry.Warn},
		{"Drive Fault", "drive fault", registry.Warn},
		{"Cooling/Fan Fault", "cooling/fan fault", registry.Warn},
	} {
		if strings.EqualFold(ch[f.key], "true") {
			faults = append(faults, f.name)
			worst = max(worst, f.status)
		}
	}
	if strings.EqualFold(ch["Chassis Intrusion"], "active") {
		faults = append(faults, "chassis intrusion")
		worst = max(worst, registry.Warn)
	}
	return worst, faults
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// --- hardware_sensors ------------------------------------------------------

type sensorsInput struct {
	Type  string `json:"type,omitempty" jsonschema:"temperature, fan, voltage, current, power, drive, memory, processor, battery, other (default: all types)"`
	State string `json:"state,omitempty" jsonschema:"all (default) or problems (outside thresholds or in a fault state)"`
}

func (m *Module) sensorsTool(ctx context.Context, env *registry.Env, in sensorsInput) (string, error) {
	class := strings.ToLower(strings.TrimSpace(in.Type))
	if class == "all" {
		class = ""
	}
	if class != "" && !contains(classOrder, class) {
		return "", fmt.Errorf("type %q: expected one of %s", in.Type, strings.Join(classOrder, ", "))
	}
	state := strings.ToLower(strings.TrimSpace(in.State))
	if state == "" {
		state = "all"
	}
	if state != "all" && state != "problems" {
		return "", fmt.Errorf("state %q: expected all or problems", in.State)
	}
	list, err := readSensors(ctx, env)
	if err != nil {
		return "", err
	}
	return renderSensors(list, class, state), nil
}

func renderSensors(list []sensor, class, state string) string {
	var shown []sensor
	absent := 0
	for _, s := range list {
		if !matches(s, class) {
			continue
		}
		if !s.available() {
			absent++
			continue
		}
		shown = append(shown, s)
	}
	var b strings.Builder
	what := "sensors"
	if class != "" {
		what = class + " sensors"
	}
	fmt.Fprintf(&b, "%d %s with a reading (%d more without one: absent or disabled hardware)\n", len(shown), what, absent)
	probs := problems(shown)
	if len(probs) == 0 {
		b.WriteString("Problems: none (all within thresholds, no fault states)\n")
	} else {
		b.WriteString("Problems:\n")
		for _, p := range probs {
			fmt.Fprintf(&b, "  %s %s\n", p.status, p.describe())
		}
	}
	if state == "problems" || len(shown) == 0 {
		return b.String()
	}
	rank := map[string]int{}
	for i, c := range classOrder {
		rank[c] = i
	}
	sort.SliceStable(shown, func(i, j int) bool { return rank[classOf(shown[i])] < rank[classOf(shown[j])] })
	b.WriteString("\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprint(tw, "SENSOR\tTYPE\tREADING\tSTATUS\tTHRESHOLDS\n")
	for _, s := range shown {
		st, _ := s.rate()
		status := strings.ToLower(st.String())
		if s.Threshold && st > registry.OK {
			status += " (" + s.Status + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", label(s), classOf(s), reading(s), status, or(thresholds(s), "-"))
	}
	tw.Flush()
	return b.String()
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// --- hardware_events -------------------------------------------------------

type eventsInput struct {
	Since    string `json:"since,omitempty" jsonschema:"only entries newer than this, e.g. 24h, 7d, 30d"`
	Problems bool   `json:"problems,omitempty" jsonschema:"only entries reporting a fault (warning or critical)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"maximum entries listed, newest first (default 50, max 500)"`
}

// selScan bounds how many of the newest entries are read when filtering.
const selScan = 1000

func (m *Module) eventsTool(ctx context.Context, env *registry.Env, in eventsInput) (string, error) {
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = 50
	case limit > 500:
		limit = 500
	}
	var since time.Duration
	if in.Since != "" {
		d, err := parseSince(in.Since)
		if err != nil {
			return "", err
		}
		since = d
	}
	n := limit
	if since > 0 || in.Problems {
		n = selScan
	}
	info, entries, err := readSEL(ctx, env, n)
	if err != nil {
		return "", err
	}
	return renderEvents(info, entries, time.Now(), since, in.Problems, limit), nil
}

// readSEL returns "sel info" and the newest n entries of "sel elist".
func readSEL(ctx context.Context, env *registry.Env, n int) (map[string]string, []selEntry, error) {
	infoOut, err := ipmi(ctx, env, cmdTimeout, "sel", "info")
	if err != nil {
		return nil, nil, err
	}
	args := []string{"sel", "elist", "last", strconv.Itoa(n)}
	if p := sdrCache(ctx, env); p != "" {
		args = append([]string{"-S", p}, args...)
	}
	out, err := ipmi(ctx, env, sdrTimeout, args...)
	if err != nil && strings.TrimSpace(out) == "" {
		if strings.Contains(err.Error(), "SEL has no entries") {
			return parseKV(infoOut), nil, nil
		}
		return nil, nil, err
	}
	return parseKV(infoOut), parseSEL(out, time.Local), nil
}

// parseSince accepts Go durations and whole days ("7d").
func parseSince(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if d, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(d); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d, nil
	}
	return 0, fmt.Errorf("since %q: expected e.g. 24h, 7d or 30d", s)
}

// recentFaults returns the fault entries of the last 24 hours.
func recentFaults(entries []selEntry, now time.Time) []selEntry {
	var out []selEntry
	for _, e := range entries {
		if !e.Time.IsZero() && now.Sub(e.Time) < 24*time.Hour && rateEvent(e) > registry.OK {
			out = append(out, e)
		}
	}
	return out
}

func renderEvents(info map[string]string, entries []selEntry, now time.Time, since time.Duration, onlyProblems bool, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Event log (SEL): %s entries, %s used, overflow %s, last added %s, last cleared %s\n",
		or(info["Entries"], "?"), or(info["Percent Used"], "?"), or(info["Overflow"], "?"), or(isoTime(info["Last Add Time"]), "-"), or(isoTime(info["Last Del Time"]), "-"))
	if pct := percent(info["Percent Used"]); pct >= 90 || strings.EqualFold(info["Overflow"], "true") {
		b.WriteString("Note: the log is (nearly) full; depending on the BMC new events are dropped or the oldest overwritten. Review and clear it in the BMC.\n")
	}
	var shown []selEntry
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if since > 0 && (e.Time.IsZero() || now.Sub(e.Time) > since) {
			continue
		}
		if onlyProblems && rateEvent(e) == registry.OK {
			continue
		}
		shown = append(shown, e)
	}
	if len(shown) == 0 {
		b.WriteString("No entries match.\n")
		return b.String()
	}
	b.WriteString("\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprint(tw, "TIME\tSEVERITY\tSENSOR\tEVENT\tDETAIL\n")
	for i, e := range shown {
		if i == limit {
			fmt.Fprintf(tw, "... %d more (raise limit or narrow since)\n", len(shown)-limit)
			break
		}
		sev := "info"
		switch r := rateEvent(e); {
		case r > registry.OK:
			sev = r.String()
		case !e.Asserted && rateText(sensorTypeOf(e.Sensor), e.Event) > registry.OK:
			sev = "recovered"
		}
		ev := e.Event
		if !e.Asserted {
			ev += " (deasserted)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.When, sev, e.Sensor, ev, or(e.Detail, "-"))
	}
	tw.Flush()
	return b.String()
}

// percent reads "37%" (-1 when unknown).
func percent(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%")))
	if err != nil {
		return -1
	}
	return n
}
