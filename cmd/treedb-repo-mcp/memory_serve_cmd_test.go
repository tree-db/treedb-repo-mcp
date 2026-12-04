package main

import (
	"strings"
	"testing"
)

func TestRunMemoryServeRejectsUnknownCompat(t *testing.T) {
	err := runMemoryServe([]string{"--data-dir", t.TempDir(), "--compat", "unknown-mode"})
	if err == nil {
		t.Fatalf("expected error for unknown --compat value, got nil")
	}
	if !strings.Contains(err.Error(), "invalid memory-serve --compat mode") {
		t.Fatalf("unexpected error: %v", err)
	}
}
