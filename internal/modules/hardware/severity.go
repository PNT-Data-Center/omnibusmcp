package hardware

import (
	"fmt"
	"sort"
	"strings"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// stateRules rate the texts ipmitool prints for discrete sensor states and
// event log entries (the sensor-specific offsets of the IPMI specification:
// power supply, drive slot, memory, processor, redundancy, intrusion...).
// The first matching rule wins, so specific texts come before general ones.
// A text no rule matches is not a fault: presence, "Fully Redundant",
// "Drive Present", "Connected", log cleared...
var stateRules = []struct {
	match  string
	status registry.Status
}{
	{"fully redundant", registry.OK},
	{"insufficient resources", registry.Crit}, // Non-Redundant: Insufficient Resources
	{"redundancy lost", registry.Crit},
	{"redundancy degraded", registry.Warn},
	{"non-redundant", registry.Warn},
	// Threshold events: "Upper Critical going high", "Lower Non-critical going low".
	{"non-recoverable", registry.Crit},
	{"non-critical", registry.Warn},
	{"critical going", registry.Crit},
	{"transition to critical", registry.Crit},
	{"failure detected", registry.Crit}, // power supply, power unit
	{"predictive failure", registry.Warn},
	{"drive fault", registry.Crit},
	{"in failed array", registry.Crit},
	{"in critical array", registry.Warn},
	{"rebuild", registry.Warn}, // in progress or aborted
	{"ac lost", registry.Warn}, // one supply lost its input; redundancy decides the impact
	{"out-of-range", registry.Warn},
	{"config error", registry.Warn},
	{"configuration error", registry.Warn},
	{"uncorrectable", registry.Crit}, // ECC, machine check, bus errors
	{"correctable", registry.Warn},   // correctable ECC, logging limit reached
	{"ierr", registry.Crit},
	{"thermal trip", registry.Crit},
	{"critical overtemperature", registry.Crit},
	{"fatal", registry.Crit},
	{"bist failure", registry.Crit},
	{"hang in post", registry.Crit},
	{"scrub failed", registry.Warn},
	{"device disabled", registry.Warn},
	{"throttled", registry.Warn},
	{"intrusion", registry.Warn},
	{"failure", registry.Warn},
	{"failed", registry.Warn},
}

// rateText rates one state or event text of a sensor of type typ.
func rateText(typ, text string) registry.Status {
	low := strings.ToLower(text)
	// Battery states are bare words ("Low", "Failed").
	if strings.EqualFold(typ, "Battery") && (low == "low" || low == "failed") {
		return registry.Warn
	}
	for _, r := range stateRules {
		if strings.Contains(low, r.match) {
			return r.status
		}
	}
	return registry.OK
}

// rateThreshold rates the status of a threshold sensor: "ok", "nc"/"cr"/"nr"
// in the short form, "Upper Critical"... in the long one.
func rateThreshold(status string) registry.Status {
	low := strings.ToLower(strings.TrimSpace(status))
	switch {
	case low == "" || low == "ok" || low == "ns" || low == "not available":
		return registry.OK
	case strings.Contains(low, "non-recoverable") || low == "nr" || low == "lnr" || low == "unr":
		return registry.Crit
	case strings.Contains(low, "non-critical") || low == "nc" || low == "lnc" || low == "unc":
		return registry.Warn
	case strings.Contains(low, "critical") || low == "cr" || low == "lcr" || low == "ucr":
		return registry.Crit
	}
	return registry.OK
}

// digitalFault names the "State Asserted"/"State Deasserted" sensors (Dell
// power-good and error lines: "PS1 PG FAIL", "VCORE PG") whose asserted
// state is a fault; their normal state is "State Deasserted".
func digitalFault(name string) bool {
	low := " " + strings.ToLower(name) + " "
	for _, w := range []string{"fail", " err", "fault", " pg "} {
		if strings.Contains(low, w) {
			return true
		}
	}
	return false
}

// rate returns the severity of a sensor and the states behind it.
func (s sensor) rate() (registry.Status, string) {
	if !s.available() {
		return registry.OK, ""
	}
	if s.Threshold {
		return rateThreshold(s.Status), s.Status
	}
	worst, why := registry.OK, []string{}
	for _, st := range s.States {
		r := rateText(s.Type, st)
		if strings.EqualFold(st, "State Asserted") && digitalFault(s.Name) {
			r = registry.Warn
		}
		if r > registry.OK {
			why = append(why, st)
		}
		if r > worst {
			worst = r
		}
	}
	return worst, strings.Join(why, ", ")
}

// problem is a sensor outside its thresholds or in a fault state.
type problem struct {
	s      sensor
	status registry.Status
	why    string
}

// problems returns the sensors that need attention, worst first.
func problems(list []sensor) []problem {
	var out []problem
	for _, s := range list {
		if st, why := s.rate(); st > registry.OK {
			out = append(out, problem{s, st, why})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].status > out[j].status })
	return out
}

// describe is a one-line description of a problem for health details.
func (p problem) describe() string {
	if p.s.Threshold {
		return fmt.Sprintf("%s %s (%s)", label(p.s), reading(p.s), p.why)
	}
	return fmt.Sprintf("%s: %s", label(p.s), p.why)
}

// rateEvent rates an event log entry; an entry reporting that a condition
// went away (Deasserted) is a recovery, not a fault.
func rateEvent(e selEntry) registry.Status {
	if !e.Asserted {
		return registry.OK
	}
	return rateText(sensorTypeOf(e.Sensor), e.Event)
}

// sensorTypeOf guesses the sensor type from the sensor column of the event
// log, which is "<type> <name>" ("Battery ROMB Battery").
func sensorTypeOf(s string) string {
	if strings.HasPrefix(s, "Battery") {
		return "Battery"
	}
	return ""
}
