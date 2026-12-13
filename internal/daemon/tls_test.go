package daemon

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

type testPKI struct {
	caCertPEM           []byte
	caPool              *x509.CertPool
	serverCertPath      string
	serverKeyPath       string
	clientCAPath        string
	validClientCert     tls.Certificate
	untrustedClientCert tls.Certificate
}

func generateTestPKI(t *testing.T, dir string) testPKI {
	t.Helper()

	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		return k
	}
	writePEM := func(path, typ string, der []byte) {
		b := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}
	keyPEM := func(k *ecdsa.PrivateKey) []byte {
		der, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatalf("MarshalECPrivateKey: %v", err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	}

	now := time.Now().UTC()

	// Root CA
	caKey := newKey()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "treedb-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	clientCAPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(clientCAPath, caCertPEM, 0o600); err != nil {
		t.Fatalf("WriteFile(ca.crt): %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caCertPEM) {
		t.Fatalf("AppendCertsFromPEM failed")
	}

	// Server cert signed by CA
	srvKey := newKey()
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(server): %v", err)
	}
	serverCertPath := filepath.Join(dir, "server.crt")
	serverKeyPath := filepath.Join(dir, "server.key")
	writePEM(serverCertPath, "CERTIFICATE", srvDER)
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey(server): %v", err)
	}
	writePEM(serverKeyPath, "EC PRIVATE KEY", srvKeyDER)

	// Valid client cert signed by CA
	cliKey := newKey()
	cliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "treedb-valid-client"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, &cliKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(client): %v", err)
	}
	validClientCert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER}),
		keyPEM(cliKey),
	)
	if err != nil {
		t.Fatalf("X509KeyPair(valid client): %v", err)
	}

	// Untrusted client cert signed by an unrelated CA
	rogueCAKey := newKey()
	rogueCATmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "rogue-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rogueCADER, err := x509.CreateCertificate(rand.Reader, rogueCATmpl, rogueCATmpl, &rogueCAKey.PublicKey, rogueCAKey)
	if err != nil {
		t.Fatalf("CreateCertificate(rogue CA): %v", err)
	}
	rogueCACert, err := x509.ParseCertificate(rogueCADER)
	if err != nil {
		t.Fatalf("ParseCertificate(rogue CA): %v", err)
	}
	rogueCliKey := newKey()
	rogueCliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(11),
		Subject:      pkix.Name{CommonName: "rogue-client"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	rogueCliDER, err := x509.CreateCertificate(rand.Reader, rogueCliTmpl, rogueCACert, &rogueCliKey.PublicKey, rogueCAKey)
	if err != nil {
		t.Fatalf("CreateCertificate(rogue client): %v", err)
	}
	untrustedClientCert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rogueCliDER}),
		keyPEM(rogueCliKey),
	)
	if err != nil {
		t.Fatalf("X509KeyPair(rogue client): %v", err)
	}

	return testPKI{
		caCertPEM:           caCertPEM,
		caPool:              pool,
		serverCertPath:      serverCertPath,
		serverKeyPath:       serverKeyPath,
		clientCAPath:        clientCAPath,
		validClientCert:     validClientCert,
		untrustedClientCert: untrustedClientCert,
	}
}

func startTestMultiDaemonTLS(t *testing.T, tlsCfg *config.TLSConfig) (*MultiDaemon, string, func()) {
	t.Helper()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{"main.go": "package main\n"})

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0

	reg := config.RegistryConfig{
		HTTPAddr: "127.0.0.1:0",
		TLS:      tlsCfg,
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{
		{Name: "test/repo", Config: cfg},
	}, "", "127.0.0.1:0", Options{
		Logf:            func(string, ...any) {},
		DisableTracesDB: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- md.ServeWithReady(ctx, http.NotFoundHandler(), func() { close(readyCh) })
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		cancel()
		_ = md.Close()
		t.Fatalf("ServeWithReady failed before ready: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		_ = md.Close()
		t.Fatalf("ServeWithReady timed out")
	}

	addr := md.BoundHTTPAddr()
	if addr == "" {
		cancel()
		_ = md.Close()
		t.Fatalf("BoundHTTPAddr() is empty")
	}
	cleanup := func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("ServeWithReady returned error on shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("ServeWithReady did not exit after cancel")
		}
		_ = md.Close()
	}
	return md, addr, cleanup
}

func TestMultiDaemon_TLS13EnforcementAndPlaintextDefault(t *testing.T) {
	// 1. Plaintext HTTP default when [tls] is unset.
	_, plainAddr, stopPlain := startTestMultiDaemonTLS(t, nil)
	resp, err := http.Get("http://" + plainAddr + "/health")
	if err != nil {
		stopPlain()
		t.Fatalf("plaintext GET /health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		stopPlain()
		t.Fatalf("plaintext GET /health status = %d, want 200", resp.StatusCode)
	}
	stopPlain()

	// 2. TLS 1.3 enabled: TLS 1.3 succeeds, TLS 1.2 is rejected.
	pki := generateTestPKI(t, t.TempDir())
	_, tlsAddr, stopTLS := startTestMultiDaemonTLS(t, &config.TLSConfig{
		CertFile: pki.serverCertPath,
		KeyFile:  pki.serverKeyPath,
	})
	defer stopTLS()

	cli13 := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pki.caPool,
				MinVersion: tls.VersionTLS13,
			},
		},
	}
	resp13, err := cli13.Get("https://" + tlsAddr + "/health")
	if err != nil {
		t.Fatalf("TLS 1.3 GET /health failed: %v", err)
	}
	_ = resp13.Body.Close()
	if resp13.StatusCode != http.StatusOK {
		t.Fatalf("TLS 1.3 GET /health status = %d, want 200", resp13.StatusCode)
	}
	if resp13.TLS == nil || resp13.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("expected negotiated TLS 1.3, got %+v", resp13.TLS)
	}

	// Client capped at TLS 1.2 must be rejected.
	cli12 := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pki.caPool,
				MinVersion: tls.VersionTLS12,
				MaxVersion: tls.VersionTLS12,
			},
		},
	}
	resp12, err := cli12.Get("https://" + tlsAddr + "/health")
	if err == nil {
		_ = resp12.Body.Close()
		t.Fatalf("expected TLS 1.2 client to be rejected, but got HTTP %d", resp12.StatusCode)
	}
}

func TestMultiDaemon_MTLSClientCertVerification(t *testing.T) {
	pki := generateTestPKI(t, t.TempDir())
	_, addr, stop := startTestMultiDaemonTLS(t, &config.TLSConfig{
		CertFile:          pki.serverCertPath,
		KeyFile:           pki.serverKeyPath,
		ClientCAFile:      pki.clientCAPath,
		RequireClientCert: true,
		MinVersion:        "1.3",
	})
	defer stop()

	// 1. Missing client cert -> rejected.
	cliNoCert := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pki.caPool,
				MinVersion: tls.VersionTLS13,
			},
		},
	}
	if resp, err := cliNoCert.Get("https://" + addr + "/health"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected mTLS to reject client without cert, got HTTP %d", resp.StatusCode)
	}

	// 2. Untrusted client cert -> rejected.
	cliUntrusted := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      pki.caPool,
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{pki.untrustedClientCert},
			},
		},
	}
	if resp, err := cliUntrusted.Get("https://" + addr + "/health"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected mTLS to reject untrusted client cert, got HTTP %d", resp.StatusCode)
	}

	// 3. Valid CA-signed client cert -> accepted.
	cliValid := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      pki.caPool,
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{pki.validClientCert},
			},
		},
	}
	resp, err := cliValid.Get("https://" + addr + "/health")
	if err != nil {
		t.Fatalf("mTLS valid client cert GET /health failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mTLS valid client cert status = %d, want 200", resp.StatusCode)
	}
}

func TestMultiDaemon_TLSMisconfiguredFailsClosed(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{"main.go": "package main\n"})

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0

	pki := generateTestPKI(t, tmp)
	reg := config.RegistryConfig{
		HTTPAddr: "127.0.0.1:0",
		TLS: &config.TLSConfig{
			CertFile:          pki.serverCertPath,
			KeyFile:           pki.serverKeyPath,
			RequireClientCert: true,
			// Missing ClientCAFile! Must fail closed.
		},
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{
		{Name: "test/repo", Config: cfg},
	}, "", "127.0.0.1:0", Options{
		Logf:            func(string, ...any) {},
		DisableTracesDB: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	if err := md.ServeWithReady(context.Background(), http.NotFoundHandler(), nil); err == nil {
		t.Fatalf("expected ServeWithReady to fail closed when require_client_cert=true without client_ca_file")
	}
}
