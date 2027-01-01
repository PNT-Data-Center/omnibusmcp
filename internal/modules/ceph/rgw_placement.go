package ceph

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// rgwZone is the part of "zone get" used here. The answer also holds
// system_key, an S3 key pair: do not add it.
type rgwZone struct {
	Name       string `json:"name"`
	Placements []struct {
		Key string `json:"key"`
		Val struct {
			IndexPool      string `json:"index_pool"`
			DataExtraPool  string `json:"data_extra_pool"`
			StorageClasses map[string]struct {
				DataPool    string `json:"data_pool"`
				Compression string `json:"compression_type"`
			} `json:"storage_classes"`
		} `json:"val"`
	} `json:"placement_pools"`
}

// rgwZonegroup is the part of "zonegroup get" used here. Cloud tiers in
// tier_targets hold S3 credentials: decode nothing but their type.
type rgwZonegroup struct {
	Name             string `json:"name"`
	DefaultPlacement string `json:"default_placement"`
	Placements       []struct {
		Name           string   `json:"name"`
		StorageClasses []string `json:"storage_classes"`
		Tiers          []struct {
			Key string `json:"key"`
			Val struct {
				Type string `json:"tier_type"`
			} `json:"val"`
		} `json:"tier_targets"`
	} `json:"placement_targets"`
}

const standardClass = "STANDARD"

// clusterPools is what the cluster view adds to placements.
type clusterPools struct {
	pools []pool
	rules []crushRule
	df    dfDetail
	err   error
}

func (m *Module) rgwPlacementTool(ctx context.Context, env *registry.Env, _ noInput) (string, error) {
	s := m.site(env)
	zone, at, err := adminQuery[rgwZone](ctx, env, s, cmdZone)
	if err != nil {
		return "", err
	}
	zg, _, err := adminQuery[rgwZonegroup](ctx, env, s, cmdZonegroup)
	if err != nil {
		return "", err
	}
	var c clusterPools
	if s.Cluster {
		errs := make([]error, 3)
		var wg sync.WaitGroup
		for i, f := range []func() error{
			func() error { return query(ctx, env, s, &c.pools, "osd", "pool", "ls", "detail") },
			func() error { return query(ctx, env, s, &c.rules, "osd", "crush", "rule", "dump") },
			func() error { return query(ctx, env, s, &c.df, "df", "detail") },
		} {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = f() }()
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				c.err = e
			}
		}
	} else {
		c.err = fmt.Errorf("no cluster view on this host: %s", s.LocalReason)
	}
	return renderPlacement(zone, zg, c, at), nil
}

func renderPlacement(zone rgwZone, zg rgwZonegroup, c clusterPools, at time.Time) string {
	byName := map[string]pool{}
	for _, p := range c.pools {
		byName[p.Name] = p
	}
	rules := map[int]crushRule{}
	for _, r := range c.rules {
		rules[r.ID] = r
	}
	stats := map[string]poolUsage{}
	for _, p := range c.df.Pools {
		stats[p.Name] = p.Stats
	}
	devices := func(name string) string {
		p, ok := byName[name]
		r, known := rules[p.CrushRule]
		if !ok || !known {
			return "unknown"
		}
		classes, _ := r.placement()
		var l []string
		for _, k := range sortedKeys(classes) {
			l = append(l, firstNonEmpty(k, "any"))
		}
		return firstNonEmpty(strings.Join(l, "+"), "unknown")
	}

	// Classes the zonegroup offers to clients, per placement.
	offered := map[string]map[string]bool{}
	tiers := map[string]string{}
	for _, t := range zg.Placements {
		set := map[string]bool{}
		for _, sc := range t.StorageClasses {
			set[sc] = true
		}
		if len(set) == 0 {
			set[standardClass] = true
		}
		offered[t.Name] = set
		for _, ti := range t.Tiers {
			tiers[t.Name+"\x00"+ti.Key] = firstNonEmpty(ti.Val.Type, "unknown type")
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Zone %s, zonegroup %s, default placement %s\n", cleanName(zone.Name), cleanName(zg.Name), cleanObject(firstNonEmpty(zg.DefaultPlacement, "-")))
	b.WriteString(readAt(at))
	b.WriteString("\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PLACEMENT\tSTORAGE CLASS\tDATA POOL\tDEVICES\tSTORED\tPOOL USE%\tCOMPRESSION")
	var diffs []string
	inZone := map[string]bool{}
	sharing := map[string]int{} // rows per data pool
	for _, p := range zone.Placements {
		inZone[p.Key] = true
		set, ok := offered[p.Key]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("placement %s is in the zone but not in the zonegroup: clients cannot use it", cleanName(p.Key)))
		}
		for _, sc := range sortedKeys(p.Val.StorageClasses) {
			v := p.Val.StorageClasses[sc]
			if v.DataPool != "" {
				sharing[v.DataPool]++
			}
			stored, pct := "unknown", "unknown"
			if u, ok := stats[v.DataPool]; ok {
				stored, pct = bytesHuman(u.Stored), fmt.Sprintf("%.1f", 100*u.PercentUsed)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", cleanName(p.Key), cleanName(sc), cleanName(firstNonEmpty(v.DataPool, "-")),
				devices(v.DataPool), stored, pct, cleanName(firstNonEmpty(v.Compression, "-")))
			if v.DataPool == "" && tiers[p.Key+"\x00"+sc] == "" {
				diffs = append(diffs, fmt.Sprintf("storage class %s of placement %s has no data pool in the zone", cleanName(sc), cleanName(p.Key)))
			}
			if ok && !set[sc] {
				diffs = append(diffs, fmt.Sprintf("storage class %s of placement %s is in the zone but not in the zonegroup: clients cannot use it", cleanName(sc), cleanName(p.Key)))
			}
		}
		for _, sc := range sortedKeys(set) {
			if _, ok := p.Val.StorageClasses[sc]; !ok && tiers[p.Key+"\x00"+sc] == "" {
				diffs = append(diffs, fmt.Sprintf("storage class %s of placement %s is offered by the zonegroup but has no pool in the zone", cleanName(sc), cleanName(p.Key)))
			}
		}
	}
	tw.Flush()
	for _, p := range sortedKeys(sharing) {
		if sharing[p] > 1 {
			fmt.Fprintf(&b, "Pool %s is shared by %d rows: STORED is the whole pool in each of them, do not add it up.\n", cleanName(p), sharing[p])
		}
	}
	for _, n := range sortedKeys(offered) {
		if !inZone[n] {
			diffs = append(diffs, fmt.Sprintf("placement %s is offered by the zonegroup but is not in the zone", cleanName(n)))
		}
	}

	b.WriteString("\nOther pools:\n")
	tw = tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, p := range zone.Placements {
		for _, o := range [][2]string{{"index", p.Val.IndexPool}, {"multipart metadata", p.Val.DataExtraPool}} {
			if o[1] != "" {
				fmt.Fprintf(tw, "  %s\t%s\t%s\tdevices: %s\n", cleanName(p.Key), o[0], cleanName(o[1]), devices(o[1]))
			}
		}
	}
	tw.Flush()
	for _, k := range sortedKeys(tiers) {
		pl, sc, _ := strings.Cut(k, "\x00")
		fmt.Fprintf(&b, "Remote tier: storage class %s of placement %s (%s)\n", cleanName(sc), cleanName(pl), cleanName(tiers[k]))
	}
	if c.err != nil {
		fmt.Fprintf(&b, "\nDevice classes or pool usage unknown: %v\n", c.err)
	}
	if len(diffs) == 0 {
		b.WriteString("\nZone and zonegroup agree.\n")
	} else {
		sort.Strings(diffs)
		b.WriteString("\nDifferences between zone and zonegroup:\n")
		for _, d := range diffs {
			fmt.Fprintf(&b, "  %s\n", d)
		}
	}
	b.WriteString("An object keeps the class it was written to until a lifecycle rule or the client moves it (rgw_lifecycle).\n")
	return b.String()
}
