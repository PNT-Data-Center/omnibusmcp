package ceph

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/executor"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

const (
	zoneJSON = `{"id":"z1","name":"default","domain_root":"default.rgw.meta:root",
"system_key":{"access_key":"SECRETACCESS","secret_key":"SECRETKEY"},
"placement_pools":[{"key":"default-placement","val":{"index_pool":"rgw.index","data_extra_pool":"rgw.non-ec","index_type":0,
"storage_classes":{"COLD":{"data_pool":"rgw.data.hdd"},"STANDARD":{"data_pool":"rgw.data","compression_type":"lz4"},"OLD":{"data_pool":"rgw.old"}}}}]}`
	zonegroupJSON = `{"id":"g1","name":"default","default_placement":"default-placement","placement_targets":[
{"name":"default-placement","tags":[],"storage_classes":["COLD","STANDARD","CLOUD","LOST"],
"tier_targets":[{"key":"CLOUD","val":{"tier_type":"cloud-s3","s3":{"access_key":"SECRETACCESS","secret":"SECRETKEY"}}}]},
{"name":"second","tags":[],"storage_classes":["STANDARD"]}]}`
	bucketsJSON = `[
{"bucket":"backup","num_shards":11,"tenant":"","placement_rule":"default-placement","id":"z1.10.1","marker":"z1.10.1","owner":"user1",
 "usage":{"rgw.main":{"size":900,"size_actual":1048576,"num_objects":90},"rgw.multimeta":{"size":0,"size_actual":0,"num_objects":7}},
 "bucket_quota":{"enabled":true,"check_on_raw":false,"max_size":1100000,"max_size_kb":1075,"max_objects":-1}},
{"bucket":"logs","num_shards":1,"tenant":"t1","placement_rule":"default-placement/COLD","id":"z1.10.2","marker":"z1.10.2","owner":"t1$user2",
 "usage":{"rgw.main":{"size":5368709120,"size_actual":5368709120,"num_objects":5000}},
 "bucket_quota":{"enabled":false,"check_on_raw":false,"max_size":-1,"max_objects":-1}},
{"bucket":"empty","num_shards":1,"tenant":"","placement_rule":"default-placement","marker":"z1.10.3","owner":"user1","usage":{},
 "bucket_quota":{"enabled":false,"max_size":0,"max_objects":0}}]`
	lcListJSON = `[
{"bucket":":backup:z1.10.1","shard":"lc.1","started":"Thu, 01 Jan 1970 00:00:00 GMT","status":"UNINITIAL"},
{"bucket":"t1:logs:z1.10.2","shard":"lc.9","started":"Thu, 31 Dec 2026 23:00:01 GMT","status":"COMPLETE"}]`
	lcGetJSON = `{"prefix_map":{"":{"status":true}},"rule_map":[
{"id":"move","rule":{"id":"move","prefix":"","status":"Enabled","expiration":{"days":"","date":""},"noncur_expiration":{"days":"","date":""},
 "mp_expiration":{"days":"7","date":""},"filter":{"prefix":"","obj_tags":{"tagset":{}}},
 "transitions":{"COLD":{"days":"30","date":"","storage_class":"COLD"}},"noncur_transitions":{},"dm_expiration":false}},
{"id":"purge","rule":{"id":"purge","prefix":"","status":"Enabled","expiration":{"days":"365","date":""},"noncur_expiration":{"days":"10","date":""},
 "mp_expiration":{"days":"","date":""},"filter":{"prefix":"tmp/","obj_tags":{"tagset":{"a":"b"}}},"transitions":{},"noncur_transitions":{},"dm_expiration":false}},
{"id":"off","rule":{"id":"off","prefix":"x/","status":"Disabled","expiration":{"days":"1","date":""},"noncur_expiration":{"days":"","date":""},
 "mp_expiration":{"days":"","date":""},"filter":{"prefix":"","obj_tags":{"tagset":{}}},"transitions":{},"noncur_transitions":{},"dm_expiration":false}}]}`
	gcJSON = `[
    {
        "tag": "z1.1\u0000",
        "time": "2026-12-31T10:00:00.000000+0000",
        "objs": [
            {
                "pool": "rgw.data",
                "oid": "z1.10.1__shadow_private-name.1_1",
                "key": "",
                "instance": ""
            },
            {
                "pool": "rgw.data",
                "oid": "z1.10.1_private \"oid\": name",
                "key": "",
                "instance": ""
            }
        ]
    },
    {
        "tag": "z1.2",
        "objs": [
            {
                "oid": "z1.99.9_private-name"
            }
        ]
    }
]`
)

// rgwHost is a host with ceph.rgw_admin enabled and a fake radosgw-admin
// that records its arguments.
func rgwHost(t *testing.T) (m *Module, env *registry.Env, calls func() []string) {
	t.Helper()
	root := fakeHost(t)
	write(t, filepath.Join(root, "etc/ceph/ceph.conf"), "[global]\n\tfsid = "+testFSID+"\n")
	write(t, filepath.Join(root, "etc/ceph/ceph.client.admin.keyring"), "")
	for name, data := range map[string]string{"zone": zoneJSON, "zonegroup": zonegroupJSON, "bucket": bucketsJSON, "lclist": lcListJSON, "lcget": lcGetJSON, "gc": gcJSON} {
		write(t, filepath.Join(root, "answers", name), data)
	}
	log := filepath.Join(root, "calls")
	script := `#!/bin/sh
for a in "$@"; do printf '[%s]' "$a"; done >> ` + log + `; echo >> ` + log + `
cd ` + filepath.Join(root, "answers") + `
case "$*" in
*"fail"*) exit 1;;
*" zone get") cat zone;;
*" zonegroup get") cat zonegroup;;
*" bucket stats") cat bucket;;
*" lc list") cat lclist;;
*" lc get --bucket="*) cat lcget;;
*" gc list --include-all") cat gc;;
*) echo "unexpected" >&2; exit 22;;
esac
`
	bin := filepath.Join(root, "radosgw-admin")
	write(t, bin, script)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	old := adminCLI
	adminCLI = bin
	reset := func() { adminMu.Lock(); adminCache = map[string]adminEntry{}; adminMu.Unlock() }
	reset()
	t.Cleanup(func() { adminCLI = old; reset() })

	cfg := config.Default()
	cfg.Ceph.RGWAdmin = true
	m = New()
	m.once.Do(func() { m.s = discover(cfg.Ceph, cliOK) })
	env = &registry.Env{Cfg: cfg, Exec: executor.New(5*time.Second, 64*1024)}
	return m, env, func() []string {
		data, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func contains(t *testing.T, out string, want, not []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in:\n%s", w, out)
		}
	}
	for _, w := range append(not, "SECRET", "private") {
		if strings.Contains(out, w) {
			t.Errorf("unexpected %q in:\n%s", w, out)
		}
	}
}

func TestRGWAdminOptIn(t *testing.T) {
	m, env, _ := rgwHost(t)
	names := func(m *Module, env *registry.Env) string {
		var l []string
		for _, tool := range m.Tools(env) {
			l = append(l, tool.Name)
		}
		return strings.Join(l, " ")
	}
	if got := names(m, env); !strings.Contains(got, "rgw_buckets rgw_placement rgw_lifecycle") {
		t.Errorf("enabled: %s", got)
	}

	def := config.Default().Ceph
	if s := discover(def, cliOK); s.RGWAdmin != "" || s.adminKeyring != "" || !strings.Contains(s.RGWAdminReason, "not enabled") {
		t.Errorf("must be off by default: %+v", s)
	}
	off := &Module{}
	off.once.Do(func() { off.s = discover(def, cliOK) })
	if got := names(off, env); strings.Contains(got, "rgw_buckets") {
		t.Errorf("off by default: %s", got)
	}
	on := def
	on.RGWAdmin = true
	if s := discover(on, cliMissing); s.RGWAdmin != "" || !strings.Contains(s.RGWAdminReason, "radosgw-admin is not installed") {
		t.Errorf("no program: %+v", s)
	}
	noCluster := on
	noCluster.Cluster = config.CephClusterOff
	if s := discover(noCluster, cliOK); s.RGWAdmin != "" {
		t.Errorf("ceph.cluster false: %+v", s)
	}
	adminKeyrings = []string{"/nonexistent"}
	if s := discover(on, cliOK); s.RGWAdmin != "" || !strings.Contains(s.RGWAdminReason, "no client.admin keyring") {
		t.Errorf("no key: %+v", s)
	}
}

func TestRGWBuckets(t *testing.T) {
	m, env, calls := rgwHost(t)
	ctx := context.Background()
	out, err := m.rgwBucketsTool(ctx, env, rgwBucketsInput{})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"Buckets: 3, accounts: 2, 5.0 GiB in 5.1k objects, unfinished multipart uploads: 7",
		"t1/logs", "t1$user2", "1.0 MiB (95% used)", "default-placement/COLD", "at 80% or more of their limit: 1"}, []string{"0 B (not", "No listed bucket"})
	if strings.Index(out, "  t1/logs") > strings.Index(out, "  backup") {
		t.Errorf("not sorted by size:\n%s", out)
	}
	out, err = m.rgwBucketsTool(ctx, env, rgwBucketsInput{Owner: "user1", Sort: "name", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"Buckets: 2, accounts: 1", "  backup", "1 more"}, []string{"logs"})
	for _, in := range []rgwBucketsInput{{Bucket: "--purge"}, {Owner: "nobody"}, {Sort: "x"}} {
		if _, err := m.rgwBucketsTool(ctx, env, in); err == nil {
			t.Errorf("%+v accepted", in)
		}
	}
	if c := calls(); len(c) != 1 || !strings.HasPrefix(c[0], "[--name][client.admin]") || !strings.HasSuffix(c[0], "[--log-to-file=false][--rgw-cache-enabled=false][bucket][stats]") {
		t.Errorf("want one cached call: %q", c)
	}
}

func TestRGWPlacement(t *testing.T) {
	m, env, _ := rgwHost(t)
	out, err := m.rgwPlacementTool(context.Background(), env, noInput{})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"rgw.data.hdd", "lz4", "rgw.index", "cloud-s3", "no cluster view on this host",
		"storage class OLD of placement default-placement is in the zone but not in the zonegroup",
		"storage class LOST of placement default-placement is offered by the zonegroup but has no pool",
		"placement second is offered by the zonegroup but is not in the zone"}, []string{"storage class CLOUD of placement default-placement is offered"})
	adminMu.Lock()
	defer adminMu.Unlock()
	for k, e := range adminCache {
		if _, raw := e.value.([]byte); raw {
			t.Errorf("raw answer of %s kept in the cache", k)
		}
	}

	var zone rgwZone
	var zg rgwZonegroup
	var c clusterPools
	mustJSON(t, zoneJSON, &zone)
	mustJSON(t, zonegroupJSON, &zg)
	mustJSON(t, `[{"pool_name":"rgw.data.hdd","crush_rule":2},{"pool_name":"rgw.data","crush_rule":1},{"pool_name":"rgw.index","crush_rule":0}]`, &c.pools)
	mustJSON(t, `[{"rule_id":0,"steps":[{"op":"take","item_name":"default"}]},{"rule_id":1,"steps":[{"op":"take","item_name":"default~ssd"}]},{"rule_id":2,"steps":[{"op":"take","item_name":"default~hdd"}]}]`, &c.rules)
	mustJSON(t, `{"pools":[{"name":"rgw.data.hdd","stats":{"stored":2048,"percent_used":0.052}}]}`, &c.df)
	out = renderPlacement(zone, zg, c, time.Now())
	for _, w := range []string{"rgw.data.hdd hdd 2.0 KiB 5.2", "rgw.data ssd unknown", "devices: any"} {
		if !strings.Contains(strings.Join(strings.Fields(out), " "), w) {
			t.Errorf("missing %q in:\n%s", w, out)
		}
	}
}

func TestRGWLifecycle(t *testing.T) {
	m, env, calls := rgwHost(t)
	ctx := context.Background()
	out, err := m.rgwLifecycleTool(ctx, env, rgwLifecycleInput{})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"Buckets with lifecycle rules: 2", "not run yet", "2026-12-31 23:00:01", "t1/logs"}, []string{"1970", "FAILED"})
	out, err = m.rgwLifecycleTool(ctx, env, rgwLifecycleInput{Bucket: "t1/logs"})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"3 rule(s), 1 active rule(s) that delete data", "moves objects to class COLD after 30 days",
		"aborts unfinished multipart uploads after 7 days", "DELETES objects after 365 days", "DELETES noncurrent versions after 10 days",
		"prefix tmp/, only with 1 given tag(s)", "Rule off: NOT ACTIVE (Disabled), objects with prefix x/"}, nil)
	n := len(calls())
	for _, b := range []string{"logs", "--bucket=x", "backup --yes", "$(id)", "nope"} {
		if _, err := m.rgwLifecycleTool(ctx, env, rgwLifecycleInput{Bucket: b}); err == nil || strings.Contains(err.Error(), b) && b != "logs" {
			t.Errorf("bucket %q: %v", b, err)
		}
	}
	if c := calls(); len(c) != n || !strings.HasSuffix(c[n-1], "[lc][get][--bucket=t1/logs]") {
		t.Errorf("text of the client reached the command: %q", c)
	}
}

func TestRGWGC(t *testing.T) {
	m, env, _ := rgwHost(t)
	out, err := m.rgwLifecycleTool(context.Background(), env, rgwLifecycleInput{GC: true})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"2 entries, 3 RADOS objects", "backup                       2", "(deleted or unknown bucket)  1"}, []string{"INCOMPLETE"})
	if out := renderGC(&gcStats{}, nil, nil, "time limit of 1m0s", time.Now()); !strings.HasPrefix(out, "INCOMPLETE") || strings.Contains(out, "empty") {
		t.Errorf("a cut count must not look empty:\n%s", out)
	}
}

func TestRGWLifecycleAge(t *testing.T) {
	now := time.Date(2027, 1, 1, 21, 3, 0, 0, time.UTC)
	entry := func(s string) lcEntry { return lcEntry{Bucket: ":b:m", Status: "COMPLETE", Started: s} }
	for s, want := range map[string]string{
		"Fri, 01 Jan 2027 00:00:03 GMT": "",
		"Thu, 31 Dec 2026 00:00:03 GMT": "skips every second daily run",
		"Mon, 28 Dec 2026 00:00:03 GMT": "LATE: in 1 bucket(s)",
		"Thu, 01 Jan 1970 00:00:00 GMT": "",
		"unknown format":                "",
	} {
		for _, out := range []string{renderLCList([]lcEntry{entry(s)}, now), renderLCRules(lcBucket{"", "b"}, entry(s), lcConfig{}, now)} {
			if want != "" && !strings.Contains(out, want) || want == "" && (strings.Contains(out, "LATE") || strings.Contains(out, "skips")) {
				t.Errorf("%s: want %q in:\n%s", s, want, out)
			}
		}
	}
}

func TestRGWSharedPoolAndNoLimits(t *testing.T) {
	var zone rgwZone
	mustJSON(t, `{"placement_pools":[{"key":"a","val":{"storage_classes":{"STANDARD":{"data_pool":"ssd"},"HDD":{"data_pool":"hdd"}}}},{"key":"b","val":{"storage_classes":{"STANDARD":{"data_pool":"hdd"}}}}]}`, &zone)
	out := renderPlacement(zone, rgwZonegroup{}, clusterPools{}, time.Now())
	contains(t, out, []string{"Pool hdd is shared by 2 rows"}, []string{"Pool ssd is shared"})
	out, err := renderBuckets([]bucketStats{{Bucket: "x"}}, rgwBucketsInput{Sort: "quota"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, []string{"No listed bucket has an active limit"}, nil)
}

// A failure must not repeat the answer, which may hold credentials.
func TestRGWAdminFailureHidesAnswer(t *testing.T) {
	m, env, _ := rgwHost(t)
	for name, script := range map[string]string{
		"error":   "echo '" + `{"secret_key":"SECRETKEY"}` + "'; echo 'failed to load zone: (1) Operation not permitted' >&2; exit 1",
		"invalid": "echo '" + `{"secret_key":"SECRETKEY"` + "'",
		"crash":   "echo SECRETKEY; kill -SEGV $$",
	} {
		write(t, adminCLI, "#!/bin/sh\n"+script+"\n")
		_, err := m.rgwPlacementTool(context.Background(), env, noInput{})
		if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "zone get") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
