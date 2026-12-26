package store

import "treedb.dev/collections"

// HasRetainedReadCaches reports whether the underlying TreeDB collection manager
// or backend currently retains any unpinned outer-leaf page read cache backing
// slabs, value-log grouped-frame / decode-scratch caches, or unreferenced typed
// column-asset mmap / part-header cache entries. Returns false on nil or closed stores.
func (s *Store) HasRetainedReadCaches() bool {
	if s == nil || s.closingAtomic.Load() || !s.closeMu.TryRLock() {
		return false
	}
	defer s.closeMu.RUnlock()
	if s.closed || s.closingAtomic.Load() {
		return false
	}
	if s.manager != nil {
		return s.manager.HasRetainedReadCaches()
	}
	if s.backend != nil {
		return s.backend.HasRetainedReadCaches()
	}
	return false
}

// PurgeReadCaches closes any cached prepared vector-index search handles
// (dropping their .tca mmap references to 0 and releasing exact-base indexGen
// lifecycle pins) and then purges all unpinned CollectionManager / TreeDB
// outer-leaf, grouped-frame, idle writer, and typed column-asset mmap/header
// caches while keeping the store open for serving.
func (s *Store) PurgeReadCaches() {
	if s == nil || s.closingAtomic.Load() || !s.closeMu.TryRLock() {
		return
	}
	defer s.closeMu.RUnlock()
	if s.closed || s.closingAtomic.Load() {
		return
	}
	for _, col := range []*collections.Collection{
		s.RepoChunks,
		s.GHItems,
		s.GHComments,
		s.AgentMemories,
	} {
		if col != nil {
			_ = col.CloseVectorIndexPreparedSearchCache()
		}
	}
	if s.manager != nil {
		s.manager.PurgeReadCaches()
		return
	}
	if s.backend != nil {
		s.backend.PurgeReadCaches()
	}
}
