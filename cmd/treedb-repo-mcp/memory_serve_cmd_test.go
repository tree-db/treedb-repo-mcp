package main

import (
	"strings"
	"testing"
	"time"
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

func TestParseAutoCompactInterval(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{in: "", want: 0},
		{in: "5m", want: 5 * time.Minute},
		{in: "30s", want: 30 * time.Second},
		{in: "0", want: -1},
		{in: "0s", want: -1},
		{in: "off", want: -1},
		{in: "OFF", want: -1},
		{in: "disabled", want: -1},
		{in: "-5m", want: -1},
		{in: "not-a-duration", wantErr: true},
	}
	for _, tc := range cases {
		got, err := parseAutoCompactInterval(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseAutoCompactInterval(%q) = %v, nil; want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseAutoCompactInterval(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("parseAutoCompactInterval(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRunMemoryServeRejectsInvalidAutoCompactInterval(t *testing.T) {
	err := runMemoryServe([]string{"--data-dir", t.TempDir(), "--auto-compact-interval", "not-a-duration"})
	if err == nil {
		t.Fatalf("expected error for invalid --auto-compact-interval, got nil")
	}
	if !strings.Contains(err.Error(), "invalid --auto-compact-interval") {
		t.Fatalf("unexpected error: %v", err)
	}
}
