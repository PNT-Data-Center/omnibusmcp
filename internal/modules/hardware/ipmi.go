package hardware

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/executor"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// ipmitool talks to the BMC through /dev/ipmi0. The interface (KCS) handles
// one request at a time, so calls are serialized and identical calls within
// cacheTTL share one result. Reading every sensor record is the slow part
// (2-3 s on an iDRAC 9, more on older BMCs); a local copy of the sensor
// definitions (SDR) cuts it to a third.
const (
	cmdTimeout     = 20 * time.Second
	sdrTimeout     = 60 * time.Second
	maxIPMIBytes   = 4 << 20
	cacheTTL       = 30 * time.Second
	sdrCacheMaxAge = 24 * time.Hour
)

var (
	ipmiSlot = make(chan struct{}, 1)
	cacheMu  sync.Mutex
	cache    = map[string]cacheEntry{}

	sdrMu  sync.Mutex
	sdrDir string // private directory for the SDR copy, made on first use

	// runIPMI executes ipmitool; tests replace it. Output is returned even
	// on failure: "fru print" exits 1 when one FRU device does not answer.
	runIPMI = func(ctx context.Context, env *registry.Env, timeout time.Duration, args []string) (string, error) {
		r := env.Exec.RunDataTimeout(ctx, timeout, maxIPMIBytes, "ipmitool", args...)
		if r.OK() && !r.Truncated {
			return r.Stdout, nil
		}
		return r.Stdout, ipmiError(r)
	}
)

type cacheEntry struct {
	at  time.Time
	out string
	err error
}

// ipmi runs "ipmitool args..." through the cache.
func ipmi(ctx context.Context, env *registry.Env, timeout time.Duration, args ...string) (string, error) {
	key := strings.Join(args, "\x00")
	if e, ok := cached(key); ok {
		return e.out, e.err
	}
	select {
	case ipmiSlot <- struct{}{}:
		defer func() { <-ipmiSlot }()
	case <-ctx.Done():
		return "", fmt.Errorf("waiting for the BMC: %w", ctx.Err())
	}
	// Another caller may have run the same command while this one waited.
	if e, ok := cached(key); ok {
		return e.out, e.err
	}
	out, err := runIPMI(ctx, env, timeout, args)
	if ctx.Err() == nil {
		cacheMu.Lock()
		now := time.Now()
		for k, e := range cache {
			if now.Sub(e.at) >= cacheTTL {
				delete(cache, k)
			}
		}
		cache[key] = cacheEntry{at: now, out: out, err: err}
		cacheMu.Unlock()
	}
	return out, err
}

func cached(key string) (cacheEntry, bool) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	e, ok := cache[key]
	if ok && time.Since(e.at) < cacheTTL {
		return e, true
	}
	return cacheEntry{}, false
}

// readSensors returns every sensor record, from the local SDR copy when
// one can be made.
func readSensors(ctx context.Context, env *registry.Env) ([]sensor, error) {
	args := []string{"-v", "sdr", "elist"}
	if p := sdrCache(ctx, env); p != "" {
		out, err := ipmi(ctx, env, sdrTimeout, append([]string{"-S", p}, args...)...)
		if list := parseSDR(out); err == nil && len(list) > 0 {
			return list, nil
		}
		// A copy that no longer matches the BMC: read from the BMC.
		os.Remove(p)
	}
	out, err := ipmi(ctx, env, sdrTimeout, args...)
	list := parseSDR(out)
	if len(list) == 0 {
		if err == nil {
			err = errors.New("ipmitool returned no sensor records")
		}
		return nil, err
	}
	return list, nil
}

// sdrCache returns a local copy of the BMC's sensor definitions, refreshed
// daily, or "" when it cannot be made. It lives in a private directory
// (the service also has a private /tmp), never at a predictable path.
func sdrCache(ctx context.Context, env *registry.Env) string {
	sdrMu.Lock()
	defer sdrMu.Unlock()
	if sdrDir == "" {
		d, err := os.MkdirTemp("", "omnibusmcp-sdr-")
		if err != nil {
			return ""
		}
		sdrDir = d
	}
	p := filepath.Join(sdrDir, "sdr.cache")
	if st, err := os.Stat(p); err == nil && st.Size() > 0 && time.Since(st.ModTime()) < sdrCacheMaxAge {
		return p
	}
	tmp := p + ".new"
	os.Remove(tmp)
	select {
	case ipmiSlot <- struct{}{}:
	case <-ctx.Done():
		return ""
	}
	_, err := runIPMI(ctx, env, sdrTimeout, []string{"sdr", "dump", tmp})
	<-ipmiSlot
	if st, serr := os.Stat(tmp); err != nil || serr != nil || st.Size() == 0 {
		os.Remove(tmp)
		return ""
	}
	if os.Rename(tmp, p) != nil {
		return ""
	}
	return p
}

// ipmiError describes a failed ipmitool run.
func ipmiError(r executor.Result) error {
	msg := strings.TrimSpace(r.Stderr)
	if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[i+1:])
	}
	switch {
	case r.NotFound:
		return errors.New("ipmitool is not installed")
	case r.TimedOut:
		return fmt.Errorf("the BMC did not answer within %s (ipmitool %s)", r.Timeout, strings.Join(r.Argv[1:], " "))
	case r.Truncated:
		return fmt.Errorf("ipmitool output larger than %d bytes", maxIPMIBytes)
	case r.Err != nil:
		return r.Err
	case strings.Contains(msg, "Could not open device"):
		return errors.New("cannot open the IPMI device: " + msg)
	case msg != "":
		return fmt.Errorf("ipmitool %s: %s", strings.Join(r.Argv[1:], " "), msg)
	}
	return fmt.Errorf("ipmitool %s exited with status %d", strings.Join(r.Argv[1:], " "), r.ExitCode)
}
