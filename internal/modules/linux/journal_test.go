package linux

import (
	"errors"
	"strings"
	"testing"

	"github.com/PNT-Data-Center/omnibusmcp/internal/executor"
)

func TestFormatJournal(t *testing.T) {
	r := executor.Result{Argv: []string{"journalctl"}, Stdout: "2026-12-31T10:03:00+0000 h a: third\n" +
		"2026-12-31T10:02:00+0000 h a: second\n                          more\n" +
		"-- Boot 0123 --\n2026-12-31T10:01:00+0000 h a: first\n"}
	want := "2026-12-31T10:01:00+0000 h a: first\n-- Reboot --\n2026-12-31T10:02:00+0000 h a: second\n                          more\n2026-12-31T10:03:00+0000 h a: third\n"
	if out := formatJournal(r); !strings.HasSuffix(out, want) {
		t.Errorf("%s", out)
	}
	// An output limit drops the oldest entries, and the one it cut.
	r.Truncated, r.Stdout = true, strings.TrimSuffix(r.Stdout, "first\n")
	out := formatJournal(r)
	if !strings.Contains(out, "older lines omitted") || strings.Contains(out, "10:01:00") || !strings.HasSuffix(out, "third\n") {
		t.Errorf("%s", out)
	}
}

func TestFormatJournalEmpty(t *testing.T) {
	for _, code := range []int{0, 1} {
		out := formatJournal(executor.Result{Argv: []string{"journalctl"}, ExitCode: code})
		if !strings.Contains(out, "no matching entries") || strings.Contains(out, "exit status") {
			t.Errorf("%s", out)
		}
	}
	for _, r := range []executor.Result{{ExitCode: 1, Stderr: "Failed to open journal"}, {ExitCode: 2}, {ExitCode: -1, TimedOut: true}, {ExitCode: -1, Err: errors.New("busy")}} {
		r.Argv = []string{"journalctl"}
		if out := formatJournal(r); strings.Contains(out, "no matching entries") {
			t.Errorf("error hidden: %+v\n%s", r, out)
		}
	}
}
