package store

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultCoChangeMinCount is the minimum co-change commit count required to
	// surface a forgotten sibling hint.
	DefaultCoChangeMinCount = 3
	// DefaultCoChangeMinProb is the minimum conditional probability P(B | A)
	// required to surface a forgotten sibling hint.
	DefaultCoChangeMinProb = 0.60
	// DefaultCoChangeLimit is the default maximum number of missing co-change
	// hints returned per query.
	DefaultCoChangeLimit = 10
	// MaxCoChangeLimit is the hard cap on missing co-change hints per query.
	MaxCoChangeLimit = 10

	coChangeSchemaVersion      = 1
	coChangeKeyPrefix          = "cochange\x1f"
	coChangeKeyPrefixPrev      = "cochange\x1e"
	coChangeMetaKey            = "cochange\x1fmeta"
	coChangeFileKeyPrefix      = "cochange\x1ff\x1f"
	maxCoChangePartnersPerFile = 512
	coChangeResetScanBatchSize = 1024
)

// CoChangePair identifies an undirected pair of normalized repo-relative file
// paths ordered lexicographically (A < B).
type CoChangePair struct {
	A string
	B string
}

// NewCoChangePair returns a canonically ordered undirected pair (A < B), or
// ok=false if either path is empty or both normalize to the same file.
func NewCoChangePair(a, b string) (CoChangePair, bool) {
	a = NormalizeCoChangePath(a)
	b = NormalizeCoChangePath(b)
	if a == "" || b == "" || a == b {
		return CoChangePair{}, false
	}
	if a > b {
		a, b = b, a
	}
	return CoChangePair{A: a, B: b}, true
}

// NormalizeCoChangePath normalizes a repo-relative path to clean forward-slash
// form without leading "./". It returns "" for empty, ".", "/", or escaping paths.
func NormalizeCoChangePath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	clean := path.Clean(s)
	clean = strings.TrimPrefix(clean, "./")
	if clean == "" || clean == "." || clean == "/" || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return ""
	}
	return clean
}

// CoChangeMeta stores the evolutionary co-change watermark and totals natively
// inside ColSyncState.
type CoChangeMeta struct {
	SchemaVersion   int       `json:"schema_version,omitempty"`
	LastCommitSHA   string    `json:"last_commit_sha,omitempty"`
	CommitsMined    int       `json:"commits_mined,omitempty"`
	InProgressBatch bool      `json:"in_progress_batch,omitempty"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
}

// CoChangeHint describes a historically co-changed sibling file absent from the
// current changed_files set.
type CoChangeHint struct {
	File          string  `json:"file"`
	TriggeredBy   string  `json:"triggered_by"`
	CoChangeCount int     `json:"cochange_count"`
	FileCount     int     `json:"file_count"`
	Probability   float64 `json:"probability"`
}

type coChangePartner struct {
	File  string `json:"file"`
	Count int    `json:"count"`
}

type coChangeFileRecord struct {
	Count    int               `json:"count"`
	Partners []coChangePartner `json:"partners,omitempty"`
}

// Sharded per-Store mutexes decouple co-change locking from Store struct layout
// with zero memory leaks and full -race safety.
var coChangeMuShards [64]sync.RWMutex

func (s *Store) coChangeLock() *sync.RWMutex {
	if s == nil {
		return &coChangeMuShards[0]
	}
	ptr := reflect.ValueOf(s).Pointer()
	return &coChangeMuShards[(ptr>>4)%uintptr(len(coChangeMuShards))]
}

func coChangeFileKey(normPath string) []byte {
	return []byte(coChangeFileKeyPrefix + normPath)
}

// GetCoChangeMeta loads the persisted co-change watermark record from sync_state.
func (s *Store) GetCoChangeMeta() (CoChangeMeta, bool, error) {
	if s == nil || s.SyncState == nil {
		return CoChangeMeta{}, false, nil
	}
	mu := s.coChangeLock()
	mu.RLock()
	defer mu.RUnlock()

	return s.getCoChangeMetaLocked()
}

func (s *Store) getCoChangeMetaLocked() (CoChangeMeta, bool, error) {
	raw, err := doccodec.GetJSON(s.SyncState, []byte(coChangeMetaKey))
	if err != nil {
		return CoChangeMeta{}, false, err
	}
	if len(raw) == 0 {
		return CoChangeMeta{}, false, nil
	}
	var meta CoChangeMeta
	if err := decodeCoChangeMeta(raw, &meta); err != nil {
		return CoChangeMeta{}, false, fmt.Errorf("store: decode co-change meta: %w", err)
	}
	return meta, true, nil
}

// GetCoChangeFileCount returns the persisted non-merge, non-sweep commit count
// touching file.
func (s *Store) GetCoChangeFileCount(file string) (int, bool, error) {
	norm := NormalizeCoChangePath(file)
	if norm == "" || s == nil || s.SyncState == nil {
		return 0, false, nil
	}
	mu := s.coChangeLock()
	mu.RLock()
	defer mu.RUnlock()

	rec, found, err := s.getCoChangeFileLocked(norm)
	if err != nil || !found {
		return 0, false, err
	}
	return rec.Count, true, nil
}

// GetCoChangePairCount returns the persisted undirected co-change count for (a, b).
func (s *Store) GetCoChangePairCount(a, b string) (int, bool, error) {
	pair, ok := NewCoChangePair(a, b)
	if !ok || s == nil || s.SyncState == nil {
		return 0, false, nil
	}
	mu := s.coChangeLock()
	mu.RLock()
	defer mu.RUnlock()

	rec, found, err := s.getCoChangeFileLocked(pair.A)
	if err != nil || !found {
		return 0, false, err
	}
	for _, p := range rec.Partners {
		if p.File == pair.B {
			return p.Count, p.Count > 0, nil
		}
	}
	return 0, false, nil
}

func (s *Store) getCoChangeFileLocked(normPath string) (coChangeFileRecord, bool, error) {
	raw, err := doccodec.GetJSON(s.SyncState, coChangeFileKey(normPath))
	if err != nil {
		return coChangeFileRecord{}, false, err
	}
	if len(raw) == 0 {
		return coChangeFileRecord{}, false, nil
	}
	var rec coChangeFileRecord
	if err := decodeCoChangeFileRecord(raw, &rec); err != nil {
		return coChangeFileRecord{}, false, fmt.Errorf("store: decode co-change file %q: %w", normPath, err)
	}
	return rec, true, nil
}

// MergeCoChangeDeltas atomically-per-batch merges incremental per-file and
// undirected pair co-change deltas into TreeDB's sync_state collection, then
// advances the LastCommitSHA watermark.
func (s *Store) MergeCoChangeDeltas(fileCounts map[string]int, pairCounts map[CoChangePair]int, lastCommitSHA string, commitsAdded int) error {
	if s == nil || s.SyncState == nil {
		return errors.New("store: uninitialized store")
	}
	if s.readOnly {
		return errors.New("store: cannot write co-change stats on read-only store")
	}
	lastCommitSHA = strings.ToLower(strings.TrimSpace(lastCommitSHA))

	// Normalize deltas outside the lock.
	normFiles := make(map[string]int, len(fileCounts))
	affected := make(map[string]struct{}, len(fileCounts)+len(pairCounts))
	for f, c := range fileCounts {
		if c <= 0 {
			continue
		}
		nf := NormalizeCoChangePath(f)
		if nf == "" {
			continue
		}
		normFiles[nf] += c
		affected[nf] = struct{}{}
	}

	adjDeltas := make(map[string]map[string]int)
	addAdj := func(a, b string, c int) {
		m := adjDeltas[a]
		if m == nil {
			m = make(map[string]int)
			adjDeltas[a] = m
		}
		m[b] += c
	}
	for rawPair, c := range pairCounts {
		if c <= 0 {
			continue
		}
		p, ok := NewCoChangePair(rawPair.A, rawPair.B)
		if !ok {
			continue
		}
		addAdj(p.A, p.B, c)
		addAdj(p.B, p.A, c)
		affected[p.A] = struct{}{}
		affected[p.B] = struct{}{}
	}

	mu := s.coChangeLock()
	mu.Lock()
	defer mu.Unlock()

	prev, _, err := s.getCoChangeMetaLocked()
	if err != nil {
		return err
	}
	if lastCommitSHA != "" && !prev.InProgressBatch && strings.EqualFold(prev.LastCommitSHA, lastCommitSHA) {
		return nil
	}
	// Persist an in-progress marker before mutating file records so any partial
	// write or crash triggers a clean rebuild instead of double-counting on retry.
	if len(affected) > 0 {
		inProg := prev
		if inProg.SchemaVersion == 0 {
			inProg.SchemaVersion = coChangeSchemaVersion
		}
		inProg.InProgressBatch = true
		inProg.UpdatedAt = time.Now().UTC()
		rawMeta, mErr := jsoncodec.Marshal(inProg)
		if mErr != nil {
			return fmt.Errorf("store: marshal co-change in-progress meta: %w", mErr)
		}
		if _, uErr := doccodec.UpsertJSON(s.SyncState, []byte(coChangeMetaKey), rawMeta); uErr != nil {
			return fmt.Errorf("store: mark co-change batch in progress: %w", uErr)
		}
	}

	if len(affected) > 0 {
		sortedFiles := make([]string, 0, len(affected))
		for f := range affected {
			sortedFiles = append(sortedFiles, f)
		}
		sort.Strings(sortedFiles)

		var (
			insertIDs  [][]byte
			insertDocs [][]byte
			updateIDs  [][]byte
			updateDocs [][]byte
		)
		for _, f := range sortedFiles {
			rec, found, err := s.getCoChangeFileLocked(f)
			if err != nil {
				return err
			}
			rec.Count += normFiles[f]
			if deltas := adjDeltas[f]; len(deltas) > 0 {
				partners := make(map[string]int, len(rec.Partners)+len(deltas))
				for _, p := range rec.Partners {
					if p.File != "" && p.Count > 0 {
						partners[p.File] += p.Count
					}
				}
				for other, d := range deltas {
					if other != "" && other != f && d > 0 {
						partners[other] += d
					}
				}
				merged := make([]coChangePartner, 0, len(partners))
				for other, cnt := range partners {
					merged = append(merged, coChangePartner{File: other, Count: cnt})
				}
				sort.Slice(merged, func(i, j int) bool {
					if merged[i].Count != merged[j].Count {
						return merged[i].Count > merged[j].Count
					}
					return merged[i].File < merged[j].File
				})
				if len(merged) > maxCoChangePartnersPerFile {
					merged = merged[:maxCoChangePartnersPerFile]
				}
				rec.Partners = merged
			}
			raw, err := jsoncodec.Marshal(rec)
			if err != nil {
				return fmt.Errorf("store: marshal co-change file %q: %w", f, err)
			}
			id := coChangeFileKey(f)
			if found {
				updateIDs = append(updateIDs, id)
				updateDocs = append(updateDocs, raw)
			} else {
				insertIDs = append(insertIDs, id)
				insertDocs = append(insertDocs, raw)
			}
		}

		if len(insertIDs) > 0 {
			if _, err := doccodec.InsertBatchJSON(s.SyncState, insertIDs, insertDocs); err != nil {
				return fmt.Errorf("store: insert co-change file batch: %w", err)
			}
		}
		if len(updateIDs) > 0 {
			if _, err := doccodec.UpdateBatchJSON(s.SyncState, updateIDs, updateDocs); err != nil {
				return fmt.Errorf("store: update co-change file batch: %w", err)
			}
		}
	}

	// Advance watermark last so partial failures never skip unmined commits.
	if lastCommitSHA != "" || commitsAdded > 0 {
		prev, _, err := s.getCoChangeMetaLocked()
		if err != nil {
			return err
		}
		meta := CoChangeMeta{
			SchemaVersion: coChangeSchemaVersion,
			LastCommitSHA: prev.LastCommitSHA,
			CommitsMined:  prev.CommitsMined,
			UpdatedAt:     time.Now().UTC(),
		}
		if lastCommitSHA != "" {
			meta.LastCommitSHA = lastCommitSHA
		}
		if commitsAdded > 0 {
			meta.CommitsMined += commitsAdded
		}
		raw, err := jsoncodec.Marshal(meta)
		if err != nil {
			return fmt.Errorf("store: marshal co-change meta: %w", err)
		}
		if _, err := doccodec.UpsertJSON(s.SyncState, []byte(coChangeMetaKey), raw); err != nil {
			return fmt.Errorf("store: upsert co-change meta: %w", err)
		}
	}
	return nil
}

// ResetCoChanges removes all persisted co-change keys ("cochange\x1f*") from
// sync_state while leaving repo/github sync state intact.
func (s *Store) ResetCoChanges() error {
	if s == nil || s.SyncState == nil {
		return errors.New("store: uninitialized store")
	}
	if s.readOnly {
		return errors.New("store: cannot reset co-change stats on read-only store")
	}
	mu := s.coChangeLock()
	mu.Lock()
	defer mu.Unlock()

	prefix := []byte(coChangeKeyPrefix)
	afterID := []byte(coChangeKeyPrefixPrev)
	for {
		var batch [][]byte
		var lastID []byte
		hitEnd := false
		more, err := s.SyncState.ScanDocumentsAfterFunc(afterID, coChangeResetScanBatchSize, func(rec collections.DocumentRecord) (bool, error) {
			lastID = append(lastID[:0], rec.ID...)
			if bytes.Compare(rec.ID, prefix) < 0 {
				return true, nil
			}
			if !bytes.HasPrefix(rec.ID, prefix) {
				hitEnd = true
				return false, nil
			}
			batch = append(batch, bytes.Clone(rec.ID))
			return true, nil
		})
		if err != nil {
			return fmt.Errorf("store: scan co-change keys for reset: %w", err)
		}
		if len(batch) > 0 {
			if _, err := s.SyncState.DeleteBatch(batch); err != nil {
				return fmt.Errorf("store: delete co-change keys during reset: %w", err)
			}
		}
		if hitEnd || !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}
	return nil
}

// QueryMissingCoChanges returns historically co-changed partners B not present
// in changedFiles where cochange_count(A, B) >= minCount and
// P(B | A) = count(A, B) / count(A) >= minProb. Results are deduplicated by
// partner file (keeping the strongest evidence), deterministically sorted, and
// capped at limit (hard-capped at MaxCoChangeLimit = 10).
func (s *Store) QueryMissingCoChanges(changedFiles []string, minCount int, minProb float64, limit int) ([]CoChangeHint, error) {
	if limit <= 0 {
		limit = DefaultCoChangeLimit
	}
	if limit > MaxCoChangeLimit {
		limit = MaxCoChangeLimit
	}
	return s.queryMissingCoChanges(changedFiles, minCount, minProb, limit)
}

// QueryMissingCoChangesCandidates returns all deduplicated, deterministically
// sorted missing co-change candidates meeting minCount and minProb without
// truncating to MaxCoChangeLimit. Callers that filter candidates against a
// specific commit tree should call this before applying the final result cap
// so deleted or renamed files do not consume the limit.
func (s *Store) QueryMissingCoChangesCandidates(changedFiles []string, minCount int, minProb float64) ([]CoChangeHint, error) {
	return s.queryMissingCoChanges(changedFiles, minCount, minProb, 0)
}

func (s *Store) queryMissingCoChanges(changedFiles []string, minCount int, minProb float64, limit int) ([]CoChangeHint, error) {
	if s == nil || s.SyncState == nil || len(changedFiles) == 0 {
		return nil, nil
	}
	if minCount <= 0 {
		minCount = DefaultCoChangeMinCount
	}
	if minProb <= 0 {
		minProb = DefaultCoChangeMinProb
	}
	if minProb > 1.0 {
		return nil, nil
	}

	changedSet := make(map[string]struct{}, len(changedFiles))
	uniqueChanged := make([]string, 0, len(changedFiles))
	for _, f := range changedFiles {
		nf := NormalizeCoChangePath(f)
		if nf == "" {
			continue
		}
		if _, dup := changedSet[nf]; dup {
			continue
		}
		changedSet[nf] = struct{}{}
		uniqueChanged = append(uniqueChanged, nf)
	}
	if len(uniqueChanged) == 0 {
		return nil, nil
	}
	sort.Strings(uniqueChanged)

	mu := s.coChangeLock()
	mu.RLock()
	defer mu.RUnlock()

	bestByFile := make(map[string]CoChangeHint)
	for _, src := range uniqueChanged {
		rec, found, err := s.getCoChangeFileLocked(src)
		if err != nil {
			return nil, err
		}
		if !found || rec.Count < minCount || len(rec.Partners) == 0 {
			continue
		}
		for _, p := range rec.Partners {
			if p.Count < minCount || p.File == "" {
				continue
			}
			if _, alreadyChanged := changedSet[p.File]; alreadyChanged {
				continue
			}
			prob := float64(p.Count) / float64(rec.Count)
			if prob < minProb {
				continue
			}
			cand := CoChangeHint{
				File:          p.File,
				TriggeredBy:   src,
				CoChangeCount: p.Count,
				FileCount:     rec.Count,
				Probability:   prob,
			}
			prev, exists := bestByFile[p.File]
			if !exists || coChangeHintBetter(cand, prev) {
				bestByFile[p.File] = cand
			}
		}
	}
	if len(bestByFile) == 0 {
		return nil, nil
	}

	out := make([]CoChangeHint, 0, len(bestByFile))
	for _, h := range bestByFile {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Probability != out[j].Probability {
			return out[i].Probability > out[j].Probability
		}
		if out[i].CoChangeCount != out[j].CoChangeCount {
			return out[i].CoChangeCount > out[j].CoChangeCount
		}
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].TriggeredBy < out[j].TriggeredBy
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func coChangeHintBetter(a, b CoChangeHint) bool {
	if a.Probability != b.Probability {
		return a.Probability > b.Probability
	}
	if a.CoChangeCount != b.CoChangeCount {
		return a.CoChangeCount > b.CoChangeCount
	}
	return a.TriggeredBy < b.TriggeredBy
}

func decodeCoChangeMeta(raw []byte, meta *CoChangeMeta) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "schema_version":
			meta.SchemaVersion, err = jsoncodec.Int(val, dt)
		case "last_commit_sha":
			meta.LastCommitSHA, err = jsoncodec.String(val, dt, &scratch)
		case "commits_mined":
			meta.CommitsMined, err = jsoncodec.Int(val, dt)
		case "in_progress_batch":
			meta.InProgressBatch, err = jsoncodec.Bool(val, dt)
		case "updated_at":
			meta.UpdatedAt, err = jsoncodec.DecodeTime(val, dt)
		}
		return err
	})
}

func decodeCoChangeFileRecord(raw []byte, rec *coChangeFileRecord) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "count":
			rec.Count, err = jsoncodec.Int(val, dt)
		case "partners":
			if dt == jsonparser.Null {
				rec.Partners = nil
				return nil
			}
			var partners []coChangePartner
			err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return nil
				}
				var p coChangePartner
				if dErr := jsoncodec.DecodeObject(elem, func(pk, pv []byte, pdt jsonparser.ValueType) error {
					var pErr error
					switch string(pk) {
					case "file":
						p.File, pErr = jsoncodec.String(pv, pdt, &scratch)
					case "count":
						p.Count, pErr = jsoncodec.Int(pv, pdt)
					}
					return pErr
				}); dErr != nil {
					return dErr
				}
				if p.File != "" && p.Count > 0 {
					partners = append(partners, p)
				}
				return nil
			})
			if err == nil {
				rec.Partners = partners
			}
		}
		return err
	})
}
