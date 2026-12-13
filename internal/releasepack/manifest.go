package releasepack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// FormatVersion is the physical release-pack wire format version.
	FormatVersion = 1
	// PackKindPhysical identifies a physical TreeDB release pack.
	PackKindPhysical = "physical_treedb"
	// ManifestFileName is the outer and embedded manifest filename.
	ManifestFileName = "treedb-index-manifest.json"
	// ChecksumFileName is the standard SHA-256 sidecar checksum filename.
	ChecksumFileName = "treedb-index.sha256"

	// DefaultMaxUnpackedBytes caps total decompressed bytes during extraction (8 GiB).
	DefaultMaxUnpackedBytes int64 = 8 << 30

	maxManifestReadBytes int64 = 32 << 20
	maxChecksumReadBytes int64 = 64 << 10
)

// FileEntry describes one durable file inside the packed treedb/ directory.
type FileEntry struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// RemoteSegmentEntry describes one individually addressable leaf_vlog or
// value_vlog segment asset published alongside the index-only archive for HTTP
// Range reads.
type RemoteSegmentEntry struct {
	Path      string `json:"path"`
	AssetName string `json:"asset_name"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}

// IsRemoteValueLogPath reports whether archivePath (e.g.
// "treedb/leaf_vlog/value-l255-000001.log" or
// "treedb/value_vlog/value-l0-000001.log") is an immutable value-log or
// leaf-log segment eligible for on-demand HTTP Range fetching.
func IsRemoteValueLogPath(archivePath string) bool {
	p := strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(archivePath), "\\", "/")), "./")
	if !strings.HasSuffix(p, ".log") {
		return false
	}
	return strings.HasPrefix(p, "treedb/leaf_vlog/") || strings.HasPrefix(p, "treedb/value_vlog/")
}

// IsRemoteColumnAssetPath reports whether archivePath (e.g.
// "treedb/column_assets/<ns>/assets/segments/segment-000001.tca") is an
// immutable typed-column or vector-graph asset file eligible for on-demand
// HTTP Range fetching.
func IsRemoteColumnAssetPath(archivePath string) bool {
	p := strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(archivePath), "\\", "/")), "./")
	return strings.HasPrefix(p, "treedb/column_assets/") && len(p) > len("treedb/column_assets/")
}

// IsRemoteRangePath reports whether archivePath is eligible for on-demand HTTP
// Range fetching (value-log/leaf-log segments or column_assets/ files).
func IsRemoteRangePath(archivePath string) bool {
	return IsRemoteValueLogPath(archivePath) || IsRemoteColumnAssetPath(archivePath)
}

// Manifest describes a portable, SHA-256-verified physical TreeDB release pack.
type Manifest struct {
	FormatVersion            int                  `json:"format_version"`
	PackKind                 string               `json:"pack_kind"`
	SchemaVersion            int                  `json:"schema_version"`
	TreeDBRepoMCPVersion     string               `json:"treedb_repo_mcp_version,omitempty"`
	GoMapModuleVersion       string               `json:"gomap_module_version,omitempty"`
	Repo                     string               `json:"repo,omitempty"`
	SourceKind               string               `json:"source_kind,omitempty"`
	GitRef                   string               `json:"git_ref,omitempty"`
	Tag                      string               `json:"tag,omitempty"`
	IndexedSHA               string               `json:"indexed_sha,omitempty"`
	BuiltAt                  string               `json:"built_at"`
	DurabilityProfile        string               `json:"durability_profile,omitempty"`
	WALExcluded              bool                 `json:"wal_excluded"`
	IndexOuterLeavesInVLog   bool                 `json:"index_outer_leaves_in_vlog"`
	FilesIndexed             int                  `json:"files_indexed,omitempty"`
	ChunksIndexed            int                  `json:"chunks_indexed,omitempty"`
	SymbolsIndexed           int                  `json:"symbols_indexed,omitempty"`
	EmbedPreset              string               `json:"embed_preset,omitempty"`
	EmbedProvider            string               `json:"embed_provider,omitempty"`
	EmbedModel               string               `json:"embed_model,omitempty"`
	EmbedDims                int                  `json:"embed_dims,omitempty"`
	EmbedFingerprint         string               `json:"embed_fingerprint,omitempty"`
	TextAnalyzer             string               `json:"text_analyzer,omitempty"`
	TextAnalyzerFingerprint  string               `json:"text_analyzer_fingerprint,omitempty"`
	ArchiveName              string               `json:"archive_name"`
	ArchiveSHA256            string               `json:"archive_sha256,omitempty"`
	ArchiveBytes             int64                `json:"archive_bytes,omitempty"`
	RemoteIndexArchiveName   string               `json:"remote_index_archive_name,omitempty"`
	RemoteIndexArchiveSHA256 string               `json:"remote_index_archive_sha256,omitempty"`
	RemoteIndexArchiveBytes  int64                `json:"remote_index_archive_bytes,omitempty"`
	RemoteSegments           []RemoteSegmentEntry `json:"remote_segments,omitempty"`
	UnpackedBytes            int64                `json:"unpacked_bytes"`
	Files                    []FileEntry          `json:"files"`
}

// ArchiveNameForSHA returns the deterministic SHA-versioned archive basename:
// treedb-index-<shortsha>.tar.zst where <shortsha> is the first 12 lowercase
// hex characters of indexedSHA, or treedb-index-snapshot.tar.zst when indexedSHA
// is empty. Non-empty strings containing non-hex characters are rejected.
func ArchiveNameForSHA(indexedSHA string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(indexedSHA))
	if s == "" {
		return "treedb-index-snapshot.tar.zst", nil
	}
	if !isLowerHex(s) {
		return "", fmt.Errorf("releasepack: invalid non-hex indexed_sha %q", indexedSHA)
	}
	if len(s) > 12 {
		s = s[:12]
	}
	name := fmt.Sprintf("treedb-index-%s.tar.zst", s)
	if err := ValidateArchiveBaseName(name); err != nil {
		return "", err
	}
	return name, nil
}

// ArchiveNameForSHAWithSuffix returns the SHA-versioned archive basename with
// an optional generation suffix (e.g. CI run ID + attempt) inserted before
// ".tar.zst" so reruns at the same commit SHA produce distinct immutable assets
// without overwriting assets referenced by an already-published manifest.
func ArchiveNameForSHAWithSuffix(indexedSHA, suffix string) (string, error) {
	base, err := ArchiveNameForSHA(indexedSHA)
	if err != nil {
		return "", err
	}
	suf := strings.ToLower(strings.TrimSpace(suffix))
	if suf == "" {
		return base, nil
	}
	if len(suf) > 64 {
		return "", fmt.Errorf("releasepack: archive suffix %q exceeds 64 chars", suffix)
	}
	for i := 0; i < len(suf); i++ {
		c := suf[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || (c == '.' && i > 0)
		if !ok {
			return "", fmt.Errorf("releasepack: invalid archive suffix %q", suffix)
		}
	}
	name := strings.TrimSuffix(base, ".tar.zst") + "-" + suf + ".tar.zst"
	if err := ValidateArchiveBaseName(name); err != nil {
		return "", err
	}
	return name, nil
}

// ValidateArchiveBaseName validates that name is a single safe filename with no
// directory separators, traversal sequences, drive prefixes, control characters,
// or NUL bytes before joining with any directory path.
func ValidateArchiveBaseName(name string) error {
	if name == "" {
		return errors.New("releasepack: archive name is empty")
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("releasepack: archive name %q must not have leading or trailing whitespace", name)
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return fmt.Errorf("releasepack: unsafe archive name %q", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == 0 || c == '/' || c == '\\' || c == ':' || c < 0x20 || c == 0x7f {
			return fmt.Errorf("releasepack: unsafe character in archive name %q", name)
		}
	}
	if filepath.Base(name) != name || path.Base(name) != name {
		return fmt.Errorf("releasepack: archive name %q is not a base name", name)
	}
	return nil
}

// EncodeManifestJSON encodes m as indented JSON with a trailing newline using
// the repository's mandatory jsoncodec encoder.
func EncodeManifestJSON(m Manifest) ([]byte, error) {
	if m.Files == nil {
		m.Files = []FileEntry{}
	}
	raw, err := jsoncodec.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("releasepack: encode manifest: %w", err)
	}
	return append(raw, '\n'), nil
}

// ParseManifestJSON strictly validates RFC 8259 syntax and decodes a release-pack
// Manifest JSON object using github.com/buger/jsonparser via internal/jsoncodec.
func ParseManifestJSON(raw []byte) (Manifest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Manifest{}, errors.New("releasepack: empty manifest JSON")
	}
	if trimmed[0] != '{' {
		return Manifest{}, errors.New("releasepack: manifest JSON must be an object")
	}
	var m Manifest
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "format_version":
			m.FormatVersion, fErr = jsoncodec.Int(val, dt)
		case "pack_kind":
			m.PackKind, fErr = jsoncodec.String(val, dt, &scratch)
		case "schema_version":
			m.SchemaVersion, fErr = jsoncodec.Int(val, dt)
		case "treedb_repo_mcp_version":
			m.TreeDBRepoMCPVersion, fErr = jsoncodec.String(val, dt, &scratch)
		case "gomap_module_version":
			m.GoMapModuleVersion, fErr = jsoncodec.String(val, dt, &scratch)
		case "repo":
			m.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "source_kind":
			m.SourceKind, fErr = jsoncodec.String(val, dt, &scratch)
		case "git_ref":
			m.GitRef, fErr = jsoncodec.String(val, dt, &scratch)
		case "tag":
			m.Tag, fErr = jsoncodec.String(val, dt, &scratch)
		case "indexed_sha":
			m.IndexedSHA, fErr = jsoncodec.String(val, dt, &scratch)
		case "built_at":
			m.BuiltAt, fErr = jsoncodec.String(val, dt, &scratch)
		case "durability_profile":
			m.DurabilityProfile, fErr = jsoncodec.String(val, dt, &scratch)
		case "wal_excluded":
			m.WALExcluded, fErr = jsoncodec.Bool(val, dt)
		case "index_outer_leaves_in_vlog":
			m.IndexOuterLeavesInVLog, fErr = jsoncodec.Bool(val, dt)
		case "files_indexed":
			m.FilesIndexed, fErr = jsoncodec.Int(val, dt)
		case "chunks_indexed":
			m.ChunksIndexed, fErr = jsoncodec.Int(val, dt)
		case "symbols_indexed":
			m.SymbolsIndexed, fErr = jsoncodec.Int(val, dt)
		case "embed_preset":
			m.EmbedPreset, fErr = jsoncodec.String(val, dt, &scratch)
		case "embed_provider":
			m.EmbedProvider, fErr = jsoncodec.String(val, dt, &scratch)
		case "embed_model":
			m.EmbedModel, fErr = jsoncodec.String(val, dt, &scratch)
		case "embed_dims":
			m.EmbedDims, fErr = jsoncodec.Int(val, dt)
		case "embed_fingerprint":
			m.EmbedFingerprint, fErr = jsoncodec.String(val, dt, &scratch)
		case "text_analyzer":
			m.TextAnalyzer, fErr = jsoncodec.String(val, dt, &scratch)
		case "text_analyzer_fingerprint":
			m.TextAnalyzerFingerprint, fErr = jsoncodec.String(val, dt, &scratch)
		case "archive_name":
			m.ArchiveName, fErr = jsoncodec.String(val, dt, &scratch)
		case "archive_sha256":
			m.ArchiveSHA256, fErr = jsoncodec.String(val, dt, &scratch)
		case "archive_bytes":
			m.ArchiveBytes, fErr = jsoncodec.Int64(val, dt)
		case "remote_index_archive_name":
			m.RemoteIndexArchiveName, fErr = jsoncodec.String(val, dt, &scratch)
		case "remote_index_archive_sha256":
			m.RemoteIndexArchiveSHA256, fErr = jsoncodec.String(val, dt, &scratch)
		case "remote_index_archive_bytes":
			m.RemoteIndexArchiveBytes, fErr = jsoncodec.Int64(val, dt)
		case "remote_segments":
			if dt == jsonparser.Null {
				m.RemoteSegments = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("releasepack: expected remote_segments array, got %s", dt)
			}
			segs := make([]RemoteSegmentEntry, 0)
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("releasepack: expected remote segment object, got %s", elemType)
				}
				var se RemoteSegmentEntry
				if eErr := jsoncodec.DecodeObject(elem, func(ek, ev []byte, edt jsonparser.ValueType) error {
					var innerErr error
					switch string(ek) {
					case "path":
						se.Path, innerErr = jsoncodec.String(ev, edt, &scratch)
					case "asset_name":
						se.AssetName, innerErr = jsoncodec.String(ev, edt, &scratch)
					case "bytes":
						se.Bytes, innerErr = jsoncodec.Int64(ev, edt)
					case "sha256":
						se.SHA256, innerErr = jsoncodec.String(ev, edt, &scratch)
					}
					return innerErr
				}); eErr != nil {
					return eErr
				}
				segs = append(segs, se)
				return nil
			})
			if fErr == nil {
				m.RemoteSegments = segs
			}
		case "unpacked_bytes":
			m.UnpackedBytes, fErr = jsoncodec.Int64(val, dt)
		case "files":
			if dt == jsonparser.Null {
				m.Files = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("releasepack: expected files array, got %s", dt)
			}
			entries := make([]FileEntry, 0)
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("releasepack: expected file entry object, got %s", elemType)
				}
				var fe FileEntry
				if eErr := jsoncodec.DecodeObject(elem, func(ek, ev []byte, edt jsonparser.ValueType) error {
					var innerErr error
					switch string(ek) {
					case "path":
						fe.Path, innerErr = jsoncodec.String(ev, edt, &scratch)
					case "bytes":
						fe.Bytes, innerErr = jsoncodec.Int64(ev, edt)
					case "sha256":
						fe.SHA256, innerErr = jsoncodec.String(ev, edt, &scratch)
					}
					return innerErr
				}); eErr != nil {
					return eErr
				}
				entries = append(entries, fe)
				return nil
			})
			if fErr == nil {
				m.Files = entries
			}
		}
		return fErr
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("releasepack: decode manifest: %w", err)
	}
	return m, nil
}

// ReadManifestFile reads and strictly parses a treedb-index-manifest.json file.
func ReadManifestFile(manifestPath string) (Manifest, error) {
	f, err := os.Open(manifestPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("releasepack: open manifest %q: %w", manifestPath, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxManifestReadBytes+1))
	if err != nil {
		return Manifest{}, fmt.Errorf("releasepack: read manifest %q: %w", manifestPath, err)
	}
	if int64(len(raw)) > maxManifestReadBytes {
		return Manifest{}, fmt.Errorf("releasepack: manifest %q exceeds %d bytes limit", manifestPath, maxManifestReadBytes)
	}
	return ParseManifestJSON(raw)
}

// FormatChecksumLine formats the standard sha256sum sidecar line "<sha256>  <archive_name>\n".
func FormatChecksumLine(sha256Hex, archiveName string) string {
	return fmt.Sprintf("%s  %s\n", strings.ToLower(strings.TrimSpace(sha256Hex)), archiveName)
}

// ParseChecksumFile parses a single-entry SHA-256 checksum file ("<sha256>  <archive_name>\n"),
// preserving any internal spaces inside archive_name while rejecting unsafe basenames.
func ParseChecksumFile(raw []byte) (sha256Hex string, archiveName string, err error) {
	var line string
	for _, rawLine := range strings.Split(string(raw), "\n") {
		rawLine = strings.TrimSuffix(rawLine, "\r")
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		if line != "" {
			return "", "", errors.New("releasepack: checksum file contains multiple entries")
		}
		line = rawLine
	}
	if line == "" {
		return "", "", errors.New("releasepack: checksum file is empty")
	}
	if len(line) <= 65 {
		return "", "", fmt.Errorf("releasepack: malformed checksum line %q", line)
	}
	sum := strings.ToLower(line[:64])
	if !isLowerHex(sum) {
		return "", "", fmt.Errorf("releasepack: invalid sha256 digest %q in checksum file", line[:64])
	}
	rest := line[64:]
	var name string
	switch {
	case strings.HasPrefix(rest, "  "):
		name = rest[2:]
	case strings.HasPrefix(rest, " *"):
		name = rest[2:]
	case strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t"):
		name = rest[1:]
	default:
		return "", "", fmt.Errorf("releasepack: malformed checksum separator in %q", line)
	}
	if err := ValidateArchiveBaseName(name); err != nil {
		return "", "", fmt.Errorf("releasepack: invalid archive name in checksum file: %w", err)
	}
	return sum, name, nil
}

// VerifyChecksumFile reads checksumPath and verifies that its recorded archive
// filename and SHA-256 digest match expectedArchiveName and expectedSHA256.
func VerifyChecksumFile(checksumPath, expectedArchiveName, expectedSHA256 string) error {
	f, err := os.Open(checksumPath)
	if err != nil {
		return fmt.Errorf("releasepack: open checksum file %q: %w", checksumPath, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxChecksumReadBytes+1))
	if err != nil {
		return fmt.Errorf("releasepack: read checksum file %q: %w", checksumPath, err)
	}
	if int64(len(raw)) > maxChecksumReadBytes {
		return fmt.Errorf("releasepack: checksum file %q exceeds size limit", checksumPath)
	}
	gotSHA, gotName, err := ParseChecksumFile(raw)
	if err != nil {
		return err
	}
	if expectedArchiveName != "" && gotName != expectedArchiveName {
		return fmt.Errorf("releasepack: checksum archive name mismatch: got %q want %q", gotName, expectedArchiveName)
	}
	if wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA256)); wantSHA != "" {
		if gotSHA != wantSHA {
			return fmt.Errorf("releasepack: checksum sha256 mismatch: got %s want %s", gotSHA, wantSHA)
		}
	}
	return nil
}

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isSHA256Hex(s string) bool {
	return len(s) == 64 && isLowerHex(strings.ToLower(s))
}

func isExcludedDBPath(relSlash string, isDir bool) bool {
	relSlash = strings.TrimSuffix(relSlash, "/")
	if relSlash == "" || relSlash == "." {
		return false
	}
	parts := strings.Split(relSlash, "/")
	for _, seg := range parts {
		if seg == "wal" {
			return true
		}
	}
	base := parts[len(parts)-1]
	if base == "LOCK" || base == "INIT.LOCK" {
		return true
	}
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".lock") {
		return true
	}
	_ = isDir
	return false
}
