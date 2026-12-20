package autoreview

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGoPerfLifecycleAnalyzer_EscapeAndLockLeak(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	tmpParent := t.TempDir()
	t.Setenv("TMPDIR", tmpParent)

	// Subtest 1: Clean baseline — pre-existing escape (shifted), still inlineable,
	// defer Unlock, unlocked channel op, and capped allocations must emit 0 net-new
	// escape or lifecycle diagnostics.
	t.Run("CleanBaseline", func(t *testing.T) {
		baseFiles := map[string]string{
			"go.mod": "module example.com/perfclean\n\ngo 1.24\n",
			"pkg/clean.go": `package pkg

import "sync"

type Service struct {
	mu sync.Mutex
	ch chan int
}

func PreExistingEscape(x int) *int {
	v := x
	return &v
}

func InlineHelper(x int) int {
	return x + 1
}

func (s *Service) SafeLock(bad bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bad {
		return -1
	}
	return 1
}

func (s *Service) SafeExplicitUnlock(bad bool) int {
	s.mu.Lock()
	if bad {
		s.mu.Unlock()
		return -1
	}
	s.mu.Unlock()
	s.ch <- 42
	return 1
}

func (s *Service) SafeNonBlockingSelect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.ch <- 1:
	default:
	}
}

func SafeAllocIfCap(size int) []byte {
	if size < 0 || size > 4096 {
		return nil
	}
	return make([]byte, size)
}

func SafeAllocMin(size int) []byte {
	n := min(size, 1024)
	return make([]byte, n)
}
`,
		}
		headFiles := map[string]string{
			"pkg/clean.go": `package pkg

// shifted comment to verify line-shift tolerance

import "sync"

type Service struct {
	mu sync.Mutex
	ch chan int
}

func PreExistingEscape(x int) *int {
	v := x
	return &v
}

func InlineHelper(x int) int {
	return x + 2
}

func (s *Service) SafeLock(bad bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bad {
		return -1
	}
	return 2
}

func (s *Service) SafeExplicitUnlock(bad bool) int {
	s.mu.Lock()
	if bad {
		s.mu.Unlock()
		return -1
	}
	s.mu.Unlock()
	s.ch <- 42
	return 2
}

func (s *Service) SafeNonBlockingSelect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.ch <- 1:
	default:
	}
}

func SafeAllocIfCap(size int) []byte {
	if size < 0 || size > 4096 {
		return nil
	}
	return make([]byte, size)
}

func SafeAllocMin(size int) []byte {
	n := min(size, 1024)
	return make([]byte, n)
}
`,
		}

		repoDir, baseSHA, headSHA := initGoStaticFixtureRepo(t, baseFiles, headFiles)
		hunks, err := GetDiffHunks(context.Background(), repoDir, baseSHA, headSHA)
		if err != nil {
			t.Fatalf("GetDiffHunks: %v", err)
		}

		analyzer := &GoStaticAnalyzer{
			Timeout:            60 * time.Second,
			DisableStaticcheck: true,
		}
		res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
			Repo:         "example/perfclean",
			RepoDir:      repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Language:     "go",
			ChangedFiles: []string{"pkg/clean.go"},
			DiffHunks:    hunks,
		})
		if err != nil {
			t.Fatalf("AnalyzeDiff unexpected error: %v", err)
		}
		if res.Skipped {
			t.Fatalf("AnalyzeDiff unexpectedly skipped: %s", res.SkipReason)
		}
		for _, d := range res.Diagnostics {
			if d.Analyzer == goEscapeAnalyzerName || d.Analyzer == goLifecycleAnalyzerName {
				t.Fatalf("expected 0 escape/lifecycle diagnostics on clean baseline, got: %+v", res.Diagnostics)
			}
		}
		if wtCount := countGitWorktrees(t, repoDir); wtCount != 1 {
			t.Fatalf("expected 1 git worktree after clean run, got %d", wtCount)
		}
	})

	// Subtest 2: Regressions — net-new heap escape, lost inlining, missing
	// Unlock on early return, blocking channel op while holding lock, and
	// unbounded make([]byte, size) from parameter without cap check.
	t.Run("Regressions", func(t *testing.T) {
		baseFiles := map[string]string{
			"go.mod": "module example.com/perfreg\n\ngo 1.24\n",
			"pkg/reg.go": `package pkg

import "sync"

var sink int

type Worker struct {
	mu sync.Mutex
	ch chan int
}

func PreExisting(x int) *int {
	v := x
	return &v
}

func HotValue(x int) int {
	return x + 1
}

func FormerlyInlineable(x int) int {
	return x * 2
}

func (w *Worker) Handle(bad bool) int {
	return 0
}

func (w *Worker) SendLocked() {
}

func AllocBuffer(size int) []byte {
	return nil
}
`,
		}

		headFiles := map[string]string{
			"pkg/reg.go": `package pkg

// shifted comment

import "sync"

var sink int

type Worker struct {
	mu sync.Mutex
	ch chan int
}

func PreExisting(x int) *int {
	v := x
	return &v
}

func HotValue(x int) int {
	escaped := x + 1
	sink = escaped
	return *(&escaped)
}

func FormerlyInlineable(x int) int {
	sum := x
	for i := 0; i < 20; i++ {
		if i%3 == 0 {
			sum += (i * x) ^ (sum + 1)
			sink += sum * 3
		} else if i%3 == 1 {
			sum -= (i + x) * (sum - 2)
			sink -= sum * 5
		} else {
			sum += (sum >> 1) + i*i
			sink ^= sum + i
		}
		sink += sum + x*i
		sum ^= sink & 0xff
	}
	return sum
}

func (w *Worker) Handle(bad bool) int {
	w.mu.Lock()
	if bad {
		return -1
	}
	w.mu.Unlock()
	return 1
}

func (w *Worker) SendLocked() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ch <- 7
}

func AllocBuffer(size int) []byte {
	return make([]byte, size)
}
`,
		}

		// Replace HotValue with an unmistakable net-new escape using interface/pointer return.
		headFiles["pkg/reg.go"] = strings.Replace(
			headFiles["pkg/reg.go"],
			`func HotValue(x int) int {
	escaped := x + 1
	sink = escaped
	return *(&escaped)
}`,
			`var anySink any

func HotValue(x int) int {
	escaped := x + 1
	anySink = &escaped
	return escaped
}`,
			1,
		)

		repoDir, baseSHA, headSHA := initGoStaticFixtureRepo(t, baseFiles, headFiles)
		hunks, err := GetDiffHunks(context.Background(), repoDir, baseSHA, headSHA)
		if err != nil {
			t.Fatalf("GetDiffHunks: %v", err)
		}

		analyzer := &GoStaticAnalyzer{
			Timeout:            60 * time.Second,
			DisableStaticcheck: true,
		}

		// Warm build cache once, then assert warm-cache single-package wall time < 5s.
		if _, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
			Repo:         "example/perfreg",
			RepoDir:      repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Language:     "go",
			ChangedFiles: []string{"pkg/reg.go"},
			DiffHunks:    hunks,
		}); err != nil {
			t.Fatalf("warmup AnalyzeDiff: %v", err)
		}

		start := time.Now()
		res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
			Repo:         "example/perfreg",
			RepoDir:      repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Language:     "go",
			ChangedFiles: []string{"pkg/reg.go"},
			DiffHunks:    hunks,
		})
		elapsed := time.Since(start)
		t.Logf("warm single-package AnalyzeDiff took %v (skipped=%v reason=%q diags=%d)", elapsed, res.Skipped, res.SkipReason, len(res.Diagnostics))
		if err != nil {
			t.Fatalf("AnalyzeDiff unexpected error: %v", err)
		}
		if res.Skipped {
			t.Fatalf("AnalyzeDiff unexpectedly skipped: %s", res.SkipReason)
		}
		if elapsed >= 5*time.Second {
			t.Fatalf("warm single-package AnalyzeDiff took %v, want < 5s", elapsed)
		}

		var (
			foundHeapEscape  bool
			foundPreExisting bool
			foundLostInline  bool
			foundLockLeak    bool
			foundBlockingOp  bool
			foundUnbounded   bool
		)
		for _, d := range res.Diagnostics {
			switch {
			case d.Analyzer == goEscapeAnalyzerName && d.Category == "performance" &&
				(d.Rule == "heap-escape" || d.Rule == "moved-to-heap") &&
				strings.Contains(d.Message, "HotValue"):
				foundHeapEscape = true
			case d.Analyzer == goEscapeAnalyzerName && strings.Contains(d.Message, "PreExisting"):
				foundPreExisting = true
			case d.Analyzer == goEscapeAnalyzerName && d.Category == "performance" &&
				d.Rule == "lost-inlining" && strings.Contains(d.Message, "FormerlyInlineable"):
				foundLostInline = true
			case d.Analyzer == goLifecycleAnalyzerName &&
				(d.Category == "concurrency" || d.Category == "bug") &&
				d.Rule == "resource-leak-early-return" && strings.Contains(d.Message, "Lock"):
				foundLockLeak = true
			case d.Analyzer == goLifecycleAnalyzerName && d.Category == "concurrency" &&
				d.Rule == "blocking-op-while-locked" && strings.Contains(d.Message, "channel send"):
				foundBlockingOp = true
			case d.Analyzer == goLifecycleAnalyzerName && d.Category == "security" &&
				d.Rule == "unbounded-alloc-from-input" && strings.Contains(d.Message, "size"):
				foundUnbounded = true
			}
		}

		if !foundHeapEscape {
			t.Errorf("expected net-new heap escape diagnostic for HotValue, got: %+v", res.Diagnostics)
		}
		if foundPreExisting {
			t.Errorf("pre-existing escape in PreExisting should be suppressed, got: %+v", res.Diagnostics)
		}
		if !foundLostInline {
			t.Errorf("expected lost-inlining diagnostic for FormerlyInlineable, got: %+v", res.Diagnostics)
		}
		if !foundLockLeak {
			t.Errorf("expected resource-leak-early-return diagnostic for missing Unlock(), got: %+v", res.Diagnostics)
		}
		if !foundBlockingOp {
			t.Errorf("expected blocking-op-while-locked diagnostic for channel send under Lock, got: %+v", res.Diagnostics)
		}
		if !foundUnbounded {
			t.Errorf("expected unbounded-alloc-from-input diagnostic for make([]byte, size), got: %+v", res.Diagnostics)
		}

		if wtCount := countGitWorktrees(t, repoDir); wtCount != 1 {
			t.Fatalf("expected 1 git worktree after regression run, got %d", wtCount)
		}
	})

	// Verify 0 leaked temp worktree directories across both subtests.
	entries, err := os.ReadDir(tmpParent)
	if err != nil {
		t.Fatalf("ReadDir(tmpParent): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leaked temp entries in %s, got %d", tmpParent, len(entries))
	}
}

func TestGoPerfLifecycleAnalyzer_ParseAndCapAndSubcommandGuard(t *testing.T) {
	// Subcommand guard allows only vet and build; strictly forbids test/run/generate.
	for _, allowed := range []string{"vet", "build"} {
		if err := validateGoSubcommand(allowed); err != nil {
			t.Fatalf("validateGoSubcommand(%q) unexpected err: %v", allowed, err)
		}
	}
	for _, forbidden := range []string{"test", "run", "generate", "install"} {
		if err := validateGoSubcommand(forbidden); err == nil {
			t.Fatalf("expected validateGoSubcommand(%q) to fail", forbidden)
		}
	}

	wtRoot := "/tmp/wt"
	modRoot := "/tmp/wt/submod"
	// Escapes to heap (exact suffix matches, duplicate -m=2 header ignored).
	if ev, ok := parseGoEscapeLine("./pkg/a.go:12:5: buf escapes to heap", wtRoot, modRoot); !ok ||
		ev.kind != goEscapeHeap || ev.relPath != "submod/pkg/a.go" || ev.line != 12 || ev.symbol != "buf" {
		t.Fatalf("unexpected parseGoEscapeLine heap result: ok=%v ev=%+v", ok, ev)
	}
	if _, ok := parseGoEscapeLine("./pkg/a.go:12:5: buf escapes to heap in Foo:", wtRoot, modRoot); ok {
		t.Fatalf("expected duplicate -m=2 header line ending in ':' to be ignored")
	}
	if ev, ok := parseGoEscapeLine("./pkg/a.go:8:2: moved to heap: v", wtRoot, modRoot); !ok ||
		ev.kind != goEscapeMovedToHeap || ev.symbol != "v" || ev.relPath != "submod/pkg/a.go" {
		t.Fatalf("unexpected parseGoEscapeLine moved-to-heap result: ok=%v ev=%+v", ok, ev)
	}
	if ev, ok := parseGoEscapeLine("./pkg/a.go:3:6: can inline (*Svc).Run with cost 12 as: method(*Svc) func() {}", wtRoot, modRoot); !ok ||
		ev.kind != goInlineCan || ev.funcKey != "(*Svc).Run" {
		t.Fatalf("unexpected parseGoEscapeLine can inline result: ok=%v ev=%+v", ok, ev)
	}
	if ev, ok := parseGoEscapeLine("./pkg/a.go:15:6: cannot inline Hot: function too complex: cost 91 exceeds budget 80", wtRoot, modRoot); !ok ||
		ev.kind != goInlineCannot || ev.funcKey != "Hot" || !strings.Contains(ev.message, "cost 91") {
		t.Fatalf("unexpected parseGoEscapeLine cannot inline result: ok=%v ev=%+v", ok, ev)
	}

	// Escape diagnostic cap enforces max 10, prioritizing InDiffHunk == true.
	var many []StaticDiagnostic
	for i := 0; i < 15; i++ {
		many = append(many, StaticDiagnostic{
			Analyzer:   goEscapeAnalyzerName,
			Path:       "pkg/a.go",
			Line:       i + 1,
			Category:   "performance",
			Rule:       "heap-escape",
			Message:    fmt.Sprintf("v%d escapes to heap", i),
			InDiffHunk: i >= 10, // 5 in-hunk items should all survive at the top
		})
	}
	capped := capEscapeDiagnostics(many, maxGoEscapeDiagnostics)
	if len(capped) != maxGoEscapeDiagnostics {
		t.Fatalf("capEscapeDiagnostics len = %d, want %d", len(capped), maxGoEscapeDiagnostics)
	}
	for i := 0; i < 5; i++ {
		if !capped[i].InDiffHunk {
			t.Fatalf("expected capped[%d] to be InDiffHunk=true, got %+v", i, capped[i])
		}
	}
}

func TestGoPerfLifecycleAnalyzer_OpenLeakAndFailOpenCompileError(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	// Verify Open() early-return leak detection while skipping err != nil and
	// ownership transfer (return f, nil).
	tmpSrc := `package sample

import "os"

func LeakFile(path string, bad bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if bad {
		return os.ErrInvalid
	}
	return f.Close()
}

func ReturnOwnership(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(full, []byte(tmpSrc), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"sample.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)
	if len(diags) != 1 {
		t.Fatalf("expected exactly 1 Open leak diagnostic (LeakFile only), got %+v", diags)
	}
	if diags[0].Rule != "resource-leak-early-return" || !strings.Contains(diags[0].Message, "Open") || diags[0].Line != 11 {
		t.Fatalf("unexpected Open leak diag: %+v", diags[0])
	}

	// Verify fail-open on compile error (e.g. missing symbol / cross-OS build error).
	repoDir, baseSHA, headSHA := initGoStaticFixtureRepo(t,
		map[string]string{
			"go.mod":     "module example.com/failopen\n\ngo 1.24\n",
			"pkg/bad.go": "package pkg\nfunc F() int { return 1 }\n",
		},
		map[string]string{
			"pkg/bad.go": "package pkg\nfunc F() int { return undefinedSymbol }\n",
		},
	)
	hunks, err := GetDiffHunks(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("GetDiffHunks: %v", err)
	}
	analyzer := &GoStaticAnalyzer{
		Timeout:            60 * time.Second,
		DisableStaticcheck: true,
	}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "go",
		ChangedFiles: []string{"pkg/bad.go"},
		DiffHunks:    hunks,
	})
	if err != nil {
		t.Fatalf("expected fail-open on compile error, got err: %v", err)
	}
	if !strings.Contains(res.SkipReason, "go build -gcflags=-m") {
		t.Fatalf("expected compact note about go build -gcflags=-m failure, got SkipReason=%q", res.SkipReason)
	}
}

func TestGoPerfLifecycleAnalyzer_TaintWireAndBufferGrow(t *testing.T) {
	src := `package sample

import (
	"bytes"
	"encoding/binary"
)

func WireAlloc(hdr []byte) []byte {
	n := binary.BigEndian.Uint32(hdr)
	return make([]byte, n)
}

func GrowUncapped(n int) {
	var b bytes.Buffer
	b.Grow(n)
}

func SafeSliceCopy(src []byte) []byte {
	return make([]byte, len(src))
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "wire.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"wire.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)
	if len(diags) != 2 {
		t.Fatalf("expected 2 unbounded alloc diagnostics (WireAlloc + GrowUncapped), got %+v", diags)
	}
	for _, d := range diags {
		if d.Category != "security" || d.Rule != "unbounded-alloc-from-input" {
			t.Fatalf("unexpected diag: %+v", d)
		}
	}
}

func TestGoPerfLifecycleAnalyzer_CodexPR620Regressions(t *testing.T) {
	src := `package sample

import (
	"os"
	"sync"
)

type Holder struct {
	f *os.File
}

// 1. PRRT_kwDOV7_xSs7GdVX_: if/else newly acquired locks must merge into curLocked.
func IfElseAcquireBlocking(b bool, mu *sync.Mutex, ch chan int) {
	if b {
		mu.Lock()
	} else {
		mu.Lock()
	}
	defer mu.Unlock()
	ch <- 1
}

func IfElseUnlockBothSafe(b bool, mu *sync.Mutex, ch chan int) {
	mu.Lock()
	if b {
		mu.Unlock()
	} else {
		mu.Unlock()
	}
	ch <- 1
}

// 2. PRRT_kwDOV7_xSs7GdVYB: switch must propagate merged surviving branch state.
func SwitchUnlockAllWithDefaultSafe(b bool, mu *sync.Mutex, ch chan int) {
	mu.Lock()
	switch b {
	case true:
		mu.Unlock()
	default:
		mu.Unlock()
	}
	ch <- 1
}

func SwitchUnlockNoDefaultWarns(b bool, mu *sync.Mutex, ch chan int) {
	mu.Lock()
	switch b {
	case true:
		mu.Unlock()
	case false:
		mu.Unlock()
	}
	ch <- 1
}

// 3. PRRT_kwDOV7_xSs7GdVYC: returning derived data (f.Stat()) is not ownership transfer.
func ReturnStatLeaks() (os.FileInfo, error) {
	f, err := os.Open("x")
	if err != nil {
		return nil, err
	}
	return f.Stat()
}

func ReturnDirectFileSafe() (*os.File, error) {
	f, err := os.Open("x")
	if err != nil {
		return nil, err
	}
	return f, nil
}

func ReturnCompositeFileSafe() (*Holder, error) {
	f, err := os.Open("x")
	if err != nil {
		return nil, err
	}
	return &Holder{f: f}, nil
}

func ReturnCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	return f.Close()
}

// 4. PRRT_kwDOV7_xSs7GdVYE: min must have at least one bounded operand to clear taint.
func MinTwoTaintedDirect(n, m int) []byte {
	return make([]byte, min(n, m))
}

func MinTwoTaintedLocal(n, m int) []byte {
	k := min(n, m)
	return make([]byte, k)
}

func MinReassignedToUncapped(n, m int) []byte {
	k := min(n, 1024)
	k = min(n, m)
	return make([]byte, k)
}

func MinOneBoundedDirectSafe(n int) []byte {
	return make([]byte, min(n, 1024))
}

func MinOneBoundedLocalSafe(n int) []byte {
	k := min(n, 1024)
	return make([]byte, k)
}

func MinOneCappedParamSafe(n, limit int) []byte {
	if limit > 4096 {
		return nil
	}
	k := min(n, limit)
	return make([]byte, k)
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	hasDiag := func(line int, rule string) bool {
		for _, d := range diags {
			if d.Line == line && d.Rule == rule {
				return true
			}
		}
		return false
	}

	// Verify exact expected diagnostics (by line number in src above).
	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	// 1. IfElseAcquireBlocking must report blocking-op-while-locked.
	if !hasDiag(lineOf("ch <- 1")+0, "blocking-op-while-locked") {
		t.Errorf("expected blocking-op-while-locked for IfElseAcquireBlocking, got: %+v", diags)
	}
	// IfElseUnlockBothSafe must emit 0 diagnostics.
	for _, d := range diags {
		if d.Line >= lineOf("func IfElseUnlockBothSafe") && d.Line <= lineOf("func SwitchUnlockAllWithDefaultSafe") {
			t.Errorf("unexpected diag in IfElseUnlockBothSafe: %+v", d)
		}
	}

	// 2. SwitchUnlockAllWithDefaultSafe must emit 0 diagnostics.
	for _, d := range diags {
		if d.Line >= lineOf("func SwitchUnlockAllWithDefaultSafe") && d.Line <= lineOf("func SwitchUnlockNoDefaultWarns") {
			t.Errorf("unexpected diag in SwitchUnlockAllWithDefaultSafe: %+v", d)
		}
	}
	// SwitchUnlockNoDefaultWarns must emit blocking-op-while-locked AND lock leak.
	switchWarnStart := lineOf("func SwitchUnlockNoDefaultWarns")
	switchWarnEnd := lineOf("func ReturnStatLeaks")
	var foundSwitchBlocking, foundSwitchLeak bool
	for _, d := range diags {
		if d.Line >= switchWarnStart && d.Line < switchWarnEnd {
			if d.Rule == "blocking-op-while-locked" {
				foundSwitchBlocking = true
			}
			if d.Rule == "resource-leak-early-return" {
				foundSwitchLeak = true
			}
		}
	}
	if !foundSwitchBlocking || !foundSwitchLeak {
		t.Errorf("expected blocking+leak diags in SwitchUnlockNoDefaultWarns, got: %+v", diags)
	}

	// 3. ReturnStatLeaks must report resource-leak-early-return on `return f.Stat()`.
	if !hasDiag(lineOf("return f.Stat()"), "resource-leak-early-return") {
		t.Errorf("expected resource-leak-early-return for ReturnStatLeaks, got: %+v", diags)
	}
	for _, d := range diags {
		if d.Line >= lineOf("func ReturnDirectFileSafe") && d.Line < lineOf("func MinTwoTaintedDirect") {
			t.Errorf("unexpected diag in safe return functions: %+v", d)
		}
	}

	// 4. Min* tainted cases must emit unbounded-alloc-from-input; bounded cases must not.
	if !hasDiag(lineOf("return make([]byte, min(n, m))"), "unbounded-alloc-from-input") {
		t.Errorf("expected unbounded-alloc-from-input for MinTwoTaintedDirect, got: %+v", diags)
	}
	var minLocalDiags, minReassignDiags int
	for _, d := range diags {
		if d.Rule != "unbounded-alloc-from-input" {
			continue
		}
		switch {
		case d.Line >= lineOf("func MinTwoTaintedLocal") && d.Line < lineOf("func MinReassignedToUncapped"):
			minLocalDiags++
		case d.Line >= lineOf("func MinReassignedToUncapped") && d.Line < lineOf("func MinOneBoundedDirectSafe"):
			minReassignDiags++
		case d.Line >= lineOf("func MinOneBoundedDirectSafe"):
			t.Errorf("unexpected diag in bounded min function: %+v", d)
		}
	}
	if minLocalDiags != 1 {
		t.Errorf("expected 1 unbounded-alloc-from-input in MinTwoTaintedLocal, got %d (all: %+v)", minLocalDiags, diags)
	}
	if minReassignDiags != 1 {
		t.Errorf("expected 1 unbounded-alloc-from-input in MinReassignedToUncapped, got %d (all: %+v)", minReassignDiags, diags)
	}
}

func TestGoPerfLifecycleAnalyzer_CodexPR620Round2Regressions(t *testing.T) {
	src := `package sample

import (
	"os"
	"sync"
)

// 1. PRRT_kwDOV7_xSs7GdZnb: require a proven bound on the opposite comparison operand.
func GuardTwoTaintedEarlyReturn(n, m int) []byte {
	if n > m {
		return nil
	}
	return make([]byte, n)
}

func GuardTwoTaintedPositive(n, m int) []byte {
	if n < m {
		return make([]byte, n)
	}
	return nil
}

func GuardTwoTaintedFlipped(n, m int) []byte {
	if m < n {
		return nil
	}
	return make([]byte, n)
}

func GuardTwoTaintedElse(n, m int) []byte {
	if n > m {
		return nil
	} else {
		return make([]byte, n)
	}
}

func GuardTaintedBoundCappedFirstSafe(n, m int) []byte {
	if m > 1024 {
		return nil
	}
	if n > m {
		return nil
	}
	return make([]byte, n)
}

func GuardPositiveConstSafe(n int) []byte {
	if n <= 1024 {
		return make([]byte, n)
	}
	return nil
}

func GuardNegativeConstSafe(n int) []byte {
	if 1024 < n {
		return nil
	}
	return make([]byte, n)
}

// 2. PRRT_kwDOV7_xSs7GdZnd: invalidate established caps when assignments enlarge a size.
func CapEnlargedMul(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = n * 1000000000
	return make([]byte, n)
}

func CapEnlargedMulAssign(n int) []byte {
	if n > 1024 {
		return nil
	}
	n *= 1000000000
	return make([]byte, n)
}

func CapEnlargedAdd(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = n + 1000000000
	return make([]byte, n)
}

func CapEnlargedShlAssign(n int) []byte {
	if n > 1024 {
		return nil
	}
	n <<= 20
	return make([]byte, n)
}

func CapEnlargedInBranch(n int, b bool) []byte {
	if n > 1024 {
		return nil
	}
	if b {
		n = n * 1000000000
	}
	return make([]byte, n)
}

func CapReassignedConstSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = 256
	return make([]byte, n)
}

func CapSubInvalidatesCapWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = n - 1
	return make([]byte, n)
}

func CapNonEnlargingDivSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = n / 2
	return make([]byte, n)
}

func CapNonEnlargingShrSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = n >> 1
	return make([]byte, n)
}

func CapSubCompoundInvalidatesCapWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	n -= 1
	n /= 2
	n >>= 1
	return make([]byte, n)
}

func CapReassignedMinSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	n = min(n*1000000000, 512)
	return make([]byte, n)
}

// 3. PRRT_kwDOV7_xSs7GdZng: propagate surviving resource states from select clauses.
func SelectDefaultUnlockSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	select {
	default:
		mu.Unlock()
	}
	ch <- 1
}

func SelectAllClausesUnlockSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	select {
	case <-ch:
		mu.Unlock()
	default:
		mu.Unlock()
	}
	ch <- 1
}

func SelectPartialUnlockWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	select {
	case <-ch:
		mu.Unlock()
	default:
	}
	ch <- 1
}

func SelectAllClausesReturnSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	select {
	case <-ch:
		mu.Unlock()
		return
	default:
		mu.Unlock()
		return
	}
}

// 4. PRRT_kwDOV7_xSs7GdZnl: recognize ownership transfer through named return values.
func NamedReturnOpenSafe() (f *os.File, err error) {
	f, err = os.Open("x")
	if err != nil {
		return
	}
	return
}

func NamedReturnDifferentVarLeaks() (f *os.File, err error) {
	g, err := os.Open("x")
	if err != nil {
		return
	}
	_ = g
	return
}

func NamedReturnExplicitNilLeaks(bad bool) (f *os.File, err error) {
	f, err = os.Open("x")
	if err != nil {
		return
	}
	if bad {
		return nil, os.ErrInvalid
	}
	return
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex_r2.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex_r2.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Comparison guard operand proof.
	expectRule("GuardTwoTaintedEarlyReturn", "GuardTwoTaintedPositive", "unbounded-alloc-from-input", 1)
	expectRule("GuardTwoTaintedPositive", "GuardTwoTaintedFlipped", "unbounded-alloc-from-input", 1)
	expectRule("GuardTwoTaintedFlipped", "GuardTwoTaintedElse", "unbounded-alloc-from-input", 1)
	expectRule("GuardTwoTaintedElse", "GuardTaintedBoundCappedFirstSafe", "unbounded-alloc-from-input", 1)
	expectNone("GuardTaintedBoundCappedFirstSafe", "GuardPositiveConstSafe")
	expectNone("GuardPositiveConstSafe", "GuardNegativeConstSafe")
	expectNone("GuardNegativeConstSafe", "CapEnlargedMul")

	// 2. Cap invalidation on enlarging assignments.
	expectRule("CapEnlargedMul", "CapEnlargedMulAssign", "unbounded-alloc-from-input", 1)
	expectRule("CapEnlargedMulAssign", "CapEnlargedAdd", "unbounded-alloc-from-input", 1)
	expectRule("CapEnlargedAdd", "CapEnlargedShlAssign", "unbounded-alloc-from-input", 1)
	expectRule("CapEnlargedShlAssign", "CapEnlargedInBranch", "unbounded-alloc-from-input", 1)
	expectRule("CapEnlargedInBranch", "CapReassignedConstSafe", "unbounded-alloc-from-input", 1)
	expectNone("CapReassignedConstSafe", "CapSubInvalidatesCapWarns")
	expectRule("CapSubInvalidatesCapWarns", "CapNonEnlargingDivSafe", "unbounded-alloc-from-input", 1)
	expectNone("CapNonEnlargingDivSafe", "CapNonEnlargingShrSafe")
	expectNone("CapNonEnlargingShrSafe", "CapSubCompoundInvalidatesCapWarns")
	expectRule("CapSubCompoundInvalidatesCapWarns", "CapReassignedMinSafe", "unbounded-alloc-from-input", 1)
	expectNone("CapReassignedMinSafe", "SelectDefaultUnlockSafe")

	// 3. Select clause state propagation.
	expectNone("SelectDefaultUnlockSafe", "SelectAllClausesUnlockSafe")
	expectNone("SelectAllClausesUnlockSafe", "SelectPartialUnlockWarns")
	partialGot := diagsInFunc("SelectPartialUnlockWarns", "SelectAllClausesReturnSafe")
	var foundPartialBlocking, foundPartialLeak bool
	for _, d := range partialGot {
		if d.Rule == "blocking-op-while-locked" {
			foundPartialBlocking = true
		}
		if d.Rule == "resource-leak-early-return" {
			foundPartialLeak = true
		}
	}
	if !foundPartialBlocking || !foundPartialLeak {
		t.Errorf("SelectPartialUnlockWarns: expected blocking+leak diagnostics, got: %+v", partialGot)
	}
	expectNone("SelectAllClausesReturnSafe", "NamedReturnOpenSafe")

	// 4. Named return bare return ownership transfer.
	expectNone("NamedReturnOpenSafe", "NamedReturnDifferentVarLeaks")
	expectRule("NamedReturnDifferentVarLeaks", "NamedReturnExplicitNilLeaks", "resource-leak-early-return", 1)
	expectRule("NamedReturnExplicitNilLeaks", "", "resource-leak-early-return", 1)
}

func TestGoPerfLifecycleAnalyzer_CodexPR620Round3Regressions(t *testing.T) {
	src := `package sample

import (
	"encoding/binary"
	"errors"
	"os"
	"sync"
)

// 1. PRRT_kwDOV7_xSs7Gddon: release calls on assignment RHS and stmt initializers.
func AssignCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	err = f.Close()
	return err
}

func IfInitCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}

func AssignWrappedCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	err = errors.Join(err, f.Close())
	return err
}

func AssignCloseClosureStillLeaks() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	fn := func() error { return f.Close() }
	_ = fn
	return nil
}

func ForInitCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	for err := f.Close(); err != nil; {
		return err
	}
	return nil
}

// 2. PRRT_kwDOV7_xSs7Gddop: propagate resource acquisitions out of loop bodies.
func InfiniteLoopBreakWarns(mu *sync.Mutex, ch chan int) {
	for {
		mu.Lock()
		break
	}
	ch <- 1
}

func InfiniteLoopConditionalBreakWarns(mu *sync.Mutex, b bool, ch chan int) {
	for {
		mu.Lock()
		if b {
			break
		}
		mu.Unlock()
	}
	ch <- 1
}

func ConditionalForBreakWarns(mu *sync.Mutex, ch chan int) {
	for i := 0; i < 3; i++ {
		mu.Lock()
		break
	}
	ch <- 1
}

func ConditionalForBodyWarns(mu *sync.Mutex, b bool, ch chan int) {
	for i := 0; i < 3; i++ {
		if b {
			mu.Lock()
		}
	}
	ch <- 1
}

func RangeLoopBreakWarns(xs []int, mu *sync.Mutex, ch chan int) {
	for _, x := range xs {
		_ = x
		mu.Lock()
		break
	}
	ch <- 1
}

func LabeledOuterBreakWarns(x int, mu *sync.Mutex, ch chan int) {
outer:
	for {
		switch x {
		case 1:
			mu.Lock()
			break outer
		}
		mu.Unlock()
	}
	ch <- 1
}

func SwitchBreakInsideLoopWarns(x int, mu *sync.Mutex, ch chan int) {
	for {
		switch x {
		case 1:
			mu.Lock()
			break
		}
		break
	}
	ch <- 1
}

func InfiniteLoopUnlockedBreakSafe(mu *sync.Mutex, ch chan int) {
	for {
		mu.Lock()
		mu.Unlock()
		break
	}
	ch <- 1
}

// 3. PRRT_kwDOV7_xSs7Gddoq: record taint introduced by var declarations.
func VarWireAllocWarns(hdr []byte) []byte {
	var n = binary.BigEndian.Uint32(hdr)
	return make([]byte, n)
}

func VarGroupedWireAllocWarns(hdr []byte) []byte {
	var (
		n   = binary.BigEndian.Uint32(hdr)
		buf = make([]byte, n)
	)
	return buf
}

func VarMinClampedSafe(size int) []byte {
	var n = min(size, 1024)
	return make([]byte, n)
}

func VarConstSafe() []byte {
	var n = 256
	return make([]byte, n)
}

// 4. PRRT_kwDOV7_xSs7Gddor: analyze function literals with their own control-flow state.
func FuncLitCappedOuterSafe(n int) []byte {
	get := func() []byte {
		if n > 1024 {
			return nil
		}
		return make([]byte, n)
	}
	return get()
}

func FuncLitUncappedOuterWarns(n int) []byte {
	get := func() []byte {
		return make([]byte, n)
	}
	return get()
}

func FuncLitOwnUncappedParamWarns() []byte {
	get := func(m int) []byte {
		return make([]byte, m)
	}
	return get(10)
}

func FuncLitOwnCappedParamSafe() []byte {
	get := func(m int) []byte {
		if m > 1024 {
			return nil
		}
		return make([]byte, m)
	}
	return get(10)
}

func FuncLitCapDoesNotEscapeToOuter(n int) []byte {
	get := func() []byte {
		if n > 1024 {
			return nil
		}
		return make([]byte, n)
	}
	_ = get()
	return make([]byte, n)
}

func FuncLitNamedReturnSafe() func() (*os.File, error) {
	return func() (f *os.File, err error) {
		f, err = os.Open("x")
		if err != nil {
			return
		}
		return
	}
}

func FuncLitShadowedNonIntSafe(n int) []byte {
	get := func(n []byte) []byte {
		return make([]byte, len(n))
	}
	return get(nil)
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex_r3.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex_r3.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectRules := func(funcName, nextFuncName string, wantRules ...string) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		for _, want := range wantRules {
			found := false
			for _, d := range got {
				if d.Rule == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: expected rule %q, got: %+v", funcName, want, got)
			}
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Release calls on assignment RHS and statement initializers.
	expectNone("AssignCloseSafe", "IfInitCloseSafe")
	expectNone("IfInitCloseSafe", "AssignWrappedCloseSafe")
	expectNone("AssignWrappedCloseSafe", "AssignCloseClosureStillLeaks")
	expectRule("AssignCloseClosureStillLeaks", "ForInitCloseSafe", "resource-leak-early-return", 1)
	expectNone("ForInitCloseSafe", "InfiniteLoopBreakWarns")

	// 2. Resource propagation out of loop bodies.
	expectRules("InfiniteLoopBreakWarns", "InfiniteLoopConditionalBreakWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("InfiniteLoopConditionalBreakWarns", "ConditionalForBreakWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("ConditionalForBreakWarns", "ConditionalForBodyWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("ConditionalForBodyWarns", "RangeLoopBreakWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("RangeLoopBreakWarns", "LabeledOuterBreakWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("LabeledOuterBreakWarns", "SwitchBreakInsideLoopWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("SwitchBreakInsideLoopWarns", "InfiniteLoopUnlockedBreakSafe", "blocking-op-while-locked", "resource-leak-early-return")
	expectNone("InfiniteLoopUnlockedBreakSafe", "VarWireAllocWarns")

	// 3. Taint introduced by var declarations.
	expectRule("VarWireAllocWarns", "VarGroupedWireAllocWarns", "unbounded-alloc-from-input", 1)
	expectRule("VarGroupedWireAllocWarns", "VarMinClampedSafe", "unbounded-alloc-from-input", 1)
	expectNone("VarMinClampedSafe", "VarConstSafe")
	expectNone("VarConstSafe", "FuncLitCappedOuterSafe")

	// 4. Function literals analyzed with their own control-flow state.
	expectNone("FuncLitCappedOuterSafe", "FuncLitUncappedOuterWarns")
	expectRule("FuncLitUncappedOuterWarns", "FuncLitOwnUncappedParamWarns", "unbounded-alloc-from-input", 1)
	expectRule("FuncLitOwnUncappedParamWarns", "FuncLitOwnCappedParamSafe", "unbounded-alloc-from-input", 1)
	expectNone("FuncLitOwnCappedParamSafe", "FuncLitCapDoesNotEscapeToOuter")
	expectRule("FuncLitCapDoesNotEscapeToOuter", "FuncLitNamedReturnSafe", "unbounded-alloc-from-input", 1)
	expectNone("FuncLitNamedReturnSafe", "FuncLitShadowedNonIntSafe")
	expectNone("FuncLitShadowedNonIntSafe", "")
}

func TestGoPerfLifecycleAnalyzer_CodexPR620Round4Regressions(t *testing.T) {
	const src = `package p

import (
	"net/http"
	"os"
	"sync"
	"time"
)

func consume(v any) {}

func TypeSwitchUnlockAllPathsSafe(mu *sync.Mutex, v any, ch chan int) {
	mu.Lock()
	switch v.(type) {
	case int:
		mu.Unlock()
	default:
		mu.Unlock()
	}
	ch <- 1
}

func TypeSwitchUnlockMissingDefaultWarns(mu *sync.Mutex, v any, ch chan int) {
	mu.Lock()
	switch v.(type) {
	case int:
		mu.Unlock()
	}
	ch <- 1
}

func TypeSwitchUnlockAllReturnSafe(mu *sync.Mutex, v any) {
	mu.Lock()
	switch v.(type) {
	case int:
		mu.Unlock()
		return
	default:
		mu.Unlock()
		return
	}
}

func TypeSwitchInitAndGuardBlockingWarns(mu *sync.Mutex, ch chan any) {
	mu.Lock()
	defer mu.Unlock()
	switch x := (<-ch).(type) {
	case int:
		_ = x
	}
}

func GoStmtBlockingArgWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	go consume(<-ch)
}

func GoStmtAsyncBlockingCallSafe(mu *sync.Mutex, url string) {
	mu.Lock()
	defer mu.Unlock()
	go time.Sleep(time.Second)
	go http.Get(url)
	go func() {
		ch := make(chan int)
		<-ch
	}()
}

func GoStmtBlockingArgFuncReceiverWarns(mu *sync.Mutex, ch chan func(int)) {
	mu.Lock()
	defer mu.Unlock()
	go (<-ch)(1)
}

func GoStmtAllocArgWarns(n int) {
	go consume(make([]byte, n))
}

func GoStmtSyncReleaseArgSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	go consume(f.Close())
	return nil
}

func DeferClosureConditionalUnlockWarns(mu *sync.Mutex, release bool) {
	mu.Lock()
	defer func() {
		if release {
			mu.Unlock()
		}
	}()
	return
}

func DeferClosureUnconditionalUnlockSafe(mu *sync.Mutex) {
	mu.Lock()
	defer func() {
		mu.Unlock()
	}()
	return
}

func DeferClosureEarlyReturnWithoutUnlockWarns(mu *sync.Mutex, skip bool) {
	mu.Lock()
	defer func() {
		if skip {
			return
		}
		mu.Unlock()
	}()
	return
}

func DeferClosureAllPathsUnlockWithReturnSafe(mu *sync.Mutex, fast bool) {
	mu.Lock()
	defer func() {
		if fast {
			mu.Unlock()
			return
		}
		mu.Unlock()
	}()
	return
}

func DeferClosureAllBranchesUnlockSafe(mu *sync.Mutex, a bool) {
	mu.Lock()
	defer func() {
		if a {
			mu.Unlock()
		} else {
			mu.Unlock()
		}
	}()
	return
}

func DeferClosureAssignCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	return nil
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex_r4.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex_r4.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectRules := func(funcName, nextFuncName string, wantRules ...string) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		for _, want := range wantRules {
			found := false
			for _, d := range got {
				if d.Rule == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: expected rule %q, got: %+v", funcName, want, got)
			}
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Type switch control-flow propagation.
	expectNone("TypeSwitchUnlockAllPathsSafe", "TypeSwitchUnlockMissingDefaultWarns")
	expectRules("TypeSwitchUnlockMissingDefaultWarns", "TypeSwitchUnlockAllReturnSafe", "blocking-op-while-locked", "resource-leak-early-return")
	expectNone("TypeSwitchUnlockAllReturnSafe", "TypeSwitchInitAndGuardBlockingWarns")
	expectRule("TypeSwitchInitAndGuardBlockingWarns", "GoStmtBlockingArgWarns", "blocking-op-while-locked", 1)

	// 2. Synchronously evaluated goroutine-call function/args.
	expectRule("GoStmtBlockingArgWarns", "GoStmtAsyncBlockingCallSafe", "blocking-op-while-locked", 1)
	expectNone("GoStmtAsyncBlockingCallSafe", "GoStmtBlockingArgFuncReceiverWarns")
	expectRule("GoStmtBlockingArgFuncReceiverWarns", "GoStmtAllocArgWarns", "blocking-op-while-locked", 1)
	expectRule("GoStmtAllocArgWarns", "GoStmtSyncReleaseArgSafe", "unbounded-alloc-from-input", 1)
	expectNone("GoStmtSyncReleaseArgSafe", "DeferClosureConditionalUnlockWarns")

	// 3. Deferred closure must release on every path.
	expectRule("DeferClosureConditionalUnlockWarns", "DeferClosureUnconditionalUnlockSafe", "resource-leak-early-return", 1)
	expectNone("DeferClosureUnconditionalUnlockSafe", "DeferClosureEarlyReturnWithoutUnlockWarns")
	expectRule("DeferClosureEarlyReturnWithoutUnlockWarns", "DeferClosureAllPathsUnlockWithReturnSafe", "resource-leak-early-return", 1)
	expectNone("DeferClosureAllPathsUnlockWithReturnSafe", "DeferClosureAllBranchesUnlockSafe")
	expectNone("DeferClosureAllBranchesUnlockSafe", "DeferClosureAssignCloseSafe")
	expectNone("DeferClosureAssignCloseSafe", "")
}

func TestGoPerfLifecycleAnalyzer_CodexPR620Round5Regressions(t *testing.T) {
	src := `package sample

import "context"

type Sem interface {
	Acquire(ctx context.Context, n int64) error
	Release(n int64)
}

type Conn interface {
	Release()
}

type Pool interface {
	Acquire(ctx context.Context) (Conn, error)
}

// 1. PRRT_kwDOV7_xSs7GdkYa: inspect assignment expressions before updating cap state.
func AssignLenOfMakeSelfWarns(n int) {
	n = len(make([]byte, n))
	_ = n
}

func AssignParallelCapAndAllocWarns(n int) {
	var b []byte
	n, b = 1, make([]byte, n)
	_, _ = n, b
}

func AssignParallelSimultaneousTaintWarns(n int) []byte {
	var m int
	n, m = 1, n
	_ = n
	return make([]byte, m)
}

func AssignLHSMakeIndexWarns(n int, a []int) {
	n, a[len(make([]byte, n))] = 1, 2
	_ = n
}

// 2. PRRT_kwDOV7_xSs7GdkYc: keep cap facts scoped to the variable binding.
func ShadowInnerBlockDefineWarns(n int) []byte {
	{
		n := 1024
		_ = n
	}
	return make([]byte, n)
}

func ShadowInnerBlockVarWarns(n int) []byte {
	{
		var n = 1024
		_ = n
	}
	return make([]byte, n)
}

func ShadowInnerBlockZeroVarWarns(n int) []byte {
	{
		var n int
		_ = n
	}
	return make([]byte, n)
}

func ShadowCappedOuterWithTaintedInnerSafe(n, m int) []byte {
	if n > 1024 {
		return nil
	}
	{
		n := m
		_ = n
	}
	return make([]byte, n)
}

func ShadowIfInitScopedSafeInsideWarnsOutside(n int) []byte {
	if n := 1024; n > 0 {
		return make([]byte, n)
	}
	return make([]byte, n)
}

// 3. PRRT_kwDOV7_xSs7GdkYd: distinguish error-only Acquire calls from resource returns.
func SemaphoreAcquireDeferReleaseSafe(ctx context.Context, sem Sem) error {
	if err := sem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer sem.Release(1)
	return nil
}

func SemaphoreAcquireMissingReleaseWarns(ctx context.Context, sem Sem) error {
	if err := sem.Acquire(ctx, 1); err != nil {
		return err
	}
	return nil
}

func PoolAcquireReturnsConnDeferSafe(ctx context.Context, pool Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	return nil
}

func PoolAcquireReturnsConnMissingReleaseWarns(ctx context.Context, pool Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	_ = conn
	return nil
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex_r5.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex_r5.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Inspect assignment expressions before updating cap state.
	expectRule("AssignLenOfMakeSelfWarns", "AssignParallelCapAndAllocWarns", "unbounded-alloc-from-input", 1)
	expectRule("AssignParallelCapAndAllocWarns", "AssignParallelSimultaneousTaintWarns", "unbounded-alloc-from-input", 1)
	expectRule("AssignParallelSimultaneousTaintWarns", "AssignLHSMakeIndexWarns", "unbounded-alloc-from-input", 1)
	expectRule("AssignLHSMakeIndexWarns", "ShadowInnerBlockDefineWarns", "unbounded-alloc-from-input", 1)

	// 2. Keep cap facts scoped to the variable binding.
	expectRule("ShadowInnerBlockDefineWarns", "ShadowInnerBlockVarWarns", "unbounded-alloc-from-input", 1)
	expectRule("ShadowInnerBlockVarWarns", "ShadowInnerBlockZeroVarWarns", "unbounded-alloc-from-input", 1)
	expectRule("ShadowInnerBlockZeroVarWarns", "ShadowCappedOuterWithTaintedInnerSafe", "unbounded-alloc-from-input", 1)
	expectNone("ShadowCappedOuterWithTaintedInnerSafe", "ShadowIfInitScopedSafeInsideWarnsOutside")
	expectRule("ShadowIfInitScopedSafeInsideWarnsOutside", "SemaphoreAcquireDeferReleaseSafe", "unbounded-alloc-from-input", 1)

	// 3. Distinguish error-only Acquire calls from resource returns.
	expectNone("SemaphoreAcquireDeferReleaseSafe", "SemaphoreAcquireMissingReleaseWarns")
	semLeakDiags := diagsInFunc("SemaphoreAcquireMissingReleaseWarns", "PoolAcquireReturnsConnDeferSafe")
	if len(semLeakDiags) != 1 || semLeakDiags[0].Rule != "resource-leak-early-return" || !strings.Contains(semLeakDiags[0].Message, `"sem"`) {
		t.Errorf("SemaphoreAcquireMissingReleaseWarns: expected 1 resource-leak-early-return on \"sem\", got: %+v", semLeakDiags)
	}
	expectNone("PoolAcquireReturnsConnDeferSafe", "PoolAcquireReturnsConnMissingReleaseWarns")
	poolLeakDiags := diagsInFunc("PoolAcquireReturnsConnMissingReleaseWarns", "")
	if len(poolLeakDiags) != 1 || poolLeakDiags[0].Rule != "resource-leak-early-return" || !strings.Contains(poolLeakDiags[0].Message, `"conn"`) {
		t.Errorf("PoolAcquireReturnsConnMissingReleaseWarns: expected 1 resource-leak-early-return on \"conn\", got: %+v", poolLeakDiags)
	}
}

func TestGoPerfLifecycleAnalyzer_CodexRound6Findings(t *testing.T) {
	const src = `package p

import (
	"context"
	"os"
	"sync"
)

type Closer interface{ Close() error }
type Sem interface {
	Acquire(ctx context.Context, n int64) error
	Release(n int64)
}

func consume[T any](v T) {}
func getCloser(v int) Closer { return nil }
func pickCh(v int) chan int { return nil }
func pickChBytes(b []byte) chan []byte { return nil }

// 1. PRRT_kwDOV7_xSs7GdopA: inspect synchronously evaluated deferred-call args & fun.
func DeferArgBlockingWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	defer consume(<-ch)
}

func DeferArgUnboundedAllocWarns(n int) {
	defer consume(make([]byte, n))
}

func DeferReceiverBlockingWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	defer getCloser(<-ch).Close()
}

func DeferCallNotSynchronousSafe(mu *sync.Mutex) {
	mu.Lock()
	defer mu.Unlock()
	defer mu.Lock()
}

// 2. PRRT_kwDOV7_xSs7GdopD: inspect select communication operands even with default.
func SelectDefaultSendUnboundedAllocWarns(ch chan []byte, n int) {
	select {
	case ch <- make([]byte, n):
	default:
	}
}

func SelectDefaultSendBlockingValueWarns(mu *sync.Mutex, ch, other chan int) {
	mu.Lock()
	defer mu.Unlock()
	select {
	case ch <- <-other:
	default:
	}
}

func SelectDefaultRecvChanArgBlockingWarns(mu *sync.Mutex, other chan int) {
	mu.Lock()
	defer mu.Unlock()
	select {
	case <-pickCh(<-other):
	default:
	}
}

func SelectDefaultAssignRecvChanArgAllocWarns(n int) {
	select {
	case v := <-pickChBytes(make([]byte, n)):
		_ = v
	default:
	}
}

func SelectDefaultSimpleRecvSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	select {
	case <-ch:
	default:
	}
}

func SelectDefaultSimpleSendSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	select {
	case ch <- 1:
	default:
	}
}

func SelectNoDefaultSimpleRecvOneBlocking(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	select {
	case <-ch:
	}
}

// 3. PRRT_kwDOV7_xSs7GdopE: record resource acquisitions in var declarations.
func VarDeclOpenMissingCloseWarns() error {
	var f, err = os.Open("x")
	if err != nil {
		return err
	}
	_ = f
	return nil
}

func VarDeclOpenDeferCloseSafe() error {
	var f, err = os.Open("x")
	if err != nil {
		return err
	}
	defer f.Close()
	return nil
}

func VarDeclSemAcquireMissingReleaseWarns(ctx context.Context, sem Sem) error {
	var err = sem.Acquire(ctx, 1)
	if err != nil {
		return err
	}
	return nil
}

func VarDeclSemAcquireDeferReleaseSafe(ctx context.Context, sem Sem) error {
	var err = sem.Acquire(ctx, 1)
	if err != nil {
		return err
	}
	defer sem.Release(1)
	return nil
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex_r6.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex_r6.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Deferred-call synchronous arguments & receiver.
	expectRule("DeferArgBlockingWhileLockedWarns", "DeferArgUnboundedAllocWarns", "blocking-op-while-locked", 1)
	expectRule("DeferArgUnboundedAllocWarns", "DeferReceiverBlockingWhileLockedWarns", "unbounded-alloc-from-input", 1)
	expectRule("DeferReceiverBlockingWhileLockedWarns", "DeferCallNotSynchronousSafe", "blocking-op-while-locked", 1)
	expectNone("DeferCallNotSynchronousSafe", "SelectDefaultSendUnboundedAllocWarns")

	// 2. Select communication operands even with default.
	expectRule("SelectDefaultSendUnboundedAllocWarns", "SelectDefaultSendBlockingValueWarns", "unbounded-alloc-from-input", 1)
	expectRule("SelectDefaultSendBlockingValueWarns", "SelectDefaultRecvChanArgBlockingWarns", "blocking-op-while-locked", 1)
	expectRule("SelectDefaultRecvChanArgBlockingWarns", "SelectDefaultAssignRecvChanArgAllocWarns", "blocking-op-while-locked", 1)
	expectRule("SelectDefaultAssignRecvChanArgAllocWarns", "SelectDefaultSimpleRecvSafe", "unbounded-alloc-from-input", 1)
	expectNone("SelectDefaultSimpleRecvSafe", "SelectDefaultSimpleSendSafe")
	expectNone("SelectDefaultSimpleSendSafe", "SelectNoDefaultSimpleRecvOneBlocking")
	expectRule("SelectNoDefaultSimpleRecvOneBlocking", "VarDeclOpenMissingCloseWarns", "blocking-op-while-locked", 1)

	// 3. Variable declaration resource acquisitions.
	fileLeakDiags := diagsInFunc("VarDeclOpenMissingCloseWarns", "VarDeclOpenDeferCloseSafe")
	if len(fileLeakDiags) != 1 || fileLeakDiags[0].Rule != "resource-leak-early-return" || !strings.Contains(fileLeakDiags[0].Message, `"f"`) {
		t.Errorf("VarDeclOpenMissingCloseWarns: expected 1 resource-leak-early-return on \"f\", got: %+v", fileLeakDiags)
	}
	expectNone("VarDeclOpenDeferCloseSafe", "VarDeclSemAcquireMissingReleaseWarns")
	semLeakDiags := diagsInFunc("VarDeclSemAcquireMissingReleaseWarns", "VarDeclSemAcquireDeferReleaseSafe")
	if len(semLeakDiags) != 1 || semLeakDiags[0].Rule != "resource-leak-early-return" || !strings.Contains(semLeakDiags[0].Message, `"sem"`) {
		t.Errorf("VarDeclSemAcquireMissingReleaseWarns: expected 1 resource-leak-early-return on \"sem\", got: %+v", semLeakDiags)
	}
	expectNone("VarDeclSemAcquireDeferReleaseSafe", "")
}

func TestGoPerfLifecycleAnalyzer_CodexRound7Findings(t *testing.T) {
	const src = `package p

import (
	"os"
	"sync"
)

// 1. PRRT_kwDOV7_xSs7Gdrdt: replace cap state with sole surviving branch state.
func IfThenExitsElseInvalidatesCapWarns(n, m int, b bool) []byte {
	if n > 1024 {
		return nil
	}
	if b {
		return nil
	} else {
		n = m
	}
	return make([]byte, n)
}

func IfElseExitsThenInvalidatesCapWarns(n, m int, b bool) []byte {
	if n > 1024 {
		return nil
	}
	if b {
		n = m
	} else {
		return nil
	}
	return make([]byte, n)
}

func IfNoElseThenExitsPreservesGuardSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n)
}

func IfThenExitsElsePreservesCapSafe(n int, b bool) []byte {
	if n > 1024 {
		return nil
	}
	if b {
		return nil
	} else {
		_ = n
	}
	return make([]byte, n)
}

// 2. PRRT_kwDOV7_xSs7Gdrdw: keep resource acquisitions distinct across shadowed bindings.
func ShadowedFileInnerDeferCloseLeaksOuter() {
	f, _ := os.Open("a")
	{
		f, _ := os.Open("b")
		defer f.Close()
	}
	_ = f
}

func ShadowedVarFileInnerDeferCloseLeaksOuter() {
	f, _ := os.Open("a")
	{
		var f, _ = os.Open("b")
		defer f.Close()
	}
	_ = f
}

func ShadowedFileBothClosedSafe() {
	f, _ := os.Open("a")
	{
		f, _ := os.Open("b")
		defer f.Close()
	}
	f.Close()
}

func ShadowedFileInnerLeaksInnerEvenIfOuterClosed() {
	f, _ := os.Open("a")
	{
		f, _ := os.Open("b")
		_ = f
	}
	f.Close()
}

func ShadowedFileIfInitErrCheckLeaksOuter() error {
	f, _ := os.Open("a")
	if f, err := os.Open("b"); err != nil {
		return err
	} else {
		defer f.Close()
	}
	_ = f
	return nil
}

func ShadowedFileInnerReturnTransfersOnlyInner() *os.File {
	f, _ := os.Open("a")
	{
		f, _ := os.Open("b")
		return f
	}
}

func ShadowedFileInnerDeferredClosureCloseLeaksOuter() {
	f, _ := os.Open("a")
	{
		f, _ := os.Open("b")
		defer func() { f.Close() }()
	}
	_ = f
}

func ShadowedFileClosureShadowsOuterLeaksOuter() {
	f, _ := os.Open("a")
	defer func() {
		f, _ := os.Open("b")
		f.Close()
	}()
	_ = f
}

func ShadowedMutexInnerUnlockLeaksOuter() {
	var mu sync.Mutex
	mu.Lock()
	{
		var mu sync.Mutex
		mu.Lock()
		mu.Unlock()
	}
}

// 3. PRRT_kwDOV7_xSs7Gdrdz: inspect evaluated switch-case expressions.
func SwitchCaseExprUnboundedAllocWarns(n int) {
	switch {
	case len(make([]byte, n)) > 0:
	}
}

func SwitchCaseExprBlockingWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	switch {
	case <-ch > 0:
	}
}

func SwitchCaseExprMultipleClausesWarns(n, x int) {
	switch x {
	case 1:
	case len(make([]byte, n)):
	}
}

func SwitchCaseExprCappedAllocSafe(n int) {
	if n > 1024 {
		return
	}
	switch {
	case len(make([]byte, n)) > 0:
	}
}
`
	dir := t.TempDir()
	full := filepath.Join(dir, "codex_r7.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{"codex_r7.go"}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	expectLeakContains := func(funcName, nextFuncName, wantSubstr string) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		if len(got) != 1 || got[0].Rule != "resource-leak-early-return" || !strings.Contains(got[0].Message, wantSubstr) {
			t.Errorf("%s: want 1 resource-leak-early-return containing %q, got: %+v", funcName, wantSubstr, got)
		}
	}

	// 1. Sole surviving branch replaces cap state.
	expectRule("IfThenExitsElseInvalidatesCapWarns", "IfElseExitsThenInvalidatesCapWarns", "unbounded-alloc-from-input", 1)
	expectRule("IfElseExitsThenInvalidatesCapWarns", "IfNoElseThenExitsPreservesGuardSafe", "unbounded-alloc-from-input", 1)
	expectNone("IfNoElseThenExitsPreservesGuardSafe", "IfThenExitsElsePreservesCapSafe")
	expectNone("IfThenExitsElsePreservesCapSafe", "ShadowedFileInnerDeferCloseLeaksOuter")

	// 2. Shadowed resource bindings remain distinct.
	expectLeakContains("ShadowedFileInnerDeferCloseLeaksOuter", "ShadowedVarFileInnerDeferCloseLeaksOuter", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedFileInnerDeferCloseLeaksOuter")+1))
	expectLeakContains("ShadowedVarFileInnerDeferCloseLeaksOuter", "ShadowedFileBothClosedSafe", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedVarFileInnerDeferCloseLeaksOuter")+1))
	expectNone("ShadowedFileBothClosedSafe", "ShadowedFileInnerLeaksInnerEvenIfOuterClosed")
	expectLeakContains("ShadowedFileInnerLeaksInnerEvenIfOuterClosed", "ShadowedFileIfInitErrCheckLeaksOuter", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedFileInnerLeaksInnerEvenIfOuterClosed")+3))
	expectLeakContains("ShadowedFileIfInitErrCheckLeaksOuter", "ShadowedFileInnerReturnTransfersOnlyInner", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedFileIfInitErrCheckLeaksOuter")+1))
	expectLeakContains("ShadowedFileInnerReturnTransfersOnlyInner", "ShadowedFileInnerDeferredClosureCloseLeaksOuter", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedFileInnerReturnTransfersOnlyInner")+1))
	expectLeakContains("ShadowedFileInnerDeferredClosureCloseLeaksOuter", "ShadowedFileClosureShadowsOuterLeaksOuter", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedFileInnerDeferredClosureCloseLeaksOuter")+1))
	expectLeakContains("ShadowedFileClosureShadowsOuterLeaksOuter", "ShadowedMutexInnerUnlockLeaksOuter", fmt.Sprintf("acquired at line %d on \"f\"", lineOf("func ShadowedFileClosureShadowsOuterLeaksOuter")+1))
	muDiags := diagsInFunc("ShadowedMutexInnerUnlockLeaksOuter", "SwitchCaseExprUnboundedAllocWarns")
	wantOuterMuLeak := fmt.Sprintf("acquired at line %d on \"mu\"", lineOf("func ShadowedMutexInnerUnlockLeaksOuter")+2)
	sawOuterMuLeak, sawNestedLock := false, false
	for _, d := range muDiags {
		if d.Rule == "resource-leak-early-return" && strings.Contains(d.Message, wantOuterMuLeak) {
			sawOuterMuLeak = true
		} else if d.Rule == "blocking-op-while-locked" {
			sawNestedLock = true
		} else {
			t.Errorf("ShadowedMutexInnerUnlockLeaksOuter: unexpected diagnostic: %+v", d)
		}
	}
	if !sawOuterMuLeak || !sawNestedLock {
		t.Errorf("ShadowedMutexInnerUnlockLeaksOuter: want outer mu leak (%q) and nested lock warning, got: %+v", wantOuterMuLeak, muDiags)
	}

	// 3. Evaluated switch-case expressions are inspected.
	expectRule("SwitchCaseExprUnboundedAllocWarns", "SwitchCaseExprBlockingWhileLockedWarns", "unbounded-alloc-from-input", 1)
	expectRule("SwitchCaseExprBlockingWhileLockedWarns", "SwitchCaseExprMultipleClausesWarns", "blocking-op-while-locked", 1)
	expectRule("SwitchCaseExprMultipleClausesWarns", "SwitchCaseExprCappedAllocSafe", "unbounded-alloc-from-input", 1)
	expectNone("SwitchCaseExprCappedAllocSafe", "")
}

func TestGoPerfLifecycleAnalyzer_CodexRound8Findings(t *testing.T) {
	t.Run("InitOrdinalsStableAcrossHunkFilter", func(t *testing.T) {
		src := `package sample

var firstInit int
var secondInit int

func init() {
	firstInit = 1
}

func init() {
	secondInit = 2
}
`
		dir := t.TempDir()
		rel := "inits.go"
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		secondInitLine := 0
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, "secondInit = 2") {
				secondInitLine = i + 1
				break
			}
		}
		if secondInitLine == 0 {
			t.Fatalf("secondInit line not found")
		}
		hunks := map[string][]DiffHunk{
			rel: {{NewStart: secondInitLine, NewCount: 1}},
		}
		baseSpans := collectChangedFuncSpans(dir, []string{rel}, nil, false)
		headSpans := collectChangedFuncSpans(dir, []string{rel}, hunks, true)
		if len(baseSpans) != 2 || baseSpans[0].key != "init#0" || baseSpans[1].key != "init#1" {
			t.Fatalf("unexpected base spans: %+v", baseSpans)
		}
		if len(headSpans) != 1 || headSpans[0].key != "init#1" {
			t.Fatalf("expected head span key init#1 matching base, got: %+v", headSpans)
		}
	})

	t.Run("LoopPostAndReacquire", func(t *testing.T) {
		const src = `package sample

import (
	"context"
	"os"
)

type semType struct{}

func (semType) Acquire(context.Context, int64) error { return nil }
func (semType) Release(int64)                        {}

func LoopPostInvalidatesCapWarns(n int, more func() bool) []byte {
	if n > 1024 {
		return nil
	}
	for ; more(); n *= 2 {
	}
	return make([]byte, n)
}

func LoopPostContinueInvalidatesCapWarns(n int, more, skip func() bool) []byte {
	if n > 1024 {
		return nil
	}
	for ; more(); n *= 2 {
		if skip() {
			continue
		}
		return nil
	}
	return make([]byte, n)
}

func LoopPostBreakStillInvalidatesCapWarns(n int, more, done func() bool) []byte {
	if n > 1024 {
		return nil
	}
	for ; more(); n *= 2 {
		if done() {
			break
		}
	}
	return make([]byte, n)
}

func LoopPostNonEnlargingSafe(n int, more func() bool) []byte {
	if n > 1024 {
		return nil
	}
	for ; more(); n /= 2 {
	}
	return make([]byte, n)
}

func LoopPostUnrelatedSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	for i := 0; i < 4; i += 1 {
	}
	return make([]byte, n)
}

func ReacquireLeaksFirst() {
	f, _ := os.Open("a")
	f, _ = os.Open("b")
	defer f.Close()
}

func ReacquireBothUnclosedLeaksBoth() {
	f, _ := os.Open("a")
	f, _ = os.Open("b")
	_ = f
}

func ReacquireAfterCloseSafe() {
	f, _ := os.Open("a")
	f.Close()
	f, _ = os.Open("b")
	defer f.Close()
}

func ReacquireSameBlockRedeclareLeaksFirst() {
	f, err1 := os.Open("a")
	f, err2 := os.Open("b")
	_, _ = err1, err2
	defer f.Close()
}

func ReacquireInErrBranchSafe() error {
	f, err := os.Open("a")
	if err != nil {
		f, err = os.Open("b")
		if err != nil {
			return err
		}
	}
	defer f.Close()
	return nil
}

func ReacquireErrorOnlyAcquireLeaksFirst(ctx context.Context, sem semType) {
	err := sem.Acquire(ctx, 1)
	err = sem.Acquire(ctx, 1)
	_ = err
	sem.Release(1)
}
`
		dir := t.TempDir()
		rel := "codex_r8.go"
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)

		lineOf := func(substr string) int {
			t.Helper()
			for i, ln := range strings.Split(src, "\n") {
				if strings.Contains(ln, substr) {
					return i + 1
				}
			}
			t.Fatalf("substring %q not found in fixture", substr)
			return 0
		}

		diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
			start := lineOf("func " + funcName)
			end := 1 << 30
			if nextFuncName != "" {
				end = lineOf("func " + nextFuncName)
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= start && d.Line < end {
					out = append(out, d)
				}
			}
			return out
		}

		expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			count := 0
			for _, d := range got {
				if d.Rule == rule {
					count++
				}
			}
			if count != wantCount || len(got) != wantCount {
				t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
			}
		}

		expectNone := func(funcName, nextFuncName string) {
			t.Helper()
			if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
			}
		}

		expectLeakAt := func(funcName, nextFuncName string, wantLine int, wantSubstr string) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			if len(got) != 1 || got[0].Rule != "resource-leak-early-return" || got[0].Line != wantLine || !strings.Contains(got[0].Message, wantSubstr) {
				t.Errorf("%s: want 1 resource-leak-early-return at line %d containing %q, got: %+v", funcName, wantLine, wantSubstr, got)
			}
		}

		// Loop-post cap invalidation tests.
		expectRule("LoopPostInvalidatesCapWarns", "LoopPostContinueInvalidatesCapWarns", "unbounded-alloc-from-input", 1)
		expectRule("LoopPostContinueInvalidatesCapWarns", "LoopPostBreakStillInvalidatesCapWarns", "unbounded-alloc-from-input", 1)
		expectRule("LoopPostBreakStillInvalidatesCapWarns", "LoopPostNonEnlargingSafe", "unbounded-alloc-from-input", 1)
		expectNone("LoopPostNonEnlargingSafe", "LoopPostUnrelatedSafe")
		expectNone("LoopPostUnrelatedSafe", "ReacquireLeaksFirst")

		// Reacquisition leak tests.
		fnStart := lineOf("func ReacquireLeaksFirst")
		expectLeakAt("ReacquireLeaksFirst", "ReacquireBothUnclosedLeaksBoth", fnStart+2, fmt.Sprintf("acquired at line %d on \"f\"", fnStart+1))
		bothDiags := diagsInFunc("ReacquireBothUnclosedLeaksBoth", "ReacquireAfterCloseSafe")
		bothStart := lineOf("func ReacquireBothUnclosedLeaksBoth")
		if len(bothDiags) != 2 ||
			bothDiags[0].Rule != "resource-leak-early-return" || !strings.Contains(bothDiags[0].Message, fmt.Sprintf("acquired at line %d on \"f\"", bothStart+1)) ||
			bothDiags[1].Rule != "resource-leak-early-return" || !strings.Contains(bothDiags[1].Message, fmt.Sprintf("acquired at line %d on \"f\"", bothStart+2)) {
			t.Errorf("ReacquireBothUnclosedLeaksBoth: want 2 resource-leak-early-return diagnostics for both opens, got: %+v", bothDiags)
		}
		expectNone("ReacquireAfterCloseSafe", "ReacquireSameBlockRedeclareLeaksFirst")
		redeclStart := lineOf("func ReacquireSameBlockRedeclareLeaksFirst")
		expectLeakAt("ReacquireSameBlockRedeclareLeaksFirst", "ReacquireInErrBranchSafe", redeclStart+2, fmt.Sprintf("acquired at line %d on \"f\"", redeclStart+1))
		expectNone("ReacquireInErrBranchSafe", "ReacquireErrorOnlyAcquireLeaksFirst")
		semStart := lineOf("func ReacquireErrorOnlyAcquireLeaksFirst")
		expectLeakAt("ReacquireErrorOnlyAcquireLeaksFirst", "", semStart+2, fmt.Sprintf("acquired at line %d on \"sem\"", semStart+1))
	})
}

func TestGoPerfLifecycleAnalyzer_CodexRound9Findings(t *testing.T) {
	dir := t.TempDir()
	rel := "round9.go"
	src := `package p

import (
	"bytes"
	"os"
	"sync"
)

func CappedMulInMakeWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n*1000000000)
}

func CappedAddInMakeWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n+1000000000)
}

func CappedShiftInMakeWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n<<20)
}

func CappedMinMulInMakeWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, min(n, 512)*1000000000)
}

func CappedSubInMakeWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n-1)
}

func CappedDivInMakeSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n/2)
}

func CappedShrInMakeSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n>>1)
}

func CappedMulThenMinSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, min(n*1000000000, 1024))
}

func CappedMulAssignedThenMakeWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	m := n * 1000000000
	return make([]byte, m)
}

func CappedMulAsGuardBoundWarns(n, k int) []byte {
	if n > 1024 {
		return nil
	}
	if k > n*1000000000 {
		return nil
	}
	return make([]byte, k)
}

func CappedMulInGrowWarns(b *bytes.Buffer, n int) {
	if n > 1024 {
		return
	}
	b.Grow(n * 1000000000)
}

func IIFEBlockingSendWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	func() {
		ch <- 1
	}()
}

func ParenIIFEBlockingSendWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	(func() {
		ch <- 1
	})()
}

func IIFEInIfCondWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	if func() bool {
		ch <- 1
		return true
	}() {
	}
}

func IIFECapturedCapSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	var out []byte
	func() {
		out = make([]byte, n)
	}()
	return out
}

func IIFEShadowedCapParamWarns(n, m int) {
	if n > 1024 {
		return
	}
	func(n int) {
		_ = make([]byte, n)
	}(m)
}

func IIFEShadowedMutexUnlockStillWarns(mu, other *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	func(mu *sync.Mutex) {
		mu.Unlock()
		ch <- 1
	}(other)
}

func DeferClosureBlockingWhileLockedSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	defer func() {
		ch <- 1
	}()
}

func GoClosureBlockingWhileLockedSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	go func() {
		ch <- 1
	}()
}

func StoredClosureBlockingWhileLockedSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	fn := func() {
		ch <- 1
	}
	_ = fn
}

func GoArgIIFEBlockingWhileLockedWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	go func(v int) {
		_ = v
	}(func() int {
		ch <- 1
		return 1
	}())
}

func VarInitCloseNoLeak() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	var closeErr = f.Close()
	return closeErr
}

func VarInitBlankCloseNoLeak() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	var _ = f.Close()
	return nil
}

func VarInitShadowSelfCloseNoLeak() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	{
		var f = f.Close()
		return f
	}
}

func DeferredClosureVarInitCloseNoLeak() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	defer func() {
		var closeErr = f.Close()
		_ = closeErr
	}()
	return nil
}
`
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Recheck bounds after arithmetic in allocation-size expressions.
	expectRule("CappedMulInMakeWarns", "CappedAddInMakeWarns", "unbounded-alloc-from-input", 1)
	expectRule("CappedAddInMakeWarns", "CappedShiftInMakeWarns", "unbounded-alloc-from-input", 1)
	expectRule("CappedShiftInMakeWarns", "CappedMinMulInMakeWarns", "unbounded-alloc-from-input", 1)
	expectRule("CappedMinMulInMakeWarns", "CappedSubInMakeWarns", "unbounded-alloc-from-input", 1)
	expectRule("CappedSubInMakeWarns", "CappedDivInMakeSafe", "unbounded-alloc-from-input", 1)
	expectNone("CappedDivInMakeSafe", "CappedShrInMakeSafe")
	expectNone("CappedShrInMakeSafe", "CappedMulThenMinSafe")
	expectNone("CappedMulThenMinSafe", "CappedMulAssignedThenMakeWarns")
	expectRule("CappedMulAssignedThenMakeWarns", "CappedMulAsGuardBoundWarns", "unbounded-alloc-from-input", 1)
	expectRule("CappedMulAsGuardBoundWarns", "CappedMulInGrowWarns", "unbounded-alloc-from-input", 1)
	expectRule("CappedMulInGrowWarns", "IIFEBlockingSendWhileLockedWarns", "unbounded-alloc-from-input", 1)

	// 2. Carry caller lock/cap state into immediately invoked closures.
	expectRule("IIFEBlockingSendWhileLockedWarns", "ParenIIFEBlockingSendWhileLockedWarns", "blocking-op-while-locked", 1)
	expectRule("ParenIIFEBlockingSendWhileLockedWarns", "IIFEInIfCondWhileLockedWarns", "blocking-op-while-locked", 1)
	expectRule("IIFEInIfCondWhileLockedWarns", "IIFECapturedCapSafe", "blocking-op-while-locked", 1)
	expectNone("IIFECapturedCapSafe", "IIFEShadowedCapParamWarns")
	expectRule("IIFEShadowedCapParamWarns", "IIFEShadowedMutexUnlockStillWarns", "unbounded-alloc-from-input", 1)
	expectRule("IIFEShadowedMutexUnlockStillWarns", "DeferClosureBlockingWhileLockedSafe", "blocking-op-while-locked", 1)
	expectNone("DeferClosureBlockingWhileLockedSafe", "GoClosureBlockingWhileLockedSafe")
	expectNone("GoClosureBlockingWhileLockedSafe", "StoredClosureBlockingWhileLockedSafe")
	expectNone("StoredClosureBlockingWhileLockedSafe", "GoArgIIFEBlockingWhileLockedWarns")
	expectRule("GoArgIIFEBlockingWhileLockedWarns", "VarInitCloseNoLeak", "blocking-op-while-locked", 1)

	// 3. Apply release handling to variable declaration initializers.
	expectNone("VarInitCloseNoLeak", "VarInitBlankCloseNoLeak")
	expectNone("VarInitBlankCloseNoLeak", "VarInitShadowSelfCloseNoLeak")
	expectNone("VarInitShadowSelfCloseNoLeak", "DeferredClosureVarInitCloseNoLeak")
	expectNone("DeferredClosureVarInitCloseNoLeak", "")
}

func TestGoPerfLifecycleAnalyzer_IIFEStateDeferShadowLoopBackEdge(t *testing.T) {
	dir := t.TempDir()
	rel := "pkg/final_codex_p2.go"
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	src := `package pkg

import (
	"os"
	"sync"
)

type svc struct {
	mu sync.Mutex
}

func IIFEUnlockPropagatesToCallerSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	func() {
		mu.Unlock()
	}()
	ch <- 1
}

func IIFEConditionalUnlockAllPathsSafe(mu *sync.Mutex, ch chan int, cond bool) {
	mu.Lock()
	func() {
		if cond {
			mu.Unlock()
			return
		}
		mu.Unlock()
	}()
	ch <- 1
}

func IIFEPartialUnlockStillWarns(mu *sync.Mutex, ch chan int, cond bool) {
	mu.Lock()
	func() {
		if cond {
			mu.Unlock()
		}
	}()
	ch <- 1
}

func IIFELockPropagatesToCallerWarns(mu *sync.Mutex, ch chan int) {
	func() {
		mu.Lock()
	}()
	ch <- 1
}

func IIFELockCallerUnlockSafe(mu *sync.Mutex) {
	func() {
		mu.Lock()
	}()
	mu.Unlock()
}

func IIFECapInvalidationPropagatesWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	func() {
		n *= 1000000000
	}()
	return make([]byte, n)
}

func IIFEShadowedParamDoesNotInvalidateOuterCapSafe(n, m int) []byte {
	if n > 1024 {
		return nil
	}
	func(n int) {
		n *= 1000000000
		_ = n
	}(m)
	return make([]byte, n)
}

func IIFEInnerBlockShadowReturnPreservesOuterCapSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	func() {
		{
			n := 999999999
			_ = n
			return
		}
	}()
	return make([]byte, n)
}

func IIFEArgEvaluatedBeforeBodyUnlockWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	func(x int) {
		_ = x
		mu.Unlock()
	}(func() int {
		ch <- 1
		return 1
	}())
}

func IIFELocalMutexLeakWarns() {
	func() {
		var localMu sync.Mutex
		localMu.Lock()
	}()
}

func DeferClosureShadowedFileParamStillLeaks(other *os.File) {
	f, _ := os.Open("x")
	defer func(f *os.File) {
		f.Close()
	}(other)
}

func DeferClosureShadowedNamedReturnStillLeaks() {
	f, _ := os.Open("x")
	defer func() (f *os.File) {
		f.Close()
		return
	}()
}

func DeferClosureShadowedReceiverStillLeaks(s, other *svc) {
	s.mu.Lock()
	defer func(s *svc) {
		s.mu.Unlock()
	}(other)
}

func DeferClosureUnshadowedCloseSafe() {
	f, _ := os.Open("x")
	defer func() {
		f.Close()
	}()
}

func LoopBackEdgeMulEnlargeWarns(n int, more func() bool) {
	if n > 1024 {
		return
	}
	for more() {
		_ = make([]byte, n)
		n *= 1000000000
	}
}

func LoopPostMulEnlargeWarns(n int, more func() bool) {
	if n > 1024 {
		return
	}
	for ; more(); n *= 1000000000 {
		_ = make([]byte, n)
	}
}

func LoopRangeMulEnlargeWarns(n int, items []int) {
	if n > 1024 {
		return
	}
	for range items {
		_ = make([]byte, n)
		n *= 1000000000
	}
}

func LoopContinueAfterEnlargeWarns(n int, more func() bool, cond bool) {
	if n > 1024 {
		return
	}
	for more() {
		_ = make([]byte, n)
		if cond {
			n *= 1000000000
			continue
		}
		break
	}
}

func LoopBreakAfterEnlargeSafe(n int, more func() bool) {
	if n > 1024 {
		return
	}
	for more() {
		_ = make([]byte, n)
		n *= 1000000000
		break
	}
}

func LoopShrinkSafe(n int) {
	if n > 1024 {
		return
	}
	for n > 0 {
		_ = make([]byte, n)
		n /= 2
	}
}

func LoopShadowVarSafe(n int, more func() bool) {
	if n > 1024 {
		return
	}
	for more() {
		_ = make([]byte, n)
		n := 1000000000
		_ = n
	}
}

func LoopChainedEnlargeWarns(n, k int, more func() bool) {
	if n > 1024 || k > 1024 {
		return
	}
	for more() {
		_ = make([]byte, n)
		n = k
		k *= 1000000000
	}
}

func LoopIIFEEnlargeWarns(n int, more func() bool) {
	if n > 1024 {
		return
	}
	for more() {
		_ = make([]byte, n)
		func() {
			n *= 1000000000
		}()
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectRules := func(funcName, nextFuncName string, want ...string) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		wantMap := make(map[string]int)
		for _, r := range want {
			wantMap[r]++
		}
		gotMap := make(map[string]int)
		for _, d := range got {
			gotMap[d.Rule]++
		}
		match := len(got) == len(want)
		for r, c := range wantMap {
			if gotMap[r] != c {
				match = false
			}
		}
		if !match {
			t.Errorf("%s: want rules %v, got: %+v", funcName, want, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Propagate synchronous closure state back to the caller.
	expectNone("IIFEUnlockPropagatesToCallerSafe", "IIFEConditionalUnlockAllPathsSafe")
	expectNone("IIFEConditionalUnlockAllPathsSafe", "IIFEPartialUnlockStillWarns")
	expectRules("IIFEPartialUnlockStillWarns", "IIFELockPropagatesToCallerWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("IIFELockPropagatesToCallerWarns", "IIFELockCallerUnlockSafe", "blocking-op-while-locked", "resource-leak-early-return")
	expectNone("IIFELockCallerUnlockSafe", "IIFECapInvalidationPropagatesWarns")
	expectRule("IIFECapInvalidationPropagatesWarns", "IIFEShadowedParamDoesNotInvalidateOuterCapSafe", "unbounded-alloc-from-input", 1)
	expectNone("IIFEShadowedParamDoesNotInvalidateOuterCapSafe", "IIFEInnerBlockShadowReturnPreservesOuterCapSafe")
	expectNone("IIFEInnerBlockShadowReturnPreservesOuterCapSafe", "IIFEArgEvaluatedBeforeBodyUnlockWarns")
	expectRule("IIFEArgEvaluatedBeforeBodyUnlockWarns", "IIFELocalMutexLeakWarns", "blocking-op-while-locked", 1)
	expectRule("IIFELocalMutexLeakWarns", "DeferClosureShadowedFileParamStillLeaks", "resource-leak-early-return", 1)

	// 2. Bind deferred closure parameters before checking releases.
	expectRule("DeferClosureShadowedFileParamStillLeaks", "DeferClosureShadowedNamedReturnStillLeaks", "resource-leak-early-return", 1)
	expectRule("DeferClosureShadowedNamedReturnStillLeaks", "DeferClosureShadowedReceiverStillLeaks", "resource-leak-early-return", 1)
	expectRule("DeferClosureShadowedReceiverStillLeaks", "DeferClosureUnshadowedCloseSafe", "resource-leak-early-return", 1)
	expectNone("DeferClosureUnshadowedCloseSafe", "LoopBackEdgeMulEnlargeWarns")

	// 3. Reconcile loop back-edge state before checking the body.
	expectRule("LoopBackEdgeMulEnlargeWarns", "LoopPostMulEnlargeWarns", "unbounded-alloc-from-input", 1)
	expectRule("LoopPostMulEnlargeWarns", "LoopRangeMulEnlargeWarns", "unbounded-alloc-from-input", 1)
	expectRule("LoopRangeMulEnlargeWarns", "LoopContinueAfterEnlargeWarns", "unbounded-alloc-from-input", 1)
	expectRule("LoopContinueAfterEnlargeWarns", "LoopBreakAfterEnlargeSafe", "unbounded-alloc-from-input", 1)
	expectNone("LoopBreakAfterEnlargeSafe", "LoopShrinkSafe")
	expectNone("LoopShrinkSafe", "LoopShadowVarSafe")
	expectNone("LoopShadowVarSafe", "LoopChainedEnlargeWarns")
	expectRule("LoopChainedEnlargeWarns", "LoopIIFEEnlargeWarns", "unbounded-alloc-from-input", 1)
	expectRule("LoopIIFEEnlargeWarns", "", "unbounded-alloc-from-input", 1)
}

func TestGoPerfLifecycleAnalyzer_CodexRound10Findings(t *testing.T) {
	dir := t.TempDir()
	rel := "round10.go"
	src := `package p

import (
	"os"
	"sync"
)

func RangeAssignValueInvalidatesCapWarns(n int, sizes []int) {
	if n > 1024 {
		return
	}
	for _, n = range sizes {
		_ = make([]byte, n)
	}
}

func RangeAssignKeyInvalidatesCapWarns(n int, sizes []int) {
	if n > 1024 {
		return
	}
	for n = range sizes {
		_ = make([]byte, n)
	}
}

func RangeAssignWithGuardSafe(n int, sizes []int) {
	if n > 1024 {
		return
	}
	for _, n = range sizes {
		if n > 1024 {
			continue
		}
		_ = make([]byte, n)
	}
}

func RangeAssignTrailingGuardStillWarns(n int, sizes []int) {
	if n > 1024 {
		return
	}
	for _, n = range sizes {
		_ = make([]byte, n)
		if n > 1024 {
			return
		}
	}
}

func RangeAssignBackEdgeChainedWarns(n, k int, sizes []int) {
	if n > 1024 || k > 1024 {
		return
	}
	for _, n = range sizes {
		_ = make([]byte, k)
		k = n
	}
}

func RangeAssignPostLoopInvalidatedWarns(n int, sizes []int) {
	if n > 1024 {
		return
	}
	for _, n = range sizes {
		_ = n
	}
	_ = make([]byte, n)
}

func RangeDefineRestoresOuterCapSafe(n int, sizes []int) {
	if n > 1024 {
		return
	}
	for _, n := range sizes {
		_ = n
	}
	_ = make([]byte, n)
}

func RangeDefineDoesNotCloseOuterFileWarns(files []*os.File) {
	f, _ := os.Open("x")
	for _, f := range files {
		f.Close()
	}
}

func RangeDefineInsideIIFEReturnRestoresOuterCapSafe(n int, sizes []int, cond bool) []byte {
	if n > 1024 {
		return nil
	}
	func() {
		for _, n := range sizes {
			if cond {
				return
			}
			_ = n
		}
	}()
	return make([]byte, n)
}

func ShortCircuitAndIIFEUnlockWarns(mu *sync.Mutex, b bool, ch chan int) {
	mu.Lock()
	_ = b && func() bool {
		mu.Unlock()
		return true
	}()
	ch <- 1
}

func ShortCircuitOrIIFEUnlockWarns(mu *sync.Mutex, b bool, ch chan int) {
	mu.Lock()
	_ = b || func() bool {
		mu.Unlock()
		return true
	}()
	ch <- 1
}

func ShortCircuitLHSIIFEUnlockSafe(mu *sync.Mutex, b bool, ch chan int) {
	mu.Lock()
	_ = func() bool {
		mu.Unlock()
		return true
	}() && b
	ch <- 1
}

func ShortCircuitAndIIFELockWarns(mu *sync.Mutex, b bool, ch chan int) {
	_ = b && func() bool {
		mu.Lock()
		return true
	}()
	ch <- 1
}

func ShortCircuitAndIIFECapInvalidationWarns(n int, b bool) []byte {
	if n > 1024 {
		return nil
	}
	_ = b && func() bool {
		n *= 1000000000
		return true
	}()
	return make([]byte, n)
}

func ShortCircuitAndIIFECloseWarns(b bool) {
	f, _ := os.Open("x")
	_ = b && func() bool {
		f.Close()
		return true
	}()
}

func ShortCircuitAndIIFENoOpPreservesCapSafe(n int, b bool) []byte {
	if n > 1024 {
		return nil
	}
	_ = b && func() bool {
		return true
	}()
	return make([]byte, n)
}
`
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
	diags := analyzeGoResourceLifecycle(spans, nil)

	lineOf := func(substr string) int {
		t.Helper()
		for i, ln := range strings.Split(src, "\n") {
			if strings.Contains(ln, substr) {
				return i + 1
			}
		}
		t.Fatalf("substring %q not found in fixture", substr)
		return 0
	}

	diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
		start := lineOf("func " + funcName)
		end := 1 << 30
		if nextFuncName != "" {
			end = lineOf("func " + nextFuncName)
		}
		var out []StaticDiagnostic
		for _, d := range diags {
			if d.Line >= start && d.Line < end {
				out = append(out, d)
			}
		}
		return out
	}

	expectRule := func(funcName, nextFuncName, rule string, wantCount int) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		count := 0
		for _, d := range got {
			if d.Rule == rule {
				count++
			}
		}
		if count != wantCount || len(got) != wantCount {
			t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
		}
	}

	expectRules := func(funcName, nextFuncName string, want ...string) {
		t.Helper()
		got := diagsInFunc(funcName, nextFuncName)
		wantMap := make(map[string]int)
		for _, r := range want {
			wantMap[r]++
		}
		gotMap := make(map[string]int)
		for _, d := range got {
			gotMap[d.Rule]++
		}
		match := len(got) == len(want)
		for r, c := range wantMap {
			if gotMap[r] != c {
				match = false
			}
		}
		if !match {
			t.Errorf("%s: want rules %v, got: %+v", funcName, want, got)
		}
	}

	expectNone := func(funcName, nextFuncName string) {
		t.Helper()
		if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
			t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
		}
	}

	// 1. Apply range-variable bindings before analyzing the loop body and back-edges.
	expectRule("RangeAssignValueInvalidatesCapWarns", "RangeAssignKeyInvalidatesCapWarns", "unbounded-alloc-from-input", 1)
	expectRule("RangeAssignKeyInvalidatesCapWarns", "RangeAssignWithGuardSafe", "unbounded-alloc-from-input", 1)
	expectNone("RangeAssignWithGuardSafe", "RangeAssignTrailingGuardStillWarns")
	expectRule("RangeAssignTrailingGuardStillWarns", "RangeAssignBackEdgeChainedWarns", "unbounded-alloc-from-input", 1)
	expectRule("RangeAssignBackEdgeChainedWarns", "RangeAssignPostLoopInvalidatedWarns", "unbounded-alloc-from-input", 1)
	expectRule("RangeAssignPostLoopInvalidatedWarns", "RangeDefineRestoresOuterCapSafe", "unbounded-alloc-from-input", 1)
	expectNone("RangeDefineRestoresOuterCapSafe", "RangeDefineDoesNotCloseOuterFileWarns")
	expectRule("RangeDefineDoesNotCloseOuterFileWarns", "RangeDefineInsideIIFEReturnRestoresOuterCapSafe", "resource-leak-early-return", 1)
	expectNone("RangeDefineInsideIIFEReturnRestoresOuterCapSafe", "ShortCircuitAndIIFEUnlockWarns")

	// 2. Merge skipped paths when propagating short-circuit IIFE state.
	expectRules("ShortCircuitAndIIFEUnlockWarns", "ShortCircuitOrIIFEUnlockWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRules("ShortCircuitOrIIFEUnlockWarns", "ShortCircuitLHSIIFEUnlockSafe", "blocking-op-while-locked", "resource-leak-early-return")
	expectNone("ShortCircuitLHSIIFEUnlockSafe", "ShortCircuitAndIIFELockWarns")
	expectRules("ShortCircuitAndIIFELockWarns", "ShortCircuitAndIIFECapInvalidationWarns", "blocking-op-while-locked", "resource-leak-early-return")
	expectRule("ShortCircuitAndIIFECapInvalidationWarns", "ShortCircuitAndIIFECloseWarns", "unbounded-alloc-from-input", 1)
	expectRule("ShortCircuitAndIIFECloseWarns", "ShortCircuitAndIIFENoOpPreservesCapSafe", "resource-leak-early-return", 1)
	expectNone("ShortCircuitAndIIFENoOpPreservesCapSafe", "")
}

func TestGoPerfLifecycleAnalyzer_CodexRound11Findings(t *testing.T) {
	runFixture := func(t *testing.T, rel, src string) (
		expectRule func(funcName, nextFuncName, rule string, wantCount int),
		expectRules func(funcName, nextFuncName string, want ...string),
		expectNone func(funcName, nextFuncName string),
	) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)

		lineOf := func(substr string) int {
			t.Helper()
			for i, ln := range strings.Split(src, "\n") {
				if strings.Contains(ln, substr) {
					return i + 1
				}
			}
			t.Fatalf("substring %q not found in fixture", substr)
			return 0
		}

		diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
			start := lineOf("func " + funcName)
			end := 1 << 30
			if nextFuncName != "" {
				end = lineOf("func " + nextFuncName)
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= start && d.Line < end {
					out = append(out, d)
				}
			}
			return out
		}

		expectRule = func(funcName, nextFuncName, rule string, wantCount int) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			count := 0
			for _, d := range got {
				if d.Rule == rule {
					count++
				}
			}
			if count != wantCount || len(got) != wantCount {
				t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
			}
		}

		expectRules = func(funcName, nextFuncName string, want ...string) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			wantMap := make(map[string]int)
			for _, r := range want {
				wantMap[r]++
			}
			gotMap := make(map[string]int)
			for _, d := range got {
				gotMap[d.Rule]++
			}
			match := len(got) == len(want)
			for r, c := range wantMap {
				if gotMap[r] != c {
					match = false
				}
			}
			if !match {
				t.Errorf("%s: want rules %v, got: %+v", funcName, want, got)
			}
		}

		expectNone = func(funcName, nextFuncName string) {
			t.Helper()
			if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
			}
		}
		return expectRule, expectRules, expectNone
	}

	t.Run("IncDecInvalidatesCap", func(t *testing.T) {
		src := `package p

import "sync"

func IncDecDecrementUintWarns(n uint) {
	if n > 1024 {
		return
	}
	n--
	_ = make([]byte, n)
}

func IncDecIncrementWarns(n int) {
	if n > 1024 {
		return
	}
	n++
	_ = make([]byte, n)
}

func IncDecForPostInvalidatesCapWarns(n uint) {
	if n > 1024 {
		return
	}
	for i := 0; i < 2; n-- {
		_ = make([]byte, n)
	}
}

func IncDecForPostAfterLoopWarns(n uint) {
	if n > 1024 {
		return
	}
	for i := 0; i < 1; n++ {
		_ = i
	}
	_ = make([]byte, n)
}

func IncDecOperandCheckedWhileLockedWarns(mu *sync.Mutex, arr []int, ch chan int) {
	mu.Lock()
	arr[func() int {
		ch <- 1
		return 0
	}()]++
	mu.Unlock()
}

func IncDecUntaintedSafe() {
	n := 10
	n++
	_ = make([]byte, n)
}
`
		expectRule, _, expectNone := runFixture(t, "round11_incdec.go", src)
		expectRule("IncDecDecrementUintWarns", "IncDecIncrementWarns", "unbounded-alloc-from-input", 1)
		expectRule("IncDecIncrementWarns", "IncDecForPostInvalidatesCapWarns", "unbounded-alloc-from-input", 1)
		expectRule("IncDecForPostInvalidatesCapWarns", "IncDecForPostAfterLoopWarns", "unbounded-alloc-from-input", 1)
		expectRule("IncDecForPostAfterLoopWarns", "IncDecOperandCheckedWhileLockedWarns", "unbounded-alloc-from-input", 1)
		expectRule("IncDecOperandCheckedWhileLockedWarns", "IncDecUntaintedSafe", "blocking-op-while-locked", 1)
		expectNone("IncDecUntaintedSafe", "")
	})

	t.Run("SwitchFallthrough", func(t *testing.T) {
		src := `package p

import "sync"

func SwitchFallthroughUnlockSafe(mu *sync.Mutex, n int, ch chan int) {
	mu.Lock()
	switch n {
	case 1:
		fallthrough
	default:
		mu.Unlock()
	}
	ch <- 1
}

func SwitchFallthroughChainUnlockSafe(mu *sync.Mutex, n int, ch chan int) {
	mu.Lock()
	switch n {
	case 1:
		fallthrough
	case 2:
		fallthrough
	default:
		mu.Unlock()
	}
	ch <- 1
}

func SwitchFallthroughDefaultFirstSafe(mu *sync.Mutex, n int, ch chan int) {
	mu.Lock()
	switch n {
	default:
		fallthrough
	case 1:
		mu.Unlock()
	}
	ch <- 1
}

func SwitchFallthroughPropagatesLockWarns(mu *sync.Mutex, n int, ch chan int) {
	switch n {
	case 1:
		mu.Lock()
		fallthrough
	default:
		ch <- 1
	}
}

func SwitchFallthroughInvalidatesCapWarns(n, x int) {
	if n > 1024 {
		return
	}
	switch x {
	case 1:
		n *= 1000000
		fallthrough
	default:
		_ = make([]byte, n)
	}
}

func SwitchFallthroughBreakStillWarns(mu *sync.Mutex, n int, cond bool, ch chan int) {
	mu.Lock()
	switch n {
	case 1:
		fallthrough
	default:
		if cond {
			break
		}
		mu.Unlock()
	}
	ch <- 1
}

func SwitchFallthroughNoDefaultStillWarns(mu *sync.Mutex, n int, ch chan int) {
	mu.Lock()
	switch n {
	case 1:
		fallthrough
	case 2:
		mu.Unlock()
	}
	ch <- 1
}
`
		expectRule, expectRules, expectNone := runFixture(t, "round11_fallthrough.go", src)
		expectNone("SwitchFallthroughUnlockSafe", "SwitchFallthroughChainUnlockSafe")
		expectNone("SwitchFallthroughChainUnlockSafe", "SwitchFallthroughDefaultFirstSafe")
		expectNone("SwitchFallthroughDefaultFirstSafe", "SwitchFallthroughPropagatesLockWarns")
		expectRules("SwitchFallthroughPropagatesLockWarns", "SwitchFallthroughInvalidatesCapWarns", "blocking-op-while-locked", "resource-leak-early-return")
		expectRule("SwitchFallthroughInvalidatesCapWarns", "SwitchFallthroughBreakStillWarns", "unbounded-alloc-from-input", 1)
		expectRules("SwitchFallthroughBreakStillWarns", "SwitchFallthroughNoDefaultStillWarns", "blocking-op-while-locked", "resource-leak-early-return")
		expectRules("SwitchFallthroughNoDefaultStillWarns", "", "blocking-op-while-locked", "resource-leak-early-return")
	})

	t.Run("IIFEDeferUnlock", func(t *testing.T) {
		src := `package p

import "sync"

func IIFEDeferUnlockSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	func() {
		defer mu.Unlock()
	}()
	ch <- 1
}

func IIFEDeferUnlockEarlyReturnAfterSafe(mu *sync.Mutex, cond bool, ch chan int) {
	mu.Lock()
	func() {
		defer mu.Unlock()
		if cond {
			return
		}
	}()
	ch <- 1
}

func IIFEDeferUnlockEarlyReturnBeforeWarns(mu *sync.Mutex, cond bool, ch chan int) {
	mu.Lock()
	func() {
		if cond {
			return
		}
		defer mu.Unlock()
	}()
	ch <- 1
}

func IIFEDeferUnlockConditionalWarns(mu *sync.Mutex, cond bool, ch chan int) {
	mu.Lock()
	func() {
		if cond {
			defer mu.Unlock()
		}
	}()
	ch <- 1
}

func IIFEDeferUnlockBothBranchesSafe(mu *sync.Mutex, cond bool, ch chan int) {
	mu.Lock()
	func() {
		if cond {
			defer mu.Unlock()
		} else {
			defer mu.Unlock()
		}
	}()
	ch <- 1
}

func IIFEDeferUnlockBlocksInsideThenSafeAfter(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	func() {
		defer mu.Unlock()
		ch <- 1
	}()
	ch <- 1
}

func IIFEOuterDeferStillBlocksWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	func() {}()
	ch <- 1
}

func IIFEDeferShadowedMutexStillWarns(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	func() {
		mu := &sync.Mutex{}
		mu.Lock()
		defer mu.Unlock()
	}()
	ch <- 1
}

func IIFEDeferClosureUnlockSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	func() {
		defer func() {
			mu.Unlock()
		}()
	}()
	ch <- 1
}

func IIFEDeferInsideLoopWarns(mu *sync.Mutex, n int, ch chan int) {
	mu.Lock()
	func() {
		for i := 0; i < n; i++ {
			defer mu.Unlock()
		}
	}()
	ch <- 1
}

func IIFEDeferAcquireAndUnlockSafe(mu *sync.Mutex, ch chan int) {
	func() {
		mu.Lock()
		defer mu.Unlock()
	}()
	ch <- 1
}

func IIFEDeferWithOuterDeferAndInnerClosureUnlockSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	func() {
		defer func() {
			mu.Unlock()
		}()
	}()
	ch <- 1
}

func IIFEShortCircuitAndDeferUnlockWarns(mu *sync.Mutex, b bool, ch chan int) {
	mu.Lock()
	_ = b && func() bool {
		defer mu.Unlock()
		return true
	}()
	ch <- 1
}

func IIFEShortCircuitLHSDeferUnlockSafe(mu *sync.Mutex, b bool, ch chan int) {
	mu.Lock()
	_ = func() bool {
		defer mu.Unlock()
		return true
	}() && b
	ch <- 1
}
`
		expectRule, expectRules, expectNone := runFixture(t, "round11_iife_defer.go", src)
		expectNone("IIFEDeferUnlockSafe", "IIFEDeferUnlockEarlyReturnAfterSafe")
		expectNone("IIFEDeferUnlockEarlyReturnAfterSafe", "IIFEDeferUnlockEarlyReturnBeforeWarns")
		expectRules("IIFEDeferUnlockEarlyReturnBeforeWarns", "IIFEDeferUnlockConditionalWarns", "blocking-op-while-locked", "resource-leak-early-return")
		expectRules("IIFEDeferUnlockConditionalWarns", "IIFEDeferUnlockBothBranchesSafe", "blocking-op-while-locked", "resource-leak-early-return")
		expectNone("IIFEDeferUnlockBothBranchesSafe", "IIFEDeferUnlockBlocksInsideThenSafeAfter")
		expectRule("IIFEDeferUnlockBlocksInsideThenSafeAfter", "IIFEOuterDeferStillBlocksWarns", "blocking-op-while-locked", 1)
		expectRule("IIFEOuterDeferStillBlocksWarns", "IIFEDeferShadowedMutexStillWarns", "blocking-op-while-locked", 1)
		expectRules("IIFEDeferShadowedMutexStillWarns", "IIFEDeferClosureUnlockSafe", "blocking-op-while-locked", "blocking-op-while-locked", "resource-leak-early-return")
		expectNone("IIFEDeferClosureUnlockSafe", "IIFEDeferInsideLoopWarns")
		expectRules("IIFEDeferInsideLoopWarns", "IIFEDeferAcquireAndUnlockSafe", "blocking-op-while-locked", "resource-leak-early-return")
		expectNone("IIFEDeferAcquireAndUnlockSafe", "IIFEDeferWithOuterDeferAndInnerClosureUnlockSafe")
		expectNone("IIFEDeferWithOuterDeferAndInnerClosureUnlockSafe", "IIFEShortCircuitAndDeferUnlockWarns")
		expectRules("IIFEShortCircuitAndDeferUnlockWarns", "IIFEShortCircuitLHSDeferUnlockSafe", "blocking-op-while-locked", "resource-leak-early-return")
		expectNone("IIFEShortCircuitLHSDeferUnlockSafe", "")
	})
}

func TestGoPerfLifecycleAnalyzer_CodexRound12Findings(t *testing.T) {
	runFixture := func(t *testing.T, rel, src string) (
		expectRule func(funcName, nextFuncName, rule string, wantCount int),
		expectRules func(funcName, nextFuncName string, want ...string),
		expectNone func(funcName, nextFuncName string),
	) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)

		lineOf := func(substr string) int {
			t.Helper()
			for i, ln := range strings.Split(src, "\n") {
				if strings.Contains(ln, substr) {
					return i + 1
				}
			}
			t.Fatalf("substring %q not found in fixture", substr)
			return 0
		}

		diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
			start := lineOf("func " + funcName)
			end := 1 << 30
			if nextFuncName != "" {
				end = lineOf("func " + nextFuncName)
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= start && d.Line < end {
					out = append(out, d)
				}
			}
			return out
		}

		expectRule = func(funcName, nextFuncName, rule string, wantCount int) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			count := 0
			for _, d := range got {
				if d.Rule == rule {
					count++
				}
			}
			if count != wantCount || len(got) != wantCount {
				t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
			}
		}

		expectRules = func(funcName, nextFuncName string, want ...string) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			wantMap := make(map[string]int)
			for _, r := range want {
				wantMap[r]++
			}
			gotMap := make(map[string]int)
			for _, d := range got {
				gotMap[d.Rule]++
			}
			match := len(got) == len(want)
			for r, c := range wantMap {
				if gotMap[r] != c {
					match = false
				}
			}
			if !match {
				t.Errorf("%s: want rules %v, got: %+v", funcName, want, got)
			}
		}

		expectNone = func(funcName, nextFuncName string) {
			t.Helper()
			if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
			}
		}

		return expectRule, expectRules, expectNone
	}

	t.Run("MultiResultReassign", func(t *testing.T) {
		src := `package p

func MultiResultReassignMapWarns(n int, sizes map[string]int) {
	if n > 1024 {
		return
	}
	var ok bool
	n, ok = sizes["x"]
	_ = ok
	_ = make([]byte, n)
}

func MultiResultRedeclareParamWarns(n int, sizes map[string]int) {
	if n > 1024 {
		return
	}
	n, ok := sizes["x"]
	_ = ok
	_ = make([]byte, n)
}

func MultiResultBlankAssignWarns(n int, sizes map[string]int) {
	if n > 1024 {
		return
	}
	n, _ = sizes["x"]
	_ = make([]byte, n)
}

func MultiResultInnerShadowSafe(n int, sizes map[string]int) {
	if n > 1024 {
		return
	}
	{
		n, ok := sizes["x"]
		_, _ = n, ok
	}
	_ = make([]byte, n)
}

func MultiResultOtherVarSafe(n int, sizes map[string]int) {
	if n > 1024 {
		return
	}
	var m int
	var ok bool
	m, ok = sizes["x"]
	_, _ = m, ok
	_ = make([]byte, n)
}
`
		expectRule, _, expectNone := runFixture(t, "round12_multi_assign.go", src)
		expectRule("MultiResultReassignMapWarns", "MultiResultRedeclareParamWarns", "unbounded-alloc-from-input", 1)
		expectRule("MultiResultRedeclareParamWarns", "MultiResultBlankAssignWarns", "unbounded-alloc-from-input", 1)
		expectRule("MultiResultBlankAssignWarns", "MultiResultInnerShadowSafe", "unbounded-alloc-from-input", 1)
		expectNone("MultiResultInnerShadowSafe", "MultiResultOtherVarSafe")
		expectNone("MultiResultOtherVarSafe", "")
	})

	t.Run("SelectReceiveBinding", func(t *testing.T) {
		src := `package p

import "sync"

func SelectReceiveReassignWarns(n int, ch chan int) {
	if n > 1024 {
		return
	}
	select {
	case n = <-ch:
		_ = make([]byte, n)
	default:
	}
}

func SelectReceiveMultiReassignWarns(n int, ch chan int) {
	if n > 1024 {
		return
	}
	var ok bool
	select {
	case n, ok = <-ch:
		_ = ok
		_ = make([]byte, n)
	default:
	}
}

func SelectReceiveInvalidatesAfterWarns(n int, ch chan int) {
	if n > 1024 {
		return
	}
	select {
	case n = <-ch:
	default:
	}
	_ = make([]byte, n)
}

func SelectReceiveShadowMutexStillLeaks(mu *sync.Mutex, ch chan *sync.Mutex) {
	mu.Lock()
	select {
	case mu, ok := <-ch:
		_ = ok
		mu.Unlock()
	default:
	}
}

func SelectReceiveShadowCapPreservedAfterSafe(n int, ch chan int) {
	if n > 1024 {
		return
	}
	select {
	case n, ok := <-ch:
		_, _ = n, ok
		break
	default:
		_ = make([]byte, n)
	}
	_ = make([]byte, n)
}

func SelectReceiveShadowReusedInBodySafe(ch chan *sync.Mutex) {
	select {
	case mu, ok := <-ch:
		_ = ok
		mu.Lock()
		mu, ok2 := mu, true
		_ = ok2
		mu.Unlock()
	default:
	}
}
`
		expectRule, _, expectNone := runFixture(t, "round12_select_recv.go", src)
		expectRule("SelectReceiveReassignWarns", "SelectReceiveMultiReassignWarns", "unbounded-alloc-from-input", 1)
		expectRule("SelectReceiveMultiReassignWarns", "SelectReceiveInvalidatesAfterWarns", "unbounded-alloc-from-input", 1)
		expectRule("SelectReceiveInvalidatesAfterWarns", "SelectReceiveShadowMutexStillLeaks", "unbounded-alloc-from-input", 1)
		expectRule("SelectReceiveShadowMutexStillLeaks", "SelectReceiveShadowCapPreservedAfterSafe", "resource-leak-early-return", 1)
		expectNone("SelectReceiveShadowCapPreservedAfterSafe", "SelectReceiveShadowReusedInBodySafe")
		expectNone("SelectReceiveShadowReusedInBodySafe", "")
	})

	t.Run("ReuseParamBinding", func(t *testing.T) {
		src := `package p

import "sync"

type S struct {
	mu sync.Mutex
}

func ReuseParamMutexSafe(mu *sync.Mutex) {
	mu.Lock()
	mu, ok := mu, true
	_ = ok
	mu.Unlock()
}

func (s *S) ReuseReceiverSafe() {
	s.mu.Lock()
	s, ok := s, true
	_ = ok
	s.mu.Unlock()
}

func ReuseNamedReturnSafe() (mu *sync.Mutex) {
	mu = &sync.Mutex{}
	mu.Lock()
	mu, ok := mu, true
	_ = ok
	mu.Unlock()
	return
}

func ReuseClosureParamSafe() {
	fn := func(mu *sync.Mutex) {
		mu.Lock()
		mu, ok := mu, true
		_ = ok
		mu.Unlock()
	}
	_ = fn
}

func ReuseDeferredClosureParamSafe(m *sync.Mutex) {
	m.Lock()
	defer func(mu *sync.Mutex) {
		mu.Lock()
		mu, ok := mu, true
		_ = ok
		mu.Unlock()
	}(m)
	m.Unlock()
}

func InnerBlockShadowParamStillLeaks(mu *sync.Mutex) {
	mu.Lock()
	{
		mu, ok := &sync.Mutex{}, true
		_ = ok
		mu.Unlock()
	}
}

func ReuseCappedParamSafe(n int) {
	if n > 1024 {
		return
	}
	n, ok := n, true
	_ = ok
	_ = make([]byte, n)
}
`
		expectRule, _, expectNone := runFixture(t, "round12_reuse_param.go", src)
		expectNone("ReuseParamMutexSafe", "(s *S) ReuseReceiverSafe")
		expectNone("(s *S) ReuseReceiverSafe", "ReuseNamedReturnSafe")
		expectNone("ReuseNamedReturnSafe", "ReuseClosureParamSafe")
		expectNone("ReuseClosureParamSafe", "ReuseDeferredClosureParamSafe")
		expectNone("ReuseDeferredClosureParamSafe", "InnerBlockShadowParamStillLeaks")
		expectRule("InnerBlockShadowParamStillLeaks", "ReuseCappedParamSafe", "resource-leak-early-return", 1)
		expectNone("ReuseCappedParamSafe", "")
	})
}

func TestGoPerfLifecycleAnalyzer_CodexRound13Findings(t *testing.T) {
	runFixture := func(t *testing.T, rel, src string) (
		expectRule func(funcName, nextFuncName, rule string, wantCount int),
		expectNone func(funcName, nextFuncName string),
	) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)

		lineOf := func(substr string) int {
			t.Helper()
			for i, ln := range strings.Split(src, "\n") {
				if strings.Contains(ln, substr) {
					return i + 1
				}
			}
			t.Fatalf("substring %q not found in fixture", substr)
			return 0
		}

		diagsInFunc := func(funcName, nextFuncName string) []StaticDiagnostic {
			start := lineOf("func " + funcName)
			end := 1 << 30
			if nextFuncName != "" {
				end = lineOf("func " + nextFuncName)
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= start && d.Line < end {
					out = append(out, d)
				}
			}
			return out
		}

		expectRule = func(funcName, nextFuncName, rule string, wantCount int) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			count := 0
			for _, d := range got {
				if d.Rule == rule {
					count++
				}
			}
			if count != wantCount || len(got) != wantCount {
				t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
			}
		}

		expectNone = func(funcName, nextFuncName string) {
			t.Helper()
			if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
			}
		}

		return expectRule, expectNone
	}

	t.Run("SubtractionUnderflowInvalidatesCap", func(t *testing.T) {
		src := `package p

func SubAssignUint32UnderflowWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	n -= 1
	return make([]byte, n)
}

func SubExprUint32UnderflowWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, n-1)
}

func SubReassignUint32UnderflowWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	n = n - 1
	return make([]byte, n)
}

func SubThenDivUint32Warns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	n -= 1
	n /= 2
	return make([]byte, n)
}

func SubThenMinClampedSafe(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, min(n-1, 1024))
}

func DivAndShrStillPreservedSafe(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	n /= 2
	n >>= 1
	return make([]byte, n)
}
`
		expectRule, expectNone := runFixture(t, "round13_sub_underflow.go", src)
		expectRule("SubAssignUint32UnderflowWarns", "SubExprUint32UnderflowWarns", "unbounded-alloc-from-input", 1)
		expectRule("SubExprUint32UnderflowWarns", "SubReassignUint32UnderflowWarns", "unbounded-alloc-from-input", 1)
		expectRule("SubReassignUint32UnderflowWarns", "SubThenDivUint32Warns", "unbounded-alloc-from-input", 1)
		expectRule("SubThenDivUint32Warns", "SubThenMinClampedSafe", "unbounded-alloc-from-input", 1)
		expectNone("SubThenMinClampedSafe", "DivAndShrStillPreservedSafe")
		expectNone("DivAndShrStillPreservedSafe", "")
	})

	t.Run("NestedReleaseInReturn", func(t *testing.T) {
		src := `package p

import (
	"errors"
	"fmt"
	"os"
)

func ReturnErrorsJoinCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	return errors.Join(f.Close())
}

func ReturnFmtErrorfCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	return fmt.Errorf("close: %w", f.Close())
}

func ReturnMultiResultCloseSafe() (int, error) {
	f, err := os.Open("x")
	if err != nil {
		return 0, err
	}
	return 0, errors.Join(f.Close())
}

func ReturnSyncIIFENestedCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	return func() error {
		return errors.Join(f.Close())
	}()
}

func ReturnClosureWrappingCloseStillLeaks() func() error {
	f, err := os.Open("x")
	if err != nil {
		return nil
	}
	return func() error {
		return f.Close()
	}
}

func ReturnShortCircuitCloseStillLeaks(ok bool) bool {
	f, err := os.Open("x")
	if err != nil {
		return false
	}
	return ok && f.Close() == nil
}
`
		expectRule, expectNone := runFixture(t, "round13_return_nested_release.go", src)
		expectNone("ReturnErrorsJoinCloseSafe", "ReturnFmtErrorfCloseSafe")
		expectNone("ReturnFmtErrorfCloseSafe", "ReturnMultiResultCloseSafe")
		expectNone("ReturnMultiResultCloseSafe", "ReturnSyncIIFENestedCloseSafe")
		expectNone("ReturnSyncIIFENestedCloseSafe", "ReturnClosureWrappingCloseStillLeaks")
		expectRule("ReturnClosureWrappingCloseStillLeaks", "ReturnShortCircuitCloseStillLeaks", "resource-leak-early-return", 1)
		expectRule("ReturnShortCircuitCloseStillLeaks", "", "resource-leak-early-return", 1)
	})
}

func TestGoPerfLifecycleAnalyzer_CodexRound14Findings(t *testing.T) {
	runFixture := func(t *testing.T, rel, src string) (
		diagsInFunc func(funcName, nextFuncName string) []StaticDiagnostic,
		expectRule func(funcName, nextFuncName, rule string, wantCount int),
		expectNone func(funcName, nextFuncName string),
		lineOf func(substr string) int,
	) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)

		lineOf = func(substr string) int {
			t.Helper()
			for i, ln := range strings.Split(src, "\n") {
				if strings.Contains(ln, substr) {
					return i + 1
				}
			}
			t.Fatalf("substring %q not found in fixture", substr)
			return 0
		}

		diagsInFunc = func(funcName, nextFuncName string) []StaticDiagnostic {
			start := lineOf("func " + funcName)
			end := 1 << 30
			if nextFuncName != "" {
				end = lineOf("func " + nextFuncName)
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= start && d.Line < end {
					out = append(out, d)
				}
			}
			return out
		}

		expectRule = func(funcName, nextFuncName, rule string, wantCount int) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			count := 0
			for _, d := range got {
				if d.Rule == rule {
					count++
				}
			}
			if count != wantCount || len(got) != wantCount {
				t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
			}
		}

		expectNone = func(funcName, nextFuncName string) {
			t.Helper()
			if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
			}
		}

		return diagsInFunc, expectRule, expectNone, lineOf
	}

	t.Run("BlockingChecksInEvaluationOrder", func(t *testing.T) {
		src := `package p

import "sync"

func consume(bool, int) {}

func LockInEarlierArgBlocksLaterRecvWarns(mu *sync.Mutex, ch chan int) {
	consume(func() bool { mu.Lock(); return true }(), <-ch)
	mu.Unlock()
}

func UnlockInEarlierArgAllowsLaterRecvSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	consume(func() bool { mu.Unlock(); return true }(), <-ch)
}

func RecvBeforeLockArgSafe(mu *sync.Mutex, ch chan int) {
	consume(func() bool { _ = <-ch; return true }(), func() int { mu.Lock(); return 1 }())
	mu.Unlock()
}

func BinaryNonShortCircuitLockThenRecvWarns(mu *sync.Mutex, ch chan int) int {
	v := func() int { mu.Lock(); return 1 }() + <-ch
	mu.Unlock()
	return v
}

func BinaryNonShortCircuitUnlockThenRecvSafe(mu *sync.Mutex, ch chan int) int {
	mu.Lock()
	return func() int { mu.Unlock(); return 1 }() + <-ch
}

func ShortCircuitLockThenRecvWarns(mu *sync.Mutex, ch chan bool) bool {
	ok := func() bool { mu.Lock(); return true }() && <-ch
	mu.Unlock()
	return ok
}

func ShortCircuitUnlockThenRecvSafe(mu *sync.Mutex, ch chan bool) bool {
	mu.Lock()
	return func() bool { mu.Unlock(); return true }() && <-ch
}
`
		_, expectRule, expectNone, _ := runFixture(t, "round14_eval_order_blocking.go", src)
		expectRule("LockInEarlierArgBlocksLaterRecvWarns", "UnlockInEarlierArgAllowsLaterRecvSafe", "blocking-op-while-locked", 1)
		expectNone("UnlockInEarlierArgAllowsLaterRecvSafe", "RecvBeforeLockArgSafe")
		expectNone("RecvBeforeLockArgSafe", "BinaryNonShortCircuitLockThenRecvWarns")
		expectRule("BinaryNonShortCircuitLockThenRecvWarns", "BinaryNonShortCircuitUnlockThenRecvSafe", "blocking-op-while-locked", 1)
		expectNone("BinaryNonShortCircuitUnlockThenRecvSafe", "ShortCircuitLockThenRecvWarns")
		expectRule("ShortCircuitLockThenRecvWarns", "ShortCircuitUnlockThenRecvSafe", "blocking-op-while-locked", 1)
		expectNone("ShortCircuitUnlockThenRecvSafe", "")
	})

	t.Run("DeferredClosurePreservesAcquisitionUntilExit", func(t *testing.T) {
		src := `package p

import "os"

func DeferredClosureReassignedLeaksFirst() {
	f, _ := os.Open("a")
	defer func() { f.Close() }()
	f, _ = os.Open("b")
	defer f.Close()
}

func DeferredClosureNoReassignSafe() {
	f, _ := os.Open("a")
	defer func() { f.Close() }()
}

func DeferredClosureReassignedNoSecondDeferLeaksFirstOnly() {
	f, _ := os.Open("a")
	defer func() { f.Close() }()
	f, _ = os.Open("b")
}

func ValueDeferReassignedLeaksSecondOnly() {
	f, _ := os.Open("a")
	defer f.Close()
	f, _ = os.Open("b")
}

func DeferredClosureEarlyReturnSafe() error {
	f, err := os.Open("a")
	if err != nil {
		return err
	}
	defer func() { f.Close() }()
	return nil
}

func ConditionalDeferredClosureStillLeaks(cond bool) {
	f, _ := os.Open("a")
	if cond {
		defer func() { f.Close() }()
	}
}
`
		diagsInFunc, _, expectNone, lineOf := runFixture(t, "round14_deferred_closure.go", src)
		expectLeakAt := func(funcName, nextFuncName string, wantLine int, wantSubstr string) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			if len(got) != 1 || got[0].Rule != "resource-leak-early-return" || got[0].Line != wantLine || !strings.Contains(got[0].Message, wantSubstr) {
				t.Errorf("%s: want 1 resource-leak-early-return at line %d containing %q, got: %+v", funcName, wantLine, wantSubstr, got)
			}
		}

		fn1 := lineOf("func DeferredClosureReassignedLeaksFirst")
		expectLeakAt("DeferredClosureReassignedLeaksFirst", "DeferredClosureNoReassignSafe", fn1+3, fmt.Sprintf("acquired at line %d on \"f\"", fn1+1))
		expectNone("DeferredClosureNoReassignSafe", "DeferredClosureReassignedNoSecondDeferLeaksFirstOnly")
		fn3 := lineOf("func DeferredClosureReassignedNoSecondDeferLeaksFirstOnly")
		expectLeakAt("DeferredClosureReassignedNoSecondDeferLeaksFirstOnly", "ValueDeferReassignedLeaksSecondOnly", fn3+3, fmt.Sprintf("acquired at line %d on \"f\"", fn3+1))
		fn4 := lineOf("func ValueDeferReassignedLeaksSecondOnly")
		expectLeakAt("ValueDeferReassignedLeaksSecondOnly", "DeferredClosureEarlyReturnSafe", fn4+4, fmt.Sprintf("acquired at line %d on \"f\"", fn4+3))
		expectNone("DeferredClosureEarlyReturnSafe", "ConditionalDeferredClosureStillLeaks")
		fn6 := lineOf("func ConditionalDeferredClosureStillLeaks")
		expectLeakAt("ConditionalDeferredClosureStillLeaks", "", fn6+5, fmt.Sprintf("acquired at line %d on \"f\"", fn6+1))
	})

	t.Run("NestedReleaseInExprStmt", func(t *testing.T) {
		src := `package p

import (
	"log"
	"os"
)

func ExprStmtNestedCloseSafe() {
	f, _ := os.Open("x")
	log.Print(f.Close())
}

func ExprStmtParenCloseSafe() {
	f, _ := os.Open("x")
	(f.Close())
}

func ExprStmtDeferredClosureNestedCloseSafe() {
	f, _ := os.Open("x")
	defer func() {
		log.Print(f.Close())
	}()
}

func ExprStmtClosureWrappingCloseStillLeaks() {
	f, _ := os.Open("x")
	log.Print(func() error { return f.Close() })
}
`
		_, expectRule, expectNone, _ := runFixture(t, "round14_expr_stmt_release.go", src)
		expectNone("ExprStmtNestedCloseSafe", "ExprStmtParenCloseSafe")
		expectNone("ExprStmtParenCloseSafe", "ExprStmtDeferredClosureNestedCloseSafe")
		expectNone("ExprStmtDeferredClosureNestedCloseSafe", "ExprStmtClosureWrappingCloseStillLeaks")
		expectRule("ExprStmtClosureWrappingCloseStillLeaks", "", "resource-leak-early-return", 1)
	})
}

func TestGoPerfLifecycleAnalyzer_CodexRound15Findings(t *testing.T) {
	runFixture := func(t *testing.T, rel, src string) (
		diagsInFunc func(funcName, nextFuncName string) []StaticDiagnostic,
		expectRule func(funcName, nextFuncName, rule string, wantCount int),
		expectNone func(funcName, nextFuncName string),
		lineOf func(substr string) int,
	) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{rel}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)

		lineOf = func(substr string) int {
			t.Helper()
			for i, ln := range strings.Split(src, "\n") {
				if strings.Contains(ln, substr) {
					return i + 1
				}
			}
			t.Fatalf("substring %q not found in fixture", substr)
			return 0
		}

		diagsInFunc = func(funcName, nextFuncName string) []StaticDiagnostic {
			start := lineOf("func " + funcName)
			end := 1 << 30
			if nextFuncName != "" {
				end = lineOf("func " + nextFuncName)
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= start && d.Line < end {
					out = append(out, d)
				}
			}
			return out
		}

		expectRule = func(funcName, nextFuncName, rule string, wantCount int) {
			t.Helper()
			got := diagsInFunc(funcName, nextFuncName)
			count := 0
			for _, d := range got {
				if d.Rule == rule {
					count++
				}
			}
			if count != wantCount || len(got) != wantCount {
				t.Errorf("%s: want %d %q diagnostic(s) and 0 others, got: %+v", funcName, wantCount, rule, got)
			}
		}

		expectNone = func(funcName, nextFuncName string) {
			t.Helper()
			if got := diagsInFunc(funcName, nextFuncName); len(got) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got: %+v", funcName, got)
			}
		}

		return diagsInFunc, expectRule, expectNone, lineOf
	}

	t.Run("SelectOperandsEvaluatedBeforeClauseBodies", func(t *testing.T) {
		src := `package p

import "sync"

func SelectLaterOperandLocksBeforeEarlierBody(ch, other chan int) {
	var mu sync.Mutex
	select {
	case ch <- 1:
		<-other
	case ch <- func() int { mu.Lock(); return 2 }():
	default:
	}
	mu.Unlock()
}

func SelectLaterOperandLocksBeforeBlockingWait(ch chan int) {
	var mu sync.Mutex
	select {
	case ch <- 1:
	case ch <- func() int { mu.Lock(); return 2 }():
	}
	mu.Unlock()
}

func SelectLaterOperandUnlocksBeforeBlockingWaitSafe(mu *sync.Mutex, ch chan int) {
	mu.Lock()
	select {
	case ch <- 1:
	case ch <- func() int { mu.Unlock(); return 2 }():
	}
}

func SelectLaterOperandUncapsBeforeEarlierBody(ch chan int, n, raw int) []byte {
	if n > 1024 {
		return nil
	}
	var out []byte
	select {
	case ch <- 1:
		out = make([]byte, n)
	case ch <- func() int { n = raw; return 2 }():
	default:
	}
	return out
}

func SelectOperandSourceOrderRecvBeforeLockSafe(ch, other chan int) {
	var mu sync.Mutex
	select {
	case ch <- func() int { return <-other }():
	case ch <- func() int { mu.Lock(); return 2 }():
	default:
	}
	mu.Unlock()
}
`
		_, expectRule, expectNone, _ := runFixture(t, "round15_select_eval_order.go", src)
		expectRule("SelectLaterOperandLocksBeforeEarlierBody", "SelectLaterOperandLocksBeforeBlockingWait", "blocking-op-while-locked", 1)
		expectRule("SelectLaterOperandLocksBeforeBlockingWait", "SelectLaterOperandUnlocksBeforeBlockingWaitSafe", "blocking-op-while-locked", 2)
		expectNone("SelectLaterOperandUnlocksBeforeBlockingWaitSafe", "SelectLaterOperandUncapsBeforeEarlierBody")
		expectRule("SelectLaterOperandUncapsBeforeEarlierBody", "SelectOperandSourceOrderRecvBeforeLockSafe", "unbounded-alloc-from-input", 1)
		expectNone("SelectOperandSourceOrderRecvBeforeLockSafe", "")
	})

	t.Run("IntegerConversionsInvalidateCaps", func(t *testing.T) {
		src := `package p

func NarrowingAndSignednessConversionWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, uint32(int8(n)))
}

func AssignedConversionInvalidatesCapWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	m := uint32(int8(n))
	return make([]byte, m)
}

func SignedToUnsignedConversionWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, uint(n))
}

func ConversionBeforeDivWarns(n int) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, uint32(n)/2)
}

func ConversionAroundMinClampWarns(n int) []byte {
	return make([]byte, uint32(int8(min(n, 1024))))
}

func ConversionRevalidatedSafe(n int) []byte {
	if n > 1024 {
		return nil
	}
	m := int64(n)
	if m > 1024 {
		return nil
	}
	return make([]byte, m)
}

func MinClampAfterConversionSafe(n int) []byte {
	return make([]byte, min(uint32(int8(n)), 1024))
}

func ConstantConversionSafe() []byte {
	return make([]byte, uint32(16))
}
`
		_, expectRule, expectNone, _ := runFixture(t, "round15_int_conversion_bounds.go", src)
		expectRule("NarrowingAndSignednessConversionWarns", "AssignedConversionInvalidatesCapWarns", "unbounded-alloc-from-input", 1)
		expectRule("AssignedConversionInvalidatesCapWarns", "SignedToUnsignedConversionWarns", "unbounded-alloc-from-input", 1)
		expectRule("SignedToUnsignedConversionWarns", "ConversionBeforeDivWarns", "unbounded-alloc-from-input", 1)
		expectRule("ConversionBeforeDivWarns", "ConversionAroundMinClampWarns", "unbounded-alloc-from-input", 1)
		expectRule("ConversionAroundMinClampWarns", "ConversionRevalidatedSafe", "unbounded-alloc-from-input", 1)
		expectNone("ConversionRevalidatedSafe", "MinClampAfterConversionSafe")
		expectNone("MinClampAfterConversionSafe", "ConstantConversionSafe")
		expectNone("ConstantConversionSafe", "")
	})
}

func TestGoPerfLifecycleAnalyzer_Issue624UnaryAndIfCondRelease(t *testing.T) {
	runFixture := func(t *testing.T, relPath, src string) ([]StaticDiagnostic, func(startFn, endFn, rule string, want int), func(startFn, endFn string)) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, relPath), []byte(src), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		spans := collectChangedFuncSpans(dir, []string{relPath}, nil, true)
		diags := analyzeGoResourceLifecycle(spans, nil)
		lineOf := func(needle string) int {
			for i, line := range strings.Split(src, "\n") {
				if strings.Contains(line, needle) {
					return i + 1
				}
			}
			t.Fatalf("needle %q not found in %s", needle, relPath)
			return 0
		}
		diagsIn := func(startFn, endFn string) []StaticDiagnostic {
			lo := lineOf("func " + startFn + "(")
			hi := len(strings.Split(src, "\n")) + 1
			if endFn != "" {
				hi = lineOf("func " + endFn + "(")
			}
			var out []StaticDiagnostic
			for _, d := range diags {
				if d.Line >= lo && d.Line < hi {
					out = append(out, d)
				}
			}
			return out
		}
		expectRule := func(startFn, endFn, rule string, want int) {
			t.Helper()
			got := 0
			inRange := diagsIn(startFn, endFn)
			for _, d := range inRange {
				if d.Rule == rule {
					got++
				}
			}
			if got != want {
				t.Errorf("%s: got %d %q diagnostics, want %d (all=%+v)", startFn, got, rule, want, inRange)
			}
		}
		expectNone := func(startFn, endFn string) {
			t.Helper()
			if inRange := diagsIn(startFn, endFn); len(inRange) != 0 {
				t.Errorf("%s: expected 0 diagnostics, got %+v", startFn, inRange)
			}
		}
		return diags, expectRule, expectNone
	}

	t.Run("UnarySizeExpressionsAndConstants", func(t *testing.T) {
		src := `package p

func UnaryNegCappedWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, -n)
}

func UnaryPlusUncappedWarns(n uint32) []byte {
	return make([]byte, +n)
}

func UnaryXorCappedWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, ^n)
}

func UnaryNegAssignedWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	m := -n
	return make([]byte, m)
}

func UnaryNegBeforeDivWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, (-n)/2)
}

func UnaryNegAroundMinWarns(n uint32) []byte {
	return make([]byte, -min(n, 1024))
}

func UnaryPlusCappedSafe(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, +n)
}

func UnaryPlusAroundDivSafe(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	return make([]byte, (+n)/2)
}

func UnaryPlusAroundMinSafe(n uint32) []byte {
	return make([]byte, +min(n, 1024))
}

func ConstDivisorSafe(n uint32) []byte {
	const maxDiv = 4
	if n > 1024 {
		return nil
	}
	return make([]byte, n/maxDiv)
}

func NegConstDivisorWarns(n uint32) []byte {
	const badDiv = -2
	if n > 1024 {
		return nil
	}
	return make([]byte, n/badDiv)
}
`
		_, expectRule, expectNone := runFixture(t, "issue624_unary_sizes.go", src)
		expectRule("UnaryNegCappedWarns", "UnaryPlusUncappedWarns", "unbounded-alloc-from-input", 1)
		expectRule("UnaryPlusUncappedWarns", "UnaryXorCappedWarns", "unbounded-alloc-from-input", 1)
		expectRule("UnaryXorCappedWarns", "UnaryNegAssignedWarns", "unbounded-alloc-from-input", 1)
		expectRule("UnaryNegAssignedWarns", "UnaryNegBeforeDivWarns", "unbounded-alloc-from-input", 1)
		expectRule("UnaryNegBeforeDivWarns", "UnaryNegAroundMinWarns", "unbounded-alloc-from-input", 1)
		expectRule("UnaryNegAroundMinWarns", "UnaryPlusCappedSafe", "unbounded-alloc-from-input", 1)
		expectNone("UnaryPlusCappedSafe", "UnaryPlusAroundDivSafe")
		expectNone("UnaryPlusAroundDivSafe", "UnaryPlusAroundMinSafe")
		expectNone("UnaryPlusAroundMinSafe", "ConstDivisorSafe")
		expectNone("ConstDivisorSafe", "NegConstDivisorWarns")
		expectRule("NegConstDivisorWarns", "", "unbounded-alloc-from-input", 1)
	})

	t.Run("IfConditionSynchronousReleases", func(t *testing.T) {
		src := `package p

import "os"

func IfCondCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if f.Close() != nil {
		return nil
	}
	return nil
}

func IfCondCloseAndSafe(flag bool) error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if f.Close() != nil && flag {
		return nil
	}
	return nil
}

func IfCondShortCircuitAndLeakWarns(flag bool) error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if flag && f.Close() != nil {
		return nil
	}
	return nil
}

func IfCondShortCircuitAndElseClosedSafe(flag bool) error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if flag && f.Close() != nil {
		return nil
	} else {
		_ = f.Close()
		return nil
	}
}

func IfCondShortCircuitOrLeakWarns(flag bool) error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if flag || f.Close() != nil {
		return nil
	}
	return nil
}

func IfCondShortCircuitOrThenClosedSafe(flag bool) error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if flag || f.Close() != nil {
		_ = f.Close()
		return nil
	}
	return nil
}

func IfCondNegatedCloseSafe() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if !(f.Close() == nil) {
		return nil
	}
	return nil
}
`
		_, expectRule, expectNone := runFixture(t, "issue624_if_cond_close.go", src)
		expectNone("IfCondCloseSafe", "IfCondCloseAndSafe")
		expectNone("IfCondCloseAndSafe", "IfCondShortCircuitAndLeakWarns")
		expectRule("IfCondShortCircuitAndLeakWarns", "IfCondShortCircuitAndElseClosedSafe", "resource-leak-early-return", 1)
		expectNone("IfCondShortCircuitAndElseClosedSafe", "IfCondShortCircuitOrLeakWarns")
		expectRule("IfCondShortCircuitOrLeakWarns", "IfCondShortCircuitOrThenClosedSafe", "resource-leak-early-return", 1)
		expectNone("IfCondShortCircuitOrThenClosedSafe", "IfCondNegatedCloseSafe")
		expectNone("IfCondNegatedCloseSafe", "")
	})

	t.Run("IfCondUnsafeIntrinsicNotEvaluated", func(t *testing.T) {
		src := `package p

import (
	"os"
	u "unsafe"
)

func IfCondUnsafeSizeofLeakWarns() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if u.Sizeof(f.Close()) > 0 {
		return nil
	}
	_ = f.Close()
	return nil
}

func IfCondUnsafeAlignofLeakWarns() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if u.Alignof(f.Close()) > 0 {
		return nil
	}
	_ = f.Close()
	return nil
}

func IfCondParenUnsafeSizeofLeakWarns() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	if (u.Sizeof)(f.Close()) > 0 {
		return nil
	}
	_ = f.Close()
	return nil
}
`
		_, expectRule, _ := runFixture(t, "issue624_if_cond_unsafe.go", src)
		expectRule("IfCondUnsafeSizeofLeakWarns", "IfCondUnsafeAlignofLeakWarns", "resource-leak-early-return", 1)
		expectRule("IfCondUnsafeAlignofLeakWarns", "IfCondParenUnsafeSizeofLeakWarns", "resource-leak-early-return", 1)
		expectRule("IfCondParenUnsafeSizeofLeakWarns", "", "resource-leak-early-return", 1)
	})

	t.Run("BoundedArithmeticPreservesProvenance", func(t *testing.T) {
		src := `package p

func BoundedConstDivThenMulWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	const divisor = 2
	m := n / divisor
	return make([]byte, m*1000000000)
}

func BoundedConstDivDirectSafe(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	const divisor = 2
	m := n / divisor
	return make([]byte, m)
}

func BoundedConstShiftThenMulWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	const shift = 1
	m := n >> shift
	return make([]byte, m*1000000000)
}

func BoundedUnaryPlusThenNegWarns(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	m := +n
	return make([]byte, -m)
}

func BoundedUnaryPlusDirectSafe(n uint32) []byte {
	if n > 1024 {
		return nil
	}
	m := +n
	return make([]byte, m)
}

func BoundedMinThenMulWarns(n uint32) []byte {
	m := min(n, 1024)
	return make([]byte, m*1000000000)
}

func ReassignedPureConstClearsTaintSafe(n uint32) []byte {
	m := n
	m = 10
	return make([]byte, m*1000000000)
}

func ConditionalConstReassignPreservesTaintWarns(n uint32, flag bool) []byte {
	if flag {
		n = 10
	}
	return make([]byte, n)
}

func ConditionalConstReassignBothBranchesClearsSafe(n uint32, flag bool) []byte {
	if flag {
		n = 10
	} else {
		n = 20
	}
	return make([]byte, n*1000000000)
}

func ConditionalConstReassignInExitingBranchPreservesTaintWarns(n uint32, flag bool) []byte {
	if flag {
		n = 10
		return nil
	}
	return make([]byte, n)
}

func ConditionalConstReassignInElseExitingBranchClearsSafe(n uint32, flag bool) []byte {
	if flag {
		n = 10
	} else {
		return nil
	}
	return make([]byte, n*1000000000)
}

func SwitchExplicitBreakPreservesTaintWarns(n uint32, flag bool) []byte {
	m := uint32(10)
	switch flag {
	case true:
		m = n
		break
	default:
		return nil
	}
	return make([]byte, m)
}

func TypeSwitchExplicitBreakPreservesTaintWarns(n uint32, x any) []byte {
	m := uint32(10)
	switch x.(type) {
	case int:
		m = n
		break
	default:
		return nil
	}
	return make([]byte, m)
}

func SelectExplicitBreakPreservesTaintWarns(n uint32, ch chan int) []byte {
	m := uint32(10)
	select {
	case <-ch:
		m = n
		break
	default:
		return nil
	}
	return make([]byte, m)
}

func ForPostAssignPreservesTaintWarns(n uint32) []byte {
	m := uint32(10)
	for i := 0; i < 1; m = n {
		i++
	}
	return make([]byte, m)
}

func SyncClosureConstAssignClearsTaintSafe(n uint32) []byte {
	m := min(n, 1024)
	func() { m = 10 }()
	return make([]byte, m*2)
}

func SyncClosureConditionalAssignPreservesTaintWarns(n uint32, flag bool) []byte {
	m := min(n, 1024)
	func() {
		if flag {
			m = 10
			return
		}
	}()
	return make([]byte, m*1000000000)
}

func SyncClosureShadowedReturnPreservesOuterTaintWarns(n uint32) []byte {
	func() {
		n := uint32(10)
		_ = n
		return
	}()
	return make([]byte, n)
}

func SwitchCaseExprResetsTaintWarns(n uint32, flag bool) {
	switch {
	case flag:
		n = 10
	case len(make([]byte, n)) > 0:
	}
}

func CompoundAssignPropagatesRHSTaintWarns(n, size uint32) []byte {
	n = 0
	n += size
	return make([]byte, n)
}
`
		_, expectRule, expectNone := runFixture(t, "issue633_bounded_provenance.go", src)
		expectRule("BoundedConstDivThenMulWarns", "BoundedConstDivDirectSafe", "unbounded-alloc-from-input", 1)
		expectNone("BoundedConstDivDirectSafe", "BoundedConstShiftThenMulWarns")
		expectRule("BoundedConstShiftThenMulWarns", "BoundedUnaryPlusThenNegWarns", "unbounded-alloc-from-input", 1)
		expectRule("BoundedUnaryPlusThenNegWarns", "BoundedUnaryPlusDirectSafe", "unbounded-alloc-from-input", 1)
		expectNone("BoundedUnaryPlusDirectSafe", "BoundedMinThenMulWarns")
		expectRule("BoundedMinThenMulWarns", "ReassignedPureConstClearsTaintSafe", "unbounded-alloc-from-input", 1)
		expectNone("ReassignedPureConstClearsTaintSafe", "ConditionalConstReassignPreservesTaintWarns")
		expectRule("ConditionalConstReassignPreservesTaintWarns", "ConditionalConstReassignBothBranchesClearsSafe", "unbounded-alloc-from-input", 1)
		expectNone("ConditionalConstReassignBothBranchesClearsSafe", "ConditionalConstReassignInExitingBranchPreservesTaintWarns")
		expectRule("ConditionalConstReassignInExitingBranchPreservesTaintWarns", "ConditionalConstReassignInElseExitingBranchClearsSafe", "unbounded-alloc-from-input", 1)
		expectNone("ConditionalConstReassignInElseExitingBranchClearsSafe", "SwitchExplicitBreakPreservesTaintWarns")
		expectRule("SwitchExplicitBreakPreservesTaintWarns", "TypeSwitchExplicitBreakPreservesTaintWarns", "unbounded-alloc-from-input", 1)
		expectRule("TypeSwitchExplicitBreakPreservesTaintWarns", "SelectExplicitBreakPreservesTaintWarns", "unbounded-alloc-from-input", 1)
		expectRule("SelectExplicitBreakPreservesTaintWarns", "ForPostAssignPreservesTaintWarns", "unbounded-alloc-from-input", 1)
		expectRule("ForPostAssignPreservesTaintWarns", "SyncClosureConstAssignClearsTaintSafe", "unbounded-alloc-from-input", 1)
		expectNone("SyncClosureConstAssignClearsTaintSafe", "SyncClosureConditionalAssignPreservesTaintWarns")
		expectRule("SyncClosureConditionalAssignPreservesTaintWarns", "SyncClosureShadowedReturnPreservesOuterTaintWarns", "unbounded-alloc-from-input", 1)
		expectRule("SyncClosureShadowedReturnPreservesOuterTaintWarns", "SwitchCaseExprResetsTaintWarns", "unbounded-alloc-from-input", 1)
		expectRule("SwitchCaseExprResetsTaintWarns", "CompoundAssignPropagatesRHSTaintWarns", "unbounded-alloc-from-input", 1)
		expectRule("CompoundAssignPropagatesRHSTaintWarns", "", "unbounded-alloc-from-input", 1)
	})
}
