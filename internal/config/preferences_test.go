package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreferences_RoundTripAndDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "preferences.json")

	def, err := LoadPreferences(p)
	if err != nil {
		t.Fatalf("LoadPreferences missing: %v", err)
	}
	if def.DirectiveProfile != "solo" || def.BugReports != "off" || def.RunMode != "stdio" {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	want := Preferences{
		DirectiveProfile: "fleet",
		BugReports:       "local",
		RunMode:          "http_daemon",
	}
	if err := SavePreferences(p, want); err != nil {
		t.Fatalf("SavePreferences: %v", err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("got mode %o, want 0600", info.Mode().Perm())
	}

	got, err := LoadPreferences(p)
	if err != nil {
		t.Fatalf("LoadPreferences saved: %v", err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
