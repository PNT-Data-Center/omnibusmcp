package ceph

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// bucketStats is one entry of "bucket stats".
type bucketStats struct {
	Bucket    string `json:"bucket"`
	Tenant    string `json:"tenant"`
	Owner     string `json:"owner"`
	Placement string `json:"placement_rule"`
	Marker    string `json:"marker"`
	Shards    int    `json:"num_shards"`
	// Usage is keyed by category (rgw.main, rgw.multimeta...); an empty
	// bucket has none.
	Usage map[string]struct {
		Size       int64 `json:"size"`
		SizeActual int64 `json:"size_actual"`
		Objects    int64 `json:"num_objects"`
	} `json:"usage"`
	Quota struct {
		Enabled    bool  `json:"enabled"`
		CheckOnRaw bool  `json:"check_on_raw"`
		MaxSize    int64 `json:"max_size"`
		MaxObjects int64 `json:"max_objects"`
	} `json:"bucket_quota"`
}

func (b bucketStats) Name() string {
	if b.Tenant != "" {
		return b.Tenant + "/" + b.Bucket
	}
	return b.Bucket
}

func (b bucketStats) size() (actual, raw int64) {
	for _, u := range b.Usage {
		actual += u.SizeActual
		raw += u.Size
	}
	return actual, raw
}

func (b bucketStats) objects() int64 { return b.Usage["rgw.main"].Objects }
func (b bucketStats) uploads() int64 { return b.Usage["rgw.multimeta"].Objects }

// quotaShare is the used part of the tighter bucket limit, -1 without one.
func (b bucketStats) quotaShare() float64 {
	share := -1.0
	if !b.Quota.Enabled {
		return share
	}
	size, raw := b.size()
	if b.Quota.CheckOnRaw {
		size = raw
	}
	for _, l := range [][2]int64{{size, b.Quota.MaxSize}, {b.objects(), b.Quota.MaxObjects}} {
		switch {
		case l[1] > 0:
			share = max(share, float64(l[0])/float64(l[1]))
		case l[1] == 0: // nothing may be written
			share = max(share, 1)
		}
	}
	return share
}

func (b bucketStats) quotaText() string {
	var limits []string
	if b.Quota.MaxSize > 0 || b.Quota.Enabled && b.Quota.MaxSize == 0 {
		limits = append(limits, bytesHuman(b.Quota.MaxSize))
	}
	if b.Quota.MaxObjects > 0 || b.Quota.Enabled && b.Quota.MaxObjects == 0 {
		limits = append(limits, count(b.Quota.MaxObjects)+" objects")
	}
	switch {
	case len(limits) == 0:
		return "-"
	case !b.Quota.Enabled:
		return strings.Join(limits, ", ") + " (not enabled)"
	}
	return fmt.Sprintf("%s (%.0f%% used)", strings.Join(limits, ", "), 100*b.quotaShare())
}

type rgwBucketsInput struct {
	Bucket string `json:"bucket,omitempty" jsonschema:"only this bucket (name or tenant/name)"`
	Owner  string `json:"owner,omitempty" jsonschema:"only buckets of this account (user id or tenant$user)"`
	Sort   string `json:"sort,omitempty" jsonschema:"size (default), objects, quota (share of the bucket limit used), uploads (unfinished multipart uploads) or name"`
	Limit  int    `json:"limit,omitempty" jsonschema:"buckets and accounts listed, default 30, max 200"`
}

var bucketOrders = map[string]func(a, b bucketStats) bool{
	"size": func(a, b bucketStats) bool {
		x, _ := a.size()
		y, _ := b.size()
		return x > y
	},
	"objects": func(a, b bucketStats) bool { return a.objects() > b.objects() },
	"quota":   func(a, b bucketStats) bool { return a.quotaShare() > b.quotaShare() },
	"uploads": func(a, b bucketStats) bool { return a.uploads() > b.uploads() },
	"name":    func(a, b bucketStats) bool { return false },
}

func (m *Module) rgwBucketsTool(ctx context.Context, env *registry.Env, in rgwBucketsInput) (string, error) {
	in.Sort = firstNonEmpty(in.Sort, "size")
	if bucketOrders[in.Sort] == nil {
		return "", fmt.Errorf("invalid sort %q (size, objects, quota, uploads, name)", cleanName(in.Sort))
	}
	all, at, err := adminQuery[[]bucketStats](ctx, env, m.site(env), cmdBuckets)
	if err != nil {
		return "", err
	}
	return renderBuckets(all, in, at)
}

func renderBuckets(all []bucketStats, in rgwBucketsInput, at time.Time) (string, error) {
	var list []bucketStats // a copy: the answer is shared through the cache
	for _, b := range all {
		if (in.Bucket == "" || b.Name() == in.Bucket) && (in.Owner == "" || b.Owner == in.Owner) {
			list = append(list, b)
		}
	}
	if len(list) == 0 && (in.Bucket != "" || in.Owner != "") {
		return "", fmt.Errorf("no bucket matches (of %d in the cluster)", len(all))
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name() < list[j].Name() })
	sort.SliceStable(list, func(i, j int) bool { return bucketOrders[in.Sort](list[i], list[j]) })
	limit := clampLimit(in.Limit, 30, 200)

	type ownerSum struct {
		name                            string
		buckets, size, objects, uploads int64
	}
	sums := map[string]*ownerSum{}
	var total ownerSum
	for _, b := range list {
		o := sums[b.Owner]
		if o == nil {
			o = &ownerSum{name: b.Owner}
			sums[b.Owner] = o
		}
		size, _ := b.size()
		for _, s := range []*ownerSum{o, &total} {
			s.buckets++
			s.size += size
			s.objects += b.objects()
			s.uploads += b.uploads()
		}
	}
	var owners []*ownerSum
	for _, k := range sortedKeys(sums) {
		owners = append(owners, sums[k])
	}
	sort.SliceStable(owners, func(i, j int) bool { return owners[i].size > owners[j].size })

	var out strings.Builder
	fmt.Fprintf(&out, "Buckets: %d, accounts: %d, %s in %s objects, unfinished multipart uploads: %d\n",
		total.buckets, len(owners), bytesHuman(total.size), count(total.objects), total.uploads)
	out.WriteString("Sizes are net, before replication or erasure coding. They are not split by storage class: see rgw_placement for the pools.\n")
	out.WriteString(readAt(at))

	out.WriteString("\nAccounts (sum of their buckets; account limits are not shown):\n")
	tw := tabwriter.NewWriter(&out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  ACCOUNT\tBUCKETS\tSIZE\tOBJECTS\tUNFINISHED UPLOADS")
	for i, o := range owners {
		if i == limit {
			break
		}
		fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%d\n", cleanName(o.name), o.buckets, bytesHuman(o.size), count(o.objects), o.uploads)
	}
	tw.Flush()
	more(&out, len(owners), limit)

	fmt.Fprintf(&out, "\nBuckets by %s:\n", in.Sort)
	tw = tabwriter.NewWriter(&out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  BUCKET\tACCOUNT\tSIZE\tOBJECTS\tUNFINISHED UPLOADS\tBUCKET LIMIT\tPLACEMENT\tINDEX SHARDS")
	for i, b := range list {
		if i == limit {
			break
		}
		size, _ := b.size()
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%d\t%s\t%s\t%d\n", cleanObject(b.Name()), cleanName(b.Owner), bytesHuman(size), count(b.objects()),
			b.uploads(), b.quotaText(), cleanObject(b.Placement), b.Shards)
	}
	tw.Flush()
	more(&out, len(list), limit)

	near, limited := 0, 0
	for _, b := range list {
		if b.quotaShare() >= 0 {
			limited++
		}
		if b.quotaShare() >= quotaWarn {
			near++
		}
	}
	if limited == 0 && in.Sort == "quota" {
		out.WriteString("\nNo listed bucket has an active limit of its own, so the order is by name. Account limits are not shown here.\n")
	}
	if near > 0 {
		fmt.Fprintf(&out, "\nBuckets at %.0f%% or more of their limit: %d (sort=quota lists them first). Writes over the limit are rejected.\n", 100*quotaWarn, near)
	}
	return out.String(), nil
}

func more(b *strings.Builder, n, limit int) {
	if n > limit {
		fmt.Fprintf(b, "  ... %d more (raise limit or use a filter)\n", n-limit)
	}
}
