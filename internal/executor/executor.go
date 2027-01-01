// Package executor runs diagnostic commands safely: no shell, fixed argv,
// a hard timeout that kills the whole process group, and bounded output.
package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// safePATH is used both for lookup and inside the child environment, so the
// service environment cannot redirect commands.
const safePATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// MaxConcurrent bounds the commands running at once. Every child process
// and the OS thread waiting for it count against the unit's TasksMax; a burst
// of parallel requests (each health_summary runs a dozen commands, the docker
// CLI alone has ~10 threads) used to reach the limit, and a Go runtime that
// cannot create a thread aborts the whole server.
const MaxConcurrent = 8

// ErrBusy is returned when no command slot frees up within the timeout.
var ErrBusy = errors.New("server busy: too many commands running at once, retry shortly")

// Executor runs commands with default limits.
type Executor struct {
	Timeout   time.Duration
	MaxOutput int
	// slots limits concurrent commands; nil means unlimited.
	slots chan struct{}
}

// New returns an Executor with the given limits and at most MaxConcurrent
// commands running at once.
func New(timeout time.Duration, maxOutput int) *Executor {
	return &Executor{Timeout: timeout, MaxOutput: maxOutput, slots: make(chan struct{}, MaxConcurrent)}
}

// Result describes one finished (or failed) command.
type Result struct {
	Argv      []string
	Stdout    string
	Stderr    string
	ExitCode  int
	Duration  time.Duration
	Timeout   time.Duration
	TimedOut  bool
	Truncated bool
	// KeptTail is set when truncation kept the end of stdout (logs).
	KeptTail bool
	NotFound bool
	// Err is set when the command could not be started or was cancelled.
	Err error
}

// OK reports whether the command ran and exited with status 0.
func (r Result) OK() bool {
	return r.Err == nil && !r.TimedOut && !r.NotFound && r.ExitCode == 0
}

// Run executes name with args using the default timeout.
func (e *Executor) Run(ctx context.Context, name string, args ...string) Result {
	return e.RunTimeout(ctx, e.Timeout, name, args...)
}

// RunTail is like Run but, when stdout exceeds the limit, keeps its end
// instead of its beginning. Use it for logs, where the newest entries come last.
func (e *Executor) RunTail(ctx context.Context, name string, args ...string) Result {
	return e.run(ctx, e.Timeout, true, e.MaxOutput, name, args...)
}

// RunTimeout executes name with args and an explicit timeout.
func (e *Executor) RunTimeout(ctx context.Context, timeout time.Duration, name string, args ...string) Result {
	return e.run(ctx, timeout, false, e.MaxOutput, name, args...)
}

// RunData runs a command whose output is machine-readable data (e.g. JSON)
// that the caller parses and condenses itself. It allows up to maxBytes so
// the data is not cut mid-document; the caller must bound what it returns.
func (e *Executor) RunData(ctx context.Context, maxBytes int, name string, args ...string) Result {
	return e.run(ctx, e.Timeout, false, maxBytes, name, args...)
}

// RunDataTimeout is RunData with an explicit timeout, for data sources that
// are slow by nature (e.g. reading every sensor record of a BMC).
func (e *Executor) RunDataTimeout(ctx context.Context, timeout time.Duration, maxBytes int, name string, args ...string) Result {
	return e.run(ctx, timeout, false, maxBytes, name, args...)
}

// StreamResult is the outcome of RunStream. OK reports only a command that
// ran to its end; Stopped and Limited tell why it was ended early.
type StreamResult struct {
	Result
	Stopped bool // the callback asked to stop
	Limited bool // more than maxBytes of output
}

// maxStreamLine bounds one line passed to a RunStream callback; the rest of
// a longer line is dropped.
const maxStreamLine = 64 << 10

// RunStream runs a command whose output is too large to keep and passes it
// to fn line by line, without the newline. The line is valid only during the
// call. The command is killed when fn returns false, after maxBytes of
// output, or at the timeout; a line cut by the kill is not passed.
func (e *Executor) RunStream(ctx context.Context, timeout time.Duration, maxBytes int64, fn func(line []byte) bool, name string, args ...string) StreamResult {
	w := &lineWriter{fn: fn, max: maxBytes}
	res := e.start(ctx, timeout, func(cancel func()) (outputBuffer, outputBuffer) {
		w.cancel = cancel
		return w, &limitedBuffer{max: max(e.MaxOutput/4, 1024)}
	}, name, args...)
	if res.OK() {
		w.flush()
	}
	return StreamResult{Result: res, Stopped: w.stopped, Limited: w.limited}
}

func (e *Executor) run(ctx context.Context, timeout time.Duration, keepTail bool, maxOut int, name string, args ...string) Result {
	res := e.start(ctx, timeout, func(func()) (outputBuffer, outputBuffer) {
		maxErr := max(e.MaxOutput/4, 1024)
		if keepTail {
			// Logs: both streams keep their newest lines (docker logs writes
			// the container's stderr to stderr).
			return &tailBuffer{max: maxOut}, &tailBuffer{max: maxErr}
		}
		return &limitedBuffer{max: maxOut}, &limitedBuffer{max: maxErr}
	}, name, args...)
	res.KeptTail = keepTail && res.Truncated
	return res
}

// start runs the command with the output buffers made by buffers, which
// receives a function that kills the command.
func (e *Executor) start(ctx context.Context, timeout time.Duration, buffers func(cancel func()) (stdout, stderr outputBuffer), name string, args ...string) Result {
	res := Result{Argv: append([]string{name}, args...), Timeout: timeout, ExitCode: -1}

	path, err := lookPath(name)
	if err != nil {
		res.NotFound = true
		res.Err = err
		return res
	}

	// Waiting for a slot is bounded by the command timeout, so a request
	// never queues longer than its command could have run.
	if e.slots != nil {
		wait := time.NewTimer(timeout)
		select {
		case e.slots <- struct{}{}:
			wait.Stop()
			defer func() { <-e.slots }()
		case <-ctx.Done():
			wait.Stop()
			res.Err = ctx.Err()
			return res
		case <-wait.C:
			res.Err = ErrBusy
			return res
		}
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, path, args...)
	cmd.Env = childEnv()
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Kill the whole process group: tools like cephadm spawn children that
	// would otherwise survive the timeout and keep the pipes open.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second

	stdout, stderr := buffers(cancel)
	cmd.Stdout, cmd.Stderr = stdout, stderr

	start := time.Now()
	err = cmd.Run()
	res.Duration = time.Since(start)
	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	res.Truncated = stdout.Truncated() || stderr.Truncated()

	var exitErr *exec.ExitError
	switch {
	case errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		res.TimedOut = true
	case ctx.Err() != nil:
		res.Err = ctx.Err()
	case errors.As(err, &exitErr):
		res.ExitCode = exitErr.ExitCode()
	case err != nil:
		res.Err = err
	default:
		res.ExitCode = 0
	}
	return res
}

// Format renders the result for an LLM: the command line, its output and any
// abnormal condition spelled out explicitly.
func (r Result) Format() string {
	var b strings.Builder
	fmt.Fprintf(&b, "$ %s\n", quoteArgv(r.Argv))
	switch {
	case r.NotFound:
		fmt.Fprintf(&b, "[command not found: %s is not installed or not in PATH]\n", r.Argv[0])
		return b.String()
	case r.TimedOut:
		fmt.Fprintf(&b, "[TIMEOUT after %s: the command did not finish; the underlying service may be hung or unreachable (e.g. no quorum)]\n", r.Timeout)
	}
	if r.KeptTail {
		b.WriteString("[output truncated: older lines omitted, showing only the most recent output; narrow the query to see earlier entries]\n")
	}
	if out := strings.TrimRight(r.Stdout, "\n"); out != "" {
		b.WriteString(out)
		b.WriteByte('\n')
	}
	if errOut := strings.TrimRight(r.Stderr, "\n"); errOut != "" {
		b.WriteString("--- stderr ---\n")
		b.WriteString(errOut)
		b.WriteByte('\n')
	}
	if r.Truncated && !r.KeptTail {
		b.WriteString("[output truncated: the end of the output was omitted; narrow the query, e.g. fewer lines or a filter]\n")
	}
	if r.Err != nil {
		fmt.Fprintf(&b, "[error: %v]\n", r.Err)
	} else if !r.TimedOut && r.ExitCode != 0 {
		fmt.Fprintf(&b, "[exit status %d]\n", r.ExitCode)
	}
	return b.String()
}

func lookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		return exec.LookPath(name)
	}
	for _, dir := range strings.Split(safePATH, ":") {
		p := dir + "/" + name
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: %w", name, exec.ErrNotFound)
}

func childEnv() []string {
	home := os.Getenv("HOME")
	if home == "" {
		home = "/root"
	}
	return []string{
		"PATH=" + safePATH,
		"HOME=" + home,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
		"PAGER=cat",
		"SYSTEMD_PAGER=",
		"SYSTEMD_COLORS=0",
		"NO_COLOR=1",
	}
}

func quoteArgv(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\$*?;|&<>()") {
			parts[i] = strconv.Quote(a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

type outputBuffer interface {
	io.Writer
	String() string
	Truncated() bool
}

// limitedBuffer keeps the first max bytes and silently discards the rest,
// reporting full writes so the child never blocks or gets EPIPE.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
			l.truncated = true
		} else {
			l.buf.Write(p)
		}
	} else if len(p) > 0 {
		l.truncated = true
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string  { return strings.ToValidUTF8(l.buf.String(), "\uFFFD") }
func (l *limitedBuffer) Truncated() bool { return l.truncated }

// tailBuffer keeps the last max bytes, starting at a line boundary once
// anything was dropped.
type tailBuffer struct {
	buf       []byte
	max       int
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	// Compact only when the buffer doubles, to keep copying amortised.
	if len(t.buf) > 2*t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	out := t.buf
	dropped := t.truncated
	if len(out) > t.max {
		out, dropped = out[len(out)-t.max:], true
	}
	if dropped {
		if i := bytes.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

func (t *tailBuffer) Truncated() bool { return t.truncated || len(t.buf) > t.max }

// lineWriter splits output into lines for RunStream and keeps none of it.
type lineWriter struct {
	fn               func([]byte) bool
	cancel           func()
	max, n           int64
	line             []byte
	stopped, limited bool
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !w.stopped && !w.limited {
		i := bytes.IndexByte(p, '\n')
		part := p
		if i >= 0 {
			part = p[:i]
		}
		if w.n += int64(len(part)) + 1; w.n > w.max {
			w.limited = true
			w.cancel()
			break
		}
		if room := maxStreamLine - len(w.line); room > 0 {
			w.line = append(w.line, part[:min(room, len(part))]...)
		}
		if i < 0 {
			break
		}
		p = p[i+1:]
		w.flush()
	}
	return n, nil // the rest is discarded, so the child never blocks
}

func (w *lineWriter) flush() {
	if len(w.line) > 0 && !w.fn(w.line) {
		w.stopped = true
		w.cancel()
	}
	w.line = w.line[:0]
}

func (w *lineWriter) String() string  { return "" }
func (w *lineWriter) Truncated() bool { return w.limited }
