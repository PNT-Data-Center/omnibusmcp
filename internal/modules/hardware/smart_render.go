package hardware

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

type disksInput struct {
	State string `json:"state,omitempty" jsonschema:"all (default) or problems (disks with problems or notes)"`
}

type diskInput struct {
	Disk string `json:"disk" jsonschema:"a disk from hardware_disks: its DISK column (e.g. sda, nvme0, megaraid,36) or its serial number"`
}

// diskRow is a disk with its rating.
type diskRow struct {
	d      *disk
	status registry.Status
	probs  []string
	notes  []string
}

func rateDisks(set *diskSet) []diskRow {
	rows := make([]diskRow, 0, len(set.disks))
	for _, d := range set.disks {
		st, p, n := d.evaluate()
		rows = append(rows, diskRow{d, st, p, n})
	}
	return rows
}

// accessNotes explains disks the service could not reach; fixable is set
// when rerunning the installer would grant the missing access.
func (m *Module) accessNotes(set *diskSet, s site) (notes []string, fixable bool) {
	megaraidRead := false
	for _, d := range set.disks {
		if strings.HasPrefix(d.Type, "megaraid,") && d.Err == "" {
			megaraidRead = true
		}
	}
	if s.Disks.MegaRAID && !megaraidRead {
		why := "rerun omnibusmcp install (it grants the service CAP_SYS_ADMIN and /dev/megaraid_sas_ioctl_node) and restart omnibusmcp"
		switch {
		case !s.SysAdmin:
			why = "reading them needs CAP_SYS_ADMIN, disabled in the configuration (hardware.smart_sys_admin: false)"
		case hasCap(capSysAdmin):
			why = "smartctl listed none or could not open the controller; see hardware_disks errors"
			fixable = true
		default:
			fixable = true
		}
		notes = append(notes, "a MegaRAID/PERC controller is present, but the physical disks behind it were not read: "+why)
	}
	for drv, vols := range s.Disks.RAIDVolumes {
		if drv != "megaraid_sas" {
			notes = append(notes, fmt.Sprintf("logical volumes of a %s RAID controller (%s): the disks behind it are not supported", drv, strings.Join(vols, ", ")))
		}
	}
	denied := false
	for _, d := range set.disks {
		low := strings.ToLower(d.Err)
		if strings.Contains(low, "permission denied") || strings.Contains(low, "operation not permitted") {
			denied = true
		}
		if d.Protocol == "NVMe" && d.Err == "" && d.Spare < 0 && !hasCap(capSysAdmin) {
			notes = append(notes, d.ID+": NVMe health log not read: it needs CAP_SYS_ADMIN (hardware.smart_sys_admin)")
			fixable = fixable || s.SysAdmin
		}
	}
	if denied {
		notes = append(notes, "some disks could not be opened: rerun omnibusmcp install (it grants the service read access to the disks) and restart omnibusmcp")
		fixable = true
	}
	sort.Strings(notes)
	return notes, fixable
}

func (m *Module) disksTool(ctx context.Context, env *registry.Env, in disksInput) (string, error) {
	state := strings.ToLower(strings.TrimSpace(in.State))
	if state == "" {
		state = "all"
	}
	if state != "all" && state != "problems" {
		return "", fmt.Errorf("state %q: expected all or problems", in.State)
	}
	set, err := readDisks(ctx, env)
	if err != nil {
		return "", err
	}
	return m.renderDisks(set, m.site(env), state), nil
}

func (m *Module) renderDisks(set *diskSet, s site, state string) string {
	rows := rateDisks(set)
	var b strings.Builder
	behind := 0
	for _, r := range rows {
		if strings.HasPrefix(r.d.Type, "megaraid,") {
			behind++
		}
	}
	fmt.Fprintf(&b, "%d disks (smartctl %s)", len(rows), or(set.version, "?"))
	if behind > 0 {
		fmt.Fprintf(&b, ", %d of them behind a MegaRAID/PERC controller", behind)
	}
	if len(set.volumes) > 0 {
		fmt.Fprintf(&b, "; RAID volumes skipped (not physical disks): %s", strings.Join(set.volumes, ", "))
	}
	b.WriteString("\n")

	var probs, notes []string
	sorted := append([]diskRow(nil), rows...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].status > sorted[j].status })
	for _, r := range sorted {
		for _, p := range r.probs {
			probs = append(probs, fmt.Sprintf("  %s %s (%s): %s", r.status, r.d.ID, or(r.d.Model, "?"), p))
		}
		if len(r.notes) > 0 {
			notes = append(notes, fmt.Sprintf("  %s: %s", r.d.ID, strings.Join(r.notes, "; ")))
		}
	}
	access, _ := m.accessNotes(set, s)
	for _, n := range access {
		notes = append(notes, "  "+n)
	}
	if len(probs) == 0 {
		b.WriteString("Problems: none\n")
	} else {
		b.WriteString("Problems:\n" + strings.Join(probs, "\n") + "\n")
	}
	if len(notes) > 0 {
		b.WriteString("Notes:\n" + strings.Join(notes, "\n") + "\n")
	}

	shown := rows
	if state == "problems" {
		shown = nil
		for _, r := range rows {
			if r.status > registry.OK || len(r.notes) > 0 {
				shown = append(shown, r)
			}
		}
	}
	if len(shown) == 0 {
		return b.String()
	}
	b.WriteString("\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprint(tw, "DISK\tMODEL\tSERIAL\tSIZE\tTYPE\tSMART\tTEMP\tHOURS\tWEAR\tSTATUS\n")
	for _, r := range shown {
		d := r.d
		status := strings.ToLower(r.status.String())
		switch {
		case d.Err != "":
			status = "not read"
		case d.Standby:
			status = "standby"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, or(d.Model, "-"), or(d.Serial, "-"), size(d.Bytes),
			d.kind(), verdict(d), temp(d.Temp), hours(d.Hours), percentOr(d.Wear), status)
	}
	tw.Flush()
	return b.String()
}

func verdict(d *disk) string {
	switch {
	case d.Passed == nil:
		return "-"
	case *d.Passed:
		return "PASSED"
	}
	return "FAILED"
}

func size(n int64) string {
	switch {
	case n <= 0:
		return "-"
	case n >= 1e12:
		return fmt.Sprintf("%.1f TB", float64(n)/1e12)
	}
	return fmt.Sprintf("%.0f GB", float64(n)/1e9)
}

func temp(t int) string {
	if t < 0 {
		return "-"
	}
	return fmt.Sprintf("%d °C", t)
}

func hours(h int64) string {
	if h < 0 {
		return "-"
	}
	return fmt.Sprintf("%d", h)
}

func percentOr(p int) string {
	if p < 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", p)
}

// findDisk resolves the disk argument: an ID or a serial number.
func findDisk(set *diskSet, arg string) (*disk, error) {
	arg = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(arg), "/dev/"))
	if arg == "" {
		return nil, fmt.Errorf("disk is required: one of %s", diskIDs(set))
	}
	for _, d := range set.disks {
		if strings.EqualFold(d.ID, arg) || d.Serial != "" && strings.EqualFold(d.Serial, arg) {
			return d, nil
		}
	}
	return nil, fmt.Errorf("no disk %q: expected one of %s (or a serial number)", arg, diskIDs(set))
}

func diskIDs(set *diskSet) string {
	ids := make([]string, len(set.disks))
	for i, d := range set.disks {
		ids[i] = d.ID
	}
	return strings.Join(ids, ", ")
}

func (m *Module) diskTool(ctx context.Context, env *registry.Env, in diskInput) (string, error) {
	set, err := readDisks(ctx, env)
	if err != nil {
		return "", err
	}
	d, err := findDisk(set, in.Disk)
	if err != nil {
		return "", err
	}
	return renderDisk(d), nil
}

// renderDisk shows everything the module reads about one disk.
func renderDisk(d *disk) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Disk %s: %s, serial %s, firmware %s, %s, %s\n", d.ID, or(d.Model, "?"), or(d.Serial, "?"), or(d.Firmware, "?"), size(d.Bytes), d.kind())
	dev := d.Name
	if d.Type != "" {
		dev += " -d " + d.Type
	}
	fmt.Fprintf(&b, "Device: %s\n", dev)
	st, probs, notes := d.evaluate()
	fmt.Fprintf(&b, "Status: %s; SMART overall health %s; temperature %s", st, verdict(d), temp(d.Temp))
	if d.TempLimit > 0 {
		fmt.Fprintf(&b, " (limit %d °C)", d.TempLimit)
	}
	fmt.Fprintf(&b, "; power-on hours %s; endurance used %s\n", hours(d.Hours), percentOr(d.Wear))
	for _, p := range probs {
		fmt.Fprintf(&b, "Problem: %s\n", p)
	}
	for _, n := range notes {
		fmt.Fprintf(&b, "Note: %s\n", n)
	}
	if d.Err != "" || d.raw == nil {
		return b.String()
	}
	if d.SelfTest != "" {
		fmt.Fprintf(&b, "Last self-test: %s\n", d.SelfTest)
	}

	var j smartJSON
	_ = json.Unmarshal(d.raw, &j)
	if t := j.ATAAttributes.Table; len(t) > 0 {
		b.WriteString("\nATA attributes (value, worst, threshold: normalized, higher is better; FAILED: at or below threshold):\n")
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		fmt.Fprint(tw, "ID\tATTRIBUTE\tVALUE\tWORST\tTHRESH\tTYPE\tFAILED\tRAW\n")
		for _, a := range t {
			typ := "old-age"
			if a.Flags.Prefailure {
				typ = "pre-fail"
			}
			fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n", a.ID, a.Name, a.Value, a.Worst, a.Thresh, typ, or(a.WhenFailed, "-"), a.Raw.String)
		}
		tw.Flush()
	}
	if n := j.NVMeLog; n != nil {
		fmt.Fprintf(&b, "\nNVMe health log: critical warning 0x%02x, temperature %d °C, available spare %d%% (threshold %d%%), percentage used %d%%, media errors %d, error log entries %d, unsafe shutdowns %d, power-on hours %d\n",
			n.CriticalWarning, n.Temperature, n.AvailableSpare, n.SpareThreshold, n.PercentageUsed, n.MediaErrors, n.ErrorLogEntries, n.UnsafeShutdowns, n.PowerOnHours)
	}
	if len(d.Counters) > 0 && j.ATAAttributes.Table == nil {
		var parts []string
		for _, c := range d.Counters {
			parts = append(parts, fmt.Sprintf("%s %d", c.Name, c.Value))
		}
		fmt.Fprintf(&b, "Counters: %s\n", strings.Join(parts, ", "))
	}
	writeSelfTests(&b, d.raw, j)
	if l := j.ATAErrorLog.Extended; l != nil && l.Count > 0 {
		fmt.Fprintf(&b, "\nATA error log: %d errors since manufacture; newest:\n", l.Count)
		for i, e := range l.Table {
			if i == 5 {
				break
			}
			fmt.Fprintf(&b, "  #%d at %d h: %s\n", e.ErrorNumber, e.LifetimeHours, e.Description)
		}
	}
	return b.String()
}

// writeSelfTests lists up to five self-tests, newest first.
func writeSelfTests(b *strings.Builder, raw []byte, j smartJSON) {
	var lines []string
	st := j.ATASelfTest.Extended
	if st == nil {
		st = j.ATASelfTest.Standard
	}
	if st != nil {
		for _, t := range st.Table {
			lines = append(lines, fmt.Sprintf("%s: %s at %d h", t.Type.String, t.Status.String, t.LifetimeHours))
		}
	}
	for _, t := range j.NVMeSelfTest.Table {
		lines = append(lines, fmt.Sprintf("%s: %s at %d h", t.Code.String, t.Result.String, t.PowerOnHours))
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(raw, &all) == nil {
		for i := 0; i < 20; i++ {
			v, ok := all[fmt.Sprintf("scsi_self_test_%d", i)]
			if !ok {
				break
			}
			var t scsiSelfTest
			if json.Unmarshal(v, &t) == nil {
				lines = append(lines, fmt.Sprintf("%s: %s at %d h", t.Code.String, t.Result.String, t.PowerOnTime.Hours))
			}
		}
	}
	if len(lines) == 0 {
		b.WriteString("\nSelf-tests: none logged\n")
		return
	}
	b.WriteString("\nSelf-tests (newest first):\n")
	for i, l := range lines {
		if i == 5 {
			fmt.Fprintf(b, "  ... %d older\n", len(lines)-5)
			break
		}
		b.WriteString("  " + l + "\n")
	}
}

// writeDiskSummary is the disk line of hardware_overview.
func (m *Module) writeDiskSummary(ctx context.Context, env *registry.Env, b *strings.Builder) {
	s := m.site(env)
	if !s.hasDisks() {
		return
	}
	if !s.smartUsable() {
		fmt.Fprintf(b, "Disks (SMART): not read: %s\n", s.smartReason())
		return
	}
	set, err := readDisks(ctx, env)
	if err != nil {
		fmt.Fprintf(b, "Disks (SMART): cannot be read: %v\n", err)
		return
	}
	c := evalDisks(set, s, m)
	fmt.Fprintf(b, "Disks (SMART): %s (details: hardware_disks)\n", c.Detail)
}

// evalDisks is the "disks" health check.
func evalDisks(set *diskSet, s site, m *Module) registry.Check {
	rows := rateDisks(set)
	c := registry.Check{Name: "disks", Status: registry.OK}
	var probs, notes []string
	passed, read := 0, 0
	for _, r := range rows {
		if r.d.Err == "" && !r.d.Standby {
			read++
			if r.d.Passed != nil && *r.d.Passed {
				passed++
			}
		}
		c.Status = max(c.Status, r.status)
		for _, p := range r.probs {
			probs = append(probs, r.d.ID+" "+p)
		}
		for _, n := range r.notes {
			notes = append(notes, r.d.ID+" "+n)
		}
	}
	access, fixable := m.accessNotes(set, s)
	if fixable {
		c.Status = max(c.Status, registry.Warn)
	}
	notes = append(notes, access...)
	parts := []string{fmt.Sprintf("%d disks read, %d SMART PASSED", read, passed)}
	if len(rows) > read {
		parts[0] += fmt.Sprintf(", %d not read or asleep", len(rows)-read)
	}
	if len(probs) > 0 {
		parts = append(parts, "problems: "+limitList(probs, 5))
	} else {
		parts = append(parts, "problems: none")
	}
	if len(notes) > 0 {
		parts = append(parts, "notes: "+limitList(notes, 3))
	}
	c.Detail = strings.Join(parts, "; ")
	return c
}

func limitList(list []string, n int) string {
	if len(list) <= n {
		return strings.Join(list, "; ")
	}
	return strings.Join(list[:n], "; ") + fmt.Sprintf("; %d more", len(list)-n)
}
