package ceph

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

const tib = 1 << 30 // in KiB

// classFixture is an SSD class of three small and three large hosts with
// two OSDs each; one OSD of node7 is the fullest at 67.6%.
func classFixture() []osdRow {
	var rows []osdRow
	add := func(host, class string, size, used, topUtil float64) {
		for i := 0; i < 2; i++ {
			r := osdRow{ID: len(rows), Name: fmt.Sprintf("osd.%d", len(rows)), Host: host, Class: class, Status: "up", Reweight: 1,
				SizeKB: int64(size / 2 * tib), UsedKB: int64(used / 2 * tib), Util: 100 * used / size}
			if i == 0 && topUtil > 0 {
				r.Util = topUtil
			}
			rows = append(rows, r)
		}
	}
	add("node1", "ssd", 10.48, 6.42, 0)
	add("node2", "ssd", 10.48, 6.42, 0)
	add("node3", "ssd", 10.48, 6.41, 0)
	add("node7", "ssd", 24.45, 16.13, 67.6)
	add("node8", "ssd", 24.45, 16.09, 0)
	add("node9", "ssd", 24.45, 16.08, 0)
	return rows
}

const rulesJSON = `[{"rule_id":1,"steps":[{"op":"take","item":-2,"item_name":"default~ssd"},{"op":"chooseleaf_firstn","num":0,"type":"host"},{"op":"emit"}]},
{"rule_id":2,"steps":[{"op":"take","item":-3,"item_name":"default~hdd"},{"op":"chooseleaf_firstn","num":0,"type":"host"},{"op":"emit"}]},
{"rule_id":3,"steps":[{"op":"set_chooseleaf_tries","num":5},{"op":"take","item":-2,"item_name":"default~ssd"},{"op":"chooseleaf_indep","num":0,"type":"host"},{"op":"emit"}]},
{"rule_id":4,"steps":[{"op":"take","item":-2,"item_name":"default~ssd"},{"op":"chooseleaf_firstn","num":0,"type":"rack"},{"op":"emit"}]}]`

func near(got, want, tol float64) bool { return math.Abs(got-want) <= tol }

func TestClassHostFailure(t *testing.T) {
	rows := classFixture()
	cs := classUsages(rows)
	if len(cs) != 1 || !near(cs[0].pct(), 64.5, 0.1) || cs[0].Fullest.Host != "node7" {
		t.Fatalf("%+v", cs[0])
	}
	fs := cs[0].failures()
	if len(fs) != 6 || fs[0].Host != "node7" || !near(fs[0].Fullest, 88, 0.5) {
		t.Fatalf("%+v", fs)
	}
	for _, f := range fs {
		want := 84.1
		if f.Host <= "node3" {
			want = 71.6
		}
		if !near(f.Pct, want, 0.1) {
			t.Errorf("%s: %.2f, want %.1f", f.Host, f.Pct, want)
		}
	}
	for h, want := range map[string]float64{"node1": 61.3, "node3": 61.2, "node7": 66.0, "node8": 65.8} {
		if got := cs[0].Hosts[h].pct(); !near(got, want, 0.1) {
			t.Errorf("%s: %.2f, want %.1f", h, got, want)
		}
	}

	var rules []crushRule
	mustJSON(t, rulesJSON, &rules)
	om := osdMap{NearFullRatio: 0.85, Pools: []pool{{Name: "data", Type: 1, Size: 3, CrushRule: 1}}}
	var b strings.Builder
	renderClasses(&b, rows, om, nil, rules, nil, "")
	out := b.String()
	for _, w := range []string{"ssd: node7 lost -> class 84.1%, fullest OSD about 88.", "after: 7", "fullest OSD would exceed it", "at 3x replication", "not simulated"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, "REBUILD NOT POSSIBLE") || strings.Contains(out, "Not checked") {
		t.Errorf("%s", out)
	}
}

func TestClassPoolsAndEdges(t *testing.T) {
	rows := classFixture()[:6] // node1-3 only
	rows = append(rows,
		osdRow{Name: "osd.20", Host: "node4", Class: "hdd", Status: "up", Reweight: 1, SizeKB: 10 * tib, UsedKB: tib, Util: 10},
		osdRow{Name: "osd.21", Host: "node1", Class: "ssd", Status: "down", Reweight: 0, SizeKB: 100 * tib, UsedKB: 50 * tib, Util: 50})
	var rules []crushRule
	mustJSON(t, rulesJSON, &rules)
	om := osdMap{NearFullRatio: 0.85, Pools: []pool{
		{Name: "rep", Type: 1, Size: 3, CrushRule: 1}, {Name: "ec", Type: 3, Size: 3, CrushRule: 3},
		{Name: "two", Type: 1, Size: 2, CrushRule: 1}, {Name: "racks", Type: 1, Size: 3, CrushRule: 4}}}
	render := func(rErr error, filter string) string {
		var b strings.Builder
		renderClasses(&b, rows, om, nil, rules, rErr, filter)
		return b.String()
	}
	out := render(nil, "")
	for _, w := range []string{"hdd: node4 is the only host: REBUILD NOT POSSIBLE", "rep (size 3, 2 hosts left), ec (size 3, 2 hosts left)",
		"1 erasure pools use this class", "Not checked (failure domain other than host or osd): racks", "no other host in the class"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q:\n%s", w, out)
		}
	}
	// The OSD that is out adds neither capacity nor data.
	if strings.Contains(out, "two (size") || !strings.Contains(out, "31.4 TiB") {
		t.Errorf("%s", out)
	}
	if out := render(nil, "ssd"); strings.Contains(out, "hdd") || strings.Contains(out, "node4") {
		t.Errorf("class filter:\n%s", out)
	}
	if out := render(errors.New("denied"), ""); !strings.Contains(out, "Not checked whether enough hosts remain") {
		t.Errorf("%s", out)
	}
	// Only erasure pools: no 3x figure.
	om.Pools = om.Pools[1:2]
	if out := render(nil, "ssd"); strings.Contains(out, "at 3x replication") {
		t.Errorf("%s", out)
	}
}
