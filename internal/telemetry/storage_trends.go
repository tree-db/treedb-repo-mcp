package telemetry

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// ColStorageTrends stores periodic (hourly) fleet-wide storage hygiene snapshots.
	ColStorageTrends = "storage_trends"
	// DefaultStorageTrendRetention is the default retention window for hourly
	// storage trend samples (30 days).
	DefaultStorageTrendRetention = 30 * 24 * time.Hour
)

// StorageTrendSample is one point-in-time fleet storage hygiene measurement
// persisted in control.db's storage_trends collection.
type StorageTrendSample struct {
	ID                    string `json:"id"`
	TimestampUnixMs       int64  `json:"timestamp_unix_ms"`
	TotalDiskBytes        int64  `json:"total_disk_bytes"`
	TotalTCABytes         int64  `json:"total_tca_bytes"`
	TotalTCACount         int    `json:"total_tca_count"`
	UnknownColumnSegments int    `json:"unknown_column_segments"`
	UnlinkedFDs           int    `json:"unlinked_fds"`
	RepoCount             int    `json:"repo_count"`
}

// DecodeStorageTrendSample decodes a StorageTrendSample JSON document using
// buger/jsonparser (no stdlib encoding/json).
func DecodeStorageTrendSample(data []byte, out *StorageTrendSample) error {
	*out = StorageTrendSample{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, &scratch)
		case "timestamp_unix_ms":
			out.TimestampUnixMs, err = jsoncodec.Int64(val, dt)
		case "total_disk_bytes":
			out.TotalDiskBytes, err = jsoncodec.Int64(val, dt)
		case "total_tca_bytes":
			out.TotalTCABytes, err = jsoncodec.Int64(val, dt)
		case "total_tca_count":
			out.TotalTCACount, err = jsoncodec.Int(val, dt)
		case "unknown_column_segments":
			out.UnknownColumnSegments, err = jsoncodec.Int(val, dt)
		case "unlinked_fds":
			out.UnlinkedFDs, err = jsoncodec.Int(val, dt)
		case "repo_count":
			out.RepoCount, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

func storageTrendsCollectionMeta() *collections.CollectionMeta {
	return &collections.CollectionMeta{
		Name: ColStorageTrends,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
	}
}

// ensureStorageTrendsColLocked lazily opens or creates ColStorageTrends.
// Callers MUST hold c.mu.RLock(), c.writeMu.RLock() (or Lock), and c.trendsMu.Lock().
func (c *ControlStore) ensureStorageTrendsColLocked() error {
	if c.trendsCol != nil {
		return nil
	}
	if c.manager == nil {
		return errors.New("telemetry: collection manager unavailable")
	}
	col, err := c.manager.OpenCollection(ColStorageTrends)
	if errors.Is(err, collections.ErrCollectionNotFound) {
		if _, err := c.manager.CreateCollection(storageTrendsCollectionMeta()); err != nil {
			return fmt.Errorf("telemetry: create collection %q: %w", ColStorageTrends, err)
		}
		col, err = c.manager.OpenCollection(ColStorageTrends)
	}
	if err != nil {
		return fmt.Errorf("telemetry: open collection %q: %w", ColStorageTrends, err)
	}
	c.trendsCol = col
	c.trendsCount.Store(countDocs(col))
	return nil
}

// RecordStorageTrend idempotently persists a fleet storage hygiene trend sample
// into control.db's storage_trends collection (lazily creating the collection on
// existing control-db instances if absent).
func (c *ControlStore) RecordStorageTrend(sample StorageTrendSample) error {
	if c == nil {
		return nil
	}
	if sample.TimestampUnixMs <= 0 {
		sample.TimestampUnixMs = time.Now().UTC().UnixMilli()
	}
	sample.ID = strings.TrimSpace(sample.ID)
	if sample.ID == "" {
		sample.ID = fmt.Sprintf("trend_%020d", sample.TimestampUnixMs)
	}
	raw, err := jsoncodec.Marshal(sample)
	if err != nil {
		return fmt.Errorf("telemetry: marshal storage trend: %w", err)
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return errors.New("telemetry: control store closed")
	}

	upsert := func() error {
		if err := c.ensureStorageTrendsColLocked(); err != nil {
			return err
		}
		idBytes := []byte(sample.ID)
		existing, getErr := doccodec.GetJSON(c.trendsCol, idBytes)
		if getErr == nil && len(existing) > 0 {
			_, _, err := doccodec.UpdateJSON(c.trendsCol, idBytes, raw)
			return err
		}
		_, err := doccodec.InsertJSON(c.trendsCol, idBytes, raw)
		if err == nil {
			c.trendsCount.Add(1)
		}
		return err
	}

	c.writeMu.RLock()
	c.trendsMu.Lock()
	writeErr := upsert()
	c.trendsMu.Unlock()
	if writeErr != nil && (isRetriableRootPublishErr(writeErr) || errors.Is(writeErr, collections.ErrConcurrentMutation)) {
		c.writeMu.RUnlock()
		c.writeMu.Lock()
		c.trendsMu.Lock()
		writeErr = upsert()
		c.trendsMu.Unlock()
		c.writeMu.Unlock()
	} else {
		c.writeMu.RUnlock()
	}
	if writeErr != nil {
		c.mu.RUnlock()
		return fmt.Errorf("telemetry: record storage trend: %w", writeErr)
	}
	syncErr := c.syncDurable()
	c.mu.RUnlock()
	return syncErr
}

// ListStorageTrends returns persisted fleet storage trend samples with
// TimestampUnixMs >= since.UnixMilli() (or all samples if since.IsZero()),
// ordered ascending by TimestampUnixMs. When limit > 0 and more than limit
// samples match, the most recent limit samples are returned (still ascending).
func (c *ControlStore) ListStorageTrends(since time.Time, limit int) ([]StorageTrendSample, error) {
	if c == nil {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, nil
	}
	c.trendsMu.RLock()
	defer c.trendsMu.RUnlock()
	if c.trendsCol == nil {
		return nil, nil
	}

	var sinceMs int64
	if !since.IsZero() {
		sinceMs = since.UnixMilli()
	}
	var out []StorageTrendSample
	err := forEachDoc(c.trendsCol, func(id, doc []byte) error {
		var s StorageTrendSample
		if DecodeStorageTrendSample(doc, &s) != nil {
			return nil
		}
		if s.ID == "" {
			s.ID = string(id)
		}
		if sinceMs > 0 && s.TimestampUnixMs < sinceMs {
			return nil
		}
		out = append(out, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TimestampUnixMs != out[j].TimestampUnixMs {
			return out[i].TimestampUnixMs < out[j].TimestampUnixMs
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// PruneStorageTrends deletes storage trend samples older than maxAge relative
// to time.Now().UTC().
func (c *ControlStore) PruneStorageTrends(maxAge time.Duration) (int, error) {
	return c.PruneStorageTrendsAt(time.Now().UTC(), maxAge)
}

// PruneStorageTrendsAt deletes storage trend samples older than maxAge relative
// to now.
func (c *ControlStore) PruneStorageTrendsAt(now time.Time, maxAge time.Duration) (int, error) {
	if c == nil || maxAge <= 0 {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return 0, nil
	}
	c.writeMu.RLock()
	deleted := c.pruneStorageTrendsLocked(now, maxAge)
	c.writeMu.RUnlock()
	if deleted > 0 {
		if err := c.syncDurable(); err != nil {
			return deleted, err
		}
	}
	return deleted, nil
}

// pruneStorageTrendsLocked deletes storage trend samples older than maxAge.
// Callers MUST hold c.mu.RLock() and c.writeMu.RLock().
func (c *ControlStore) pruneStorageTrendsLocked(now time.Time, maxAge time.Duration) int {
	if maxAge <= 0 {
		return 0
	}
	cutMs := now.Add(-maxAge).UnixMilli()
	c.trendsMu.Lock()
	defer c.trendsMu.Unlock()
	if c.trendsCol == nil {
		return 0
	}
	var delIDs [][]byte
	_ = forEachDoc(c.trendsCol, func(id, doc []byte) error {
		var s StorageTrendSample
		if DecodeStorageTrendSample(doc, &s) == nil && s.TimestampUnixMs > 0 && s.TimestampUnixMs < cutMs {
			delIDs = append(delIDs, append([]byte(nil), id...))
		}
		return nil
	})
	deleted := 0
	for _, id := range delIDs {
		if ok, err := c.trendsCol.DeleteDocument(id); err == nil && ok {
			deleted++
			c.trendsCount.Add(-1)
		}
	}
	return deleted
}
