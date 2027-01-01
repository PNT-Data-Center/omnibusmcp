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

// A crash of the ceph client is retried once; an ordinary error is not.
func TestCLICrashRetried(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		calls  int
		out    string
		errMsg string
	}{
		"crash once":  {`[ $n -eq 1 ] && { echo '{"cut'; echo "free(): invalid pointer" >&2; kill -ABRT $$; }; echo '{}'`, 2, "{}", ""},
		"crash twice": {`echo '{"cut'; echo "free(): invalid pointer" >&2; kill -ABRT $$`, 2, "", "crashed twice on this host (free(): invalid pointer)"},
		"error":       {`echo "Error EINVAL: bad" >&2; exit 22`, 1, "", "Error EINVAL: bad"},
		"timeout":     {`sleep 30`, 1, "", "monitors unreachable"},
		"ok":          {`echo '{}'`, 1, "{}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			count := filepath.Join(dir, "count")
			fake := filepath.Join(dir, "ceph")
			script := "#!/bin/sh\necho x >> " + count + "\nn=$(wc -l < " + count + ")\n" + c.script + "\n"
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			old := cephCLI
			cephCLI = fake
			defer func() { cephCLI = old }()
			env := &registry.Env{Cfg: config.Default(), Exec: executor.New(2*time.Second, 64*1024)}
			out, err := runCLI(context.Background(), env, []string{"status"})
			if strings.TrimSpace(string(out)) != c.out {
				t.Errorf("output %q", out)
			}
			if (err == nil) != (c.errMsg == "") || err != nil && !strings.Contains(err.Error(), c.errMsg) {
				t.Errorf("error %v, want %q", err, c.errMsg)
			}
			calls, _ := os.ReadFile(count)
			if n := strings.Count(string(calls), "x"); n != c.calls {
				t.Errorf("%d calls, want %d", n, c.calls)
			}
		})
	}
}
