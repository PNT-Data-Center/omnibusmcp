package containers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/executor"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// callLogs calls containers_logs through an MCP client, with script in
// place of the docker command.
func callLogs(t *testing.T, script string, args map[string]any) string {
	t.Helper()
	fake := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := dockerCLI
	dockerCLI = fake
	defer func() { dockerCLI = old }()

	env := &registry.Env{Cfg: config.Default(), Exec: executor.New(10*time.Second, 64*1024)}
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	for _, tool := range New().Tools(env) {
		tool.Install(s, func(_ context.Context, _ *mcp.CallToolRequest, _ *registry.Tool, _ any, next func() (string, error)) (string, error) {
			return next()
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "containers_logs", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// The gateway's access log and applications log presigned S3 URLs, whose
// query is a credential.
func TestLogsHidePresignedURLs(t *testing.T) {
	const lines = `cat <<'X'
2026-12-31T10:00:00Z beast: 0x7f09: 192.0.2.10 - user1 [31/Dec/2026:10:00:00.000 +0000] "GET /bucket1/a?X-Amz-Credential=SECRETCRED&other=SECRETQUERY&X-Amz-Signature=SECRETSIG HTTP/1.1" 200 5
2026-12-31T10:00:01Z app: fetching https://s3.example.com/b/c?page=2&X-Amz-Signature=SECRETSIG
2026-12-31T10:00:02Z plain line
X
`
	for name, c := range map[string]struct {
		script string
		args   map[string]any
		want   []string
	}{
		"tail":   {lines, map[string]any{"container": "rgw"}, []string{`"GET /bucket1/a?*** HTTP/1.1" 200`, "?page=2&X-Amz-Signature=***", "plain line"}},
		"grep":   {lines, map[string]any{"container": "rgw", "grep": "signature"}, []string{`"GET /bucket1/a?*** HTTP/1.1" 200`, "?page=2&X-Amz-Signature=***", "2 matching line(s)"}},
		"stderr": {"(" + strings.TrimSuffix(lines, "\n") + "\n) >&2\n", map[string]any{"container": "rgw", "grep": "beast"}, []string{"/bucket1/a?***", "[stderr]"}},
		"failed": {lines + "exit 1\n", map[string]any{"container": "rgw", "grep": "beast"}, []string{"/bucket1/a?***"}},
	} {
		t.Run(name, func(t *testing.T) {
			out := callLogs(t, c.script, c.args)
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			if strings.Contains(out, "SECRET") {
				t.Errorf("credential shown:\n%s", out)
			}
		})
	}
}
