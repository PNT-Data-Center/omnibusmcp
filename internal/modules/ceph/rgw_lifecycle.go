package ceph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// lcEntry is one entry of "lc list".
type lcEntry struct {
	Bucket  string `json:"bucket"` // "tenant:bucket:marker"
	Started string `json:"started"`
	Status  string `json:"status"`
}

// lcBucket names a bucket that has lifecycle rules.
type lcBucket struct{ tenant, bucket string }

func (b lcBucket) Name() string {
	if b.tenant != "" {
		return b.tenant + "/" + b.bucket
	}
	return b.bucket
}

// parse splits the entry name; ok is false for an unknown format.
func (e lcEntry) parse() (b lcBucket, ok bool) {
	p := strings.Split(e.Bucket, ":")
	if len(p) != 3 || !nameArgRe.MatchString(p[1]) || p[0] != "" && !nameArgRe.MatchString(p[0]) {
		return b, false
	}
	return lcBucket{p[0], p[1]}, true
}

const lcTime = "Mon, 02 Jan 2006 15:04:05 MST"

func (e lcEntry) lastRun() string {
	t, err := time.Parse(lcTime, e.Started)
	switch {
	case err != nil:
		return "unknown"
	case t.Unix() == 0:
		return "not run yet"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// Ceph starts a run once a day, but 18.2 skips it when less than 24 h have
// passed since the end of the previous one. With a fixed start time that is
// every second day, so only a run older than two days is suspicious.
const (
	lcDaily = 24 * time.Hour
	lcLate  = 49 * time.Hour
)

// runAge is the time since the last run started, 0 if there was none.
func (e lcEntry) runAge(now time.Time) time.Duration {
	t, err := time.Parse(lcTime, e.Started)
	if err != nil || t.Unix() == 0 {
		return 0
	}
	return now.Sub(t)
}

// lcAgeNote explains runs older than a day; late and skipped count buckets.
func lcAgeNote(late, skipped int) string {
	var s string
	if late > 0 {
		s += fmt.Sprintf("LATE: in %d bucket(s) the last run started more than 2 days ago. Check that a gateway with lifecycle enabled is running and its log.\n", late)
	}
	if skipped > 0 {
		s += fmt.Sprintf("In %d bucket(s) the last run started more than 24 h ago. Ceph 18.2 often skips every second daily run, because it wants more than 24 h since the end of the previous one; rules may act up to a day later than set.\n", skipped)
	}
	return s
}

// lcWhen is a rule's condition: days, or a date.
type lcWhen struct {
	Days         string `json:"days"`
	Date         string `json:"date"`
	StorageClass string `json:"storage_class"`
}

func (w lcWhen) set() bool { return w.Days != "" || w.Date != "" }

func (w lcWhen) text() string {
	if w.Days != "" {
		return "after " + cleanName(w.Days) + " days"
	}
	return "from " + cleanName(w.Date)
}

// lcConfig is "lc get".
type lcConfig struct {
	Rules []struct {
		ID   string `json:"id"`
		Rule struct {
			Prefix           string `json:"prefix"`
			Status           string `json:"status"`
			Expiration       lcWhen `json:"expiration"`
			NoncurExpiration lcWhen `json:"noncur_expiration"`
			MPExpiration     lcWhen `json:"mp_expiration"`
			Filter           struct {
				Prefix string `json:"prefix"`
				Tags   struct {
					Set map[string]string `json:"tagset"`
				} `json:"obj_tags"`
			} `json:"filter"`
			Transitions       map[string]lcWhen `json:"transitions"`
			NoncurTransitions map[string]lcWhen `json:"noncur_transitions"`
			DMExpiration      bool              `json:"dm_expiration"`
		} `json:"rule"`
	} `json:"rule_map"`
}

type rgwLifecycleInput struct {
	Bucket string `json:"bucket,omitempty" jsonschema:"show the rules of this bucket (name or tenant/name)"`
	GC     bool   `json:"gc,omitempty" jsonschema:"count the garbage collection queue (may take up to a minute)"`
}

func (m *Module) rgwLifecycleTool(ctx context.Context, env *registry.Env, in rgwLifecycleInput) (string, error) {
	if in.Bucket != "" && in.GC {
		return "", errors.New("use either bucket or gc")
	}
	s := m.site(env)
	if in.GC {
		return m.rgwGC(ctx, env, s)
	}
	list, at, err := adminQuery[[]lcEntry](ctx, env, s, cmdLCList)
	if err != nil {
		return "", err
	}
	if in.Bucket == "" {
		return renderLCList(list, at), nil
	}
	for _, e := range list {
		// The name given by the client is only compared; the command gets
		// the name the cluster reported.
		b, ok := e.parse()
		if !ok || b.Name() != in.Bucket {
			continue
		}
		cfg, at, err := adminQuery[lcConfig](ctx, env, s, cmdLCGet(b))
		if err != nil {
			return "", err
		}
		return renderLCRules(b, e, cfg, at), nil
	}
	return "", fmt.Errorf("no bucket with this name has lifecycle rules (of %d that have); call without bucket for the list", len(list))
}

func renderLCList(list []lcEntry, at time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Buckets with lifecycle rules: %d\n", len(list))
	b.WriteString(readAt(at))
	if len(list) == 0 {
		return b.String()
	}
	b.WriteString("\n")
	rows := append([]lcEntry(nil), list...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Bucket < rows[j].Bucket })
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BUCKET\tSTATUS\tLAST RUN STARTED (UTC)")
	failed, late, skipped := 0, 0, 0
	for _, e := range rows {
		name := cleanObject(e.Bucket)
		if bk, ok := e.parse(); ok {
			name = bk.Name()
		}
		if e.Status == "FAILED" {
			failed++
		}
		switch age := e.runAge(at); {
		case age > lcLate:
			late++
		case age > lcDaily:
			skipped++
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, cleanName(e.Status), e.lastRun())
	}
	tw.Flush()
	b.WriteString("\nUNINITIAL and \"not run yet\" mean that no scheduled run has reached the bucket yet; this is not an error.\n")
	if failed > 0 {
		fmt.Fprintf(&b, "FAILED: %d. The gateway log says why (ceph_logs on a gateway host).\n", failed)
	}
	b.WriteString(lcAgeNote(late, skipped))
	b.WriteString("Rules, including those that delete data: call with bucket.\n")
	return b.String()
}

func renderLCRules(bk lcBucket, e lcEntry, cfg lcConfig, at time.Time) string {
	var b strings.Builder
	deleting := 0
	var body strings.Builder
	for _, r := range cfg.Rules {
		enabled := strings.EqualFold(r.Rule.Status, "Enabled")
		state := "enabled"
		if !enabled {
			state = "NOT ACTIVE (" + cleanName(firstNonEmpty(r.Rule.Status, "no status")) + ")"
		}
		scope := "all objects"
		if p := firstNonEmpty(r.Rule.Filter.Prefix, r.Rule.Prefix); p != "" {
			scope = "objects with prefix " + cleanObject(p)
		}
		if n := len(r.Rule.Filter.Tags.Set); n > 0 {
			scope += fmt.Sprintf(", only with %d given tag(s)", n)
		}
		fmt.Fprintf(&body, "\nRule %s: %s, %s\n", cleanName(firstNonEmpty(r.ID, "-")), state, scope)
		actions := 0
		act := func(format string, a ...any) { actions++; fmt.Fprintf(&body, "  "+format+"\n", a...) }
		if w := r.Rule.Expiration; w.set() {
			act("DELETES objects %s", w.text())
		}
		if w := r.Rule.NoncurExpiration; w.set() {
			act("DELETES noncurrent versions %s", w.text())
		}
		if enabled && actions > 0 {
			deleting++
		}
		if w := r.Rule.MPExpiration; w.set() {
			act("aborts unfinished multipart uploads %s", w.text())
		}
		if r.Rule.DMExpiration {
			act("removes delete markers that have no versions left")
		}
		for _, sc := range sortedKeys(r.Rule.Transitions) {
			w := r.Rule.Transitions[sc]
			act("moves objects to class %s %s", cleanName(firstNonEmpty(w.StorageClass, sc)), w.text())
		}
		for _, sc := range sortedKeys(r.Rule.NoncurTransitions) {
			w := r.Rule.NoncurTransitions[sc]
			act("moves noncurrent versions to class %s %s", cleanName(firstNonEmpty(w.StorageClass, sc)), w.text())
		}
		if actions == 0 {
			act("no action recognized")
		}
	}
	fmt.Fprintf(&b, "Lifecycle of bucket %s: %d rule(s), %d active rule(s) that delete data\n", bk.Name(), len(cfg.Rules), deleting)
	fmt.Fprintf(&b, "Status %s, last run started: %s (UTC)\n", cleanName(e.Status), e.lastRun())
	switch age := e.runAge(at); {
	case age > lcLate:
		b.WriteString(lcAgeNote(1, 0))
	case age > lcDaily:
		b.WriteString(lcAgeNote(0, 1))
	}
	b.WriteString(readAt(at))
	b.WriteString(body.String())
	return b.String()
}

// gcStats counts the garbage collection queue from the indented JSON of
// "gc list", which can be too large to decode at once. Object names are
// not kept.
type gcStats struct {
	entries, objects int64
	byMarker         map[string]int64
	other            int64 // objects of markers beyond gcMaxMarkers
}

const gcMaxMarkers = 10000

func (g *gcStats) line(l []byte) bool {
	l = bytes.TrimSpace(l)
	switch {
	case bytes.HasPrefix(l, []byte(`"tag":`)):
		g.entries++
	case bytes.HasPrefix(l, []byte(`"oid":`)):
		g.objects++
		v := bytes.TrimPrefix(bytes.TrimSpace(l[len(`"oid":`):]), []byte(`"`))
		marker, _, ok := bytes.Cut(v, []byte("_")) // "<bucket marker>_<name>"
		if !ok {
			g.other++
			return true
		}
		if _, known := g.byMarker[string(marker)]; !known && len(g.byMarker) >= gcMaxMarkers {
			g.other++
			return true
		}
		g.byMarker[string(marker)]++
	}
	return true
}

func (m *Module) rgwGC(ctx context.Context, env *registry.Env, s site) (string, error) {
	buckets, _, bErr := adminQuery[[]bucketStats](ctx, env, s, cmdBuckets)
	if s.RGWAdmin == "" {
		return "", bErr
	}
	release, err := takeAdminSlot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	g := &gcStats{byMarker: map[string]int64{}}
	r := env.Exec.RunStream(context.WithoutCancel(ctx), adminTimeout, gcMaxBytes, g.line, adminCLI, adminArgs(s, cmdGCList)...)
	cut := ""
	switch {
	case r.Limited:
		cut = "size limit of " + bytesHuman(gcMaxBytes)
	case r.TimedOut:
		cut = "time limit of " + adminTimeout.String()
	case !r.OK():
		return "", fmt.Errorf("radosgw-admin gc list failed: %s", adminFailure(r.Stderr, r.ExitCode, r.Err))
	}
	return renderGC(g, buckets, bErr, cut, time.Now()), nil
}

func renderGC(g *gcStats, buckets []bucketStats, bErr error, cut string, at time.Time) string {
	var b strings.Builder
	if cut != "" {
		fmt.Fprintf(&b, "INCOMPLETE: stopped at the %s. The numbers are minimums.\n", cut)
	}
	fmt.Fprintf(&b, "Garbage collection queue: %d entries, %d RADOS objects to delete (counted at %s UTC)\n", g.entries, g.objects, at.UTC().Format("2006-01-02 15:04:05"))
	if g.entries == 0 && cut == "" {
		b.WriteString("The queue is empty.\n")
		return b.String()
	}
	names := map[string]string{}
	for _, k := range buckets {
		names[k.Marker] = k.Name()
	}
	byName := map[string]int64{}
	for mk, n := range g.byMarker {
		byName[firstNonEmpty(names[mk], "(deleted or unknown bucket)")] += n
	}
	if g.other > 0 {
		byName["(not recognized)"] += g.other
	}
	keys := sortedKeys(byName)
	sort.SliceStable(keys, func(i, j int) bool { return byName[keys[i]] > byName[keys[j]] })
	b.WriteString("\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BUCKET\tRADOS OBJECTS")
	const limit = 50
	for i, k := range keys {
		if i == limit {
			break
		}
		name := k
		if !strings.HasPrefix(k, "(") {
			name = cleanObject(k)
		}
		fmt.Fprintf(tw, "%s\t%d\n", name, byName[k])
	}
	tw.Flush()
	if len(keys) > limit {
		fmt.Fprintf(&b, "... %d more\n", len(keys)-limit)
	}
	if bErr != nil {
		fmt.Fprintf(&b, "\nBucket names unknown: %v\n", bErr)
	}
	b.WriteString("\nThe queue shrinks in steps and later than disk space is freed: do not read it as space still to be recovered.\n")
	return b.String()
}
