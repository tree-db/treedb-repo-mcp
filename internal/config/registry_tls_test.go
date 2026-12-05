package config

import (
	"crypto/tls"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryTLSConfig_TOMLAndJSONRoundTrip(t *testing.T) {
	tomlSrc := `
http_addr = "127.0.0.1:7337"

[tls]
cert_file = "/etc/treedb/server.crt"
key_file = "/etc/treedb/server.key"
client_ca_file = "/etc/treedb/clients-ca.crt"
require_client_cert = true
min_version = "1.3"

[[repos]]
name = "snissn/gomap"
path = "/tmp/gomap"
`
	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.TLS == nil {
		t.Fatalf("expected reg.TLS != nil")
	}
	if reg.TLS.CertFile != "/etc/treedb/server.crt" ||
		reg.TLS.KeyFile != "/etc/treedb/server.key" ||
		reg.TLS.ClientCAFile != "/etc/treedb/clients-ca.crt" ||
		!reg.TLS.RequireClientCert ||
		reg.TLS.MinVersion != "1.3" {
		t.Fatalf("unexpected TLS config: %+v", *reg.TLS)
	}

	// Format back to TOML and re-parse.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "[tls]\n") {
		t.Fatalf("formatted TOML missing [tls] section:\n%s", formatted)
	}
	reparsed, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("re-parse formatted TOML: %v", err)
	}
	if reparsed.TLS == nil || *reparsed.TLS != *reg.TLS {
		t.Fatalf("TOML round-trip mismatch: got %+v want %+v", reparsed.TLS, reg.TLS)
	}

	// JSON save + load round-trip via jsoncodec.
	jsonPath := filepath.Join(t.TempDir(), "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if loadedJSON.TLS == nil || *loadedJSON.TLS != *reg.TLS {
		t.Fatalf("JSON round-trip mismatch: got %+v want %+v", loadedJSON.TLS, reg.TLS)
	}
}

func TestTLSConfig_ValidationFailClosed(t *testing.T) {
	if (&TLSConfig{}).Configured() {
		t.Fatalf("empty TLSConfig should not be Configured()")
	}
	if !(&TLSConfig{CertFile: "/tmp/a.crt"}).Configured() {
		t.Fatalf("partial TLSConfig must be Configured() so it fails closed")
	}

	// Missing key_file must fail closed.
	if _, err := (&TLSConfig{CertFile: "/tmp/a.crt"}).BuildTLSConfig(); err == nil {
		t.Fatalf("expected error for missing key_file")
	}
	// Missing cert_file must fail closed.
	if _, err := (&TLSConfig{KeyFile: "/tmp/a.key"}).BuildTLSConfig(); err == nil {
		t.Fatalf("expected error for missing cert_file")
	}
	// Unsupported min_version must fail closed.
	if _, err := (&TLSConfig{CertFile: "/tmp/a.crt", KeyFile: "/tmp/a.key", MinVersion: "1.1"}).BuildTLSConfig(); err == nil {
		t.Fatalf("expected error for min_version=1.1")
	}
	// EffectiveMinVersion defaults to TLS 1.3.
	ver, err := (&TLSConfig{}).EffectiveMinVersion()
	if err != nil || ver != tls.VersionTLS13 {
		t.Fatalf("EffectiveMinVersion() = %x, %v; want TLS 1.3", ver, err)
	}
	ver12, err := (&TLSConfig{MinVersion: "1.2"}).EffectiveMinVersion()
	if err != nil || ver12 != tls.VersionTLS12 {
		t.Fatalf("EffectiveMinVersion(1.2) = %x, %v; want TLS 1.2", ver12, err)
	}
}
