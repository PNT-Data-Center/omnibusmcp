package server

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/PNT-Data-Center/omnibusmcp/internal/audit"
	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/executor"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// serveTest runs Serve on a free port and returns its address, a stop
// function and the channel with its result.
func serveTest(t *testing.T, h http.Handler) (string, func(), chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Listen = ln.Addr().String()
	ln.Close()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, cfg, nil, h) }()
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", cfg.Listen); err == nil {
			c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cfg.Listen, stop, done
}

func waitStop(t *testing.T, done chan error, limit time.Duration) {
	t.Helper()
	start := time.Now()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
		if d := time.Since(start); d > limit {
			t.Errorf("stopped after %s", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
	}
}

// A connected client, which keeps a GET open, does not delay a stop.
func TestStopWithConnectedClient(t *testing.T) {
	env := &registry.Env{Cfg: config.Default(), Exec: executor.New(5*time.Second, 64*1024)}
	s, err := NewMCPServer(Options{Env: env, Modules: []registry.Module{fakeModule{}}, Audit: audit.Discard(), Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	addr, stop, done := serveTest(t, Handler(s, testToken, audit.Discard(), nil))
	cs, err := connect(t, "http://"+addr+"/mcp", testToken)
	if err != nil {
		t.Fatal(err)
	}
	toolNames(t, cs)
	time.Sleep(200 * time.Millisecond) // let the client open its GET
	stop()
	waitStop(t, done, 2*time.Second)
}

// A running call may finish; one that does not is cut off without an error.
func TestStopWithRunningCall(t *testing.T) {
	old := shutdownGrace
	shutdownGrace = time.Second
	defer func() { shutdownGrace = old }()
	for name, d := range map[string]time.Duration{"finishes": 300 * time.Millisecond, "hangs": time.Minute} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			addr, stop, done := serveTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-time.After(d):
				case <-r.Context().Done():
				}
			}))
			got := make(chan error, 1)
			go func() {
				resp, err := http.Post("http://"+addr+"/", "text/plain", nil)
				if err == nil {
					resp.Body.Close()
				}
				got <- err
			}()
			<-started
			stop()
			waitStop(t, done, 3*time.Second)
			if err := <-got; (err == nil) != (name == "finishes") {
				t.Errorf("call: %v", err)
			}
		})
	}
}
