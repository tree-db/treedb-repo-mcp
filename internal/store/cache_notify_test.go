package store

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"

	treedb "treedb.dev"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestBuildRWTreeDBOptionsRightSizedDefaults(t *testing.T) {
	opts := buildRWTreeDBOptions(treedb.ProfileCommandWALDurable, t.TempDir(), false, true, false)
	if opts.LeafPageReadCacheEntries != DefaultLeafPageReadCacheEntries {
		t.Fatalf("LeafPageReadCacheEntries = %d, want %d", opts.LeafPageReadCacheEntries, DefaultLeafPageReadCacheEntries)
	}
	if opts.ValueLog.GroupedFrameCacheEntries != DefaultGroupedFrameCacheEntries {
		t.Fatalf("GroupedFrameCacheEntries = %d, want %d", opts.ValueLog.GroupedFrameCacheEntries, DefaultGroupedFrameCacheEntries)
	}
	if opts.ValueLog.GroupedFrameCacheMaxBytes != DefaultGroupedFrameCacheMaxBytes {
		t.Fatalf("GroupedFrameCacheMaxBytes = %d, want %d", opts.ValueLog.GroupedFrameCacheMaxBytes, DefaultGroupedFrameCacheMaxBytes)
	}
	if opts.LeafPageReadCacheEntries >= 32768 || opts.ValueLog.GroupedFrameCacheMaxBytes >= 64<<20 {
		t.Fatalf("expected right-sized daemon defaults below legacy 32768/64MiB, got leaf=%d frameBytes=%d",
			opts.LeafPageReadCacheEntries, opts.ValueLog.GroupedFrameCacheMaxBytes)
	}
}

func TestApplyStoreCacheOptionsColdAndOverrides(t *testing.T) {
	var coldOpts treedb.Options
	applyStoreCacheOptions(&coldOpts, config.Config{}, false, false, true)
	if coldOpts.LeafPageReadCacheEntries != ColdLeafPageReadCacheEntries ||
		coldOpts.ValueLog.GroupedFrameCacheEntries != ColdGroupedFrameCacheEntries ||
		coldOpts.ValueLog.GroupedFrameCacheMaxBytes != ColdGroupedFrameCacheMaxBytes {
		t.Fatalf("cold cache = (%d, %d, %d), want (%d, %d, %d)",
			coldOpts.LeafPageReadCacheEntries,
			coldOpts.ValueLog.GroupedFrameCacheEntries,
			coldOpts.ValueLog.GroupedFrameCacheMaxBytes,
			ColdLeafPageReadCacheEntries,
			ColdGroupedFrameCacheEntries,
			ColdGroupedFrameCacheMaxBytes)
	}

	var overrideOpts treedb.Options
	applyStoreCacheOptions(&overrideOpts, config.Config{
		LeafPageReadCacheEntries:  16384,
		GroupedFrameCacheEntries:  2048,
		GroupedFrameCacheMaxBytes: 32 << 20,
	}, false, false, true)
	if overrideOpts.LeafPageReadCacheEntries != 16384 ||
		overrideOpts.ValueLog.GroupedFrameCacheEntries != 2048 ||
		overrideOpts.ValueLog.GroupedFrameCacheMaxBytes != 32<<20 {
		t.Fatalf("override cache = (%d, %d, %d), want (16384, 2048, %d)",
			overrideOpts.LeafPageReadCacheEntries,
			overrideOpts.ValueLog.GroupedFrameCacheEntries,
			overrideOpts.ValueLog.GroupedFrameCacheMaxBytes,
			int64(32<<20))
	}

	var disabledOpts treedb.Options
	applyStoreCacheOptions(&disabledOpts, config.Config{
		LeafPageReadCacheEntries:  -1,
		GroupedFrameCacheEntries:  -1,
		GroupedFrameCacheMaxBytes: -1,
	}, false, false, false)
	if disabledOpts.LeafPageReadCacheEntries != -1 ||
		disabledOpts.ValueLog.GroupedFrameCacheEntries != -1 ||
		disabledOpts.ValueLog.GroupedFrameCacheMaxBytes != -1 {
		t.Fatalf("disabled cache = (%d, %d, %d), want (-1, -1, -1)",
			disabledOpts.LeafPageReadCacheEntries,
			disabledOpts.ValueLog.GroupedFrameCacheEntries,
			disabledOpts.ValueLog.GroupedFrameCacheMaxBytes)
	}
}

func TestWrapNotifyError(t *testing.T) {
	if fn := wrapNotifyError("/tmp/db", nil, false); fn != nil {
		t.Fatalf("expected nil callback when fn==nil and defaultToLog==false")
	}

	var got []error
	fn := wrapNotifyError("/tmp/db", func(err error) {
		got = append(got, err)
	}, true)
	fn(nil)
	if len(got) != 0 {
		t.Fatalf("expected nil error to be ignored, got %v", got)
	}
	sentinel := errors.New("leaf gc timeout")
	fn(sentinel)
	if len(got) != 1 || !errors.Is(got[0], sentinel) {
		t.Fatalf("got %v, want [%v]", got, sentinel)
	}

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOut)
	defaultFn := wrapNotifyError("/tmp/example-db", nil, true)
	if defaultFn == nil {
		t.Fatalf("expected non-nil default logger callback")
	}
	defaultFn(nil)
	defaultFn(sentinel)
	logged := buf.String()
	if !strings.Contains(logged, "/tmp/example-db") || !strings.Contains(logged, "leaf gc timeout") {
		t.Fatalf("default NotifyError log = %q, want db path and error message", logged)
	}
}
