package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func TestSetupPrintQuestionsJSON_Schema(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	var buf bytes.Buffer
	if err := printSetupQuestionsJSON(&buf, home, cwd); err != nil {
		t.Fatalf("printSetupQuestionsJSON: %v", err)
	}
	raw := buf.Bytes()
	if !jsoncodec.Valid(raw) {
		t.Fatalf("invalid JSON output:\n%s", string(raw))
	}
	ver, err := jsonparser.GetInt(raw, "schema_version")
	if err != nil || ver != 1 {
		t.Fatalf("unexpected schema_version=%d err=%v", ver, err)
	}
	wantIDs := map[string]bool{
		"clients":           false,
		"directive_profile": false,
		"run_mode":          false,
		"open_browser":      false,
		"bug_reports":       false,
		"extras":            false,
	}
	if _, err := jsonparser.ArrayEach(raw, func(val []byte, _ jsonparser.ValueType, _ int, _ error) {
		id, _ := jsonparser.GetString(val, "id")
		if _, ok := wantIDs[id]; ok {
			wantIDs[id] = true
		}
	}, "questions"); err != nil {
		t.Fatalf("ArrayEach questions: %v", err)
	}
	for id, seen := range wantIDs {
		if !seen {
			t.Fatalf("missing canonical question id %q in schema:\n%s", id, string(raw))
		}
	}
	if !strings.Contains(string(raw), "https://treedb.ai") || !strings.Contains(string(raw), "https://treedb.dev") {
		t.Fatalf("schema missing website links:\n%s", string(raw))
	}
}

func TestBuildIDEDirectiveProfile_SoloVsFleet(t *testing.T) {
	solo := buildIDEDirectiveProfile("claude", "", "solo")
	if !strings.Contains(solo, "find_symbol") || !strings.Contains(solo, "memory_pack") {
		t.Fatalf("solo directive missing core search/memory guidance:\n%s", solo)
	}
	for _, fleetOnly := range []string{"agent_activity", "register_turn", "compute_lease", "agent_lease", "search_traces"} {
		if strings.Contains(solo, fleetOnly) {
			t.Fatalf("solo directive must omit fleet rule %q:\n%s", fleetOnly, solo)
		}
	}

	fleet := buildIDEDirectiveProfile("claude", "", "fleet")
	for _, want := range []string{"agent_activity(limit=20)", "register_turn", "compute_lease", "agent_lease", "search_traces"} {
		if !strings.Contains(fleet, want) {
			t.Fatalf("fleet directive missing %q:\n%s", want, fleet)
		}
	}
}

func TestRunInteractiveSetupWizard_Answers(t *testing.T) {
	home := t.TempDir()
	// Pretend no clients detected -> user explicitly specifies claude, chooses solo, http_daemon, bug reports yes, open browser no.
	in := strings.NewReader("claude\nsolo\n2\ny\nn\n")
	var out bytes.Buffer
	ans, err := runInteractiveSetupWizard(in, &out, home, "~/.config/treedb-mcp/repos.toml")
	if err != nil {
		t.Fatalf("runInteractiveSetupWizard: %v", err)
	}
	if !ans.confirmed {
		t.Fatalf("expected confirmed=true")
	}
	if len(ans.clients) != 1 || ans.clients[0] != "claude" {
		t.Fatalf("got clients=%v, want [claude]", ans.clients)
	}
	if ans.directiveProfile != "solo" {
		t.Fatalf("got profile=%q, want solo", ans.directiveProfile)
	}
	if ans.runMode != "http_daemon" || ans.httpURL != "http://127.0.0.1:7337/mcp" {
		t.Fatalf("got runMode=%q httpURL=%q", ans.runMode, ans.httpURL)
	}
	if ans.bugReports != "local" {
		t.Fatalf("got bugReports=%q, want local", ans.bugReports)
	}
	if ans.openWebsite {
		t.Fatalf("expected openWebsite=false")
	}

	// Verify blank input when nothing detected cancels cleanly (no silent fallback to antigravity).
	inCancel := strings.NewReader("\n")
	ansCancel, err := runInteractiveSetupWizard(inCancel, &out, home, filepath.Join(home, "repos.toml"))
	if err != nil {
		t.Fatalf("cancel wizard: %v", err)
	}
	if ansCancel.confirmed || len(ansCancel.clients) != 0 {
		t.Fatalf("expected clean cancel with no clients, got %+v", ansCancel)
	}

	// Ensure default prefs remain off.
	def, err := config.LoadPreferences(filepath.Join(home, "missing-preferences.json"))
	if err != nil || def.BugReports != "off" {
		t.Fatalf("expected default bug_reports=off, got %+v err=%v", def, err)
	}
}

func TestRunInteractiveSetupWizard_EOFAndRemoteValidation(t *testing.T) {
	home := t.TempDir()
	// Create a detected client dir (.claude) so EOF would previously accept defaults and confirm=true.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := runInteractiveSetupWizard(strings.NewReader(""), &out, home, "repos.toml"); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on empty stdin with detected client, got %v", err)
	}
	if _, err := runInteractiveSetupWizard(strings.NewReader("claude\nsolo\n"), &out, home, "repos.toml"); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF mid-wizard, got %v", err)
	}
	if _, err := runInteractiveSetupWizard(strings.NewReader("claude\nsolo\n3\n\n"), &out, home, "repos.toml"); err == nil {
		t.Fatalf("expected error for blank remote URL")
	}
	if _, err := runInteractiveSetupWizard(strings.NewReader("claude\nsolo\n3\nnot-a-url\n"), &out, home, "repos.toml"); err == nil {
		t.Fatalf("expected error for malformed remote URL")
	}

	// Verify emitIDETemplatesProfile solo omits fleet-only rules.
	dir := t.TempDir()
	if err := emitIDETemplatesProfile(dir, "", "solo", false); err != nil {
		t.Fatalf("emitIDETemplatesProfile solo: %v", err)
	}
	claudeMD, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claudeMD), "agent_activity") || strings.Contains(string(claudeMD), "compute_lease") {
		t.Fatalf("emitted solo CLAUDE.md must omit fleet rules:\n%s", string(claudeMD))
	}
}

func TestDeriveEndpointURL_StripsCredentialsAndQuery(t *testing.T) {
	got := deriveEndpointURL("https://user:secret@example.com:7337/mcp?token=abc#frag", "/dashboard")
	want := "https://example.com:7337/dashboard"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	health := deriveEndpointURL("https://user:secret@example.com:7337/mcp?token=abc#frag", "/health")
	if health != "https://example.com:7337/health" {
		t.Fatalf("got health=%q, want https://example.com:7337/health", health)
	}
}
