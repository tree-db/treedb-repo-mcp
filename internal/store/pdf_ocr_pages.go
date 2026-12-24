package store

import (
	"errors"
	"sort"
	"strconv"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// PDFOCRPagesKeyPrefix namespaces per-file cached OCR page text stored inside
// ColSyncState for PDFs that have failed pages waiting for retry.
const PDFOCRPagesKeyPrefix = "pdf_ocr_pages:"

// DefaultMaxPDFOCRPagesBytes caps the aggregate raw text bytes cached per file
// in ColSyncState. Whole pages are admitted in ascending page-number order;
// any page that would exceed the budget is omitted rather than truncated.
const DefaultMaxPDFOCRPagesBytes = 4 << 20 // 4 MiB

// PDFOCRPagesRecord stores successfully read OCR text per 1-based page number
// for an incomplete PDF so subsequent retry attempts only OCR missing pages.
type PDFOCRPagesRecord struct {
	SHA256         string         `json:"sha256"`
	OCRFingerprint string         `json:"ocr_fingerprint"`
	Pages          map[int]string `json:"pages"`
}

// PDFOCRPagesKey returns the ColSyncState document ID for relPath's cached OCR
// page text.
func PDFOCRPagesKey(relPath string) string {
	return PDFOCRPagesKeyPrefix + EncodeParentID(relPath)
}

// GetPDFOCRPages loads cached OCR page text for relPath only when both
// sha256Hex and ocrFingerprint match the stored record. It returns
// (nil, false, nil) when absent or mismatched.
func (s *Store) GetPDFOCRPages(relPath, sha256Hex, ocrFingerprint string) (map[int]string, bool, error) {
	if s == nil || s.SyncState == nil || sha256Hex == "" || ocrFingerprint == "" {
		return nil, false, nil
	}
	s.syncStateMu.RLock()
	raw, err := doccodec.GetJSON(s.SyncState, []byte(PDFOCRPagesKey(relPath)))
	s.syncStateMu.RUnlock()
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, false, nil
	}
	var rec PDFOCRPagesRecord
	if err := DecodePDFOCRPagesRecord(raw, &rec); err != nil {
		return nil, false, err
	}
	if rec.SHA256 != sha256Hex || rec.OCRFingerprint != ocrFingerprint || len(rec.Pages) == 0 {
		return nil, false, nil
	}
	return rec.Pages, true, nil
}

// PutPDFOCRPages persists successfully read OCR page text for an incomplete PDF
// natively in TreeDB ColSyncState, enforcing DefaultMaxPDFOCRPagesBytes across
// whole pages in deterministic ascending page-number order.
func (s *Store) PutPDFOCRPages(relPath, sha256Hex, ocrFingerprint string, pages map[int]string) error {
	return s.PutPDFOCRPagesWithBudget(relPath, sha256Hex, ocrFingerprint, pages, DefaultMaxPDFOCRPagesBytes)
}

// PutPDFOCRPagesWithBudget is like PutPDFOCRPages with an explicit byte budget
// (<= 0 falls back to DefaultMaxPDFOCRPagesBytes).
func (s *Store) PutPDFOCRPagesWithBudget(relPath, sha256Hex, ocrFingerprint string, pages map[int]string, maxBytes int) error {
	if s == nil || s.SyncState == nil || len(pages) == 0 || sha256Hex == "" || ocrFingerprint == "" {
		return nil
	}
	if s.readOnly {
		return errors.New("store: cannot write pdf ocr pages on read-only store")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPDFOCRPagesBytes
	}
	bounded := boundPDFOCRPages(pages, maxBytes)
	if len(bounded) == 0 {
		return nil
	}
	rec := PDFOCRPagesRecord{
		SHA256:         sha256Hex,
		OCRFingerprint: ocrFingerprint,
		Pages:          bounded,
	}
	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return err
	}
	s.syncStateMu.Lock()
	defer s.syncStateMu.Unlock()
	s.syncStateGen++
	_, err = doccodec.UpsertJSON(s.SyncState, []byte(PDFOCRPagesKey(relPath)), raw)
	return err
}

func boundPDFOCRPages(pages map[int]string, maxBytes int) map[int]string {
	pageNums := make([]int, 0, len(pages))
	for pn := range pages {
		pageNums = append(pageNums, pn)
	}
	sort.Ints(pageNums)

	bounded := make(map[int]string, len(pageNums))
	used := 0
	for _, pn := range pageNums {
		txt := pages[pn]
		if used+len(txt) > maxBytes {
			continue
		}
		bounded[pn] = txt
		used += len(txt)
	}
	return bounded
}

// DeletePDFOCRPagesBatch removes cached OCR page records for the given paths
// from ColSyncState. Missing keys are a no-op.
func (s *Store) DeletePDFOCRPagesBatch(relPaths []string) error {
	if s == nil || s.SyncState == nil || len(relPaths) == 0 {
		return nil
	}
	if s.readOnly {
		return errors.New("store: cannot delete pdf ocr pages on read-only store")
	}
	keys := make([][]byte, 0, len(relPaths))
	for _, rel := range relPaths {
		keys = append(keys, []byte(PDFOCRPagesKey(rel)))
	}
	s.syncStateMu.Lock()
	defer s.syncStateMu.Unlock()
	s.syncStateGen++
	_, err := s.SyncState.DeleteBatch(keys)
	return err
}

// DecodePDFOCRPagesRecord decodes a PDFOCRPagesRecord JSON document using
// buger/jsonparser via internal/jsoncodec.
func DecodePDFOCRPagesRecord(raw []byte, out *PDFOCRPagesRecord) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "sha256":
			out.SHA256, err = jsoncodec.String(val, dt, &scratch)
		case "ocr_fingerprint":
			out.OCRFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "pages":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Object {
				return jsonparser.MalformedObjectError
			}
			pages := make(map[int]string)
			err = jsoncodec.DecodeObject(val, func(pKey, pVal []byte, pDT jsonparser.ValueType) error {
				pageNum, convErr := strconv.Atoi(string(pKey))
				if convErr != nil {
					return convErr
				}
				var text string
				text, convErr = jsoncodec.String(pVal, pDT, &scratch)
				if convErr != nil {
					return convErr
				}
				pages[pageNum] = text
				return nil
			})
			if err == nil {
				out.Pages = pages
			}
		}
		return err
	})
}
