package ingest

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

type singleShotEOFReader struct {
	data []byte
	done bool
}

func (r *singleShotEOFReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.done = true
		return n, io.EOF
	}
	return n, nil
}

type failingAfterReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, r.prefix)
		return n, nil
	}
	return 0, r.err
}

func TestReadAllWithSizeHint_BufferAllocsGrowthTruncationAndOverflow(t *testing.T) {
	// 1. Empty & negative size hints
	for _, hint := range []int64{0, -1, -4096} {
		got, err := readAllWithSizeHint(bytes.NewReader(nil), hint, 1024)
		if err != nil || len(got) != 0 {
			t.Fatalf("empty read (hint=%d): len=%d err=%v", hint, len(got), err)
		}
	}

	// 2. Exact-sized 64 KiB buffer allocates strictly 1 slice (zero geometric doublings).
	const exactSize = 64 * 1024
	payload := bytes.Repeat([]byte("abcd1234"), exactSize/8)
	var br bytes.Reader
	var lr io.LimitedReader
	allocs := testing.AllocsPerRun(100, func() {
		br.Reset(payload)
		lr = io.LimitedReader{R: &br, N: 1<<20 + 1}
		got, err := readAllWithSizeHint(&lr, exactSize, 1<<20)
		if err != nil || len(got) != exactSize {
			t.Fatalf("exact 64 KiB read: len=%d err=%v", len(got), err)
		}
	})
	if allocs > 1 {
		t.Fatalf("expected <= 1 buffer alloc/op in readAllWithSizeHint for exact 64 KiB file, got %.2f", allocs)
	}

	// 3. Concurrent file growth after f.Stat() within maxBytes (1 KiB hint -> 6 KiB actual <= 8 KiB maxBytes).
	grownWithin := bytes.Repeat([]byte("G"), 6*1024)
	gotWithin, err := readAllWithSizeHint(io.LimitReader(bytes.NewReader(grownWithin), 8*1024+1), 1024, 8*1024)
	if err != nil || !bytes.Equal(gotWithin, grownWithin) {
		t.Fatalf("post-Stat growth within maxBytes failed: len=%d err=%v", len(gotWithin), err)
	}

	// 4. Concurrent file growth from 0-byte f.Stat() hint (0 B hint -> 4 KiB actual).
	grownFromZero := bytes.Repeat([]byte("Z"), 4*1024)
	gotFromZero, err := readAllWithSizeHint(io.LimitReader(bytes.NewReader(grownFromZero), 8*1024+1), 0, 8*1024)
	if err != nil || !bytes.Equal(gotFromZero, grownFromZero) {
		t.Fatalf("post-Stat growth from 0-byte hint failed: len=%d err=%v", len(gotFromZero), err)
	}

	// 5. Concurrent file growth after f.Stat() EXCEEDING maxBytes (1 KiB hint -> 12 KiB actual > 4 KiB maxBytes).
	const capBytes = 4096
	grownOver := bytes.Repeat([]byte("O"), 12*1024)
	gotOver, err := readAllWithSizeHint(io.LimitReader(bytes.NewReader(grownOver), capBytes+1), 1024, capBytes)
	if err != nil || int64(len(gotOver)) != capBytes+1 {
		t.Fatalf("expected LimitReader+readAllWithSizeHint to return maxBytes+1 (%d) on oversized growth, got len=%d err=%v",
			capBytes+1, len(gotOver), err)
	}

	// 6. Concurrent file truncation after f.Stat() (64 KiB hint -> 137 bytes and -> 0 bytes).
	truncData := bytes.Repeat([]byte("T"), 137)
	gotTrunc, err := readAllWithSizeHint(io.LimitReader(bytes.NewReader(truncData), 1<<20+1), exactSize, 1<<20)
	if err != nil || !bytes.Equal(gotTrunc, truncData) {
		t.Fatalf("post-Stat truncation to 137B failed: len=%d err=%v", len(gotTrunc), err)
	}
	gotTruncZero, err := readAllWithSizeHint(io.LimitReader(bytes.NewReader(nil), 1<<20+1), exactSize, 1<<20)
	if err != nil || len(gotTruncZero) != 0 {
		t.Fatalf("post-Stat truncation to 0B failed: len=%d err=%v", len(gotTruncZero), err)
	}

	// 7. sizeHint > maxBytes caps initial capacity at maxBytes+1, and huge/MaxInt64 sizeHint never overflows.
	gotCapped, err := readAllWithSizeHint(bytes.NewReader([]byte("ok")), 1<<30, 1024)
	if err != nil || string(gotCapped) != "ok" || cap(gotCapped) != 1025 {
		t.Fatalf("expected capHint capped at maxBytes+1 (1025), got %q cap=%d err=%v", string(gotCapped), cap(gotCapped), err)
	}
	gotHuge, err := readAllWithSizeHint(bytes.NewReader([]byte("safe")), math.MaxInt64, 2048)
	if err != nil || string(gotHuge) != "safe" || cap(gotHuge) != 2049 {
		t.Fatalf("expected MaxInt64 with maxBytes=2048 capped at 2049, got %q cap=%d err=%v", string(gotHuge), cap(gotHuge), err)
	}
	gotHugeNoLimit, err := readAllWithSizeHint(bytes.NewReader([]byte("unbounded")), math.MaxInt64, 0)
	if err != nil || string(gotHugeNoLimit) != "unbounded" || cap(gotHugeNoLimit) > maxInitialReadHint {
		t.Fatalf("expected MaxInt64 with maxBytes=0 bounded by maxInitialReadHint, got %q cap=%d err=%v",
			string(gotHugeNoLimit), cap(gotHugeNoLimit), err)
	}

	// 8. Reader returning (n > 0, io.EOF) in the same Read call, and error propagation.
	gotSingleEOF, err := readAllWithSizeHint(&singleShotEOFReader{data: []byte("hello-eof")}, 9, 1024)
	if err != nil || string(gotSingleEOF) != "hello-eof" {
		t.Fatalf("single-shot (n, io.EOF) failed: got %q err=%v", string(gotSingleEOF), err)
	}
	wantErr := errors.New("synthetic disk read failure")
	_, err = readAllWithSizeHint(&failingAfterReader{prefix: []byte("part"), err: wantErr}, 16, 1024)
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v, got %v", wantErr, err)
	}
}

func TestReadSafeRepoFileWithDirCache_EmptyExactAndBounds(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg", "engine"), 0o755); err != nil {
		t.Fatal(err)
	}

	const fileSize = 64 * 1024
	want64K := bytes.Repeat([]byte("0123456789abcdef"), fileSize/16)
	overLimit := append(bytes.Clone(want64K), 'X')

	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "engine", "empty.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "engine", "exact64k.go"), want64K, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "engine", "over64k.go"), overLimit, 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := openRepoRoot(repoDir)
	if err != nil {
		t.Fatalf("openRepoRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	cache := newRepoDirRootCache()
	defer cache.Close()

	// 1. 0-byte file
	info, raw, safeOK, oversized, err := readSafeRepoFileWithDirCache(root, "pkg/engine/empty.go", fileSize, cache)
	if err != nil || !safeOK || oversized || info == nil || len(raw) != 0 {
		t.Fatalf("0-byte file: safeOK=%v oversized=%v len=%d err=%v", safeOK, oversized, len(raw), err)
	}

	// 2. Exact maxBytes boundary (64 KiB == maxBytes)
	info, raw, safeOK, oversized, err = readSafeRepoFileWithDirCache(root, "pkg/engine/exact64k.go", fileSize, cache)
	if err != nil || !safeOK || oversized || info == nil || !bytes.Equal(raw, want64K) {
		t.Fatalf("exact maxBytes file: safeOK=%v oversized=%v len=%d err=%v", safeOK, oversized, len(raw), err)
	}

	// 3. maxBytes + 1 (65537 bytes > 65536)
	info, raw, safeOK, oversized, err = readSafeRepoFileWithDirCache(root, "pkg/engine/over64k.go", fileSize, cache)
	if err != nil || !safeOK || !oversized || info == nil || raw != nil {
		t.Fatalf("over-limit file: safeOK=%v oversized=%v rawLen=%d err=%v", safeOK, oversized, len(raw), err)
	}

	// 4. Allocation regression check on exact-sized 64 KiB file with warm dir cache:
	// io.ReadAll geometric doubling allocates ~255.5 KiB/op (~262,000 B/op across 9 slices),
	// whereas size-hinted single-buffer read allocates ~72.5 KiB/op (1 x 72 KiB heap span + tiny OS structs).
	res := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, got, ok, over, rErr := readSafeRepoFileWithDirCache(root, "pkg/engine/exact64k.go", 1<<20, cache)
			if rErr != nil || !ok || over || len(got) != fileSize {
				b.Fatalf("read failed: ok=%v over=%v len=%d err=%v", ok, over, len(got), rErr)
			}
		}
	})
	const maxAllowedBytesPerOp = 80 * 1024
	if gotBytes := res.AllocedBytesPerOp(); gotBytes > maxAllowedBytesPerOp {
		t.Fatalf("expected single-buffer pre-sized read <= %d B/op on 64 KiB file, got %d B/op (%d allocs/op)",
			maxAllowedBytesPerOp, gotBytes, res.AllocsPerOp())
	}
}

func TestReadSafeRepoFileWithDirCache_ConcurrentSameInodeAppendAndTruncate(t *testing.T) {
	repoDir := t.TempDir()
	livePath := filepath.Join(repoDir, "live.bin")
	fill := bytes.Repeat([]byte{'A'}, 16*1024)
	if err := os.WriteFile(livePath, fill[:1024], 0o644); err != nil {
		t.Fatal(err)
	}

	wf, err := os.OpenFile(livePath, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wf.Close() }()

	root, err := openRepoRoot(repoDir)
	if err != nil {
		t.Fatalf("openRepoRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	cache := newRepoDirRootCache()
	defer cache.Close()

	const maxBytes = 4096
	var stop atomic.Bool
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for !stop.Load() {
			// Truncate down to 0 bytes, grow within maxBytes (1 KiB -> 3 KiB),
			// then grow past maxBytes (16 KiB) on the exact same inode.
			_ = wf.Truncate(0)
			_, _ = wf.WriteAt(fill[:1024], 0)
			_, _ = wf.WriteAt(fill[1024:3072], 1024)
			_, _ = wf.WriteAt(fill[3072:], 3072)
			_ = wf.Truncate(512)
		}
	}()

	var readerWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for i := 0; i < 150; i++ {
				_, raw, safeOK, oversized, rErr := readSafeRepoFileWithDirCache(root, "live.bin", maxBytes, cache)
				if rErr != nil {
					t.Errorf("unexpected read error: %v", rErr)
					return
				}
				if !safeOK {
					t.Errorf("expected same-inode regular file safeOK=true")
					return
				}
				if oversized {
					if raw != nil {
						t.Errorf("expected raw == nil when oversized=true, got %d bytes", len(raw))
						return
					}
					continue
				}
				if len(raw) > maxBytes {
					t.Errorf("expected len(raw) <= %d when oversized=false, got %d", maxBytes, len(raw))
					return
				}
				for idx, b := range raw {
					if b != 'A' {
						t.Errorf("corrupt byte %#x at offset %d (len=%d)", b, idx, len(raw))
						return
					}
				}
			}
		}()
	}
	readerWG.Wait()
	stop.Store(true)
	writerWG.Wait()
}

func BenchmarkReadSafeRepoFileWithDirCache_64KiB(b *testing.B) {
	repoDir := b.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg", "engine"), 0o755); err != nil {
		b.Fatal(err)
	}
	const fileSize = 64 * 1024
	payload := bytes.Repeat([]byte("0123456789abcdef"), fileSize/16)
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "engine", "storage.go"), payload, 0o644); err != nil {
		b.Fatal(err)
	}

	root, err := openRepoRoot(repoDir)
	if err != nil {
		b.Fatalf("openRepoRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	cache := newRepoDirRootCache()
	defer cache.Close()

	// Warm directory root cache so benchmark measures steady-state SyncRepo file reads.
	if _, got, ok, over, err := readSafeRepoFileWithDirCache(root, "pkg/engine/storage.go", 1<<20, cache); err != nil || !ok || over || len(got) != fileSize {
		b.Fatalf("warmup read failed: ok=%v over=%v len=%d err=%v", ok, over, len(got), err)
	}

	b.ReportAllocs()
	b.SetBytes(fileSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, got, ok, over, err := readSafeRepoFileWithDirCache(root, "pkg/engine/storage.go", 1<<20, cache)
		if err != nil || !ok || over || len(got) != fileSize {
			b.Fatalf("read failed: ok=%v over=%v len=%d err=%v", ok, over, len(got), err)
		}
	}
}
