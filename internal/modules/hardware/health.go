package hardware

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// Health implements registry.Module: the BMC answers, sensors, chassis
// faults and recent faults in the event log (hosts with a BMC), and disk
// health (physical hosts with disks). A part that cannot be read gets one
// check saying why.
func (m *Module) Health(ctx context.Context, env *registry.Env) []registry.Check {
	s := m.site(env)
	var checks []registry.Check
	add := func(c registry.Check) {
		c.Module = Name
		checks = append(checks, c)
	}
	if s.BMC || s.Device != "" {
		m.ipmiHealth(ctx, env, s, add)
	}
	if s.hasDisks() {
		switch {
		case !s.SmartEnabled:
			add(registry.Check{Name: "disks", Status: registry.OK, Detail: s.smartReason()})
		case !s.SmartTool:
			add(registry.Check{Name: "disks", Status: registry.Warn, Detail: s.smartReason()})
		default:
			if set, err := readDisks(ctx, env); err != nil {
				add(registry.Check{Name: "disks", Status: registry.Unknown, Detail: err.Error()})
			} else {
				add(evalDisks(set, s, m))
			}
		}
	}
	return checks
}

func (m *Module) ipmiHealth(ctx context.Context, env *registry.Env, s site, add func(registry.Check)) {
	if !s.usable() {
		st := registry.Warn
		if !s.Enabled {
			st = registry.OK
		}
		add(registry.Check{Name: "bmc", Status: st, Detail: s.reason()})
		return
	}
	mcOut, err := ipmi(ctx, env, cmdTimeout, "mc", "info")
	if err != nil {
		add(registry.Check{Name: "bmc", Status: registry.Warn, Detail: "the BMC does not answer: " + err.Error()})
		for _, n := range []string{"sensors", "chassis", "events"} {
			add(registry.Check{Name: n, Status: registry.Unknown, Detail: "skipped: the BMC does not answer"})
		}
		return
	}
	selftest, _ := ipmi(ctx, env, cmdTimeout, "mc", "selftest")
	add(evalBMC(parseKV(mcOut), selftest))

	if list, err := readSensors(ctx, env); err != nil {
		add(registry.Check{Name: "sensors", Status: registry.Unknown, Detail: err.Error()})
	} else {
		add(evalSensors(list))
	}
	if out, err := ipmi(ctx, env, cmdTimeout, "chassis", "status"); err != nil {
		add(registry.Check{Name: "chassis", Status: registry.Unknown, Detail: err.Error()})
	} else {
		add(evalChassis(parseKV(out)))
	}
	if info, entries, err := readSEL(ctx, env, 200); err != nil {
		add(registry.Check{Name: "events", Status: registry.Unknown, Detail: err.Error()})
	} else {
		add(evalEvents(info, entries, time.Now()))
	}
}

func evalBMC(mc map[string]string, selftest string) registry.Check {
	c := registry.Check{Name: "bmc", Status: registry.OK,
		Detail: fmt.Sprintf("%s BMC, firmware %s", or(mc["Manufacturer Name"], "unknown vendor"), or(mc["Firmware Revision"], "?"))}
	st := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(selftest), "Selftest:"))
	switch {
	case st == "":
	case strings.HasPrefix(st, "passed"):
		c.Detail += ", self-test passed"
	default:
		c.Status = registry.Warn
		c.Detail += ", self-test: " + strings.Join(strings.Fields(st), " ")
	}
	return c
}

func evalSensors(list []sensor) registry.Check {
	readable := 0
	for _, s := range list {
		if s.available() {
			readable++
		}
	}
	probs := problems(list)
	if len(probs) == 0 {
		return registry.Check{Name: "sensors", Status: registry.OK,
			Detail: fmt.Sprintf("%d sensors with a reading, all within thresholds, no fault states", readable)}
	}
	return registry.Check{Name: "sensors", Status: probs[0].status, Detail: summarize(probs, 5)}
}

func evalChassis(ch map[string]string) registry.Check {
	st, faults := chassisFaults(ch)
	if len(faults) == 0 {
		return registry.Check{Name: "chassis", Status: registry.OK, Detail: "power " + or(ch["System Power"], "?") + ", no faults"}
	}
	return registry.Check{Name: "chassis", Status: st, Detail: "chassis reports: " + strings.Join(faults, ", ")}
}

func evalEvents(info map[string]string, entries []selEntry, now time.Time) registry.Check {
	c := registry.Check{Name: "events", Status: registry.OK}
	recent := recentFaults(entries, now)
	var notes []string
	if len(recent) > 0 {
		c.Status = registry.Warn
		var parts []string
		for i := len(recent) - 1; i >= 0 && len(parts) < 3; i-- {
			e := recent[i]
			parts = append(parts, fmt.Sprintf("%s %s: %s", e.When, e.Sensor, e.Event))
		}
		notes = append(notes, fmt.Sprintf("%d fault entries in the last 24 h, newest: %s (see hardware_events)", len(recent), strings.Join(parts, "; ")))
	}
	if pct := percent(info["Percent Used"]); pct >= 90 || strings.EqualFold(info["Overflow"], "true") {
		c.Status = registry.Warn
		notes = append(notes, fmt.Sprintf("event log %s used (overflow %s): new events may be lost; review and clear it in the BMC", or(info["Percent Used"], "?"), or(info["Overflow"], "?")))
	}
	if len(notes) == 0 {
		c.Detail = fmt.Sprintf("no fault entries in the last 24 h (%s entries, %s used)", or(info["Entries"], "?"), or(info["Percent Used"], "?"))
	} else {
		c.Detail = strings.Join(notes, "; ")
	}
	return c
}
