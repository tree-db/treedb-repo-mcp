package releasepack_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snissn/compress/zstd"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/releasepack"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestTextAnalyzerManifestRoundTripAndDefaults(t *testing.T) {
	fp1 := store.TextAnalyzerFingerprint()
	fp2 := store.TextAnalyzerFingerprint()
	if fp1 == "" {
		t.Fatal("store.TextAnalyzerFingerprint() returned empty string")
	}
	if fp1 != fp2 {
		t.Fatalf("TextAnalyzerFingerprint not deterministic: %q != %q", fp1, fp2)
	}
	if !strings.HasPrefix(fp1, "code:stem=english:") {
		t.Fatalf("unexpected TextAnalyzerFingerprint format: %q", fp1)
	}

	// Fingerprint must be invariant to stopword order/case/duplicates and sensitive to changes.
	fpOrdered := store.TextAnalyzerFingerprintFor(collections.TextAnalyzerCode, &collections.TextAnalyzerOptions{
		Stemmer:   collections.TextStemmerEnglish,
		StopWords: []string{"the", "and", "of"},
	})
	fpShuffled := store.TextAnalyzerFingerprintFor(collections.TextAnalyzerCode, &collections.TextAnalyzerOptions{
		Stemmer:   collections.TextStemmerEnglish,
		StopWords: []string{"OF", "the", "and", "the"},
	})
	if fpOrdered != fpShuffled {
		t.Fatalf("fingerprint should normalize stopword order/case/dups: %q vs %q", fpOrdered, fpShuffled)
	}
	fpSimple := store.TextAnalyzerFingerprintFor(collections.TextAnalyzerSimple, store.TextAnalyzerOptions())
	if fpSimple == fp1 {
		t.Fatalf("simple vs code analyzer fingerprints must differ: both %q", fp1)
	}

	orig := releasepack.Manifest{
		FormatVersion:           releasepack.FormatVersion,
		PackKind:                releasepack.PackKindPhysical,
		SchemaVersion:           store.SchemaVersion,
		Repo:                    "snissn/treedb-repo-mcp",
		BuiltAt:                 "2026-04-02T12:00:00Z",
		WALExcluded:             true,
		TextAnalyzer:            string(store.TextAnalyzer),
		TextAnalyzerFingerprint: fp1,
		ArchiveName:             "treedb-index-0123456789ab.tar.zst",
		ArchiveSHA256:           strings.Repeat("a", 64),
		ArchiveBytes:            1234,
		UnpackedBytes:           5678,
		Files: []releasepack.FileEntry{
			{Path: "treedb/index.db", Bytes: 5678, SHA256: strings.Repeat("b", 64)},
		},
	}

	raw, err := releasepack.EncodeManifestJSON(orig)
	if err != nil {
		t.Fatalf("EncodeManifestJSON: %v", err)
	}

	var oracle releasepack.Manifest
	if err := json.Unmarshal(raw, &oracle); err != nil {
		t.Fatalf("stdlib json.Unmarshal oracle: %v", err)
	}
	if oracle.TextAnalyzer != orig.TextAnalyzer || oracle.TextAnalyzerFingerprint != orig.TextAnalyzerFingerprint {
		t.Fatalf("stdlib oracle mismatch: got (%q, %q) want (%q, %q)",
			oracle.TextAnalyzer, oracle.TextAnalyzerFingerprint, orig.TextAnalyzer, orig.TextAnalyzerFingerprint)
	}

	parsed, err := releasepack.ParseManifestJSON(raw)
	if err != nil {
		t.Fatalf("ParseManifestJSON: %v", err)
	}
	if parsed.TextAnalyzer != orig.TextAnalyzer || parsed.TextAnalyzerFingerprint != orig.TextAnalyzerFingerprint {
		t.Fatalf("ParseManifestJSON mismatch: got (%q, %q) want (%q, %q)",
			parsed.TextAnalyzer, parsed.TextAnalyzerFingerprint, orig.TextAnalyzer, orig.TextAnalyzerFingerprint)
	}

	// Verify PackPhysicalStore populates defaults when unset in PackOptions.
	ctx := context.Background()
	_, dataDir := seedCommandWALDurableStore(t, "abcdef0123456789abcdef0123456789abcdef01")
	outDir := filepath.Join(t.TempDir(), "pack")
	res, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     outDir,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: "abcdef0123456789abcdef0123456789abcdef01",
		BuiltAt:    time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	if res.Manifest.TextAnalyzer != string(store.TextAnalyzer) {
		t.Fatalf("expected default TextAnalyzer=%q, got %q", store.TextAnalyzer, res.Manifest.TextAnalyzer)
	}
	if res.Manifest.TextAnalyzerFingerprint != fp1 {
		t.Fatalf("expected default TextAnalyzerFingerprint=%q, got %q", fp1, res.Manifest.TextAnalyzerFingerprint)
	}
	if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: outDir}); err != nil {
		t.Fatalf("VerifyPack: %v", err)
	}
}

func TestTextAnalyzerManifestLegacyCompatAndParityRejection(t *testing.T) {
	ctx := context.Background()
	_, dataDir := seedCommandWALDurableStore(t, "1111222233334444555566667777888899990000")
	packDir := filepath.Join(t.TempDir(), "pack")
	res, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     packDir,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: "1111222233334444555566667777888899990000",
		BuiltAt:    time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	// 1. Parity mismatch rejection: mutate outer manifest text_analyzer.
	badAnalyzerDir := filepath.Join(t.TempDir(), "bad-analyzer")
	copyPackDir(t, packDir, badAnalyzerDir)
	badM := res.Manifest
	badM.TextAnalyzer = "simple"
	rawBad, err := releasepack.EncodeManifestJSON(badM)
	if err != nil {
		t.Fatalf("EncodeManifestJSON: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badAnalyzerDir, releasepack.ManifestFileName), rawBad, 0o644); err != nil {
		t.Fatalf("write bad outer manifest: %v", err)
	}
	if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: badAnalyzerDir}); err == nil || !strings.Contains(err.Error(), "text_analyzer") {
		t.Fatalf("expected text_analyzer parity mismatch error, got %v", err)
	}

	// 2. Parity mismatch rejection: mutate outer manifest text_analyzer_fingerprint.
	badFPDir := filepath.Join(t.TempDir(), "bad-fp")
	copyPackDir(t, packDir, badFPDir)
	badFPM := res.Manifest
	badFPM.TextAnalyzerFingerprint = "code:stem=english:sw=0:0000000000000000"
	rawBadFP, err := releasepack.EncodeManifestJSON(badFPM)
	if err != nil {
		t.Fatalf("EncodeManifestJSON: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badFPDir, releasepack.ManifestFileName), rawBadFP, 0o644); err != nil {
		t.Fatalf("write bad fp outer manifest: %v", err)
	}
	if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: badFPDir}); err == nil || !strings.Contains(err.Error(), "text_analyzer") {
		t.Fatalf("expected text_analyzer_fingerprint parity mismatch error, got %v", err)
	}

	// 3. Legacy backward compatibility: rebuild archive with embedded+outer manifests omitting both fields.
	legacyDir := filepath.Join(t.TempDir(), "legacy-pack")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacyDir: %v", err)
	}
	legacyArchivePath := filepath.Join(legacyDir, res.Manifest.ArchiveName)
	newSHA, newBytes := rewriteArchiveStrippingTextAnalyzer(t, res.ArchivePath, legacyArchivePath)

	legacyOuter := res.Manifest
	legacyOuter.TextAnalyzer = ""
	legacyOuter.TextAnalyzerFingerprint = ""
	legacyOuter.ArchiveSHA256 = newSHA
	legacyOuter.ArchiveBytes = newBytes
	legacyOuterRaw, err := releasepack.EncodeManifestJSON(legacyOuter)
	if err != nil {
		t.Fatalf("EncodeManifestJSON legacy: %v", err)
	}
	if bytes.Contains(legacyOuterRaw, []byte("text_analyzer")) {
		t.Fatalf("expected omitempty to omit text_analyzer fields from legacy JSON, got:\n%s", string(legacyOuterRaw))
	}
	if err := os.WriteFile(filepath.Join(legacyDir, releasepack.ManifestFileName), legacyOuterRaw, 0o644); err != nil {
		t.Fatalf("write legacy outer manifest: %v", err)
	}
	csLine := releasepack.FormatChecksumLine(newSHA, legacyOuter.ArchiveName)
	if err := os.WriteFile(filepath.Join(legacyDir, releasepack.ChecksumFileName), []byte(csLine), 0o644); err != nil {
		t.Fatalf("write legacy checksum: %v", err)
	}

	vRes, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: legacyDir})
	if err != nil {
		t.Fatalf("VerifyPack on legacy pack omitting text_analyzer fields failed: %v", err)
	}
	if !vRes.OK || vRes.Manifest.TextAnalyzer != "" || vRes.Manifest.TextAnalyzerFingerprint != "" {
		t.Fatalf("unexpected legacy verify result: %+v", vRes)
	}
}

func copyPackDir(t *testing.T, srcDir, dstDir string) {
	t.Helper()
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dstDir, err)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", srcDir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, e.Name()), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", e.Name(), err)
		}
	}
}

func rewriteArchiveStrippingTextAnalyzer(t *testing.T, srcArchive, dstArchive string) (string, int64) {
	t.Helper()
	inFile, err := os.Open(srcArchive)
	if err != nil {
		t.Fatalf("open src archive: %v", err)
	}
	defer inFile.Close()

	zr, err := zstd.NewReader(inFile)
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)

	outFile, err := os.Create(dstArchive)
	if err != nil {
		t.Fatalf("create dst archive: %v", err)
	}
	defer outFile.Close()

	hasher := sha256.New()
	var nBytes int64
	cw := &struct {
		w io.Writer
		n *int64
	}{w: io.MultiWriter(outFile, hasher), n: &nBytes}
	zw, err := zstd.NewWriter(writerFunc(func(p []byte) (int, error) {
		n, err := cw.w.Write(p)
		*cw.n += int64(n)
		return n, err
	}), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	tw := tar.NewWriter(zw)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatalf("write dir header: %v", err)
			}
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read entry %s: %v", hdr.Name, err)
		}
		if hdr.Name == releasepack.ManifestFileName {
			m, err := releasepack.ParseManifestJSON(body)
			if err != nil {
				t.Fatalf("parse embedded manifest: %v", err)
			}
			m.TextAnalyzer = ""
			m.TextAnalyzerFingerprint = ""
			body, err = releasepack.EncodeManifestJSON(m)
			if err != nil {
				t.Fatalf("encode stripped embedded manifest: %v", err)
			}
			hdr.Size = int64(len(body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %s: %v", hdr.Name, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write body %s: %v", hdr.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zw.Close: %v", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nBytes
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
