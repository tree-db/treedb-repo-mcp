package store

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"

	ingestcontracts "github.com/snissn/treedb-repo-mcp/internal/ingest/contracts"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

// ColHTTPContracts is the native TreeDB BSON collection storing extracted HTTP
// API provider and consumer contracts with file-keyed manifests and secondary
// indexes by canonical ContractID and normalized path.
const ColHTTPContracts = "http_contracts"

const (
	contractKeySep     byte = 0x1f // ASCII unit separator (< 0x20, escaped in tokens)
	contractKeySepPrev byte = 0x1e // Immediate lexicographic predecessor of contractKeySep
	contractRoleProv   byte = 'p'
	contractRoleCons   byte = 'c'
)

// HTTPContract aliases the canonical extracted HTTP contract record so store
// and search share one zero-copy type.
type HTTPContract = ingestcontracts.HTTPContract

// contractFileManifest is persisted at key `f\x1f<filePath>` so replacing or
// deleting a file's contracts knows the exact secondary keys to clean up in O(K).
type contractFileManifest struct {
	FilePath      string         `json:"file_path"`
	Contracts     []HTTPContract `json:"contracts"`
	SecondaryKeys [][]byte       `json:"secondary_keys,omitempty"`
}

// Sharded per-Store mutexes keep internal/store/contracts.go completely
// decoupled from internal/store/store.go struct layout with zero memory leaks.
var contractsMuShards [64]sync.RWMutex

func (s *Store) contractsLock() *sync.RWMutex {
	if s == nil {
		return &contractsMuShards[0]
	}
	ptr := reflect.ValueOf(s).Pointer()
	return &contractsMuShards[(ptr>>4)%uintptr(len(contractsMuShards))]
}

// ensureContractsCollection lazily opens (or creates on writable stores) the
// index-free BSON `http_contracts` collection. On read-only stores where the
// collection has not been created yet, it returns (nil, nil).
func (s *Store) ensureContractsCollection(create bool) (*collections.Collection, error) {
	if s == nil || s.manager == nil {
		return nil, errors.New("store: uninitialized store")
	}
	col, err := s.manager.OpenCollection(ColHTTPContracts)
	if err == nil {
		return col, nil
	}
	if !errors.Is(err, collections.ErrCollectionNotFound) {
		return nil, fmt.Errorf("store: open %s: %w", ColHTTPContracts, err)
	}
	if !create || s.readOnly {
		return nil, nil
	}
	meta := &collections.CollectionMeta{
		Name: ColHTTPContracts,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatBSON,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
	}
	if _, err = s.manager.CreateCollection(meta); err != nil {
		// Handle concurrent creation race cleanly.
		if opened, openErr := s.manager.OpenCollection(ColHTTPContracts); openErr == nil {
			return opened, nil
		}
		return nil, fmt.Errorf("store: create %s: %w", ColHTTPContracts, err)
	}
	col, err = s.manager.OpenCollection(ColHTTPContracts)
	if err != nil {
		return nil, fmt.Errorf("store: open created %s: %w", ColHTTPContracts, err)
	}
	return col, nil
}

// ReplaceFileContracts atomically replaces all stored HTTP contracts for
// filePath, updating the primary file manifest and both secondary indexes
// (ContractID and normalized path) and deleting any stale secondary keys.
// Passing an empty slice evicts filePath from the store.
func (s *Store) ReplaceFileContracts(filePath string, records []HTTPContract) error {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil
	}
	return s.ReplaceFileContractsBatch(map[string][]HTTPContract{filePath: records})
}

// DeleteFileContracts removes all stored HTTP contracts and secondary index
// entries owned by filePath.
func (s *Store) DeleteFileContracts(filePath string) error {
	return s.ReplaceFileContracts(filePath, nil)
}

// contractBatchOps abstracts the collection batch mutations for
// ReplaceFileContractsBatch so tests can inject phase failures and verify
// compensating rollback consistency.
type contractBatchOps struct {
	insert func(ids, docs [][]byte) error
	update func(items []collections.UpdateBatchItem) ([]collections.UpdateBatchResult, error)
	del    func(ids [][]byte) (int, error)
}

func defaultContractBatchOps(col *collections.Collection) contractBatchOps {
	return contractBatchOps{
		insert: col.InsertBatchValidatedBSONNoResultIDs,
		update: col.UpdateBatch,
		del:    col.DeleteBatch,
	}
}

// ReplaceFileContractsBatch replaces or evicts HTTP contracts for a batch of
// files in one locked pass over TreeDB's `http_contracts` collection.
func (s *Store) ReplaceFileContractsBatch(updates map[string][]HTTPContract) error {
	return s.replaceFileContractsBatchWithOps(updates, nil)
}

func (s *Store) replaceFileContractsBatchWithOps(updates map[string][]HTTPContract, customOps *contractBatchOps) error {
	if s == nil || len(updates) == 0 {
		return nil
	}
	if s.readOnly {
		return errors.New("store: cannot write http_contracts on read-only store")
	}

	mu := s.contractsLock()
	mu.Lock()
	defer mu.Unlock()

	// If every update is an eviction and the collection doesn't exist yet, nothing to do.
	hasNonEmpty := false
	for _, recs := range updates {
		if len(recs) > 0 {
			hasNonEmpty = true
			break
		}
	}
	col, err := s.ensureContractsCollection(hasNonEmpty)
	if err != nil || col == nil {
		return err
	}

	ops := defaultContractBatchOps(col)
	if customOps != nil {
		if customOps.insert != nil {
			ops.insert = customOps.insert
		}
		if customOps.update != nil {
			ops.update = customOps.update
		}
		if customOps.del != nil {
			ops.del = customOps.del
		}
	}

	type kvItem struct {
		id  []byte
		doc []byte
	}
	var upserts []kvItem
	staleSet := make(map[string][]byte)
	newKeySet := make(map[string]struct{})

	// Process files in deterministic order.
	paths := make([]string, 0, len(updates))
	for fp := range updates {
		if strings.TrimSpace(fp) != "" {
			paths = append(paths, fp)
		}
	}
	sort.Strings(paths)

	for _, fp := range paths {
		recs := updates[fp]
		fKey := contractFileKey(fp)

		// Read previous manifest (if any) to collect stale secondary keys.
		// Fail before mutating the collection if an existing manifest cannot be
		// unwrapped or decoded, so we never orphan its secondary index entries.
		if oldRaw, found, gErr := contractGetInto(col, fKey); gErr != nil {
			return fmt.Errorf("store: read old contract manifest for %q: %w", fp, gErr)
		} else if found {
			payload, uErr := contractUnwrapBSON(oldRaw)
			if uErr != nil {
				return fmt.Errorf("store: unwrap old contract manifest for %q: %w", fp, uErr)
			}
			var oldManifest contractFileManifest
			if jErr := decodeContractFileManifest(payload, &oldManifest); jErr != nil {
				return fmt.Errorf("store: decode old contract manifest for %q: %w", fp, jErr)
			}
			for _, sk := range oldManifest.SecondaryKeys {
				staleSet[string(sk)] = sk
			}
			if len(recs) == 0 {
				staleSet[string(fKey)] = fKey
			}
		}

		if len(recs) == 0 {
			continue
		}

		// Normalize file path & canonical IDs on copies before indexing.
		normRecs := make([]HTTPContract, len(recs))
		byIDRole := make(map[string][]HTTPContract)
		byPathMethodRole := make(map[string][]HTTPContract)
		byResidual := make(map[string][]HTTPContract)

		for i, r := range recs {
			if r.FilePath == "" {
				r.FilePath = fp
			}
			r.Method = ingestcontracts.NormalizeHTTPMethod(r.Method)
			if r.Path == "" {
				r.Path = "/"
			}
			if r.ContractID == "" {
				r.ContractID = ingestcontracts.CanonicalContractID(r.Method, r.Path)
			}
			normRecs[i] = r

			rb := roleToByte(r.Role)
			cKey := string(contractIDIndexKey(r.ContractID, rb, fp))
			byIDRole[cKey] = append(byIDRole[cKey], r)

			pKey := string(contractPathIndexKey(r.Path, r.Method, rb, fp))
			byPathMethodRole[pKey] = append(byPathMethodRole[pKey], r)

			isMixedCaseFlexible := !r.CaseSensitive && (r.Framework == "express" || r.Framework == "koa" || r.Framework == "nestjs") && r.Path != strings.ToLower(r.Path)
			if r.Role == ingestcontracts.RoleProvider && (IsResidualParamProvider(r.Path) || isMixedCaseFlexible) {
				rKey := string(contractResidualIndexKey(r.Path, r.Method, fp))
				byResidual[rKey] = append(byResidual[rKey], r)
			}
		}

		secondaryKeys := make([][]byte, 0, len(byIDRole)+len(byPathMethodRole)+len(byResidual))

		for kStr, group := range byIDRole {
			kBytes := []byte(kStr)
			secondaryKeys = append(secondaryKeys, kBytes)
			newKeySet[kStr] = struct{}{}
			rawJSON, mErr := jsoncodec.Marshal(group)
			if mErr != nil {
				return fmt.Errorf("store: marshal contract id index: %w", mErr)
			}
			upserts = append(upserts, kvItem{id: kBytes, doc: contractWrapBSON(rawJSON)})
		}

		for kStr, group := range byPathMethodRole {
			kBytes := []byte(kStr)
			secondaryKeys = append(secondaryKeys, kBytes)
			newKeySet[kStr] = struct{}{}
			rawJSON, mErr := jsoncodec.Marshal(group)
			if mErr != nil {
				return fmt.Errorf("store: marshal contract path index: %w", mErr)
			}
			upserts = append(upserts, kvItem{id: kBytes, doc: contractWrapBSON(rawJSON)})
		}
		for kStr, group := range byResidual {
			kBytes := []byte(kStr)
			secondaryKeys = append(secondaryKeys, kBytes)
			newKeySet[kStr] = struct{}{}
			rawJSON, mErr := jsoncodec.Marshal(group)
			if mErr != nil {
				return fmt.Errorf("store: marshal contract residual index: %w", mErr)
			}
			upserts = append(upserts, kvItem{id: kBytes, doc: contractWrapBSON(rawJSON)})
		}

		manifest := contractFileManifest{
			FilePath:      fp,
			Contracts:     normRecs,
			SecondaryKeys: secondaryKeys,
		}
		manifestJSON, mErr := jsoncodec.Marshal(manifest)
		if mErr != nil {
			return fmt.Errorf("store: marshal contract file manifest: %w", mErr)
		}
		newKeySet[string(fKey)] = struct{}{}
		upserts = append(upserts, kvItem{id: fKey, doc: contractWrapBSON(manifestJSON)})
	}

	// Snapshot prior state of all keys to be upserted or deleted so any mid-batch
	// write error can compensate and restore exact manifest/index consistency.
	var insertIDs, insertDocs [][]byte
	var updateTargets []kvItem
	var updatePrev []kvItem

	if len(upserts) > 0 {
		sort.Slice(upserts, func(i, j int) bool {
			return bytes.Compare(upserts[i].id, upserts[j].id) < 0
		})
		for _, item := range upserts {
			oldRaw, found, gErr := contractGetInto(col, item.id)
			if gErr != nil {
				return fmt.Errorf("store: snapshot contract key before upsert: %w", gErr)
			}
			if found {
				prevCopy := append([]byte(nil), oldRaw...)
				updateTargets = append(updateTargets, item)
				updatePrev = append(updatePrev, kvItem{id: item.id, doc: prevCopy})
			} else {
				insertIDs = append(insertIDs, item.id)
				insertDocs = append(insertDocs, item.doc)
			}
		}
	}

	var toDelete [][]byte
	var deletePrev []kvItem
	if len(staleSet) > 0 {
		for kStr, kBytes := range staleSet {
			if _, kept := newKeySet[kStr]; !kept {
				toDelete = append(toDelete, kBytes)
			}
		}
		if len(toDelete) > 0 {
			sort.Slice(toDelete, func(i, j int) bool {
				return bytes.Compare(toDelete[i], toDelete[j]) < 0
			})
			for _, k := range toDelete {
				oldRaw, found, gErr := contractGetInto(col, k)
				if gErr != nil {
					return fmt.Errorf("store: snapshot stale contract key before delete: %w", gErr)
				}
				if found {
					deletePrev = append(deletePrev, kvItem{id: k, doc: append([]byte(nil), oldRaw...)})
				}
			}
		}
	}

	restoreUpdates := func() {
		if len(updatePrev) == 0 {
			return
		}
		restoreItems := make([]collections.UpdateBatchItem, len(updatePrev))
		for i := range updatePrev {
			prevDoc := updatePrev[i].doc
			restoreItems[i] = collections.UpdateBatchItem{
				DocumentID: updatePrev[i].id,
				Update: func([]byte) ([]byte, bool, error) {
					return prevDoc, true, nil
				},
			}
		}
		_, _ = col.UpdateBatch(restoreItems)
	}

	restoreDeletes := func() {
		if len(deletePrev) == 0 {
			return
		}
		var reinsertIDs, reinsertDocs [][]byte
		for _, item := range deletePrev {
			if _, found, gErr := contractGetInto(col, item.id); gErr == nil && !found {
				reinsertIDs = append(reinsertIDs, item.id)
				reinsertDocs = append(reinsertDocs, item.doc)
			}
		}
		if len(reinsertIDs) > 0 {
			_ = col.InsertBatchValidatedBSONNoResultIDs(reinsertIDs, reinsertDocs)
		}
	}

	// Step 1: Insert brand-new keys.
	if len(insertIDs) > 0 {
		if iErr := ops.insert(insertIDs, insertDocs); iErr != nil {
			_, _ = col.DeleteBatch(insertIDs)
			return fmt.Errorf("store: insert http_contracts batch: %w", iErr)
		}
	}

	// Step 2: Update existing keys (including manifests).
	if len(updateTargets) > 0 {
		updateItems := make([]collections.UpdateBatchItem, len(updateTargets))
		for i := range updateTargets {
			docCopy := updateTargets[i].doc
			updateItems[i] = collections.UpdateBatchItem{
				DocumentID: updateTargets[i].id,
				Update: func([]byte) ([]byte, bool, error) {
					return docCopy, true, nil
				},
			}
		}
		if _, uErr := ops.update(updateItems); uErr != nil {
			restoreUpdates()
			if len(insertIDs) > 0 {
				_, _ = col.DeleteBatch(insertIDs)
			}
			return fmt.Errorf("store: update http_contracts batch: %w", uErr)
		}
	}

	// Step 3: Delete stale keys no longer referenced.
	if len(toDelete) > 0 {
		if _, dErr := ops.del(toDelete); dErr != nil {
			restoreUpdates()
			if len(insertIDs) > 0 {
				_, _ = col.DeleteBatch(insertIDs)
			}
			restoreDeletes()
			return fmt.Errorf("store: delete stale http_contracts keys: %w", dErr)
		}
	}

	return nil
}

// ListFileContracts returns all stored HTTP contracts for filePath.
func (s *Store) ListFileContracts(filePath string) ([]HTTPContract, error) {
	if s == nil || strings.TrimSpace(filePath) == "" {
		return nil, nil
	}
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, err
	}
	raw, found, err := contractGetInto(col, contractFileKey(filePath))
	if err != nil || !found {
		return nil, err
	}
	payload, err := contractUnwrapBSON(raw)
	if err != nil {
		return nil, err
	}
	var manifest contractFileManifest
	if err := decodeContractFileManifest(payload, &manifest); err != nil {
		return nil, err
	}
	return manifest.Contracts, nil
}

// LookupContractsByID performs an O(1) B+Tree prefix seek on the ContractID
// secondary index. When role is empty, both providers and consumers are returned.
func (s *Store) LookupContractsByID(contractID string, role ingestcontracts.Role) ([]HTTPContract, error) {
	if s == nil || strings.TrimSpace(contractID) == "" {
		return nil, nil
	}
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, err
	}
	prefix := contractIDIndexPrefix(contractID, role)
	return scanContractGroupsByPrefix(col, prefix, 0, nil)
}

// LookupContractsByPath performs an O(1) B+Tree prefix seek on the normalized
// path secondary index, returning all matching contracts across all HTTP methods
// (including ANY). When role is empty, both providers and consumers are returned.
func (s *Store) LookupContractsByPath(normPath string, role ingestcontracts.Role) ([]HTTPContract, error) {
	if s == nil || strings.TrimSpace(normPath) == "" {
		return nil, nil
	}
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, err
	}
	prefix := contractPathExactPrefix(normPath)
	return scanContractGroupsByPrefix(col, prefix, 0, func(c HTTPContract) bool {
		if role != "" && c.Role != role {
			return false
		}
		return true
	})
}

// ScanContractsByPathPrefix scans the normalized path secondary index for all
// contracts whose normalized path equals pathPrefix or sits beneath pathPrefix/.
// Pass limit <= 0 for unlimited results.
func (s *Store) ScanContractsByPathPrefix(pathPrefix string, role ingestcontracts.Role, limit int) ([]HTTPContract, error) {
	if s == nil {
		return nil, nil
	}
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, err
	}
	normPrefix, _ := ingestcontracts.NormalizeHTTPPath(pathPrefix)
	if normPrefix == "/" {
		return s.scanAllContractsLocked(col, role, limit)
	}
	prefix := make([]byte, 0, 2+len(normPrefix))
	prefix = append(prefix, 'p', contractKeySep)
	prefix = append(prefix, contractEscapeToken(normPrefix)...)

	return scanContractGroupsByPrefix(col, prefix, limit, func(c HTTPContract) bool {
		if role != "" && c.Role != role {
			return false
		}
		return c.Path == normPrefix || strings.HasPrefix(c.Path, normPrefix+"/")
	})
}

// ScanAllContracts returns all stored HTTP contracts (optionally filtered by
// role) by scanning the primary file manifests once per file.
func (s *Store) ScanAllContracts(role ingestcontracts.Role, limit int) ([]HTTPContract, error) {
	if s == nil {
		return nil, nil
	}
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, err
	}
	return s.scanAllContractsLocked(col, role, limit)
}

const contractStreamBatchDocs = 256

// ScanContractsFunc streams stored HTTP contracts (optionally filtered by role)
// in bounded document batches, invoking fn without holding the store lock so
// callers may issue native secondary-index lookups (e.g. LookupContractsByPath)
// on the same store without deadlocking or buffering the full corpus in RAM.
func (s *Store) ScanContractsFunc(role ingestcontracts.Role, fn func(HTTPContract) (bool, error)) error {
	if s == nil || fn == nil {
		return nil
	}
	prefix := []byte{'f', contractKeySep}
	cursor := []byte{'f', contractKeySepPrev}

	for {
		batch, nextCursor, done, err := s.readManifestBatch(prefix, cursor, role, contractStreamBatchDocs)
		if err != nil {
			return err
		}
		for _, c := range batch {
			cont, cbErr := fn(c)
			if cbErr != nil {
				return cbErr
			}
			if !cont {
				return nil
			}
		}
		if done || len(nextCursor) == 0 {
			return nil
		}
		cursor = nextCursor
	}
}

// ScanContractsByPathPrefixFunc streams stored HTTP contracts whose normalized
// path equals pathPrefix or sits beneath pathPrefix/ in bounded document
// batches, invoking fn without holding the store lock.
func (s *Store) ScanContractsByPathPrefixFunc(pathPrefix string, role ingestcontracts.Role, fn func(HTTPContract) (bool, error)) error {
	if s == nil || fn == nil {
		return nil
	}
	normPrefix, _ := ingestcontracts.NormalizeHTTPPath(pathPrefix)
	return s.ScanContractsByNormalizedPathPrefixFunc(normPrefix, role, fn)
}

// ScanContractsByNormalizedPathPrefixFunc is like ScanContractsByPathPrefixFunc
// but assumes normPrefix is already normalized (avoiding double percent-decoding).
func (s *Store) ScanContractsByNormalizedPathPrefixFunc(normPrefix string, role ingestcontracts.Role, fn func(HTTPContract) (bool, error)) error {
	if s == nil || fn == nil {
		return nil
	}
	if normPrefix == "" || normPrefix == "/" {
		return s.ScanContractsFunc(role, fn)
	}
	prefix := make([]byte, 0, 2+len(normPrefix))
	prefix = append(prefix, 'p', contractKeySep)
	prefix = append(prefix, contractEscapeToken(normPrefix)...)
	cursor := prefixPredecessor(prefix)

	for {
		batch, nextCursor, done, err := s.readGroupBatch(prefix, cursor, contractStreamBatchDocs, func(c HTTPContract) bool {
			if role != "" && c.Role != role {
				return false
			}
			return c.Path == normPrefix || strings.HasPrefix(c.Path, normPrefix+"/")
		})
		if err != nil {
			return err
		}
		for _, c := range batch {
			cont, cbErr := fn(c)
			if cbErr != nil {
				return cbErr
			}
			if !cont {
				return nil
			}
		}
		if done || len(nextCursor) == 0 {
			return nil
		}
		cursor = nextCursor
	}
}

func (s *Store) readManifestBatch(prefix, afterID []byte, role ingestcontracts.Role, maxDocs int) ([]HTTPContract, []byte, bool, error) {
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, nil, true, err
	}

	for attempt := 0; attempt < 4; attempt++ {
		var out []HTTPContract
		var lastID []byte
		docsSeen := 0
		hitPrefixEnd := false

		_, scanErr := col.ScanDocumentsAfterFunc(afterID, maxDocs, func(rec collections.DocumentRecord) (bool, error) {
			if !bytes.HasPrefix(rec.ID, prefix) {
				hitPrefixEnd = true
				return false, nil
			}
			docsSeen++
			lastID = append(lastID[:0], rec.ID...)
			payload, uErr := contractUnwrapBSON(rec.Document)
			if uErr != nil {
				return false, fmt.Errorf("store: unwrap contract manifest %q: %w", string(rec.ID), uErr)
			}
			var manifest contractFileManifest
			if jErr := decodeContractFileManifest(payload, &manifest); jErr != nil {
				return false, fmt.Errorf("store: decode contract manifest %q: %w", string(rec.ID), jErr)
			}
			for _, c := range manifest.Contracts {
				if role != "" && c.Role != role {
					continue
				}
				out = append(out, c)
			}
			return true, nil
		})
		if scanErr != nil && docsSeen == 0 && isContractTransientScanErr(scanErr) && attempt < 3 {
			continue
		}
		if scanErr != nil {
			return nil, nil, true, scanErr
		}
		done := hitPrefixEnd || docsSeen < maxDocs
		return out, lastID, done, nil
	}
	return nil, nil, true, nil
}

func (s *Store) readGroupBatch(
	prefix, afterID []byte,
	maxDocs int,
	filter func(HTTPContract) bool,
) ([]HTTPContract, []byte, bool, error) {
	mu := s.contractsLock()
	mu.RLock()
	defer mu.RUnlock()

	col, err := s.ensureContractsCollection(false)
	if err != nil || col == nil {
		return nil, nil, true, err
	}

	for attempt := 0; attempt < 4; attempt++ {
		var out []HTTPContract
		var lastID []byte
		docsSeen := 0
		hitPrefixEnd := false

		_, scanErr := col.ScanDocumentsAfterFunc(afterID, maxDocs, func(rec collections.DocumentRecord) (bool, error) {
			docsSeen++
			lastID = append(lastID[:0], rec.ID...)
			if bytes.Compare(rec.ID, prefix) < 0 {
				return true, nil
			}
			if !bytes.HasPrefix(rec.ID, prefix) {
				hitPrefixEnd = true
				return false, nil
			}
			payload, uErr := contractUnwrapBSON(rec.Document)
			if uErr != nil {
				return true, nil
			}
			var group []HTTPContract
			if jErr := decodeHTTPContractSlice(payload, &group); jErr != nil {
				return true, nil
			}
			for _, c := range group {
				if filter != nil && !filter(c) {
					continue
				}
				out = append(out, c)
			}
			return true, nil
		})
		if scanErr != nil && docsSeen == 0 && isContractTransientScanErr(scanErr) && attempt < 3 {
			continue
		}
		if scanErr != nil {
			return nil, nil, true, scanErr
		}
		done := hitPrefixEnd || docsSeen < maxDocs
		return out, lastID, done, nil
	}
	return nil, nil, true, nil
}

// MaxExactWholeParamSegments is the segment ceiling for exhaustive whole-segment
// `{param}` native path-index point probes. Providers with >6 parameterized
// segments or embedded `{param}` tokens (e.g. `/api/v{param}/users`) are indexed
// under the dedicated native TreeDB residual prefix `r\x1f`.
const MaxExactWholeParamSegments = 6

// IsResidualParamProvider reports whether a provider path requires the native
// residual-provider secondary index (embedded `{param}` inside a segment or
// >6 segments containing `{param}`).
func IsResidualParamProvider(providerPath string) bool {
	if !strings.Contains(providerPath, "{param}") {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(providerPath, "/"), "/")
	if len(segs) > MaxExactWholeParamSegments {
		return true
	}
	for _, s := range segs {
		if s != "{param}" && strings.Contains(s, "{param}") {
			return true
		}
	}
	return false
}

func contractResidualIndexKey(normPath, method, filePath string) []byte {
	ep := contractEscapeToken(normPath)
	em := contractEscapeToken(method)
	ef := contractEscapeToken(filePath)
	var b bytes.Buffer
	b.Grow(len(ep) + len(em) + len(ef) + 8)
	b.WriteByte('r')
	b.WriteByte(contractKeySep)
	b.WriteString(ep)
	b.WriteByte(contractKeySep)
	b.WriteString(em)
	b.WriteByte(contractKeySep)
	b.WriteString(ef)
	return b.Bytes()
}

// ScanResidualProvidersFunc streams residual parameterized providers directly
// from TreeDB's native `r\x1f` secondary index in bounded batches (no Go-heap
// sidecar index). On repositories without embedded-parameter or >6-segment
// parameterized providers, this performs a single seek and visits 0 records.
func (s *Store) ScanResidualProvidersFunc(fn func(HTTPContract) (bool, error)) error {
	if s == nil || fn == nil {
		return nil
	}
	prefix := []byte{'r', contractKeySep}
	afterID := []byte{'r', contractKeySepPrev}
	const batchDocs = 256
	for {
		batch, lastID, done, err := s.readGroupBatch(prefix, afterID, batchDocs, nil)
		if err != nil {
			return err
		}
		for _, c := range batch {
			cont, cbErr := fn(c)
			if cbErr != nil {
				return cbErr
			}
			if !cont {
				return nil
			}
		}
		if done || len(lastID) == 0 {
			return nil
		}
		afterID = lastID
	}
}

func (s *Store) scanAllContractsLocked(col *collections.Collection, role ingestcontracts.Role, limit int) ([]HTTPContract, error) {
	prefix := []byte{'f', contractKeySep}
	afterID := []byte{'f', contractKeySepPrev}

	for attempt := 0; attempt < 4; attempt++ {
		var out []HTTPContract
		_, err := col.ScanDocumentsAfterFunc(afterID, math.MaxInt, func(rec collections.DocumentRecord) (bool, error) {
			if !bytes.HasPrefix(rec.ID, prefix) {
				return false, nil
			}
			payload, uErr := contractUnwrapBSON(rec.Document)
			if uErr != nil {
				return false, fmt.Errorf("store: unwrap contract manifest %q: %w", string(rec.ID), uErr)
			}
			var manifest contractFileManifest
			if jErr := decodeContractFileManifest(payload, &manifest); jErr != nil {
				return false, fmt.Errorf("store: decode contract manifest %q: %w", string(rec.ID), jErr)
			}
			for _, c := range manifest.Contracts {
				if role != "" && c.Role != role {
					continue
				}
				out = append(out, c)
				if limit > 0 && len(out) >= limit {
					return false, nil
				}
			}
			return true, nil
		})
		if err != nil && len(out) == 0 && isContractTransientScanErr(err) && attempt < 3 {
			continue
		}
		return out, err
	}
	return nil, nil
}

func scanContractGroupsByPrefix(
	col *collections.Collection,
	prefix []byte,
	limit int,
	filter func(HTTPContract) bool,
) ([]HTTPContract, error) {
	afterID := prefixPredecessor(prefix)
	for attempt := 0; attempt < 4; attempt++ {
		var out []HTTPContract
		_, err := col.ScanDocumentsAfterFunc(afterID, math.MaxInt, func(rec collections.DocumentRecord) (bool, error) {
			if bytes.Compare(rec.ID, prefix) < 0 {
				return true, nil
			}
			if !bytes.HasPrefix(rec.ID, prefix) {
				return false, nil
			}
			payload, uErr := contractUnwrapBSON(rec.Document)
			if uErr != nil {
				return true, nil
			}
			var group []HTTPContract
			if jErr := decodeHTTPContractSlice(payload, &group); jErr != nil {
				return true, nil
			}
			for _, c := range group {
				if filter != nil && !filter(c) {
					continue
				}
				out = append(out, c)
				if limit > 0 && len(out) >= limit {
					return false, nil
				}
			}
			return true, nil
		})
		if err != nil && len(out) == 0 && isContractTransientScanErr(err) && attempt < 3 {
			continue
		}
		return out, err
	}
	return nil, nil
}

func prefixPredecessor(prefix []byte) []byte {
	if len(prefix) == 0 {
		return nil
	}
	if prefix[len(prefix)-1] == contractKeySep {
		after := make([]byte, len(prefix))
		copy(after, prefix)
		after[len(after)-1] = contractKeySepPrev
		return after
	}
	after := make([]byte, len(prefix)+4)
	copy(after, prefix)
	if after[len(prefix)-1] > 0 {
		after[len(prefix)-1]--
	}
	after[len(prefix)] = 0xff
	after[len(prefix)+1] = 0xff
	after[len(prefix)+2] = 0xff
	after[len(prefix)+3] = 0xff
	return after
}

func roleToByte(r ingestcontracts.Role) byte {
	if r == ingestcontracts.RoleProvider {
		return contractRoleProv
	}
	return contractRoleCons
}

func contractFileKey(filePath string) []byte {
	esc := contractEscapeToken(filePath)
	key := make([]byte, 0, 2+len(esc))
	key = append(key, 'f', contractKeySep)
	key = append(key, esc...)
	return key
}

func contractIDIndexPrefix(contractID string, role ingestcontracts.Role) []byte {
	esc := contractEscapeToken(contractID)
	key := make([]byte, 0, 5+len(esc))
	key = append(key, 'c', contractKeySep)
	key = append(key, esc...)
	key = append(key, contractKeySep)
	if role != "" {
		key = append(key, roleToByte(role), contractKeySep)
	}
	return key
}

func contractIDIndexKey(contractID string, roleByte byte, filePath string) []byte {
	escID := contractEscapeToken(contractID)
	escFile := contractEscapeToken(filePath)
	key := make([]byte, 0, 5+len(escID)+len(escFile))
	key = append(key, 'c', contractKeySep)
	key = append(key, escID...)
	key = append(key, contractKeySep, roleByte, contractKeySep)
	key = append(key, escFile...)
	return key
}

func contractPathExactPrefix(normPath string) []byte {
	esc := contractEscapeToken(normPath)
	key := make([]byte, 0, 3+len(esc))
	key = append(key, 'p', contractKeySep)
	key = append(key, esc...)
	key = append(key, contractKeySep)
	return key
}

func contractPathIndexKey(normPath, method string, roleByte byte, filePath string) []byte {
	escPath := contractEscapeToken(normPath)
	escMethod := contractEscapeToken(method)
	escFile := contractEscapeToken(filePath)
	key := make([]byte, 0, 6+len(escPath)+len(escMethod)+len(escFile))
	key = append(key, 'p', contractKeySep)
	key = append(key, escPath...)
	key = append(key, contractKeySep)
	key = append(key, escMethod...)
	key = append(key, contractKeySep, roleByte, contractKeySep)
	key = append(key, escFile...)
	return key
}

func contractEscapeToken(s string) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == '~' {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == '~' {
			fmt.Fprintf(&b, "~%02x", s[i])
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func contractGetInto(col *collections.Collection, id []byte) ([]byte, bool, error) {
	for attempt := 0; attempt < 4; attempt++ {
		doc, found, err := col.GetInto(id, nil)
		if err != nil && isContractTransientScanErr(err) && attempt < 3 {
			continue
		}
		return doc, found, err
	}
	return nil, false, nil
}

func isContractTransientScanErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "concurrent modification")
}

// contractWrapBSON wraps a raw payload in a minimal 13-byte standard BSON
// binary document so it passes TreeDB's BSON validation in O(1).
func contractWrapBSON(payload []byte) []byte {
	total := len(payload) + 13
	doc := make([]byte, total)
	binary.LittleEndian.PutUint32(doc[0:4], uint32(total))
	doc[4] = 0x05 // bson.TypeBinary
	doc[5] = 'd'
	doc[6] = 0x00
	binary.LittleEndian.PutUint32(doc[7:11], uint32(len(payload)))
	doc[11] = 0x00 // generic binary subtype
	copy(doc[12:], payload)
	doc[total-1] = 0x00
	return doc
}

func contractUnwrapBSON(doc []byte) ([]byte, error) {
	if len(doc) < 13 || doc[4] != 0x05 || doc[5] != 'd' || doc[6] != 0x00 || doc[len(doc)-1] != 0x00 {
		return nil, errors.New("store: malformed http_contracts BSON envelope")
	}
	declaredLen := int(int32(binary.LittleEndian.Uint32(doc[0:4])))
	if declaredLen != len(doc) {
		return nil, errors.New("store: http_contracts BSON length mismatch")
	}
	pLen := int(int32(binary.LittleEndian.Uint32(doc[7:11])))
	if pLen < 0 || 12+pLen != len(doc)-1 {
		return nil, errors.New("store: http_contracts BSON payload length mismatch")
	}
	return doc[12 : 12+pLen], nil
}

func decodeHTTPContract(data []byte, out *HTTPContract) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "contract_id":
			out.ContractID, err = jsoncodec.String(val, dt, &scratch)
		case "method":
			out.Method, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "wire_path":
			out.WirePath, err = jsoncodec.String(val, dt, &scratch)
		case "raw_path":
			out.RawPath, err = jsoncodec.String(val, dt, &scratch)
		case "param_names":
			out.ParamNames, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "role":
			var s string
			s, err = jsoncodec.String(val, dt, &scratch)
			out.Role = ingestcontracts.Role(s)
		case "framework":
			out.Framework, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			out.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "file_path":
			out.FilePath, err = jsoncodec.String(val, dt, &scratch)
		case "line":
			out.Line, err = jsoncodec.Int(val, dt)
		case "symbol_name":
			out.SymbolName, err = jsoncodec.String(val, dt, &scratch)
		case "handler_name":
			out.HandlerName, err = jsoncodec.String(val, dt, &scratch)
		case "confidence":
			out.Confidence, err = jsoncodec.Float64(val, dt)
		case "subtree":
			out.Subtree, err = jsoncodec.Bool(val, dt)
		case "no_implicit_head":
			out.NoImplicitHead, err = jsoncodec.Bool(val, dt)
		case "case_sensitive":
			out.CaseSensitive, err = jsoncodec.Bool(val, dt)
		case "strict_trailing_slash":
			out.StrictTrailingSlash, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

func decodeHTTPContractSlice(data []byte, out *[]HTTPContract) error {
	var res []HTTPContract
	if err := jsoncodec.DecodeArray(data, func(val []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var item HTTPContract
		if err := decodeHTTPContract(val, &item); err != nil {
			return err
		}
		res = append(res, item)
		return nil
	}); err != nil {
		return err
	}
	*out = res
	return nil
}

func decodeContractFileManifest(data []byte, out *contractFileManifest) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("store: invalid contract manifest: expected JSON object")
	}
	var scratch []byte
	return jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "file_path":
			out.FilePath, err = jsoncodec.String(val, dt, &scratch)
		case "contracts":
			switch dt {
			case jsonparser.Array:
				err = decodeHTTPContractSlice(val, &out.Contracts)
			case jsonparser.Null:
				out.Contracts = nil
			default:
				return fmt.Errorf("store: invalid contract manifest contracts field type %v", dt)
			}
		case "secondary_keys":
			switch dt {
			case jsonparser.Array:
				var keys [][]byte
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					s, sErr := jsoncodec.String(elem, edt, &scratch)
					if sErr != nil {
						return sErr
					}
					b, dErr := base64.StdEncoding.DecodeString(s)
					if dErr != nil {
						return dErr
					}
					keys = append(keys, b)
					return nil
				})
				out.SecondaryKeys = keys
			case jsonparser.Null:
				out.SecondaryKeys = nil
			default:
				return fmt.Errorf("store: invalid contract manifest secondary_keys field type %v", dt)
			}
		}
		return err
	})
}
