package store

// HasRetainedReadCaches reports whether the underlying TreeDB store currently
// retains any outer-leaf page read cache backing slabs or value-log grouped-frame /
// decode-scratch read caches. Returns false on nil or closed stores.
func (s *Store) HasRetainedReadCaches() bool {
	if s == nil || s.closingAtomic.Load() || !s.closeMu.TryRLock() {
		return false
	}
	defer s.closeMu.RUnlock()
	if s.closed || s.closingAtomic.Load() || s.backend == nil {
		return false
	}
	return s.backend.HasRetainedReadCaches()
}

// PurgeReadCaches drops all unpinned TreeDB outer-leaf page read cache backing
// slabs and value-log grouped-frame / decode-scratch caches while keeping the
// store open and immediately ready to serve subsequent reads and writes.
func (s *Store) PurgeReadCaches() {
	if s == nil || s.closingAtomic.Load() || !s.closeMu.TryRLock() {
		return
	}
	defer s.closeMu.RUnlock()
	if s.closed || s.closingAtomic.Load() || s.backend == nil {
		return
	}
	s.backend.PurgeReadCaches()
}
