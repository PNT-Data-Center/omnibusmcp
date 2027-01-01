package ceph

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// RGW metadata is read with radosgw-admin and the administrator's key: in
// Ceph 18 every command beyond "zone get" registers a watch in the gateway
// control pool when it starts, so a read-only key is refused. The cluster
// therefore does not enforce read-only access here, this file does: only
// the commands below can be run, without a shell, and no text from an MCP
// client becomes an argument.
var (
	cmdZone      = []string{"zone", "get"}
	cmdZonegroup = []string{"zonegroup", "get"}
	cmdBuckets   = []string{"bucket", "stats"}
	cmdLCList    = []string{"lc", "list"}
	cmdGCList    = []string{"gc", "list", "--include-all"}
)

// cmdLCGet reads the rules of a bucket; b must come from "lc list".
func cmdLCGet(b lcBucket) []string { return []string{"lc", "get", "--bucket=" + b.Name()} }

const (
	adminName     = "client.admin"
	adminCacheTTL = time.Minute
	// A killed radosgw-admin leaves its watch behind for about 30 s, which
	// slows the gateways, so the limit is generous.
	adminTimeout = time.Minute
	gcMaxBytes   = 2 << 30
)

var (
	adminKeyrings = []string{"/etc/ceph/ceph.client.admin.keyring", "/etc/pve/priv/ceph.client.admin.keyring"}
	adminCLI      = "radosgw-admin" // replaced in tests
	adminSlot     = make(chan struct{}, 1)
	adminMu       sync.Mutex
	adminCache    = map[string]adminEntry{}
)

type adminEntry struct {
	at    time.Time
	value any
}

func adminArgs(s site, cmd []string) []string {
	// The service cannot write to /var/log/ceph, and the metadata cache is
	// of no use to a process that reads once.
	return append([]string{"--name", adminName, "--keyring", s.RGWAdmin, "--conf", s.Conf,
		"--log-to-file=false", "--rgw-cache-enabled=false"}, cmd...)
}

func takeAdminSlot(ctx context.Context) (release func(), err error) {
	select {
	case adminSlot <- struct{}{}:
		return func() { <-adminSlot }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for another radosgw-admin command: %w", ctx.Err())
	}
}

// adminQuery runs one of the commands above and decodes its JSON into T.
// Only the decoded value is kept: raw answers may hold credentials (the
// system key of a zone, cloud tiers of a zonegroup), so T must not name
// such fields and the answer never goes to errors or logs.
func adminQuery[T any](ctx context.Context, env *registry.Env, s site, cmd []string) (v T, at time.Time, err error) {
	if s.RGWAdmin == "" {
		return v, at, errors.New("RGW admin view is off: " + s.RGWAdminReason)
	}
	release, err := takeAdminSlot(ctx)
	if err != nil {
		return v, at, err
	}
	defer release()
	label := "radosgw-admin " + strings.Join(cmd, " ")
	key := s.RGWAdmin + "\x00" + label
	adminMu.Lock()
	for k, e := range adminCache {
		if time.Since(e.at) >= adminCacheTTL {
			delete(adminCache, k)
		}
	}
	e, ok := adminCache[key]
	adminMu.Unlock()
	if ok {
		return e.value.(T), e.at, nil
	}
	// A client that gives up must not kill the command (see adminTimeout).
	r := env.Exec.RunDataTimeout(context.WithoutCancel(ctx), adminTimeout, maxCLIBytes, adminCLI, adminArgs(s, cmd)...)
	at = time.Now()
	switch {
	case r.NotFound:
		return v, at, errors.New("radosgw-admin is not installed (package ceph-common)")
	case r.TimedOut:
		return v, at, fmt.Errorf("%s: no answer within %s", label, adminTimeout)
	case r.Truncated:
		return v, at, fmt.Errorf("%s: output larger than %s", label, bytesHuman(maxCLIBytes))
	case !r.OK():
		return v, at, fmt.Errorf("%s failed: %s", label, adminFailure(r.Stderr, r.ExitCode, r.Err))
	}
	if err := decodeFirst(label, []byte(r.Stdout), &v); err != nil {
		return v, at, fmt.Errorf("%s: the answer is not valid JSON", label)
	}
	adminMu.Lock()
	adminCache[key] = adminEntry{at: at, value: v}
	adminMu.Unlock()
	return v, at, nil
}

// adminFailure describes a failed command by its last error line.
func adminFailure(stderr string, code int, err error) string {
	if err != nil {
		return err.Error()
	}
	msg := lastLine(stderr)
	if len(msg) > 300 {
		msg = strings.ToValidUTF8(msg[:300], "") + "..."
	}
	if code < 0 {
		return "the program crashed (" + firstNonEmpty(msg, "killed by a signal") + ")"
	}
	return firstNonEmpty(msg, fmt.Sprintf("exit status %d", code))
}

// readAt says how old the data is.
func readAt(at time.Time) string {
	return fmt.Sprintf("Read at %s UTC (answers are kept for %d s).\n", at.UTC().Format("2006-01-02 15:04:05"), int(adminCacheTTL.Seconds()))
}
