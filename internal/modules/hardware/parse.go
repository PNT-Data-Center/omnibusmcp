package hardware

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// sensor is one record of "ipmitool -v sdr elist".
type sensor struct {
	Name       string
	Number     string // sensor number, e.g. "0x38"
	Entity     string // entity id.instance, e.g. "10.1"
	EntityName string // e.g. "Power Supply"
	Type       string // sensor type, e.g. "Temperature", "Drive Slot / Bay"
	Threshold  bool   // numeric sensor with limits; otherwise discrete (states)
	Reading    string // as printed
	Value      float64
	Unit       string // "degrees C", "RPM", "Volts", "Amps", "Watts", "percent"
	HasValue   bool
	Status     string             // threshold sensors: ok, nc, cr, nr, "Not Available"...
	Limits     map[string]float64 // lnr, lcr, lnc, unc, ucr, unr
	States     []string           // discrete sensors: states currently asserted
}

// limitKeys maps the verbose threshold labels to their short names.
var limitKeys = map[string]string{
	"Lower non-recoverable": "lnr",
	"Lower critical":        "lcr",
	"Lower non-critical":    "lnc",
	"Upper non-critical":    "unc",
	"Upper critical":        "ucr",
	"Upper non-recoverable": "unr",
}

// limitOrder is the order thresholds are shown in.
var limitOrder = []string{"lnr", "lcr", "lnc", "unc", "ucr", "unr"}

var (
	readingRe = regexp.MustCompile(`^(-?[0-9]+(?:\.[0-9]+)?)\s*(?:\(\+/-\s*[0-9.]+\))?\s*(.*)$`)
	numberRe  = regexp.MustCompile(`^(.*?)\s*\((0x[0-9a-fA-F]+)\)$`)
	parenRe   = regexp.MustCompile(`^(.*?)\s*\((.*)\)$`)
)

// available reports whether the sensor has a reading: sensors of absent or
// disabled hardware print "No Reading" or "Disabled".
func (s sensor) available() bool {
	switch strings.ToLower(s.Reading) {
	case "", "no reading", "disabled", "not available":
		return false
	}
	st := strings.ToLower(s.Status)
	return st != "not available" && st != "ns"
}

// parseSDR parses "ipmitool -v sdr elist". Records start with "Sensor ID";
// list values (asserted states) continue on lines holding only "[state]".
func parseSDR(out string) []sensor {
	var (
		list    []sensor
		cur     *sensor
		lastKey string
	)
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(line, "Sensor ID") {
			list = append(list, sensor{})
			cur = &list[len(list)-1]
			_, v := splitKV(line)
			cur.Name, cur.Number = v, ""
			if m := numberRe.FindStringSubmatch(v); m != nil {
				cur.Name, cur.Number = m[1], m[2]
			}
			lastKey = ""
			continue
		}
		if cur == nil || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if lastKey == "States Asserted" {
				cur.States = append(cur.States, strings.TrimSpace(trimmed[1:len(trimmed)-1]))
			}
			continue
		}
		k, v := splitKV(trimmed)
		lastKey = k
		switch {
		case k == "Entity ID":
			cur.Entity, cur.EntityName = v, ""
			if m := parenRe.FindStringSubmatch(v); m != nil {
				cur.Entity, cur.EntityName = m[1], m[2]
			}
		case strings.HasPrefix(k, "Sensor Type"):
			cur.Threshold = strings.Contains(k, "Threshold")
			cur.Type = v
			if m := parenRe.FindStringSubmatch(v); m != nil {
				cur.Type = m[1]
			}
		case k == "Sensor Reading":
			cur.Reading = v
			if m := readingRe.FindStringSubmatch(v); m != nil && cur.Threshold {
				if f, err := strconv.ParseFloat(m[1], 64); err == nil {
					cur.Value, cur.Unit, cur.HasValue = f, strings.TrimSpace(m[2]), true
				}
			}
		case k == "Status":
			cur.Status = v
		case limitKeys[k] != "":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				if cur.Limits == nil {
					cur.Limits = map[string]float64{}
				}
				cur.Limits[limitKeys[k]] = f
			}
		}
	}
	return list
}

// splitKV splits "Key   : value" at the first colon.
func splitKV(line string) (string, string) {
	k, v, ok := strings.Cut(line, ":")
	if !ok {
		return strings.TrimSpace(line), ""
	}
	return strings.TrimSpace(k), strings.TrimSpace(v)
}

// parseKV parses "Key : Value" lines; the first occurrence of a key wins
// (continuation lines of lan print start with ":" and are skipped).
func parseKV(out string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v := splitKV(line)
		if k == "" || !strings.Contains(line, ":") {
			continue
		}
		if _, dup := m[k]; !dup {
			m[k] = v
		}
	}
	return m
}

// selEntry is one line of "ipmitool sel elist".
type selEntry struct {
	ID       string
	Time     time.Time // zero when the BMC had no clock yet ("Pre-Init")
	When     string    // date and time as printed
	Sensor   string
	Event    string
	Asserted bool // false: the condition went away (Deasserted)
	Detail   string
}

// parseSEL parses "ipmitool sel elist":
//
//	1 | 04/14/26 | 08:45:34 CEST | Power Supply Status | Power Supply AC lost | Asserted
//	7 | 11/26/26 | 10:00:53 CET | Temperature Inlet Temp | Upper Critical going high | Asserted | Reading 48 > Threshold 47 degrees C
//
// Times are printed in the host's time zone and parsed in loc.
func parseSEL(out string, loc *time.Location) []selEntry {
	var list []selEntry
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) < 5 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		// ipmitool leaves "()" after events without detail ("General
		// Chassis intrusion ()").
		e := selEntry{ID: f[0], Sensor: f[3], Event: strings.TrimSpace(strings.TrimSuffix(f[4], "()")), Asserted: true}
		e.Time = parseSELTime(f[1], f[2], loc)
		e.When = isoTime(f[1] + " " + f[2])
		rest := f[5:]
		if len(rest) > 0 {
			switch strings.ToLower(rest[0]) {
			case "asserted":
				rest = rest[1:]
			case "deasserted":
				e.Asserted = false
				rest = rest[1:]
			}
		}
		e.Detail = strings.Join(rest, " | ")
		list = append(list, e)
	}
	return list
}

// parseSELTime reads "11/26/26" or "11/26/2026" and "10:00:53 CET"; the
// zone abbreviation is dropped (ipmitool prints local time).
func parseSELTime(date, clock string, loc *time.Location) time.Time {
	if len(clock) < 8 {
		return time.Time{}
	}
	for _, layout := range []string{"01/02/06 15:04:05", "01/02/2006 15:04:05"} {
		if t, err := time.ParseInLocation(layout, date+" "+clock[:8], loc); err == nil {
			return t
		}
	}
	return time.Time{}
}

// isoTime rewrites "11/26/26 10:00:53 CET" (as ipmitool prints SEL times)
// to "2026-11-26 10:00:53 CET"; other text is returned as is.
func isoTime(s string) string {
	s = strings.TrimSpace(s)
	date, clock, ok := strings.Cut(s, " ")
	clock = strings.TrimSpace(clock)
	if !ok || len(clock) < 8 {
		return s
	}
	t := parseSELTime(date, clock, time.UTC)
	if t.IsZero() {
		return s
	}
	return strings.TrimSpace(t.Format("2006-01-02 15:04:05") + " " + strings.TrimSpace(clock[8:]))
}

// fruDevice is one block of "ipmitool fru print".
type fruDevice struct {
	Name   string
	Fields map[string]string
	Err    string // e.g. "Device not present (Timeout)"
}

var fruHeadRe = regexp.MustCompile(`^FRU Device Description\s*:\s*(.*?)\s*(?:\(ID \d+\))?$`)

// parseFRU parses "ipmitool fru print"; devices that do not answer keep
// their error line.
func parseFRU(out string) []fruDevice {
	var list []fruDevice
	for _, line := range strings.Split(out, "\n") {
		if m := fruHeadRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			list = append(list, fruDevice{Name: m[1], Fields: map[string]string{}})
			continue
		}
		if len(list) == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		d := &list[len(list)-1]
		if !strings.Contains(line, ":") {
			d.Err = strings.TrimSpace(line)
			continue
		}
		k, v := splitKV(line)
		if _, dup := d.Fields[k]; !dup {
			d.Fields[k] = v
		}
	}
	return list
}

// power is the DCMI power reading.
type power struct {
	Now, Avg, Min, Max int
	Active             bool
}

var dcmiRe = regexp.MustCompile(`(?m)^\s*(Instantaneous power reading|Minimum during sampling period|Maximum during sampling period|Average power reading over sample period):\s*(\d+)\s*Watts`)

// parseDCMI parses "ipmitool dcmi power reading"; ok is false when the
// output holds no reading (BMC without DCMI).
func parseDCMI(out string) (p power, ok bool) {
	for _, m := range dcmiRe.FindAllStringSubmatch(out, -1) {
		n, _ := strconv.Atoi(m[2])
		switch m[1] {
		case "Instantaneous power reading":
			p.Now, ok = n, true
		case "Minimum during sampling period":
			p.Min = n
		case "Maximum during sampling period":
			p.Max = n
		case "Average power reading over sample period":
			p.Avg = n
		}
	}
	p.Active = strings.Contains(out, "Power reading state is:") && strings.Contains(out, "activated") && !strings.Contains(out, "deactivated")
	return p, ok
}
