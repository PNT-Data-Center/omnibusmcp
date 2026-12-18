package hardware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// Disk health comes from smartctl (smartmontools): "smartctl --scan" finds
// the disks, including the physical disks behind a MegaRAID/PERC controller
// ("-d megaraid,N"), and "smartctl -j -x -n standby" reads each one. Sleeping
// disks are not woken and no self-test is ever started. SMART changes
// slowly, so one reading of all disks is shared for smartTTL.
const (
	smartTTL       = 5 * time.Minute
	smartTimeout   = 30 * time.Second
	smartScanLimit = 20 * time.Second
	maxSmartBytes  = 4 << 20
	smartParallel  = 4
)

var (
	smartLock  = make(chan struct{}, 1)
	smartCache *diskSet

	// runSmartctl executes smartctl and returns its JSON output and exit
	// status; tests replace it. smartctl reports findings in the exit status
	// bits, so a non-zero status is not an error here.
	runSmartctl = func(ctx context.Context, env *registry.Env, timeout time.Duration, args []string) (string, int, error) {
		r := env.Exec.RunDataTimeout(ctx, timeout, maxSmartBytes, "smartctl", args...)
		switch {
		case r.NotFound:
			return "", 0, errors.New("smartctl is not installed")
		case r.TimedOut:
			return "", 0, fmt.Errorf("smartctl %s did not finish within %s", strings.Join(args, " "), r.Timeout)
		case r.Truncated:
			return "", 0, fmt.Errorf("smartctl output larger than %d bytes", maxSmartBytes)
		case r.Err != nil:
			return "", 0, r.Err
		}
		return r.Stdout, r.ExitCode, nil
	}

	// procStatus holds the capability sets of this process.
	procStatus = "/proc/self/status"

	// classifySD tells from sysfs what a /dev/sdX is; tests replace it.
	classifySD = hwdetect.ClassifySD
)

// diskSet is one reading of all disks.
type diskSet struct {
	at      time.Time
	version string // smartctl version
	disks   []*disk
	volumes []string // RAID logical volumes (not physical disks), not read
}

// disk is the health of one physical disk.
type disk struct {
	ID       string // what tools show and accept: sda, nvme0, megaraid,36
	Name     string // smartctl device: /dev/sda, /dev/bus/7
	Type     string // smartctl -d argument, "" for autodetection
	Protocol string // ATA, SCSI, NVMe
	Model    string
	Serial   string
	Firmware string
	Bytes    int64
	Rotation int // rpm; 0 = solid state; -1 unknown
	SAS      bool

	Passed      *bool // SMART overall health
	Temp        int   // °C, -1 unknown
	TempLimit   int   // operating limit, 0 unknown
	Hours       int64 // power-on hours, -1 unknown
	Wear        int   // endurance used %, -1 unknown
	Counters    []counter
	FailingNow  []string // attributes at or below threshold now
	FailedPast  []string // attributes that were below threshold
	SelfTest    string   // last self-test result
	SelfTestBad bool
	ErrorLog    int // ATA error log entries / NVMe error log entries
	CritWarning int // NVMe critical warning bits
	Spare       int // NVMe available spare %, -1 unknown
	SpareMin    int

	Err     string // the disk could not be read
	Standby bool   // asleep, not woken
	raw     []byte
}

// counter is a key error counter of a disk.
type counter struct {
	Name  string
	Value int64
	Warn  bool // > 0 is a problem; otherwise only a note
	Hint  string
}

// readDisks returns the current reading, refreshing it when older than
// smartTTL. Concurrent callers share one refresh.
func readDisks(ctx context.Context, env *registry.Env) (*diskSet, error) {
	select {
	case smartLock <- struct{}{}:
		defer func() { <-smartLock }()
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the disk reading: %w", ctx.Err())
	}
	if smartCache != nil && time.Since(smartCache.at) < smartTTL {
		return smartCache, nil
	}
	set, err := scanDisks(ctx, env)
	if err != nil {
		return nil, err
	}
	if ctx.Err() == nil {
		smartCache = set
	}
	return set, nil
}

type scanJSON struct {
	Smartctl struct {
		Version []int `json:"version"`
	} `json:"smartctl"`
	Devices []struct {
		Name     string `json:"name"`
		InfoName string `json:"info_name"`
		Type     string `json:"type"`
		Protocol string `json:"protocol"`
	} `json:"devices"`
}

// scanDisks finds the disks and reads them, smartParallel at a time.
func scanDisks(ctx context.Context, env *registry.Env) (*diskSet, error) {
	out, _, err := runSmartctl(ctx, env, smartScanLimit, []string{"--scan", "-j"})
	if err != nil {
		return nil, err
	}
	var scan scanJSON
	if err := json.Unmarshal([]byte(out), &scan); err != nil {
		return nil, fmt.Errorf("smartctl --scan: unexpected output: %v", err)
	}
	set := &diskSet{at: time.Now(), version: joinInts(scan.Smartctl.Version, ".")}
	for _, d := range scan.Devices {
		dk := &disk{Name: d.Name, Type: d.Type, Protocol: d.Protocol, Rotation: -1, Temp: -1, Hours: -1, Wear: -1, Spare: -1}
		// Plain SCSI disks: let smartctl detect SATA behind libata (SAT).
		if d.Type == "scsi" && strings.HasPrefix(d.Name, "/dev/sd") {
			dk.Type = ""
		}
		set.disks = append(set.disks, dk)
	}
	assignIDs(set.disks)
	set.disks, set.volumes = sortOut(set.disks)

	sem := make(chan struct{}, smartParallel)
	var wg sync.WaitGroup
	for _, dk := range set.disks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				dk.Err = ctx.Err().Error()
				return
			}
			args := []string{"-j", "-x", "-n", "standby"}
			if dk.Type != "" {
				args = append(args, "-d", dk.Type)
			}
			out, exit, err := runSmartctl(ctx, env, smartTimeout, append(args, dk.Name))
			if err != nil {
				dk.Err = err.Error()
				return
			}
			dk.parse([]byte(out), exit)
		}()
	}
	wg.Wait()

	// RAID volumes sysfs did not reveal: smartctl refuses them and names
	// the controller.
	kept := set.disks[:0]
	for _, dk := range set.disks {
		if dk.raidVolume() {
			set.volumes = append(set.volumes, dk.ID)
			continue
		}
		kept = append(kept, dk)
	}
	set.disks = kept
	return set, nil
}

// sortOut keeps the disks worth reading. SCSI disks are classified from
// sysfs first, as the installer does: a RAID volume is not a physical disk
// (the disks behind a MegaRAID/PERC controller are read through it), and
// USB, removable or emulated disks are not read. The installer grants no
// access to them, so opening them could fail and look like a permission
// problem.
func sortOut(disks []*disk) (keep []*disk, volumes []string) {
	for _, dk := range disks {
		if strings.HasPrefix(dk.Name, "/dev/sd") && !strings.HasPrefix(dk.Type, "megaraid,") {
			switch kind, _ := classifySD(filepath.Base(dk.Name)); kind {
			case hwdetect.DiskRAIDVolume:
				volumes = append(volumes, dk.ID)
				continue
			case hwdetect.DiskIgnored:
				continue
			}
		}
		keep = append(keep, dk)
	}
	return keep, volumes
}

// assignIDs names disks: sda, nvme0, megaraid,36 (with @busN when the same
// number appears on two controllers).
func assignIDs(disks []*disk) {
	count := map[string]int{}
	for _, d := range disks {
		if strings.HasPrefix(d.Type, "megaraid,") {
			count[d.Type]++
		}
	}
	for _, d := range disks {
		switch {
		case strings.HasPrefix(d.Type, "megaraid,") && count[d.Type] > 1:
			d.ID = d.Type + "@bus" + strings.TrimPrefix(d.Name, "/dev/bus/")
		case strings.HasPrefix(d.Type, "megaraid,"):
			d.ID = d.Type
		default:
			d.ID = filepath.Base(d.Name)
		}
	}
	sort.SliceStable(disks, func(i, j int) bool { return diskLess(disks[i], disks[j]) })
}

// diskLess orders direct disks first, then disks behind controllers by
// controller and number.
func diskLess(a, b *disk) bool {
	am, bm := strings.HasPrefix(a.Type, "megaraid,"), strings.HasPrefix(b.Type, "megaraid,")
	if am != bm {
		return !am
	}
	if !am {
		return a.ID < b.ID
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	an, _ := strconv.Atoi(strings.TrimPrefix(a.Type, "megaraid,"))
	bn, _ := strconv.Atoi(strings.TrimPrefix(b.Type, "megaraid,"))
	return an < bn
}

// raidVolume reports a logical volume of a RAID controller: smartctl
// refuses it and suggests the controller's device type. A physical disk
// read through the controller (-d megaraid,N) is never one, even when its
// error message names the controller.
func (d *disk) raidVolume() bool {
	if strings.HasPrefix(d.Type, "megaraid,") {
		return false
	}
	low := strings.ToLower(d.Err)
	return strings.Contains(low, "megaraid") || strings.Contains(low, "-d cciss") || strings.Contains(low, "-d areca") || strings.Contains(low, "-d aacraid")
}

// smartJSON holds the fields of "smartctl -j -x" this module uses.
type smartJSON struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
		Messages   []struct {
			String   string `json:"string"`
			Severity string `json:"severity"`
		} `json:"messages"`
	} `json:"smartctl"`
	Device struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelFamily  string `json:"model_family"`
	ModelName    string `json:"model_name"`
	ScsiVendor   string `json:"scsi_vendor"`
	ScsiProduct  string `json:"scsi_product"`
	SerialNumber string `json:"serial_number"`
	Firmware     string `json:"firmware_version"`
	ScsiRevision string `json:"scsi_revision"`
	UserCapacity struct {
		Bytes int64 `json:"bytes"`
	} `json:"user_capacity"`
	NVMeCapacity  int64 `json:"nvme_total_capacity"`
	RotationRate  *int  `json:"rotation_rate"`
	ScsiTransport struct {
		Name string `json:"name"`
	} `json:"scsi_transport_protocol"`
	SmartStatus *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature struct {
		Current       *int `json:"current"`
		OpLimitMax    int  `json:"op_limit_max"`
		CriticalLimit int  `json:"critical_limit_max"`
		DriveTrip     int  `json:"drive_trip"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours int64 `json:"hours"`
	} `json:"power_on_time"`
	EnduranceUsed *struct {
		CurrentPercent int `json:"current_percent"`
	} `json:"endurance_used"`
	ScsiEndurance *int `json:"scsi_percentage_used_endurance_indicator"`
	ATAAttributes struct {
		Table []ataAttr `json:"table"`
	} `json:"ata_smart_attributes"`
	ATADevStats struct {
		Pages []struct {
			Name  string `json:"name"`
			Table []struct {
				Name  string `json:"name"`
				Value *int64 `json:"value"`
				Flags struct {
					Valid bool `json:"valid"`
				} `json:"flags"`
			} `json:"table"`
		} `json:"pages"`
	} `json:"ata_device_statistics"`
	ATAErrorLog struct {
		Extended *ataErrorLog `json:"extended"`
		Summary  *ataErrorLog `json:"summary"`
	} `json:"ata_smart_error_log"`
	ATASelfTest struct {
		Extended *ataSelfTestLog `json:"extended"`
		Standard *ataSelfTestLog `json:"standard"`
	} `json:"ata_smart_self_test_log"`
	NVMeLog *struct {
		CriticalWarning int   `json:"critical_warning"`
		Temperature     int   `json:"temperature"`
		AvailableSpare  int   `json:"available_spare"`
		SpareThreshold  int   `json:"available_spare_threshold"`
		PercentageUsed  int   `json:"percentage_used"`
		PowerOnHours    int64 `json:"power_on_hours"`
		UnsafeShutdowns int64 `json:"unsafe_shutdowns"`
		MediaErrors     int64 `json:"media_errors"`
		ErrorLogEntries int64 `json:"num_err_log_entries"`
	} `json:"nvme_smart_health_information_log"`
	NVMeSelfTest struct {
		Table []struct {
			Code struct {
				String string `json:"string"`
			} `json:"self_test_code"`
			Result struct {
				Value  int    `json:"value"`
				String string `json:"string"`
			} `json:"self_test_result"`
			PowerOnHours int64 `json:"power_on_hours"`
		} `json:"table"`
	} `json:"nvme_self_test_log"`
	ScsiGrownDefects *int64 `json:"scsi_grown_defect_list"`
	ScsiErrors       struct {
		Read   *scsiErrors `json:"read"`
		Write  *scsiErrors `json:"write"`
		Verify *scsiErrors `json:"verify"`
	} `json:"scsi_error_counter_log"`
	ScsiSelfTest0 *scsiSelfTest `json:"scsi_self_test_0"`
}

type ataAttr struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Value      int    `json:"value"`
	Worst      int    `json:"worst"`
	Thresh     int    `json:"thresh"`
	WhenFailed string `json:"when_failed"`
	Flags      struct {
		Prefailure bool   `json:"prefailure"`
		String     string `json:"string"`
	} `json:"flags"`
	Raw struct {
		Value  int64  `json:"value"`
		String string `json:"string"`
	} `json:"raw"`
}

type ataErrorLog struct {
	Count int `json:"count"`
	Table []struct {
		ErrorNumber   int    `json:"error_number"`
		LifetimeHours int64  `json:"lifetime_hours"`
		Description   string `json:"error_description"`
	} `json:"table"`
}

type ataSelfTestLog struct {
	Count int `json:"count"`
	Table []struct {
		Type struct {
			String string `json:"string"`
		} `json:"type"`
		Status struct {
			Value  int    `json:"value"`
			String string `json:"string"`
			Passed *bool  `json:"passed"`
		} `json:"status"`
		LifetimeHours int64 `json:"lifetime_hours"`
	} `json:"table"`
}

type scsiErrors struct {
	TotalUncorrected int64 `json:"total_uncorrected_errors"`
}

type scsiSelfTest struct {
	Code struct {
		String string `json:"string"`
	} `json:"code"`
	Result struct {
		Value  int    `json:"value"`
		String string `json:"string"`
	} `json:"result"`
	PowerOnTime struct {
		Hours int64 `json:"hours"`
	} `json:"power_on_time"`
}

// ATA attributes counted as problems when non-zero, and as notes.
var ataCounters = []struct {
	id   int
	name string
	warn bool
	hint string
}{
	{5, "reallocated sectors", true, ""},
	{197, "pending sectors", true, ""},
	{198, "offline uncorrectable", true, ""},
	{187, "reported uncorrectable", true, ""},
	{199, "UDMA CRC errors", false, "usually a cable, backplane or connector fault, not the disk"},
}

// ATA attributes whose normalized value is the remaining SSD life (%).
var ataLifeLeft = map[int]bool{177: true, 231: true, 233: true, 202: true, 169: true}

// parse fills the disk from "smartctl -j -x" output and its exit status.
func (d *disk) parse(out []byte, exit int) {
	d.raw = out
	var j smartJSON
	if err := json.Unmarshal(out, &j); err != nil {
		d.Err = fmt.Sprintf("unexpected smartctl output (exit status %d)", exit)
		return
	}
	if exit&2 != 0 {
		// The device could not be opened, or is in standby (-n standby).
		var msgs []string
		for _, m := range j.Smartctl.Messages {
			if strings.Contains(strings.ToUpper(m.String), "STANDBY") || strings.Contains(strings.ToUpper(m.String), "SLEEP") {
				d.Standby = true
			}
			msgs = append(msgs, m.String)
		}
		if !d.Standby {
			d.Err = strings.Join(msgs, "; ")
			if d.Err == "" {
				d.Err = fmt.Sprintf("smartctl could not open the device (exit status %d)", exit)
			}
		}
	}
	if j.Device.Protocol != "" {
		d.Protocol = j.Device.Protocol
	}
	d.Model = strings.TrimSpace(j.ModelName)
	if d.Model == "" {
		d.Model = strings.TrimSpace(j.ScsiVendor + " " + j.ScsiProduct)
	}
	d.Serial = j.SerialNumber
	d.Firmware = or(j.Firmware, j.ScsiRevision)
	d.Bytes = j.UserCapacity.Bytes
	if d.Bytes == 0 {
		d.Bytes = j.NVMeCapacity
	}
	if j.RotationRate != nil {
		d.Rotation = *j.RotationRate
	}
	d.SAS = strings.HasPrefix(j.ScsiTransport.Name, "SAS")
	if j.SmartStatus != nil {
		p := j.SmartStatus.Passed
		d.Passed = &p
	}
	if j.Temperature.Current != nil {
		d.Temp = *j.Temperature.Current
	}
	d.TempLimit = j.Temperature.OpLimitMax
	if d.TempLimit == 0 {
		d.TempLimit = j.Temperature.DriveTrip
	}
	if j.PowerOnTime != nil {
		d.Hours = j.PowerOnTime.Hours
	}

	// Endurance: the generic field of newer smartctl, the SCSI indicator,
	// the ATA device statistic, or the vendor's life-left attribute.
	switch {
	case j.EnduranceUsed != nil:
		d.Wear = j.EnduranceUsed.CurrentPercent
	case j.ScsiEndurance != nil:
		d.Wear = *j.ScsiEndurance
	}
	for _, p := range j.ATADevStats.Pages {
		for _, t := range p.Table {
			if t.Name == "Percentage Used Endurance Indicator" && t.Flags.Valid && t.Value != nil && d.Wear < 0 {
				d.Wear = int(*t.Value)
			}
		}
	}
	for _, a := range j.ATAAttributes.Table {
		if ataLifeLeft[a.ID] && d.Rotation == 0 && d.Wear < 0 && a.Value <= 100 {
			d.Wear = 100 - a.Value
		}
		switch a.WhenFailed {
		case "now":
			d.FailingNow = append(d.FailingNow, fmt.Sprintf("%s (value %d, threshold %d)", a.Name, a.Value, a.Thresh))
		case "past":
			d.FailedPast = append(d.FailedPast, fmt.Sprintf("%s (worst %d, threshold %d)", a.Name, a.Worst, a.Thresh))
		}
	}
	for _, c := range ataCounters {
		for _, a := range j.ATAAttributes.Table {
			if a.ID == c.id {
				d.Counters = append(d.Counters, counter{Name: c.name, Value: a.Raw.Value, Warn: c.warn, Hint: c.hint})
			}
		}
	}
	if l := j.ATAErrorLog.Extended; l != nil {
		d.ErrorLog = l.Count
	} else if l := j.ATAErrorLog.Summary; l != nil {
		d.ErrorLog = l.Count
	}
	st := j.ATASelfTest.Extended
	if st == nil {
		st = j.ATASelfTest.Standard
	}
	if st != nil && len(st.Table) > 0 {
		t := st.Table[0]
		d.SelfTest = fmt.Sprintf("%s: %s at %d h", t.Type.String, t.Status.String, t.LifetimeHours)
		// Result codes 3-8: the test found a fault (fatal, electrical,
		// servo, read, handling damage).
		code := t.Status.Value >> 4
		d.SelfTestBad = (t.Status.Passed != nil && !*t.Status.Passed) || (code >= 3 && code <= 8)
	}

	if n := j.NVMeLog; n != nil {
		d.Protocol = "NVMe"
		d.CritWarning = n.CriticalWarning
		d.Spare, d.SpareMin = n.AvailableSpare, n.SpareThreshold
		if d.Wear < 0 {
			d.Wear = n.PercentageUsed
		}
		if d.Temp < 0 {
			d.Temp = n.Temperature
		}
		if d.Hours < 0 {
			d.Hours = n.PowerOnHours
		}
		d.Counters = append(d.Counters, counter{Name: "media errors", Value: n.MediaErrors, Warn: true})
		d.ErrorLog = int(n.ErrorLogEntries)
	}
	if t := j.NVMeSelfTest.Table; len(t) > 0 {
		d.SelfTest = fmt.Sprintf("%s: %s at %d h", t[0].Code.String, t[0].Result.String, t[0].PowerOnHours)
		v := t[0].Result.Value
		d.SelfTestBad = v >= 5 && v <= 7
	}

	if j.ScsiGrownDefects != nil {
		d.Counters = append(d.Counters, counter{Name: "grown defects", Value: *j.ScsiGrownDefects, Warn: true})
	}
	var unc int64
	seen := false
	for _, e := range []*scsiErrors{j.ScsiErrors.Read, j.ScsiErrors.Write, j.ScsiErrors.Verify} {
		if e != nil {
			unc += e.TotalUncorrected
			seen = true
		}
	}
	if seen {
		d.Counters = append(d.Counters, counter{Name: "uncorrected read/write errors", Value: unc, Warn: true})
	}
	if t := j.ScsiSelfTest0; t != nil {
		d.SelfTest = fmt.Sprintf("%s: %s at %d h", t.Code.String, t.Result.String, t.PowerOnTime.Hours)
		d.SelfTestBad = t.Result.Value >= 3 && t.Result.Value <= 7
	}
}

// nvmeWarnings decodes the NVMe critical warning bits.
var nvmeWarnings = []string{"available spare below threshold", "temperature outside limits", "reliability degraded", "media read-only", "volatile memory backup failed", "persistent memory read-only"}

// evaluate rates a disk: problems change the status, notes do not.
func (d *disk) evaluate() (registry.Status, []string, []string) {
	st := registry.OK
	var probs, notes []string
	bump := func(s registry.Status, msg string) {
		probs = append(probs, msg)
		st = max(st, s)
	}
	if d.Err != "" {
		return registry.Warn, []string{"not read: " + d.Err}, nil
	}
	if d.Standby {
		return registry.OK, nil, []string{"in standby, not woken up"}
	}
	if d.Passed != nil && !*d.Passed {
		bump(registry.Crit, "SMART overall health: FAILED")
	}
	for _, a := range d.FailingNow {
		bump(registry.Crit, "attribute failing now: "+a)
	}
	for _, a := range d.FailedPast {
		bump(registry.Warn, "attribute failed in the past: "+a)
	}
	if d.CritWarning != 0 {
		var bits []string
		for i, w := range nvmeWarnings {
			if d.CritWarning&(1<<i) != 0 {
				bits = append(bits, w)
			}
		}
		bump(registry.Crit, fmt.Sprintf("NVMe critical warning 0x%02x: %s", d.CritWarning, strings.Join(bits, ", ")))
	}
	if d.Spare >= 0 && d.SpareMin > 0 && d.Spare < d.SpareMin {
		bump(registry.Crit, fmt.Sprintf("available spare %d%% below threshold %d%%", d.Spare, d.SpareMin))
	}
	for _, c := range d.Counters {
		switch {
		case c.Value <= 0:
		case c.Warn:
			bump(registry.Warn, fmt.Sprintf("%s: %d", c.Name, c.Value))
		default:
			n := fmt.Sprintf("%s: %d", c.Name, c.Value)
			if c.Hint != "" {
				n += " (" + c.Hint + ")"
			}
			notes = append(notes, n)
		}
	}
	if d.Wear >= 90 {
		bump(registry.Warn, fmt.Sprintf("endurance used %d%%", d.Wear))
	}
	if d.Temp > 0 && d.TempLimit > 0 && d.Temp > d.TempLimit {
		bump(registry.Warn, fmt.Sprintf("temperature %d °C above limit %d °C", d.Temp, d.TempLimit))
	}
	if d.SelfTestBad {
		bump(registry.Warn, "last self-test failed: "+d.SelfTest)
	}
	if d.ErrorLog > 0 {
		what := "error log entries"
		if d.Protocol == "NVMe" {
			what = "NVMe error log entries (often harmless: rejected admin commands)"
		}
		notes = append(notes, fmt.Sprintf("%s: %d", what, d.ErrorLog))
	}
	return st, probs, notes
}

// kind describes the disk: HDD SATA, SSD SAS, NVMe...
func (d *disk) kind() string {
	if d.Protocol == "NVMe" {
		return "NVMe"
	}
	media := "?"
	switch {
	case d.Rotation == 0:
		media = "SSD"
	case d.Rotation > 0:
		media = "HDD"
	}
	iface := "SATA"
	if d.Protocol == "SCSI" {
		iface = "SCSI"
		if d.SAS {
			iface = "SAS"
		}
	}
	return media + " " + iface
}

// hasCap reports whether the capability (by number) is in this process's
// bounding set: CAP_SYS_RAWIO 17, CAP_SYS_ADMIN 21.
func hasCap(bit uint) bool {
	b, err := os.ReadFile(procStatus)
	if err != nil {
		return true // unknown: do not claim it is missing
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "CapBnd:"); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			return err != nil || n&(1<<bit) != 0
		}
	}
	return true
}

const (
	capSysRawIO = 17
	capSysAdmin = 21
)

func joinInts(v []int, sep string) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, sep)
}
