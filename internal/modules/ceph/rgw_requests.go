package ceph

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/redact"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// A busy gateway writes hundreds of thousands of lines an hour, so the log
// is counted as a stream and never kept.
const (
	rgwMaxWindow  = 2 * time.Hour
	rgwTimeout    = 45 * time.Second
	rgwMaxBytes   = 512 << 20
	rgwSlotWait   = 15 * time.Second
	rgwMaxNames   = 10000 // accounts or buckets counted separately
	rgwTop        = 10
	rgwTimeFormat = "2006-01-02 15:04:05.000"
)

// rgwSlot allows one scan at a time.
var rgwSlot = make(chan struct{}, 1)

type rgwRequestsInput struct {
	User     string `json:"user,omitempty" jsonschema:"only requests of this account (user ID, also tenant$user)"`
	Bucket   string `json:"bucket,omitempty" jsonschema:"only requests whose path starts with this bucket; requests addressed as bucket.host have no bucket in the path"`
	Since    string `json:"since,omitempty" jsonschema:"start: relative to now (30m, 3h, 1d) or absolute UTC (2026-12-31 10:00) or RFC 3339; default 1 h before until"`
	Until    string `json:"until,omitempty" jsonschema:"end, same formats (default now); move it back to look at earlier periods, at most 2 h per call"`
	Method   string `json:"method,omitempty" jsonschema:"only this HTTP method, e.g. PUT"`
	Status   string `json:"status,omitempty" jsonschema:"only this status code or class, e.g. 403, 4xx"`
	Interval string `json:"interval,omitempty" jsonschema:"time step of the table: 10m (default) or 1h"`
	Objects  bool   `json:"objects,omitempty" jsonschema:"also list the objects with the most requests, by name; requires user or bucket. Use only when a question is about specific files: names are data of the client"`
}

var (
	rgwUserRe   = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.$@:+=,/ -]{0,127}$`)
	rgwBucketRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._:-]{0,254}$`)
	rgwMethodRe = regexp.MustCompile(`^[A-Z]{3,10}$`)
	rgwStatusRe = regexp.MustCompile(`^[1-5]([0-9]{2}|xx)$`)
	rgwAgoRe    = regexp.MustCompile(`^(\d{1,5})(s|m|min|h|d)$`)
)

// rgwQuery is a validated rgwRequestsInput.
type rgwQuery struct {
	user, bucket, method, status string
	since, until                 time.Time
	interval                     time.Duration
	objects                      bool
}

func parseRGWQuery(in rgwRequestsInput, now time.Time) (rgwQuery, error) {
	q := rgwQuery{user: in.User, bucket: in.Bucket, method: strings.ToUpper(in.Method), status: strings.ToLower(in.Status), interval: 10 * time.Minute}
	switch {
	case q.user != "" && !rgwUserRe.MatchString(q.user):
		return q, fmt.Errorf("invalid user %q", in.User)
	case q.bucket != "" && !rgwBucketRe.MatchString(q.bucket):
		return q, fmt.Errorf("invalid bucket %q", in.Bucket)
	case q.method != "" && !rgwMethodRe.MatchString(q.method):
		return q, fmt.Errorf("invalid method %q", in.Method)
	case q.status != "" && !rgwStatusRe.MatchString(q.status):
		return q, fmt.Errorf("invalid status %q (e.g. 403 or 4xx)", in.Status)
	}
	switch in.Interval {
	case "", "10m":
	case "1h":
		q.interval = time.Hour
	default:
		return q, fmt.Errorf("invalid interval %q (10m, 1h)", in.Interval)
	}
	if in.Objects && q.user == "" && q.bucket == "" {
		return q, errors.New("objects requires user or bucket: object names of all clients are not listed at once")
	}
	q.objects = in.Objects
	now = now.UTC().Truncate(time.Second)
	q.until = now
	var err error
	if in.Until != "" {
		if q.until, err = rgwTime(in.Until, now); err != nil {
			return q, err
		}
	}
	if q.until.After(now) {
		q.until = now
	}
	q.since = q.until.Add(-time.Hour)
	if in.Since != "" {
		if q.since, err = rgwTime(in.Since, now); err != nil {
			return q, err
		}
	}
	if !q.since.Before(q.until) {
		return q, fmt.Errorf("since (%s UTC) must be before until (%s UTC)", q.since.Format(time.DateTime), q.until.Format(time.DateTime))
	}
	if q.until.Sub(q.since) > rgwMaxWindow {
		return q, fmt.Errorf("the window is longer than 2 h: ask for several windows, moving until back")
	}
	return q, nil
}

func rgwTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "now" {
		return now, nil
	}
	if m := rgwAgoRe.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
		return now.Add(-time.Duration(n) * unit), nil
	}
	for _, layout := range []string{time.RFC3339, time.DateTime, "2006-01-02 15:04", time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Truncate(time.Second), nil
		}
	}
	return now, fmt.Errorf("invalid time %q (use e.g. 30m, 3h, 2026-12-31 10:00 in UTC, or 2026-12-31T10:00:00+01:00)", s)
}

// rgwRequest is one access log line, without the query, the client address
// and the user agent.
type rgwRequest struct {
	logged time.Time // when the line was written (the request ended)
	start  time.Time
	user   string
	bucket string // first path element
	object string // the rest of the path, percent-encoded
	method string
	status int
	bytes  int64
}

var (
	rgwLineRe   = regexp.MustCompile(`^beast: 0x[0-9a-f]+: \S+ - (.*?) \[(\d{2}/[A-Z][a-z]{2}/\d{4}:\d{2}:\d{2}:\d{2}(?:\.\d+)? [+-]\d{4})\] "([A-Z]+) (\S+) HTTP/[0-9.]+" (\d{3}) (\d+) `)
	rgwLoggedRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+[+-]\d{4}`)
)

// parseRGWLine reads a "beast:" line; access is false for other lines and
// ok is false for an access line in an unknown format.
func parseRGWLine(line string) (r rgwRequest, access, ok bool) {
	i := strings.Index(line, "beast: ")
	if i < 0 {
		return r, false, false
	}
	m := rgwLineRe.FindStringSubmatch(line[i:])
	if m == nil {
		// "beast: 0x...: " starts every access line; others are messages.
		return r, strings.HasPrefix(line[i:], "beast: 0x"), false
	}
	start, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[2])
	if err != nil {
		return r, true, false
	}
	r = rgwRequest{start: start.UTC(), logged: start.UTC(), user: m[1], method: m[3]}
	if s := rgwLoggedRe.FindString(line[:i]); s != "" {
		if t, err := time.Parse("2006-01-02T15:04:05-0700", s); err == nil {
			r.logged = t.UTC()
		}
	}
	path, _, _ := strings.Cut(m[4], "?")
	r.bucket, r.object, _ = strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if b, err := url.PathUnescape(r.bucket); err == nil {
		r.bucket = b
	}
	r.status, _ = strconv.Atoi(m[5])
	r.bytes, _ = strconv.ParseInt(m[6], 10, 64)
	return r, true, true
}

// rgwCount counts requests by status code.
type rgwCount struct {
	total   int64
	codes   map[int]int64
	bytes   int64
	okBytes int64 // of 2xx responses
	auth    bool  // a request of an account was counted
}

func (c *rgwCount) add(r rgwRequest) {
	if c.codes == nil {
		c.codes = map[int]int64{}
	}
	c.total++
	c.codes[r.status]++
	c.bytes += r.bytes
	c.auth = c.auth || (r.user != "" && r.user != "-" && r.user != rgwAnonymous)
	if r.status/100 == 2 {
		c.okBytes += r.bytes
	}
}

func (c *rgwCount) class(n int) int64 {
	var sum int64
	for code, v := range c.codes {
		if code/100 == n {
			sum += v
		}
	}
	return sum
}

type timeSpan struct{ first, last time.Time }

func (s *timeSpan) add(t time.Time) {
	if s.first.IsZero() || t.Before(s.first) {
		s.first = t
	}
	if t.After(s.last) {
		s.last = t
	}
}

// rgwStats accumulates the requests of one scan.
type rgwStats struct {
	q         rgwQuery
	lines     int64 // access log lines read
	unparsed  int64
	logged    timeSpan // of all access log lines read
	all       rgwCount
	intervals map[int64]*rgwCount
	methods   map[string]*rgwCount
	errs      map[int]*timeSpan
	putOK     timeSpan
	putFailed timeSpan
	users     map[string]*rgwCount
	buckets   map[string]*rgwCount
	objects   *topObjects // nil unless asked for
}

func newRGWStats(q rgwQuery) *rgwStats {
	st := &rgwStats{q: q, intervals: map[int64]*rgwCount{}, methods: map[string]*rgwCount{}, errs: map[int]*timeSpan{},
		users: map[string]*rgwCount{}, buckets: map[string]*rgwCount{}}
	if q.objects {
		st.objects = newTopObjects(rgwMaxObjects, rgwMaxObjectBytes)
	}
	return st
}

const (
	rgwOthers    = "(others)"
	rgwAnonymous = "anonymous" // logged for requests without credentials
)

// addName counts under name, or under rgwOthers once the map is full:
// clients choose bucket names freely.
func addName(m map[string]*rgwCount, name string, r rgwRequest) {
	c := m[name]
	if c == nil {
		if len(m) >= rgwMaxNames {
			name = rgwOthers
			c = m[name]
		}
		if c == nil {
			c = &rgwCount{}
			m[name] = c
		}
	}
	c.add(r)
}

func (s *rgwStats) line(l []byte) bool {
	r, access, ok := parseRGWLine(string(l))
	if !access {
		return true
	}
	s.lines++
	if !ok {
		s.unparsed++
		return true
	}
	s.logged.add(r.logged)
	if (s.q.user != "" && r.user != s.q.user) || (s.q.bucket != "" && r.bucket != s.q.bucket) {
		return true
	}
	if r.method == "PUT" {
		switch r.status / 100 {
		case 2:
			s.putOK.add(r.start)
		case 4, 5:
			s.putFailed.add(r.start)
		}
	}
	code := strconv.Itoa(r.status)
	if (s.q.method != "" && r.method != s.q.method) ||
		(s.q.status != "" && code != s.q.status && code[:1]+"xx" != s.q.status) {
		return true
	}
	s.all.add(r)
	slot := r.logged.Truncate(s.q.interval).Unix()
	if s.intervals[slot] == nil {
		s.intervals[slot] = &rgwCount{}
	}
	s.intervals[slot].add(r)
	addName(s.methods, r.method, r)
	if r.status >= 400 {
		if s.errs[r.status] == nil {
			s.errs[r.status] = &timeSpan{}
		}
		s.errs[r.status].add(r.start)
	}
	addName(s.users, r.user, r)
	addName(s.buckets, r.bucket, r)
	if s.objects != nil {
		s.objects.add(r)
	}
	return true
}

// cleanName makes an account or bucket name from the log safe to show:
// clients choose them, and the text reaches an LLM.
func cleanName(s string) string {
	const max = 64
	var b strings.Builder
	n := 0
	for _, c := range s {
		if n == max {
			b.WriteString("...")
			break
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("._-$:@", c) {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	return b.String()
}

func (m *Module) rgwRequestsTool(ctx context.Context, env *registry.Env, in rgwRequestsInput) (string, error) {
	q, err := parseRGWQuery(in, time.Now())
	if err != nil {
		return "", err
	}
	if q.objects && !env.Cfg.Ceph.RGWObjectNames {
		return "", errors.New("object names are disabled on this host (ceph.rgw_object_names: false in config.yaml); repeat without objects")
	}
	s := m.site(env)
	daemons := rgwDaemons(s)
	if len(daemons) == 0 {
		return "", errors.New("no cephadm RGW daemon on this host")
	}
	wait := time.NewTimer(rgwSlotWait)
	defer wait.Stop()
	select {
	case rgwSlot <- struct{}{}:
		defer func() { <-rgwSlot }()
	case <-ctx.Done():
		return "", ctx.Err()
	case <-wait.C:
		return "", errors.New("another rgw_requests scan is running on this host, retry shortly")
	}

	starts := map[string]time.Time{}
	args := []string{"--no-pager", "--quiet", "--output=cat",
		"--since=@" + strconv.FormatInt(q.since.Unix(), 10), "--until=@" + strconv.FormatInt(q.until.Unix(), 10)}
	for _, d := range daemons {
		unit := "ceph-" + s.FSID + "@" + d + ".service"
		args = append(args, "--unit="+unit)
		starts[d] = journalStart(ctx, env, unit)
	}
	st := newRGWStats(q)
	r := env.Exec.RunStream(ctx, rgwTimeout, rgwMaxBytes, st.line, "journalctl", args...)
	cut := ""
	switch {
	case r.Limited:
		cut = fmt.Sprintf("size limit of %s", bytesHuman(rgwMaxBytes))
	case r.TimedOut:
		cut = fmt.Sprintf("time limit of %s", rgwTimeout)
	case !r.OK():
		return "", fmt.Errorf("journalctl: %s", redact.AccessLog(strings.TrimSpace(r.Format())))
	}
	return renderRGWRequests(st, daemons, starts, cut, rgwLogsToFile(s)), nil
}

// journalStart returns the time of the oldest journal entry of unit, zero
// if unknown.
func journalStart(ctx context.Context, env *registry.Env, unit string) time.Time {
	var first string
	env.Exec.RunStream(ctx, env.Cfg.Limits.CommandTimeout, 1<<20, func(l []byte) bool {
		first = string(l)
		return false
	}, "journalctl", "--no-pager", "--quiet", "--output=short-unix", "--unit="+unit)
	return parseShortUnix(first)
}

func parseShortUnix(line string) time.Time {
	sec, _, _ := strings.Cut(line, ".")
	n, err := strconv.ParseInt(strings.TrimSpace(sec), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

// rgwLogsToFile reports gateway log files (log_to_file), which this tool
// does not read.
func rgwLogsToFile(s site) bool {
	m, _ := filepath.Glob(filepath.Join(varLogCeph, s.FSID, "ceph-client.rgw.*.log"))
	for _, f := range m {
		if fi, err := os.Stat(f); err == nil && fi.Size() > 0 {
			return true
		}
	}
	return false
}

func renderRGWRequests(st *rgwStats, daemons []string, starts map[string]time.Time, cut string, toFile bool) string {
	q := st.q
	var b strings.Builder
	if cut != "" {
		fmt.Fprintf(&b, "INCOMPLETE: stopped at the %s. ", cut)
		if st.logged.last.IsZero() {
			b.WriteString("Nothing was counted.")
		} else {
			fmt.Fprintf(&b, "Counted only %s to %s UTC.", st.logged.first.Format(time.DateTime), st.logged.last.Format(time.DateTime))
		}
		b.WriteString(" Errors missing below may still have occurred; use a shorter window.\n")
	}
	fmt.Fprintf(&b, "S3 requests on this host, %s to %s UTC (by the time the request was logged)\n", q.since.Format(time.DateTime), q.until.Format(time.DateTime))
	var filters []string
	for _, f := range [][2]string{{"user", q.user}, {"bucket from path", q.bucket}, {"method", q.method}, {"status", q.status}} {
		if f[1] != "" {
			filters = append(filters, f[0]+" "+f[1])
		}
	}
	if len(filters) > 0 {
		fmt.Fprintf(&b, "Filter: %s\n", strings.Join(filters, ", "))
	}
	for _, d := range daemons {
		switch t := starts[d]; {
		case t.IsZero():
			fmt.Fprintf(&b, "Log of %s: start unknown, no journal entries found\n", d)
		case t.After(q.since):
			fmt.Fprintf(&b, "Log of %s: starts only at %s UTC; EARLIER REQUESTS OF THE WINDOW ARE NOT COUNTED\n", d, t.Format(time.DateTime))
		default:
			fmt.Fprintf(&b, "Log of %s: available from %s UTC\n", d, t.Format(time.DateTime))
		}
	}
	b.WriteString("Only gateways of this host are counted; other RGW hosts log their own requests.\n")
	if st.unparsed > 0 {
		fmt.Fprintf(&b, "WARNING: %d of %d access log lines have an unknown format and are not counted\n", st.unparsed, st.lines)
	}
	if st.lines == 0 {
		b.WriteString("\nNo access log data in the journal for this window. This does not prove there were no requests: the access log may be off (debug_rgw below 1)")
		if toFile {
			b.WriteString(" or written to files (/var/log/ceph/<fsid>/ceph-client.rgw.*.log exist), which this tool does not read")
		}
		b.WriteString(".\n")
		return b.String()
	}
	if st.all.total == 0 {
		fmt.Fprintf(&b, "\nNo matching requests among %d log lines.\n", st.lines)
	} else {
		renderRGWTables(&b, st, cut != "")
	}

	if q.method == "" || q.method == "PUT" {
		when := func(s timeSpan) string {
			if s.last.IsZero() {
				return "none in the counted period"
			}
			return s.last.Format(rgwTimeFormat)
		}
		note := ""
		if q.status != "" {
			note = " (regardless of the status filter)"
		}
		fmt.Fprintf(&b, "\nLast accepted PUT: %s%s\nLast rejected PUT: %s%s\n", when(st.putOK), note, when(st.putFailed), note)
	}
	if st.all.codes[403] > 0 {
		b.WriteString("\nThe log does not give the reason of a 403: it may be an exceeded quota, missing permissions or a bad signature.\n")
	}
	return b.String()
}

func renderRGWTables(b *strings.Builder, st *rgwStats, partial bool) {
	codes := make([]int, 0, len(st.all.codes))
	for c := range st.all.codes {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	header := ""
	for _, c := range codes {
		header += fmt.Sprintf("\t%d", c)
	}
	cells := func(c *rgwCount) string {
		s := strconv.FormatInt(c.total, 10)
		for _, code := range codes {
			s += "\t" + strconv.FormatInt(c.codes[code], 10)
		}
		return s
	}

	fmt.Fprintf(b, "\nRequests: %d\n\nBy time (UTC) and status code:\n", st.all.total)
	tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  FROM\tREQUESTS%s\n", header)
	for t := st.q.since.Truncate(st.q.interval); t.Before(st.q.until); t = t.Add(st.q.interval) {
		if partial && t.After(st.logged.last) {
			fmt.Fprintf(tw, "  %s\tnot counted from here on\n", t.Format("2006-01-02 15:04"))
			break
		}
		c := st.intervals[t.Unix()]
		if c == nil {
			c = &rgwCount{}
		}
		fmt.Fprintf(tw, "  %s\t%s\n", t.Format("2006-01-02 15:04"), cells(c))
	}
	tw.Flush()

	b.WriteString("\nBy method (bytes: request and response, as logged, including rejected uploads):\n")
	tw = tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  METHOD\tREQUESTS%s\tBYTES\tBYTES OF 2xx\n", header)
	for _, name := range sortedKeys(st.methods) {
		c := st.methods[name]
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", cleanName(name), cells(c), bytesHuman(c.bytes), bytesHuman(c.okBytes))
	}
	tw.Flush()

	if len(st.errs) > 0 {
		b.WriteString("\nErrors (UTC, by request start):\n")
		tw = tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  CODE\tCOUNT\tFIRST\tLAST")
		for _, c := range codes {
			if s := st.errs[c]; s != nil {
				fmt.Fprintf(tw, "  %d\t%d\t%s\t%s\n", c, st.all.codes[c], s.first.Format(rgwTimeFormat), s.last.Format(rgwTimeFormat))
			}
		}
		tw.Flush()
	}
	if st.q.user == "" {
		renderRGWTop(b, "accounts", "ACCOUNT", st.users, "(no account)")
		if st.users[rgwAnonymous] != nil {
			b.WriteString("  anonymous: requests without credentials, as named in the log\n")
		}
		if st.users[""] != nil || st.users["-"] != nil {
			b.WriteString("  (no account): the log names no account, usually because the request was rejected before authentication\n")
		}
	}
	if st.q.bucket == "" {
		const title = "buckets (from the path; for requests addressed as bucket.host this is not the bucket)"
		real, names, requests := splitScans(st.buckets)
		if names == 0 || st.q.status != "" {
			renderRGWTop(b, title, "BUCKET", st.buckets, "(none)")
		} else {
			renderRGWTop(b, title, "BUCKET", real, "(none)")
			fmt.Fprintf(b, "  Not listed: %d names with %d requests, all without an account and without success (typically scanners); filter by status, e.g. 4xx, to list them\n", names, requests)
		}
	}
	if st.objects != nil {
		renderRGWObjects(b, st)
	}
}

func renderRGWTop(b *strings.Builder, title, column string, m map[string]*rgwCount, empty string) {
	names := sortedKeys(m)
	sort.SliceStable(names, func(i, j int) bool { return m[names[i]].total > m[names[j]].total })
	fmt.Fprintf(b, "\nMost active %s:\n", title)
	tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  %s\tREQUESTS\t2xx\t4xx\t5xx\tBYTES\n", column)
	for i, n := range names {
		if i == rgwTop {
			fmt.Fprintf(tw, "  ... %d more\n", len(names)-i)
			break
		}
		c := m[n]
		label := cleanName(n)
		switch n {
		case "", "-":
			label = empty
		case rgwOthers:
			label = rgwOthers
		}
		fmt.Fprintf(tw, "  %s\t%d\t%d\t%d\t%d\t%s\n", label, c.total, c.class(2), c.class(4), c.class(5), bytesHuman(c.bytes))
	}
	tw.Flush()
}
