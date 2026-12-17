package snapshot

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/compress/gzip"
	"treedb.dev/collections"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	SchemaVersion      = 2
	DefaultReleaseTag  = "treedb-index-latest"
	DefaultArchiveName = "treedb-index.tar.gz"
	ManifestFileName   = "treedb-snapshot-manifest.json"
)

// ErrSnapshotNotFound is returned when a GitHub Release or snapshot asset does not exist.
var ErrSnapshotNotFound = errors.New("treedb snapshot not found")

// ErrFingerprintMismatch is returned when a published snapshot's embedding fingerprint
// does not match the caller's configured embedding model.
var ErrFingerprintMismatch = errors.New("treedb snapshot embedding fingerprint mismatch")

// Manifest describes a portable, OS/inode-independent, SHA-256-verified TreeDB index archive.
type Manifest struct {
	SchemaVersion    int            `json:"schema_version"`
	GitHubRepo       string         `json:"github_repo,omitempty"`
	IndexedSHA       string         `json:"indexed_sha,omitempty"`
	BaseBranch       string         `json:"base_branch,omitempty"`
	FilesIndexed     int            `json:"files_indexed,omitempty"`
	ChunksIndexed    int            `json:"chunks_indexed,omitempty"`
	SymbolsIndexed   int            `json:"symbols_indexed,omitempty"`
	CollectionCounts map[string]int `json:"collection_counts,omitempty"`
	EmbedPreset      string         `json:"embed_preset,omitempty"`
	EmbedProvider    string         `json:"embed_provider,omitempty"`
	EmbedModel       string         `json:"embed_model,omitempty"`
	EmbedDims        int            `json:"embed_dims,omitempty"`
	EmbedFingerprint string         `json:"embed_fingerprint,omitempty"`
	ArchiveName      string         `json:"archive_name"`
	ArchiveSHA256    string         `json:"archive_sha256"`
	ArchiveBytes     int64          `json:"archive_bytes"`
	CreatedAt        string         `json:"created_at"`
}

type exportedRow struct {
	ID  string               `json:"id"`
	Doc jsoncodec.RawMessage `json:"doc"`
}

// ExportStore exports all logical collections (sync_state, repo_chunks, repo_symbols,
// gh_items, gh_comments) plus precomputed float32 embedding vectors from st into a
// portable gzipped tar archive (outDir/treedb-index.tar.gz) and writes
// outDir/treedb-snapshot-manifest.json.
func ExportStore(ctx context.Context, st *store.Store, outDir string, m Manifest) (Manifest, error) {
	if st == nil {
		return Manifest{}, errors.New("snapshot: store is nil")
	}
	outDir = strings.TrimSpace(outDir)
	if outDir == "" {
		return Manifest{}, errors.New("snapshot: out_dir is required")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("snapshot: create out_dir: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if m.SchemaVersion == 0 {
		m.SchemaVersion = SchemaVersion
	}
	if strings.TrimSpace(m.ArchiveName) == "" {
		m.ArchiveName = DefaultArchiveName
	}
	if strings.TrimSpace(m.CreatedAt) == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	m.CollectionCounts = make(map[string]int)

	stageDir, err := os.MkdirTemp(outDir, ".treedb-export-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: create export stage dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	colsDir := filepath.Join(stageDir, "collections")
	if err := os.MkdirAll(colsDir, 0o755); err != nil {
		return Manifest{}, err
	}

	type colSpec struct {
		name      string
		col       *collections.Collection
		hasVector bool
	}
	specs := []colSpec{
		{name: store.ColSyncState, col: st.SyncState, hasVector: false},
		{name: store.ColRepoFilesMeta, col: st.RepoFilesMeta, hasVector: false},
		{name: store.ColRepoChunks, col: st.RepoChunks, hasVector: st.HasEmbedder()},
		{name: store.ColRepoSymbols, col: st.RepoSymbols, hasVector: false},
		{name: store.ColGHItems, col: st.GHItems, hasVector: st.HasEmbedder()},
		{name: store.ColGHComments, col: st.GHComments, hasVector: st.HasEmbedder()},
	}

	for _, sp := range specs {
		if sp.col == nil {
			continue
		}
		count, err := exportCollection(ctx, sp.col, sp.name, sp.hasVector, colsDir)
		if err != nil {
			return Manifest{}, fmt.Errorf("snapshot: export %s: %w", sp.name, err)
		}
		if count > 0 {
			m.CollectionCounts[sp.name] = count
		}
	}

	// Write a copy of manifest.json inside the archive (without archive_sha256/bytes).
	innerManifestBytes, err := jsoncodec.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := os.WriteFile(filepath.Join(stageDir, "manifest.json"), append(innerManifestBytes, '\n'), 0o644); err != nil {
		return Manifest{}, err
	}

	archivePath := filepath.Join(outDir, m.ArchiveName)
	tmpArchive := archivePath + ".tmp"
	f, err := os.Create(tmpArchive)
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: create archive: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpArchive)
		}
	}()

	hasher := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, hasher)}
	gz, err := gzip.NewWriterLevel(cw, gzip.DefaultCompression)
	if err != nil {
		_ = f.Close()
		return Manifest{}, fmt.Errorf("snapshot: gzip init: %w", err)
	}
	tw := tar.NewWriter(gz)

	walkErr := filepath.Walk(stageDir, func(p string, fi os.FileInfo, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(stageDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || rel == "" {
			return nil
		}
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			return nil
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		if fi.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, src)
		closeErr := src.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = f.Close()
		return Manifest{}, fmt.Errorf("snapshot: tar export: %w", walkErr)
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		return Manifest{}, err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return Manifest{}, err
	}
	if err := f.Close(); err != nil {
		return Manifest{}, err
	}
	if err := os.Rename(tmpArchive, archivePath); err != nil {
		return Manifest{}, err
	}
	cleanupTmp = false

	m.ArchiveSHA256 = hex.EncodeToString(hasher.Sum(nil))
	m.ArchiveBytes = cw.n

	manifestBytes, err := jsoncodec.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := os.WriteFile(filepath.Join(outDir, ManifestFileName), append(manifestBytes, '\n'), 0o644); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func exportCollection(ctx context.Context, col *collections.Collection, name string, extractVector bool, colsDir string) (int, error) {
	jsonlPath := filepath.Join(colsDir, name+".jsonl")
	vecPath := filepath.Join(colsDir, name+".f32")

	var jf *os.File
	var jw *bufio.Writer
	var vf *os.File
	var vw *bufio.Writer
	wroteAnyVec := false
	count := 0

	defer func() {
		if jw != nil {
			_ = jw.Flush()
		}
		if jf != nil {
			_ = jf.Close()
		}
		if vw != nil {
			_ = vw.Flush()
		}
		if vf != nil {
			_ = vf.Close()
		}
	}()

	reader, err := doccodec.NewReader(col)
	if err != nil {
		return 0, err
	}
	defer reader.Close()

	var afterID []byte
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var lastID []byte
		more, err := col.ScanDocumentsAfterFunc(afterID, 256, func(rec collections.DocumentRecord) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			lastID = append(lastID[:0], rec.ID...)
			raw := rec.Document
			if extractVector {
				// Use Get to guarantee ColumnStore vector reconstruction when needed.
				if full, gErr := col.Get(rec.ID); gErr == nil && len(full) > 0 {
					raw = full
				}
			}
			if len(raw) == 0 {
				return true, nil
			}
			jsonDoc, mErr := reader.JSON(raw)
			if mErr != nil {
				return false, mErr
			}
			raw = jsonDoc
			if jf == nil {
				var oErr error
				jf, oErr = os.Create(jsonlPath)
				if oErr != nil {
					return false, oErr
				}
				jw = bufio.NewWriterSize(jf, 256<<10)
			}

			docOut := raw
			var vec []float32
			if extractVector {
				stripped, extracted, ok := splitEmbeddingFromJSON(raw)
				if ok {
					docOut = stripped
					vec = extracted
					wroteAnyVec = true
				}
				if vf == nil {
					var oErr error
					vf, oErr = os.Create(vecPath)
					if oErr != nil {
						return false, oErr
					}
					vw = bufio.NewWriterSize(vf, 256<<10)
				}
				if err := writeVectorRecord(vw, vec); err != nil {
					return false, err
				}
			}

			row := exportedRow{
				ID:  string(rec.ID),
				Doc: jsoncodec.RawMessage(docOut),
			}
			line, err := jsoncodec.Marshal(row)
			if err != nil {
				return false, err
			}
			if _, err := jw.Write(line); err != nil {
				return false, err
			}
			if err := jw.WriteByte('\n'); err != nil {
				return false, err
			}
			count++
			return true, nil
		})
		if err != nil {
			return 0, err
		}
		if !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}

	if jw != nil {
		if err := jw.Flush(); err != nil {
			return 0, err
		}
	}
	if vw != nil {
		if err := vw.Flush(); err != nil {
			return 0, err
		}
	}
	if !wroteAnyVec && vf != nil {
		_ = vf.Close()
		vf = nil
		vw = nil
		_ = os.Remove(vecPath)
	}
	return count, nil
}

func splitEmbeddingFromJSON(raw []byte) ([]byte, []float32, bool) {
	if !bytes.Contains(raw, []byte(`"embedding"`)) {
		return raw, nil, false
	}
	obj, err := jsoncodec.DecodeRawMap(raw)
	if err != nil {
		return raw, nil, false
	}
	embRaw, ok := obj["embedding"]
	if !ok || len(embRaw) == 0 || string(embRaw) == "null" {
		return raw, nil, false
	}
	vec, err := jsoncodec.DecodeFloat32Slice(embRaw)
	if err != nil || len(vec) == 0 {
		return raw, nil, false
	}
	delete(obj, "embedding")
	stripped, err := jsoncodec.Marshal(obj)
	if err != nil {
		return raw, nil, false
	}
	return stripped, vec, true
}

func writeVectorRecord(w io.Writer, vec []float32) error {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(vec)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(vec) == 0 {
		return nil
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	_, err := w.Write(buf)
	return err
}

func readVectorRecord(r io.Reader) ([]float32, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(hdr[:]))
	if n == 0 {
		return nil, nil
	}
	if n > 65536 {
		return nil, fmt.Errorf("snapshot: vector dims %d exceeds limit", n)
	}
	buf := make([]byte, n*4)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	vec := make([]float32, n)
	for i := 0; i < n; i++ {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return vec, nil
}

// ImportStore verifies archivePath's SHA-256 (when expectedSHA256 != ""), validates tar entry
// safety, opens a fresh local TreeDB Store at cfg.DataDir, imports all exported collections
// and precomputed float32 vectors (zero embedder calls needed), seals text/vector indexes via
// Maintain, and closes the Store cleanly.
func ImportStore(ctx context.Context, archivePath, expectedSHA256 string, cfg config.Config) (Manifest, error) {
	archivePath = strings.TrimSpace(archivePath)
	if archivePath == "" {
		return Manifest{}, errors.New("snapshot: archivePath is required")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Manifest{}, errors.New("snapshot: cfg.DataDir is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if want := strings.ToLower(strings.TrimSpace(expectedSHA256)); want != "" {
		got, err := fileSHA256(archivePath)
		if err != nil {
			return Manifest{}, fmt.Errorf("snapshot: hash archive: %w", err)
		}
		if got != want {
			return Manifest{}, fmt.Errorf("snapshot: archive sha256 mismatch: got %s want %s", got, want)
		}
	}

	stageDir, err := os.MkdirTemp("", "treedb-import-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: create import stage dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	if err := extractTarGzSafe(archivePath, stageDir); err != nil {
		return Manifest{}, err
	}

	var m Manifest
	manifestRaw, err := os.ReadFile(filepath.Join(stageDir, "manifest.json"))
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: read archive manifest.json: %w", err)
	}
	if err := decodeManifestJSON(manifestRaw, &m); err != nil {
		return Manifest{}, fmt.Errorf("snapshot: decode archive manifest.json: %w", err)
	}

	// Open fresh local TreeDB store on clean local inodes.
	st, err := store.Open(cfg, false)
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: open destination store: %w", err)
	}
	defer st.Close()

	colsDir := filepath.Join(stageDir, "collections")
	type importSpec struct {
		name      string
		col       *collections.Collection
		useVector bool
	}
	specs := []importSpec{
		{name: store.ColRepoFilesMeta, col: st.RepoFilesMeta, useVector: false},
		{name: store.ColRepoChunks, col: st.RepoChunks, useVector: st.HasEmbedder()},
		{name: store.ColRepoSymbols, col: st.RepoSymbols, useVector: false},
		{name: store.ColGHItems, col: st.GHItems, useVector: st.HasEmbedder()},
		{name: store.ColGHComments, col: st.GHComments, useVector: st.HasEmbedder()},
		{name: store.ColSyncState, col: st.SyncState, useVector: false},
	}

	for _, sp := range specs {
		if sp.col == nil {
			continue
		}
		jsonlPath := filepath.Join(colsDir, sp.name+".jsonl")
		if _, err := os.Stat(jsonlPath); os.IsNotExist(err) {
			continue
		}
		vecPath := filepath.Join(colsDir, sp.name+".f32")
		if err := importCollection(ctx, st, sp.col, jsonlPath, vecPath, sp.useVector); err != nil {
			return Manifest{}, fmt.Errorf("snapshot: import %s: %w", sp.name, err)
		}
	}

	if _, err := st.Maintain(ctx, true, true); err != nil {
		return Manifest{}, fmt.Errorf("snapshot: maintain imported store: %w", err)
	}
	if err := st.Close(); err != nil {
		return Manifest{}, fmt.Errorf("snapshot: close imported store: %w", err)
	}
	return m, nil
}

func importCollection(ctx context.Context, st *store.Store, col *collections.Collection, jsonlPath, vecPath string, useVector bool) error {
	jf, err := os.Open(jsonlPath)
	if err != nil {
		return err
	}
	defer jf.Close()

	var vf *os.File
	var vr *bufio.Reader
	if useVector {
		if f, err := os.Open(vecPath); err == nil {
			vf = f
			vr = bufio.NewReaderSize(f, 256<<10)
			defer vf.Close()
		}
	}

	scanner := bufio.NewScanner(jf)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)

	const batchSize = 256
	ids := make([][]byte, 0, batchSize)
	docs := make([][]byte, 0, batchSize)
	vecs := make([][]float32, 0, batchSize)

	flush := func() error {
		if len(ids) == 0 {
			return nil
		}
		var err error
		if useVector {
			if vr != nil && len(vecs) == len(ids) {
				err = st.InsertBatchWithVectors(col, ids, docs, vecs)
			} else {
				err = st.InsertBatchWithVectors(col, ids, docs, nil)
			}
		} else {
			_, err = doccodec.InsertBatchJSON(col, ids, docs)
		}
		ids = ids[:0]
		docs = docs[:0]
		vecs = vecs[:0]
		return err
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var row exportedRow
		if err := decodeExportedRowJSON(line, &row); err != nil {
			return fmt.Errorf("decode row: %w", err)
		}
		ids = append(ids, []byte(row.ID))
		docs = append(docs, append([]byte(nil), row.Doc...))
		if vr != nil {
			v, err := readVectorRecord(vr)
			if err != nil {
				return fmt.Errorf("read vector for %q: %w", row.ID, err)
			}
			vecs = append(vecs, v)
		}
		if len(ids) >= batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flush()
}

func extractTarGzSafe(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("snapshot: open archive: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("snapshot: open gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	destClean := filepath.Clean(destDir)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("snapshot: read tar header: %w", err)
		}
		cleanName := filepath.Clean(filepath.FromSlash(hdr.Name))
		if cleanName == "." || cleanName == "" {
			continue
		}
		if filepath.IsAbs(cleanName) || strings.HasPrefix(cleanName, "..") || strings.Contains(cleanName, string(filepath.Separator)+"..") {
			return fmt.Errorf("snapshot: unsafe archive entry path %q", hdr.Name)
		}
		target := filepath.Join(destClean, cleanName)
		if target != destClean && !strings.HasPrefix(target, destClean+string(filepath.Separator)) {
			return fmt.Errorf("snapshot: archive entry %q escapes destination", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o755|0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("snapshot: archive contains forbidden link entry %q", hdr.Name)
		}
	}
	return nil
}

// PullOptions configures downloading, verifying, and hydrating a published TreeDB snapshot
// from a GitHub Release into a fresh local TreeDB Store.
type PullOptions struct {
	GitHubRepo               string
	Tag                      string // defaults to DefaultReleaseTag ("treedb-index-latest")
	DestDataDir              string
	StoreConfig              config.Config
	Token                    string // optional GITHUB_TOKEN / GH_TOKEN
	ExpectedEmbedFingerprint string                  // if non-empty and !AllowFingerprintMismatch, must exactly match manifest.EmbedFingerprint
	ExpectedEmbedding        *config.EmbeddingConfig // optional config-derived expectation (accepts compatible legacy v1 fingerprints when ExpectedEmbedFingerprint is empty)
	AllowFingerprintMismatch bool
	APIBaseURL               string       // defaults to "https://api.github.com"
	HTTPClient               *http.Client // optional custom HTTP client
}

// PullResult summarizes a hydrated snapshot download.
type PullResult struct {
	Manifest     Manifest `json:"manifest"`
	DestDataDir  string   `json:"dest_data_dir"`
	ArchiveBytes int64    `json:"archive_bytes"`
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		URL                string `json:"url"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// PullFromGitHubRelease fetches treedb-snapshot-manifest.json and the referenced archive
// from the GitHub Release tagged opts.Tag, validates SHA-256 and optional embedding fingerprint,
// and imports the portable logical snapshot into opts.StoreConfig / opts.DestDataDir.
func PullFromGitHubRelease(ctx context.Context, opts PullOptions) (PullResult, error) {
	repo := strings.TrimSpace(opts.GitHubRepo)
	if repo == "" || !strings.Contains(repo, "/") {
		return PullResult{}, fmt.Errorf("snapshot: invalid github_repo %q", opts.GitHubRepo)
	}
	storeCfg := opts.StoreConfig
	if strings.TrimSpace(storeCfg.DataDir) == "" {
		storeCfg.DataDir = strings.TrimSpace(opts.DestDataDir)
	}
	if strings.TrimSpace(storeCfg.DataDir) == "" {
		return PullResult{}, errors.New("snapshot: dest_data_dir is required")
	}
	if strings.TrimSpace(storeCfg.GitHubRepo) == "" {
		storeCfg.GitHubRepo = repo
	}
	tag := strings.TrimSpace(opts.Tag)
	if tag == "" {
		tag = DefaultReleaseTag
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
		if token == "" {
			token = strings.TrimSpace(os.Getenv("GH_TOKEN"))
		}
	}

	relURL := fmt.Sprintf("%s/repos/%s/releases/tags/%s", apiBase, repo, tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relURL, nil)
	if err != nil {
		return PullResult{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return PullResult{}, fmt.Errorf("snapshot: fetch release metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return PullResult{}, fmt.Errorf("%w: release %s/%s", ErrSnapshotNotFound, repo, tag)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return PullResult{}, fmt.Errorf("snapshot: github release API status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	relBody, err := jsoncodec.ReadAllAndTrim(resp.Body, 4<<20)
	if err != nil {
		return PullResult{}, fmt.Errorf("snapshot: read release JSON: %w", err)
	}
	var rel ghRelease
	if err := decodeGHReleaseJSON(relBody, &rel); err != nil {
		return PullResult{}, fmt.Errorf("snapshot: decode release JSON: %w", err)
	}

	assetURL := func(name string) string {
		for _, a := range rel.Assets {
			if a.Name == name {
				if token != "" && a.URL != "" {
					return a.URL
				}
				if a.BrowserDownloadURL != "" {
					return a.BrowserDownloadURL
				}
				return a.URL
			}
		}
		return ""
	}

	manifestURL := assetURL(ManifestFileName)
	if manifestURL == "" {
		return PullResult{}, fmt.Errorf("%w: asset %s missing from release %s", ErrSnapshotNotFound, ManifestFileName, tag)
	}
	manifestRaw, err := downloadBytes(ctx, client, manifestURL, token)
	if err != nil {
		return PullResult{}, fmt.Errorf("snapshot: download manifest: %w", err)
	}
	var m Manifest
	if err := decodeManifestJSON(manifestRaw, &m); err != nil {
		return PullResult{}, fmt.Errorf("snapshot: parse manifest: %w", err)
	}
	if !opts.AllowFingerprintMismatch {
		gotFP := strings.TrimSpace(m.EmbedFingerprint)
		if wantFP := strings.TrimSpace(opts.ExpectedEmbedFingerprint); wantFP != "" {
			if gotFP != wantFP {
				return PullResult{}, fmt.Errorf("%w: snapshot has %q, expected %q", ErrFingerprintMismatch, m.EmbedFingerprint, wantFP)
			}
		} else if opts.ExpectedEmbedding != nil && opts.ExpectedEmbedding.Enabled() {
			if !opts.ExpectedEmbedding.MatchesFingerprint(gotFP) {
				return PullResult{}, fmt.Errorf("%w: snapshot has %q, expected %q", ErrFingerprintMismatch, m.EmbedFingerprint, opts.ExpectedEmbedding.Fingerprint())
			}
		}
	}

	archiveName := strings.TrimSpace(m.ArchiveName)
	if archiveName == "" {
		archiveName = DefaultArchiveName
	}
	archiveURL := assetURL(archiveName)
	if archiveURL == "" {
		return PullResult{}, fmt.Errorf("%w: archive asset %s missing from release %s", ErrSnapshotNotFound, archiveName, tag)
	}

	tmpDir, err := os.MkdirTemp("", "treedb-pull-*")
	if err != nil {
		return PullResult{}, err
	}
	defer os.RemoveAll(tmpDir)
	tmpArchive := filepath.Join(tmpDir, archiveName)
	nBytes, err := downloadToFile(ctx, client, archiveURL, token, tmpArchive)
	if err != nil {
		return PullResult{}, fmt.Errorf("snapshot: download archive: %w", err)
	}

	if _, err := ImportStore(ctx, tmpArchive, m.ArchiveSHA256, storeCfg); err != nil {
		return PullResult{}, err
	}
	return PullResult{
		Manifest:     m,
		DestDataDir:  storeCfg.DataDir,
		ArchiveBytes: nBytes,
	}, nil
}

func downloadBytes(ctx context.Context, client *http.Client, url, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func downloadToFile(ctx context.Context, client *http.Client, url, token, dst string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	f, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return n, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func decodeManifestJSON(raw []byte, m *Manifest) error {
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "schema_version":
			m.SchemaVersion, err = jsoncodec.Int(val, dt)
		case "github_repo":
			m.GitHubRepo, err = jsoncodec.String(val, dt, &scratch)
		case "indexed_sha":
			m.IndexedSHA, err = jsoncodec.String(val, dt, &scratch)
		case "base_branch":
			m.BaseBranch, err = jsoncodec.String(val, dt, &scratch)
		case "files_indexed":
			m.FilesIndexed, err = jsoncodec.Int(val, dt)
		case "chunks_indexed":
			m.ChunksIndexed, err = jsoncodec.Int(val, dt)
		case "symbols_indexed":
			m.SymbolsIndexed, err = jsoncodec.Int(val, dt)
		case "collection_counts":
			m.CollectionCounts, err = jsoncodec.IntMap(val, dt)
		case "embed_preset":
			m.EmbedPreset, err = jsoncodec.String(val, dt, &scratch)
		case "embed_provider":
			m.EmbedProvider, err = jsoncodec.String(val, dt, &scratch)
		case "embed_model":
			m.EmbedModel, err = jsoncodec.String(val, dt, &scratch)
		case "embed_dims":
			m.EmbedDims, err = jsoncodec.Int(val, dt)
		case "embed_fingerprint":
			m.EmbedFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "archive_name":
			m.ArchiveName, err = jsoncodec.String(val, dt, &scratch)
		case "archive_sha256":
			m.ArchiveSHA256, err = jsoncodec.String(val, dt, &scratch)
		case "archive_bytes":
			m.ArchiveBytes, err = jsoncodec.Int64(val, dt)
		case "created_at":
			m.CreatedAt, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeExportedRowJSON(raw []byte, row *exportedRow) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			row.ID, err = jsoncodec.String(val, dt, &scratch)
		case "doc":
			row.Doc = jsoncodec.RawValue(val, dt)
		}
		return err
	})
}

func decodeGHReleaseJSON(raw []byte, rel *ghRelease) error {
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "tag_name":
			rel.TagName, err = jsoncodec.String(val, dt, &scratch)
		case "assets":
			if dt == jsonparser.Null {
				rel.Assets = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected assets array, got %s", dt)
			}
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected asset object, got %s", elemType)
				}
				var a struct {
					Name               string `json:"name"`
					URL                string `json:"url"`
					BrowserDownloadURL string `json:"browser_download_url"`
				}
				if aErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "name":
						a.Name, fErr = jsoncodec.String(v, vdt, &scratch)
					case "url":
						a.URL, fErr = jsoncodec.String(v, vdt, &scratch)
					case "browser_download_url":
						a.BrowserDownloadURL, fErr = jsoncodec.String(v, vdt, &scratch)
					}
					return fErr
				}); aErr != nil {
					return aErr
				}
				rel.Assets = append(rel.Assets, a)
				return nil
			})
		}
		return err
	})
}
