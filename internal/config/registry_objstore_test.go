package config

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func equalObjStoreConfig(a, b *ObjStoreConfig) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return reflect.DeepEqual(*a, *b)
}

func TestRegistryObjStoreConfig_TOMLAndJSONRoundTrip_AllFields(t *testing.T) {
	tomlSrc := `
http_addr = "127.0.0.1:7337"

[objstore]
enabled = true
provider = "r2"
bucket = "treedb-backups"
region = "auto"
account_id = "acct-12345"
endpoint_url = "https://custom-r2.example.com"
prefix = "fleet/host185"
use_path_style = true
access_key_id_env = "CUSTOM_S3_KEY_ID"
secret_access_key_env = "CUSTOM_S3_SECRET"
session_token_env = "CUSTOM_S3_TOKEN"
backup_interval = "2h"
keep_recent_snapshots = 5
disable_gc = true
min_object_age = "48h"
staging_dir = "/mnt/fast4tb/treedb-stage"
staging_max_bytes = 1073741824
upload_concurrency = 6
include_traces_db = true
include_control_db = false
include_repos = true
verify_prior_objects = true
max_targets_per_run = 4
exclude_repos = ["scratch/*", "Temp-Repo", "archive-*"]

[[repos]]
name = "snissn/gomap"
path = "/tmp/gomap"
`
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "repos.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatalf("write repos.toml: %v", err)
	}

	reg, err := LoadRegistry(tomlPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML: %v", err)
	}
	want := &ObjStoreConfig{
		Enabled:             true,
		Provider:            "r2",
		Bucket:              "treedb-backups",
		Region:              "auto",
		AccountID:           "acct-12345",
		EndpointURL:         "https://custom-r2.example.com",
		Prefix:              "fleet/host185",
		UsePathStyle:        true,
		AccessKeyIDEnv:      "CUSTOM_S3_KEY_ID",
		SecretAccessKeyEnv:  "CUSTOM_S3_SECRET",
		SessionTokenEnv:     "CUSTOM_S3_TOKEN",
		BackupInterval:      "2h",
		KeepRecentSnapshots: 5,
		DisableGC:           true,
		MinObjectAge:        "48h",
		StagingDir:          "/mnt/fast4tb/treedb-stage",
		StagingMaxBytes:     1073741824,
		UploadConcurrency:   6,
		IncludeTracesDB:     boolPtr(true),
		IncludeControlDB:    boolPtr(false),
		IncludeRepos:        boolPtr(true),
		VerifyPriorObjects:  true,
		MaxTargetsPerRun:    4,
		ExcludeRepos:        []string{"scratch/*", "Temp-Repo", "archive-*"},
	}
	if !equalObjStoreConfig(reg.ObjStore, want) {
		t.Fatalf("TOML parse mismatch:\n got: %+v\nwant: %+v", reg.ObjStore, want)
	}

	// Format back to TOML, save, and reload.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "[objstore]\n") {
		t.Fatalf("formatted TOML missing [objstore] section:\n%s", formatted)
	}
	tomlOutPath := filepath.Join(dir, "roundtrip.toml")
	if err := SaveRegistry(tomlOutPath, reg); err != nil {
		t.Fatalf("SaveRegistry TOML: %v", err)
	}
	loadedTOML, err := LoadRegistry(tomlOutPath)
	if err != nil {
		t.Fatalf("LoadRegistry roundtrip TOML: %v", err)
	}
	if !equalObjStoreConfig(loadedTOML.ObjStore, want) {
		t.Fatalf("TOML round-trip mismatch:\n got: %+v\nwant: %+v", loadedTOML.ObjStore, want)
	}

	// SaveRegistry + LoadRegistry JSON round-trip.
	jsonPath := filepath.Join(dir, "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if !equalObjStoreConfig(loadedJSON.ObjStore, want) {
		t.Fatalf("JSON round-trip mismatch:\n got: %+v\nwant: %+v", loadedJSON.ObjStore, want)
	}

	// Explicit encoding/json oracle Marshal + LoadRegistry round-trip.
	rawOracle, err := json.Marshal(reg)
	if err != nil {
		t.Fatalf("json.Marshal oracle: %v", err)
	}
	oraclePath := filepath.Join(dir, "oracle.json")
	if err := os.WriteFile(oraclePath, rawOracle, 0o644); err != nil {
		t.Fatalf("write oracle.json: %v", err)
	}
	loadedOracle, err := LoadRegistry(oraclePath)
	if err != nil {
		t.Fatalf("LoadRegistry oracle JSON: %v", err)
	}
	if !equalObjStoreConfig(loadedOracle.ObjStore, want) {
		t.Fatalf("oracle JSON round-trip mismatch:\n got: %+v\nwant: %+v", loadedOracle.ObjStore, want)
	}
}

func TestRegistryObjStoreConfig_OmittedAndAbsentBackwardCompat(t *testing.T) {
	// Absent [objstore] leaves reg.ObjStore == nil and omits section on format.
	absentSrc := `
http_addr = "127.0.0.1:7337"

[[repos]]
name = "tree-db/treedb"
path = "/tmp/treedb"
`
	dir := t.TempDir()
	absentPath := filepath.Join(dir, "absent.toml")
	if err := os.WriteFile(absentPath, []byte(absentSrc), 0o644); err != nil {
		t.Fatalf("write absent.toml: %v", err)
	}
	regAbsent, err := LoadRegistry(absentPath)
	if err != nil {
		t.Fatalf("LoadRegistry absent: %v", err)
	}
	if regAbsent.ObjStore != nil {
		t.Fatalf("expected nil ObjStore when [objstore] absent, got %+v", regAbsent.ObjStore)
	}
	if formatted := FormatRegistryTOML(regAbsent); strings.Contains(formatted, "[objstore]") {
		t.Fatalf("formatted TOML unexpectedly emitted [objstore]:\n%s", formatted)
	}

	// Present but empty [objstore] round-trips as non-nil with defaults via Effective*.
	emptySrc := `
http_addr = "127.0.0.1:7337"

[objstore]

[[repos]]
name = "tree-db/treedb"
path = "/tmp/treedb"
`
	emptyPath := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(emptyPath, []byte(emptySrc), 0o644); err != nil {
		t.Fatalf("write empty.toml: %v", err)
	}
	regEmpty, err := LoadRegistry(emptyPath)
	if err != nil {
		t.Fatalf("LoadRegistry empty [objstore]: %v", err)
	}
	if regEmpty.ObjStore == nil {
		t.Fatalf("expected non-nil ObjStore for explicit [objstore]")
	}
	formatted := FormatRegistryTOML(regEmpty)
	if !strings.Contains(formatted, "[objstore]\n") {
		t.Fatalf("formatted TOML missing [objstore] section:\n%s", formatted)
	}
	reparsed, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("re-parse empty [objstore]: %v", err)
	}
	if !equalObjStoreConfig(reparsed.ObjStore, &ObjStoreConfig{}) {
		t.Fatalf("empty [objstore] round-trip mismatch: %+v", reparsed.ObjStore)
	}

	jsonPath := filepath.Join(dir, "empty.json")
	if err := SaveRegistry(jsonPath, regEmpty); err != nil {
		t.Fatalf("SaveRegistry empty JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry empty JSON: %v", err)
	}
	if !equalObjStoreConfig(loadedJSON.ObjStore, &ObjStoreConfig{}) {
		t.Fatalf("empty [objstore] JSON round-trip mismatch: %+v", loadedJSON.ObjStore)
	}

	// Explicit JSON null clears ObjStore.
	nullJSONPath := filepath.Join(dir, "null.json")
	if err := os.WriteFile(nullJSONPath, []byte(`{"objstore":null,"repos":[]}`), 0o644); err != nil {
		t.Fatalf("write null.json: %v", err)
	}
	loadedNull, err := LoadRegistry(nullJSONPath)
	if err != nil {
		t.Fatalf("LoadRegistry null JSON: %v", err)
	}
	if loadedNull.ObjStore != nil {
		t.Fatalf("expected nil ObjStore for JSON null, got %+v", loadedNull.ObjStore)
	}

	// Unknown JSON key fails strictly.
	badJSONPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSONPath, []byte(`{"objstore":{"aws_secret_access_key":"nope"},"repos":[]}`), 0o644); err != nil {
		t.Fatalf("write bad.json: %v", err)
	}
	if _, err := LoadRegistry(badJSONPath); err == nil {
		t.Fatalf("expected error for unknown objstore JSON key")
	}

	// Unknown TOML key fails.
	if _, err := ParseRegistryTOML("[objstore]\naws_secret_access_key = \"nope\"\n"); err == nil {
		t.Fatalf("expected error for unknown objstore TOML key")
	}

	// Verify defaults on nil and empty ObjStoreConfig.
	for _, tc := range []struct {
		name string
		cfg  *ObjStoreConfig
	}{
		{"nil", nil},
		{"empty", &ObjStoreConfig{}},
	} {
		if got := tc.cfg.EffectiveProvider(); got != "s3" {
			t.Fatalf("%s EffectiveProvider = %q, want s3", tc.name, got)
		}
		if got := tc.cfg.EffectiveRegion(); got != "us-west-2" {
			t.Fatalf("%s EffectiveRegion = %q, want us-west-2", tc.name, got)
		}
		if got := tc.cfg.EffectivePrefix(); got != "host185" {
			t.Fatalf("%s EffectivePrefix = %q, want host185", tc.name, got)
		}
		if got := tc.cfg.EffectiveAccessKeyIDEnv(); got != "TREEDB_S3_ACCESS_KEY_ID" {
			t.Fatalf("%s EffectiveAccessKeyIDEnv = %q", tc.name, got)
		}
		if got := tc.cfg.EffectiveSecretAccessKeyEnv(); got != "TREEDB_S3_SECRET_ACCESS_KEY" {
			t.Fatalf("%s EffectiveSecretAccessKeyEnv = %q", tc.name, got)
		}
		if got := tc.cfg.EffectiveSessionTokenEnv(); got != "" {
			t.Fatalf("%s EffectiveSessionTokenEnv = %q, want empty", tc.name, got)
		}
		if d, err := tc.cfg.EffectiveBackupInterval(); err != nil || d != time.Hour {
			t.Fatalf("%s EffectiveBackupInterval = %v, %v; want 1h", tc.name, d, err)
		}
		if got := tc.cfg.EffectiveKeepRecentSnapshots(); got != 3 {
			t.Fatalf("%s EffectiveKeepRecentSnapshots = %d, want 3", tc.name, got)
		}
		if d, err := tc.cfg.EffectiveMinObjectAge(); err != nil || d != 24*time.Hour {
			t.Fatalf("%s EffectiveMinObjectAge = %v, %v; want 24h", tc.name, d, err)
		}
		if tc.cfg.EffectiveIncludeTracesDB() {
			t.Fatalf("%s EffectiveIncludeTracesDB = true, want false", tc.name)
		}
		if !tc.cfg.EffectiveIncludeControlDB() {
			t.Fatalf("%s EffectiveIncludeControlDB = false, want true", tc.name)
		}
		if !tc.cfg.EffectiveIncludeRepos() {
			t.Fatalf("%s EffectiveIncludeRepos = false, want true", tc.name)
		}
		if tc.cfg.EffectiveVerifyPriorObjects() {
			t.Fatalf("%s EffectiveVerifyPriorObjects = true, want false", tc.name)
		}
		if got := tc.cfg.EffectiveMaxTargetsPerRun(); got != 0 {
			t.Fatalf("%s EffectiveMaxTargetsPerRun = %d, want 0", tc.name, got)
		}
		if got := tc.cfg.EffectiveStagingDir(); got != "" {
			t.Fatalf("%s EffectiveStagingDir = %q, want empty", tc.name, got)
		}
		if got := tc.cfg.EffectiveStagingMaxBytes(); got != 0 {
			t.Fatalf("%s EffectiveStagingMaxBytes = %d, want 0", tc.name, got)
		}
		if got := tc.cfg.EffectiveUploadConcurrency(); got <= 0 {
			t.Fatalf("%s EffectiveUploadConcurrency = %d, want > 0", tc.name, got)
		}
	}
	if got := (&ObjStoreConfig{DisableGC: true, KeepRecentSnapshots: 5}).EffectiveKeepRecentSnapshots(); got != 0 {
		t.Fatalf("DisableGC EffectiveKeepRecentSnapshots = %d, want 0", got)
	}

	// Provider-specific region & endpoint derivation.
	r2 := &ObjStoreConfig{Provider: "r2", AccountID: "deadbeef"}
	if got := r2.EffectiveRegion(); got != "auto" {
		t.Fatalf("r2 EffectiveRegion = %q, want auto", got)
	}
	if got := r2.EffectiveEndpointURL(); got != "https://deadbeef.r2.cloudflarestorage.com" {
		t.Fatalf("r2 EffectiveEndpointURL = %q", got)
	}
	gcs := &ObjStoreConfig{Provider: "gcs"}
	if got := gcs.EffectiveRegion(); got != "auto" {
		t.Fatalf("gcs EffectiveRegion = %q, want auto", got)
	}
}

func TestObjStoreConfig_Validate(t *testing.T) {
	// Disabled or nil configs are allowed even when incomplete/partial.
	var nilCfg *ObjStoreConfig
	if err := nilCfg.Validate(); err != nil {
		t.Fatalf("nil Validate: %v", err)
	}
	if err := (&ObjStoreConfig{Enabled: false, Provider: "bogus", Prefix: "../bad"}).Validate(); err != nil {
		t.Fatalf("disabled partial Validate should succeed, got: %v", err)
	}

	validCases := []struct {
		name string
		cfg  ObjStoreConfig
	}{
		{"s3 minimal", ObjStoreConfig{Enabled: true, Bucket: "bkt"}},
		{"r2 with account_id", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "acct-1"}},
		{"r2 with endpoint_url overriding non-label account_id", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "not used", EndpointURL: "https://r2.example.com"}},
		{"r2 with endpoint_url", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", EndpointURL: "https://r2.example.com"}},
		{"minio with endpoint_url", ObjStoreConfig{Enabled: true, Provider: "minio", Bucket: "bkt", EndpointURL: "http://127.0.0.1:9000", UsePathStyle: true}},
		{"custom with endpoint_url", ObjStoreConfig{Enabled: true, Provider: "custom", Bucket: "bkt", EndpointURL: "https://obj.internal"}},
		{"gcs minimal", ObjStoreConfig{Enabled: true, Provider: "gcs", Bucket: "bkt"}},
		{"day durations", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "1d", MinObjectAge: "7d"}},
		{"spaced day durations", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "1 d", MinObjectAge: "2 d"}},
		{"zero durations", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "0s", MinObjectAge: "0s"}},
		{"zero day durations", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "0d", MinObjectAge: "0D"}},
		{"valid exclude_repos exact and glob", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"Snissn/Legacy", "tmp/*", "org/[a-z]", "org/[^a-z]", `org/[a\-z]`, `org/[a\]b]`}}},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	invalidCases := []struct {
		name string
		cfg  ObjStoreConfig
	}{
		{"empty bucket", ObjStoreConfig{Enabled: true, Provider: "s3"}},
		{"invalid provider", ObjStoreConfig{Enabled: true, Provider: "azure", Bucket: "bkt"}},
		{"r2 missing account_id and endpoint_url", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt"}},
		{"r2 account_id with space", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "bad account"}},
		{"r2 account_id with slash", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "bad/account"}},
		{"r2 account_id with at sign", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "bad@account"}},
		{"r2 account_id leading hyphen", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "-bad"}},
		{"r2 account_id trailing hyphen", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: "bad-"}},
		{"r2 account_id too long", ObjStoreConfig{Enabled: true, Provider: "r2", Bucket: "bkt", AccountID: strings.Repeat("a", 64)}},
		{"minio missing endpoint_url", ObjStoreConfig{Enabled: true, Provider: "minio", Bucket: "bkt"}},
		{"custom missing endpoint_url", ObjStoreConfig{Enabled: true, Provider: "custom", Bucket: "bkt"}},
		{"endpoint bad scheme", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "ftp://example.com"}},
		{"endpoint embedded user and pass", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "https://myuser:s3cr3t@example.com"}},
		{"endpoint embedded user only", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "https://myuser@example.com"}},
		{"endpoint embedded empty userinfo", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "https://@example.com"}},
		{"endpoint missing host", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "https:///path"}},
		{"endpoint missing hostname", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "http://:9000"}},
		{"endpoint malformed", ObjStoreConfig{Enabled: true, Bucket: "bkt", EndpointURL: "://bad"}},
		{"backup_interval invalid", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "notaduration"}},
		{"backup_interval negative", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "-5m"}},
		{"backup_interval NaNd", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "NaNd"}},
		{"backup_interval +Infd", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "+Infd"}},
		{"backup_interval 106752d", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "106752d"}},
		{"backup_interval 1000000d", ObjStoreConfig{Enabled: true, Bucket: "bkt", BackupInterval: "1000000d"}},
		{"min_object_age invalid", ObjStoreConfig{Enabled: true, Bucket: "bkt", MinObjectAge: "soon"}},
		{"min_object_age negative", ObjStoreConfig{Enabled: true, Bucket: "bkt", MinObjectAge: "-1h"}},
		{"min_object_age NaNd", ObjStoreConfig{Enabled: true, Bucket: "bkt", MinObjectAge: "NaNd"}},
		{"min_object_age +Infd", ObjStoreConfig{Enabled: true, Bucket: "bkt", MinObjectAge: "+Infd"}},
		{"min_object_age 106752d", ObjStoreConfig{Enabled: true, Bucket: "bkt", MinObjectAge: "106752d"}},
		{"min_object_age 1000000d", ObjStoreConfig{Enabled: true, Bucket: "bkt", MinObjectAge: "1000000d"}},
		{"keep_recent_snapshots negative", ObjStoreConfig{Enabled: true, Bucket: "bkt", KeepRecentSnapshots: -1}},
		{"max_targets_per_run negative", ObjStoreConfig{Enabled: true, Bucket: "bkt", MaxTargetsPerRun: -2}},
		{"staging_max_bytes negative", ObjStoreConfig{Enabled: true, Bucket: "bkt", StagingMaxBytes: -1}},
		{"upload_concurrency negative", ObjStoreConfig{Enabled: true, Bucket: "bkt", UploadConcurrency: -1}},
		{"prefix dotdot", ObjStoreConfig{Enabled: true, Bucket: "bkt", Prefix: "host/../other"}},
		{"prefix leading slash", ObjStoreConfig{Enabled: true, Bucket: "bkt", Prefix: "/host185"}},
		{"prefix backslash", ObjStoreConfig{Enabled: true, Bucket: "bkt", Prefix: `host185\sub`}},
		{"exclude_repos unclosed bracket", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/sec[ret"}}},
		{"exclude_repos empty class", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[]"}}},
		{"exclude_repos negated empty class", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[^]"}}},
		{"exclude_repos leading hyphen in class", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[-a]"}}},
		{"exclude_repos leading rbracket in class", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[]a]"}}},
		{"exclude_repos negated leading hyphen in class", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[^-a]"}}},
		{"exclude_repos negated leading rbracket in class", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[^]a]"}}},
		{"exclude_repos trailing hyphen range", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[a-]"}}},
		{"exclude_repos double hyphen range", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[a--z]"}}},
		{"exclude_repos trailing escape", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{`org/bad\`}}},
		{"exclude_repos reversed range", ObjStoreConfig{Enabled: true, Bucket: "bkt", ExcludeRepos: []string{"org/[z-a]"}}},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatalf("expected error for %+v", tc.cfg)
			}
			if tc.name == "endpoint embedded user and pass" && (strings.Contains(err.Error(), "myuser") || strings.Contains(err.Error(), "s3cr3t")) {
				t.Fatalf("endpoint validation error leaked embedded credentials: %v", err)
			}
		})
	}
}

func TestParseExtendedDuration_AndRepoIdleTTL_EdgeCases(t *testing.T) {
	for _, raw := range []string{"NaNd", "+Infd", "-Infd", "106752d", "1000000d", "-1d"} {
		if d, err := ParseExtendedDuration(raw); err == nil {
			t.Errorf("ParseExtendedDuration(%q) = %v, want error", raw, d)
		}
		if d, err := (RegistryConfig{RepoIdleTTL: raw}).EffectiveRepoIdleTTL(); err == nil {
			t.Errorf("EffectiveRepoIdleTTL(%q) = %v, want error", raw, d)
		}
	}
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"0d", 0},
		{"0D", 0},
		{"0s", 0},
		{"14d", 14 * 24 * time.Hour},
	} {
		got, err := ParseExtendedDuration(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseExtendedDuration(%q) = %v, %v; want %v, nil", tc.raw, got, err, tc.want)
		}
	}
}

func TestObjStoreConfig_IsRepoExcluded(t *testing.T) {
	cfg := &ObjStoreConfig{
		ExcludeRepos: []string{"Snissn/Legacy", "tmp/*", "sandbox-*", "team/οσ"},
	}
	cases := []struct {
		repo string
		want bool
	}{
		{"snissn/legacy", true},
		{"SNISSN/LEGACY", true},
		{"team/ος", true},
		{"team/ΟΣ", true},
		{"tmp/demo", true},
		{"TMP/EXP", true},
		{"tmp/a/b", false}, // path.Match '*' does not cross '/'
		{"sandbox-01", true},
		{"tree-db/treedb", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := cfg.IsRepoExcluded(tc.repo); got != tc.want {
			t.Errorf("IsRepoExcluded(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
	var nilCfg *ObjStoreConfig
	if nilCfg.IsRepoExcluded("anything") {
		t.Fatalf("nil config should not exclude any repo")
	}
}

func TestValidateExcludeRepoPattern_MatchesStdlibPathMatch(t *testing.T) {
	cases := []struct {
		pat        string
		sample     string
		wantErr    bool
		wantStdErr bool
	}{
		{"org/[-a]", "org/a", true, true},
		{"org/[]a]", "org/a", true, true},
		{"org/[^-a]", "org/b", true, true},
		{"org/[^]a]", "org/b", true, true},
		{"org/[a-]", "org/a", true, true},
		{"org/[a--z]", "org/b", true, true},
		// path.Match treats [z-a] as an empty range (err==nil), while Validate
		// additionally rejects reversed ranges as malformed config.
		{"org/[z-a]", "org/b", true, false},
		{"org/[]", "org/a", true, true},
		{"org/[^]", "org/a", true, true},
		{"org/sec[ret", "org/secret", true, true},
		{`org/bad\`, "org/bad", true, true},
		{`org/[a\`, "org/a", true, true},
		{"org/[a-z]", "org/b", false, false},
		{"org/[^a-z]", "org/1", false, false},
		{`org/[a\-z]`, "org/-", false, false},
		{`org/[a\]b]`, "org/]", false, false},
		{"org/*", "org/foo", false, false},
		{"snissn/legacy", "snissn/legacy", false, false},
	}
	for _, tc := range cases {
		_, stdErr := path.Match(tc.pat, tc.sample)
		gotErr := validateExcludeRepoPattern(tc.pat)
		if (stdErr != nil) != tc.wantStdErr {
			t.Errorf("path.Match(%q, %q) err=%v, wantStdErr=%v", tc.pat, tc.sample, stdErr, tc.wantStdErr)
		}
		if (gotErr != nil) != tc.wantErr {
			t.Errorf("validateExcludeRepoPattern(%q) err=%v, wantErr=%v", tc.pat, gotErr, tc.wantErr)
		}
	}
}

func TestObjStoreConfig_ResolveCredentials(t *testing.T) {
	// Disabled config returns empty strings and no error even with unset env vars.
	disabled := &ObjStoreConfig{Enabled: false}
	ak, sk, st, err := disabled.ResolveCredentials()
	if err != nil || ak != "" || sk != "" || st != "" {
		t.Fatalf("disabled ResolveCredentials = (%q, %q, %q, %v)", ak, sk, st, err)
	}

	// Default env var names: missing fails closed.
	enabled := &ObjStoreConfig{Enabled: true, Bucket: "bkt"}
	t.Setenv("TREEDB_S3_ACCESS_KEY_ID", "")
	t.Setenv("TREEDB_S3_SECRET_ACCESS_KEY", "")
	if _, _, _, err := enabled.ResolveCredentials(); err == nil {
		t.Fatalf("expected error when default credential env vars are empty")
	}

	// Only access key set still fails closed.
	t.Setenv("TREEDB_S3_ACCESS_KEY_ID", "AKIA_TEST")
	if _, _, _, err := enabled.ResolveCredentials(); err == nil {
		t.Fatalf("expected error when secret access key env var is empty")
	}

	// Both set succeeds with empty session token.
	t.Setenv("TREEDB_S3_SECRET_ACCESS_KEY", "SECRET_TEST")
	ak, sk, st, err = enabled.ResolveCredentials()
	if err != nil {
		t.Fatalf("ResolveCredentials default: %v", err)
	}
	if ak != "AKIA_TEST" || sk != "SECRET_TEST" || st != "" {
		t.Fatalf("got (%q, %q, %q)", ak, sk, st)
	}

	// Custom env var names including optional session token.
	custom := &ObjStoreConfig{
		Enabled:            true,
		Bucket:             "bkt",
		AccessKeyIDEnv:     "TEST_OBJ_AK",
		SecretAccessKeyEnv: "TEST_OBJ_SK",
		SessionTokenEnv:    "TEST_OBJ_ST",
	}
	t.Setenv("TEST_OBJ_AK", "custom-ak")
	t.Setenv("TEST_OBJ_SK", "custom-sk")
	t.Setenv("TEST_OBJ_ST", "custom-st")
	ak, sk, st, err = custom.ResolveCredentials()
	if err != nil {
		t.Fatalf("ResolveCredentials custom: %v", err)
	}
	if ak != "custom-ak" || sk != "custom-sk" || st != "custom-st" {
		t.Fatalf("got (%q, %q, %q)", ak, sk, st)
	}
}
