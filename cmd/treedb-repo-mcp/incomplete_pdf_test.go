package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCLIRefusesIncompletePDFs: what is published must not lack a file that only
// waits for its next attempt, also when that file is not opened again.
func TestCLIRefusesIncompletePDFs(t *testing.T) {
	tmp := t.TempDir()
	corpus := filepath.Join(tmp, "corpus")
	if err := os.MkdirAll(corpus, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpus, "a.pdf"), []byte("%PDF-1.7\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lit, log := filepath.Join(tmp, "lit"), filepath.Join(tmp, "reads")
	// One scanned page without text of its own.
	if err := os.WriteFile(lit, []byte(`#!/bin/sh
case "$1" in
--version) echo "lit 2.21.5 (liteparse)" ;;
is-complex) echo '[{"page_number":1,"needs_ocr":true,"reasons":["scanned"]}]'; exit 1 ;;
parse) echo read >> `+log+`; echo '{"total_pages":1,"pages":[{"page":1,"text":""}]}' ;;
screenshot)
  while [ $# -gt 0 ]; do [ "$1" = "-o" ] && out=$2; shift; done
  mkdir -p "$out"; printf '\211PNG\r\n\032\npage' > "$out/page_1.png" ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREEDB_LIT_BIN", lit)
	common := func(name string, more ...string) []string {
		return append([]string{"--dir", corpus, "--data-dir", filepath.Join(tmp, "data-"+name), "--pdf-ocr", "cmd", "--pdf-ocr-cmd", "false {image}"}, more...)
	}
	out := func(name string) string { return filepath.Join(tmp, "out-"+name) }
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"sync", func() error { return runSync(common("sync", "--no-maintain")) }},
		{"snapshot", func() error { return runSnapshot(common("snapshot", "--out", out("snapshot"))) }},
		{"pack", func() error {
			return runPackWithWriters(context.Background(), common("pack", "--sync", "--out", out("pack")), io.Discard, io.Discard)
		}},
	} {
		reads := 0
		for run := 1; run <= 2; run++ {
			if err := tc.run(); err == nil || !strings.Contains(err.Error(), "1 PDF files could not be read") {
				t.Fatalf("%s, run %d: %v", tc.name, run, err)
			}
			raw, _ := os.ReadFile(log)
			if n := strings.Count(string(raw), "\n"); run == 1 {
				if reads = n; n == 0 {
					t.Fatalf("%s did not read the file", tc.name)
				}
			} else if n != reads {
				t.Fatalf("%s: the waiting file was read again", tc.name)
			}
			if made, _ := filepath.Glob(filepath.Join(out(tc.name), "*")); len(made) != 0 {
				t.Fatalf("%s published %v", tc.name, made)
			}
		}
	}

	// Without --sync, pack uses the store that the sync above left behind.
	err := runPackWithWriters(context.Background(), []string{"--dir", corpus, "--data-dir", filepath.Join(tmp, "data-sync"), "--out", out("stored")}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "1 PDF files could not be read") {
		t.Fatalf("pack without a sync: %v", err)
	}
	if made, _ := filepath.Glob(filepath.Join(out("stored"), "*")); len(made) != 0 {
		t.Fatalf("pack without a sync published %v", made)
	}
}
