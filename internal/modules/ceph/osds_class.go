package ceph

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
)

// crushRule is one entry of "ceph osd crush rule dump".
type crushRule struct {
	ID    int `json:"rule_id"`
	Steps []struct {
		Op       string `json:"op"`
		ItemName string `json:"item_name"` // take: "default" or "default~ssd"
		Type     string `json:"type"`      // choose...: "host", "osd", "rack"
	} `json:"steps"`
}

// placement returns the device classes the rule takes ("" is every class)
// and its failure domain, "" when the rule is not a single choose step.
func (r crushRule) placement() (classes map[string]bool, domain string) {
	classes = map[string]bool{}
	chooses := 0
	for _, st := range r.Steps {
		switch {
		case st.Op == "take":
			_, class, _ := strings.Cut(st.ItemName, "~")
			classes[class] = true
		case strings.HasPrefix(st.Op, "choose"):
			chooses++
			domain = st.Type
		}
	}
	if chooses != 1 {
		domain = ""
	}
	return classes, domain
}

const noClass = "(none)"

// usage sums OSDs that are in: an OSD that is out takes no data.
type usage struct {
	OSDs, Down, Out int
	KB, UsedKB      int64
}

func (u *usage) add(r osdRow) {
	u.OSDs++
	if r.Status != "up" {
		u.Down++
	}
	if r.Reweight == 0 {
		u.Out++
		return
	}
	u.KB += r.SizeKB
	u.UsedKB += r.UsedKB
}

func (u usage) pct() float64 {
	if u.KB <= 0 {
		return 0
	}
	return 100 * float64(u.UsedKB) / float64(u.KB)
}

// classUsage is the usage of one device class.
type classUsage struct {
	usage
	Name    string
	Hosts   map[string]*usage
	Fullest osdRow
}

// classUsages groups OSDs by device class, sorted by name.
func classUsages(rows []osdRow) []*classUsage {
	byName := map[string]*classUsage{}
	for _, r := range rows {
		c := byName[r.Class]
		if c == nil {
			c = &classUsage{Name: r.Class, Hosts: map[string]*usage{}}
			byName[r.Class] = c
		}
		c.add(r)
		h := c.Hosts[r.Host]
		if h == nil {
			h = &usage{}
			c.Hosts[r.Host] = h
		}
		h.add(r)
		if r.Reweight > 0 && (c.Fullest.Name == "" || r.Util > c.Fullest.Util) {
			c.Fullest = r
		}
	}
	var out []*classUsage
	for _, k := range sortedKeys(byName) {
		out = append(out, byName[k])
	}
	return out
}

// hostFailure estimates a class after the loss of one host.
type hostFailure struct {
	Host      string
	Possible  bool    // other hosts of the class remain
	Pct       float64 // class usage once the data is rebuilt
	Fullest   float64 // estimated usage of the fullest OSD
	RemainsKB int64
}

// failures simulates the loss of every host of the class, worst first.
func (c *classUsage) failures() []hostFailure {
	var out []hostFailure
	for _, name := range sortedKeys(c.Hosts) {
		h := c.Hosts[name]
		if name == "-" || h.KB == 0 {
			continue
		}
		f := hostFailure{Host: name, RemainsKB: c.KB - h.KB}
		if f.RemainsKB > 0 {
			f.Possible = true
			f.Pct = 100 * float64(c.UsedKB) / float64(f.RemainsKB)
			if avg := c.pct(); avg > 0 {
				f.Fullest = f.Pct * c.Fullest.Util / avg
			}
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Possible != out[j].Possible {
			return !out[i].Possible
		}
		return out[i].Pct > out[j].Pct
	})
	return out
}

// dataHosts counts hosts with OSDs in, for one class or ("") for all.
func dataHosts(classes []*classUsage, class string) int {
	hosts := map[string]bool{}
	for _, c := range classes {
		for name, h := range c.Hosts {
			if (class == "" || c.Name == class) && name != "-" && h.KB > 0 {
				hosts[name] = true
			}
		}
	}
	return len(hosts)
}

// classPools is what the pools of a class say about a host failure.
type classPools struct {
	Replicated, Erasure int
	NoRebuild           []string // pools needing more hosts than remain
	Unchecked           []string // failure domain other than host or osd
}

func poolsOfClass(class string, classes []*classUsage, pools []pool, rules []crushRule) classPools {
	byID := map[int]crushRule{}
	for _, r := range rules {
		byID[r.ID] = r
	}
	var out classPools
	for _, p := range pools {
		r, ok := byID[p.CrushRule]
		if !ok {
			out.Unchecked = append(out.Unchecked, p.Name)
			continue
		}
		takes, domain := r.placement()
		if !takes[""] && !takes[class] {
			continue
		}
		if p.Type == 3 {
			out.Erasure++
		} else {
			out.Replicated++
		}
		scope := class
		if takes[""] {
			scope = "" // the rule uses every class
		}
		switch {
		case domain == "osd":
		case domain != "host" || len(takes) > 1:
			out.Unchecked = append(out.Unchecked, p.Name)
		default:
			if left := dataHosts(classes, scope) - 1; left < p.Size {
				out.NoRebuild = append(out.NoRebuild, fmt.Sprintf("%s (size %d, %d hosts left)", p.Name, p.Size, left))
			}
		}
	}
	return out
}

// headroom words the space left below a threshold.
func headroom(kb int64) string {
	if kb < 0 {
		return "exceeded by " + bytesHuman(-kb*1024)
	}
	return bytesHuman(kb * 1024)
}

func listSome(names []string, n int) string {
	if len(names) > n {
		return strings.Join(names[:n], ", ") + fmt.Sprintf(" and %d more", len(names)-n)
	}
	return strings.Join(names, ", ")
}

// renderClasses shows usage per device class and host and what the loss of
// a host would do to each class.
func renderClasses(b *strings.Builder, rows []osdRow, om osdMap, omErr error, rules []crushRule, rulesErr error, filter string) {
	all := classUsages(rows)
	var classes []*classUsage
	for _, c := range all {
		if filter == "" || c.Name == filter {
			classes = append(classes, c)
		}
	}

	b.WriteString("\nDevice classes (OSDs that are out count in OSDS only):\n")
	tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  CLASS\tHOSTS\tOSDS\tOUT\tSIZE\tUSED\tUSE%\tFULLEST OSD")
	for _, c := range classes {
		fullest := "-"
		if c.Fullest.Name != "" {
			fullest = fmt.Sprintf("%s %.1f%% (%s)", c.Fullest.Name, c.Fullest.Util, c.Fullest.Host)
		}
		fmt.Fprintf(tw, "  %s\t%d\t%d\t%d\t%s\t%s\t%.1f\t%s\n", firstNonEmpty(c.Name, noClass), dataHosts(classes, c.Name), c.OSDs, c.Out,
			bytesHuman(c.KB*1024), bytesHuman(c.UsedKB*1024), c.pct(), fullest)
	}
	tw.Flush()

	b.WriteString("\nHosts:\n")
	tw = tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  HOST\tCLASS\tOSDS\tDOWN\tSIZE\tUSED\tUSE%\tCLASS USE% IF THIS HOST FAILS")
	type hostRow struct{ host, class, line string }
	var hosts []hostRow
	for _, c := range classes {
		after := map[string]string{}
		for _, f := range c.failures() {
			after[f.Host] = "no other host in the class"
			if f.Possible {
				after[f.Host] = fmt.Sprintf("%.1f", f.Pct)
			}
		}
		for name, h := range c.Hosts {
			class := firstNonEmpty(c.Name, noClass)
			hosts = append(hosts, hostRow{name, class, fmt.Sprintf("  %s\t%s\t%d\t%d\t%s\t%s\t%.1f\t%s", name, class, h.OSDs, h.Down,
				bytesHuman(h.KB*1024), bytesHuman(h.UsedKB*1024), h.pct(), firstNonEmpty(after[name], "-"))})
		}
	}
	sort.Slice(hosts, func(i, j int) bool {
		if hosts[i].host != hosts[j].host {
			return hosts[i].host < hosts[j].host
		}
		return hosts[i].class < hosts[j].class
	})
	for _, h := range hosts {
		fmt.Fprintln(tw, h.line)
	}
	tw.Flush()

	b.WriteString("\nIf the worst host of a class fails (estimate):\n")
	near := om.NearFullRatio
	for _, c := range classes {
		fs := c.failures()
		if len(fs) == 0 {
			continue
		}
		w := fs[0]
		fmt.Fprintf(b, "  %s: ", firstNonEmpty(c.Name, noClass))
		var cp classPools
		checked := omErr == nil && rulesErr == nil
		if checked {
			cp = poolsOfClass(c.Name, all, om.Pools, rules)
		}
		net := func(kb int64) string {
			if kb <= 0 || (checked && cp.Replicated == 0) {
				return ""
			}
			return fmt.Sprintf(" raw, %s of data at 3x replication", bytesHuman(kb*1024/3))
		}
		now := int64(near*float64(c.KB)) - c.UsedKB
		if !w.Possible {
			fmt.Fprintf(b, "%s is the only host: REBUILD NOT POSSIBLE\n", w.Host)
			fmt.Fprintf(b, "    below nearfull (%.0f%%) now: %s%s\n", 100*near, headroom(now), net(now))
		} else {
			left := int64(near*float64(w.RemainsKB)) - c.UsedKB
			fmt.Fprintf(b, "%s lost -> class %.1f%%, fullest OSD about %.1f%%\n", w.Host, w.Pct, w.Fullest)
			fmt.Fprintf(b, "    below nearfull (%.0f%%) now: %s%s; after: %s%s\n", 100*near, headroom(now), net(now), headroom(left), net(left))
			switch {
			case w.Pct >= 100:
				b.WriteString("    WARNING: the data would not fit on the remaining hosts\n")
			case w.Fullest >= 100*near && left > 0:
				b.WriteString("    WARNING: the class average stays below nearfull, but the fullest OSD would exceed it; the threshold applies to single OSDs\n")
			case w.Fullest >= 100*near:
				b.WriteString("    WARNING: nearfull would be exceeded\n")
			}
		}
		if !checked {
			b.WriteString("    Not checked whether enough hosts remain for the pool sizes (pools or CRUSH rules unavailable)\n")
		}
		if len(cp.NoRebuild) > 0 {
			fmt.Fprintf(b, "    REBUILD NOT POSSIBLE, PGs would stay degraded, for pools: %s\n", listSome(cp.NoRebuild, 10))
		}
		if len(cp.Unchecked) > 0 {
			fmt.Fprintf(b, "    Not checked (failure domain other than host or osd): %s\n", listSome(cp.Unchecked, 10))
		}
		if cp.Erasure > 0 {
			fmt.Fprintf(b, "    %d erasure pools use this class; the 3x figure does not apply to them\n", cp.Erasure)
		}
	}
	b.WriteString("  Assumes the lost data spreads over the remaining hosts of the class in proportion to their size. CRUSH rules are\n" +
		"  not simulated; with hosts of different sizes the smaller ones can fill up more.\n")
}
