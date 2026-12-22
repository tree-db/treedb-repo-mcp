package traces

import (
	"errors"
	"testing"

	treedb "treedb.dev"
)

func TestBuildTraceStoreTreeDBOptionsBoundedCachesAndNotifyError(t *testing.T) {
	dbDir := t.TempDir()
	got := buildTraceStoreTreeDBOptions(treedb.ProfileCommandWALDurable, dbDir, TraceStoreOptions{EnableBM25: true})
	if got.LeafPageReadCacheEntries != DefaultLeafPageReadCacheEntries {
		t.Fatalf("LeafPageReadCacheEntries = %d, want %d", got.LeafPageReadCacheEntries, DefaultLeafPageReadCacheEntries)
	}
	if got.ValueLog.GroupedFrameCacheEntries != DefaultGroupedFrameCacheEntries {
		t.Fatalf("GroupedFrameCacheEntries = %d, want %d", got.ValueLog.GroupedFrameCacheEntries, DefaultGroupedFrameCacheEntries)
	}
	if got.ValueLog.GroupedFrameCacheMaxBytes != DefaultGroupedFrameCacheMaxBytes {
		t.Fatalf("GroupedFrameCacheMaxBytes = %d, want %d", got.ValueLog.GroupedFrameCacheMaxBytes, DefaultGroupedFrameCacheMaxBytes)
	}
	if got.NotifyError != nil {
		t.Fatalf("expected nil NotifyError when unset")
	}

	var received []error
	override := buildTraceStoreTreeDBOptions(treedb.ProfileCommandWALDurable, dbDir, TraceStoreOptions{
		EnableBM25:                true,
		LeafPageReadCacheEntries:  2048,
		GroupedFrameCacheEntries:  -1,
		GroupedFrameCacheMaxBytes: 4 << 20,
		NotifyError: func(err error) {
			received = append(received, err)
		},
	})
	if override.LeafPageReadCacheEntries != 2048 ||
		override.ValueLog.GroupedFrameCacheEntries != -1 ||
		override.ValueLog.GroupedFrameCacheMaxBytes != 4<<20 {
		t.Fatalf("override cache = (%d, %d, %d), want (2048, -1, %d)",
			override.LeafPageReadCacheEntries,
			override.ValueLog.GroupedFrameCacheEntries,
			override.ValueLog.GroupedFrameCacheMaxBytes,
			int64(4<<20))
	}
	if override.NotifyError == nil {
		t.Fatalf("expected non-nil NotifyError when set")
	}
	override.NotifyError(nil)
	sentinel := errors.New("emergency leaf gc fallback timeout")
	override.NotifyError(sentinel)
	if len(received) != 1 || !errors.Is(received[0], sentinel) {
		t.Fatalf("received = %v, want [%v]", received, sentinel)
	}
}
