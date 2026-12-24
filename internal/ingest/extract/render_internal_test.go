package extract

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestRenderPagesForOCRTimeLimits: slow pages are rendered one by one after a
// timeout, and a renderer that hangs is given up.
func TestRenderPagesForOCRTimeLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	defer func(idle, timeout time.Duration) { ocrRenderIdle, ocrRenderTimeout = idle, timeout }(ocrRenderIdle, ocrRenderTimeout)
	var lastCalls string
	var lastErr error
	render := func(perPage string, pages ...int) (map[int]string, int) {
		t.Helper()
		dir := t.TempDir()
		bin, calls := filepath.Join(dir, "lit"), filepath.Join(dir, "calls")
		script := `#!/bin/sh
while [ $# -gt 0 ]; do
  [ "$1" = "-o" ] && out=$2
  [ "$1" = "--target-pages" ] && pages=$2
  shift
done
echo "$pages" >> '` + calls + `'
had_ifs=${IFS+set}
saved_ifs=$IFS
IFS=,
set -- $pages
if [ "$had_ifs" = set ]; then IFS=$saved_ifs; else unset IFS; fi
for p in "$@"; do
  ` + perPage + `
  echo page > "$out/page_$p.png"
done
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := renderPagesForOCR(context.Background(), bin, filepath.Join(dir, "a.pdf"), pages, filepath.Join(dir, "out"))
		lastErr = err
		if err == nil {
			t.Fatal("no error although the first call ran into its limit")
		}
		raw, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		lastCalls = string(raw)
		return got, strings.Count(lastCalls, "\n")
	}

	// Four pages together exceed the limit of a call, and all calls together the
	// limit without progress, but every page succeeds alone.
	ocrRenderIdle, ocrRenderTimeout = 4*time.Second, 2*time.Second
	if got, n := render("exec 2>&-; sleep 0.7", 1, 2, 3, 4); len(got) != 4 || n != 5 {
		t.Errorf("slow pages: %d of 4 rendered in %d calls, want all in 5 (err=%v, calls=%q)", len(got), n, lastErr, lastCalls)
	}

	// The first five pages hang; the others must still get their turn.
	// Keep the production 4:1 idle-to-timeout ratio so five neighboring hangs
	// still exhaust ocrRenderIdle if retried in page order, while leaving
	// headroom under CI CPU load for the first healthy interleaved page.
	ocrRenderIdle, ocrRenderTimeout = 4*time.Second, time.Second
	if got, n := render("[ $p -le 5 ] && exec sleep 30", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16); len(got) != 11 {
		t.Errorf("hanging pages: %d rendered in %d calls, want the other 11 (err=%v, calls=%q)", len(got), n, lastErr, lastCalls)
	}

	ocrRenderIdle, ocrRenderTimeout = 500*time.Millisecond, 300*time.Millisecond
	if got, n := render("exec sleep 30", 1, 2, 3, 4, 5, 6, 7, 8); len(got) != 0 || n > 3 {
		t.Errorf("hanging renderer: %d pages in %d calls, want none and an early end (err=%v, calls=%q)", len(got), n, lastErr, lastCalls)
	}
}

// TestOCRFirstPage: the attempts at a document begin with different pages, also
// if pages are then rendered in steps.
func TestOCRFirstPage(t *testing.T) {
	for n := 4; n <= 200; n++ {
		starts, groups := map[int]bool{}, map[int]bool{}
		for attempt := range 4 {
			first := ocrFirstPage(n, attempt)
			if first < 0 || first >= n {
				t.Fatalf("%d pages, attempt %d: starts at %d", n, attempt, first)
			}
			starts[first], groups[first%ocrRenderStep] = true, true
		}
		if len(starts) != 4 || (n >= 2*ocrRenderStep && len(groups) < 2) {
			t.Errorf("%d pages: starts %v", n, starts)
		}
	}
}

func TestOCRDocumentLimitQuickFailures(t *testing.T) {
	failed := fmt.Errorf("%w: HTTP 500", ErrOCRTransient)
	limit := &ocrDocumentLimit{}
	for range 10 {
		limit.note(failed, 5*time.Second)
	}
	limit.note(nil, time.Second)
	for i := range 12 {
		if err := limit.skip(1); err != nil {
			t.Fatalf("closed after %d quick failures: %v", i, err)
		}
		limit.note(failed, 5*time.Second)
	}
	if err := limit.skip(1); !errors.Is(err, ErrOCRTransient) {
		t.Fatalf("still open after a minute of failures: %v", err)
	}
	limit.note(nil, time.Second)
	if limit.skip(1) == nil {
		t.Fatal("a late page reopened it")
	}
}
