package CAManager

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockCAHierarchy struct {
	rootCert  *x509.Certificate
	rootKey   *ecdsa.PrivateKey
	rootPEM   string
	interCert *x509.Certificate
	interKey  *ecdsa.PrivateKey
	interPEM  string
}

func newMockCAHierarchy(t *testing.T, cnPrefix string) *mockCAHierarchy {
	t.Helper()
	now := time.Now().Add(-time.Hour)

	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cnPrefix + " Root CA"},
		NotBefore:             now,
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	rootPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}))

	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: cnPrefix + " Intermediate CA"},
		NotBefore:             now,
		NotAfter:              now.Add(180 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, rootCert, &interKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	interCert, err := x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatal(err)
	}
	interPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: interDER}))

	return &mockCAHierarchy{
		rootCert:  rootCert,
		rootKey:   rootKey,
		rootPEM:   rootPEM,
		interCert: interCert,
		interKey:  interKey,
		interPEM:  interPEM,
	}
}

func (h *mockCAHierarchy) signCSR(t *testing.T, csrPEM string, serial int64) (leafPEM, chainPEM, leafFP string, notBefore, notAfter time.Time) {
	t.Helper()
	blk, _ := pem.Decode([]byte(csrPEM))
	if blk == nil {
		t.Fatal("failed to decode CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := csr.CheckSignature(); err != nil {
		t.Fatal(err)
	}

	notBefore = time.Now().Add(-5 * time.Minute)
	notAfter = time.Now().Add(30 * 24 * time.Hour)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      csr.Subject,
		DNSNames:     csr.DNSNames,
		IPAddresses:  csr.IPAddresses,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, h.interCert, csr.PublicKey, h.interKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}))
	chainPEM = leafPEM + h.interPEM
	leafFP = certSHA256Hex(leafCert)
	return
}

type mockCAManagerServer struct {
	server    *httptest.Server
	ca        *mockCAHierarchy
	siteCAPEM string
	token     string

	mu            sync.Mutex
	serial        int64
	issueCount    int
	hbAction      string
	hbRevision    int64
	lastHB        *heartbeatRequest
	hbReceivedCh  chan heartbeatRequest
	issueOverride atomic.Bool
}

func newMockCAManagerServer(t *testing.T, token string) *mockCAManagerServer {
	t.Helper()
	ca := newMockCAHierarchy(t, "Biz")
	m := &mockCAManagerServer{
		ca:           ca,
		token:        token,
		serial:       100,
		hbAction:     "none",
		hbReceivedCh: make(chan heartbeatRequest, 16),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/issue/Singtel/Dev", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var req issueRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.serial++
		ser := m.serial
		m.issueCount++
		rev := m.hbRevision
		if req.RequiredRenewalRevision != nil {
			rev = *req.RequiredRenewalRevision
		}
		m.mu.Unlock()

		leafPEM, chainPEM, leafFP, nb, na := m.ca.signCSR(t, req.CSRPEM, ser)
		resp := issuedCertificateResponse{
			ID:              "cert-" + strings.TrimSpace(big.NewInt(ser).String()),
			CertificatePEM:  leafPEM,
			TLSChainPEM:     chainPEM,
			RootCAPEM:       m.ca.rootPEM,
			NotBefore:       nb.UTC().Format(time.RFC3339),
			NotAfter:        na.UTC().Format(time.RFC3339),
			RenewalRevision: rev,
			LeafSHA256:      leafFP,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/api/v1/heartbeat/Singtel/Dev", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var req heartbeatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		reqCopy := req
		m.lastHB = &reqCopy
		action := m.hbAction
		rev := m.hbRevision
		m.mu.Unlock()

		select {
		case m.hbReceivedCh <- req:
		default:
		}

		resp := heartbeatResponse{
			NextHeartbeatSeconds:    1,
			RequiredRenewalRevision: rev,
			Action:                  action,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	srv := httptest.NewTLSServer(mux)
	m.server = srv
	m.siteCAPEM = string(pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	}))
	return m
}

func (m *mockCAManagerServer) close() {
	m.server.Close()
}

func TestValidateAndNormalizeConfig(t *testing.T) {
	if _, err := NormalizeCAManagerURL("http://10.0.0.1:9443"); err == nil {
		t.Fatal("expected http:// to be rejected")
	}
	u, err := NormalizeCAManagerURL("10.0.0.1:9443")
	if err != nil || u != "https://10.0.0.1:9443" {
		t.Fatalf("unexpected normalized URL: %q err=%v", u, err)
	}
	if id := DefaultInstanceID("api", "10211150_8101"); !IsValidCAManagerScopeName(id) {
		t.Fatalf("invalid default instance id: %q", id)
	}

	tmp := t.TempDir()
	jsonPath := filepath.Join(tmp, "ca.json")
	content := `{
		"enabled": true,
		"project": "Singtel",
		"environment": "Dev",
		"instance_id": "svc-01",
		"host": "127.0.0.1",
		"state_file": "state/ca.json",
		"managers": [{
			"url": "127.0.0.1:9443",
			"token_file": "secrets/token",
			"root_ca_file": "certs/root.pem",
			"tls_ca_file": "certs/site.pem"
		}]
	}`
	if err := os.WriteFile(jsonPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadFromJSONFile(jsonPath)
	if err != nil {
		t.Fatalf("LoadFromJSONFile failed: %v", err)
	}
	if loaded.StateFile != filepath.Join(tmp, "state/ca.json") {
		t.Fatalf("unexpected resolved state_file: %s", loaded.StateFile)
	}
	if loaded.Managers[0].TokenFile != filepath.Join(tmp, "secrets/token") {
		t.Fatalf("unexpected resolved token_file: %s", loaded.Managers[0].TokenFile)
	}
}

func TestLoadFromTOMLFile(t *testing.T) {
	tmp := t.TempDir()

	// 1. Flat ca-managers.toml
	flatPath := filepath.Join(tmp, "ca-managers.toml")
	flatContent := `
enabled = true
project = "Singtel"
environment = "Dev"
instance_id = "myservice-dev-01"
host = "10.21.1.150"
sans = ["10.21.1.150", "svc.dev.example.com"]
state_file = "state/ca-manager-state.json"
records_dir = "records"

[[managers]]
url = "https://10.21.1.82:9443"
token_file = "/run/secrets/ca-1-token"
tls_ca_file = "ca-1-site-root.pem"
root_ca_file = "ca-1-root.pem"

[[managers]]
url = "10.21.1.82:9444"
token_file = "secrets/ca-2-token"
root_ca_file = "ca-2-root.pem"
`
	if err := os.WriteFile(flatPath, []byte(flatContent), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFromTOMLFile(flatPath)
	if err != nil {
		t.Fatalf("LoadFromTOMLFile (flat) failed: %v", err)
	}
	if !cfg.Enabled || cfg.Project != "Singtel" || cfg.Environment != "Dev" || cfg.InstanceID != "myservice-dev-01" {
		t.Fatalf("unexpected flat TOML config: %+v", cfg)
	}
	if cfg.StateFile != filepath.Join(tmp, "state/ca-manager-state.json") {
		t.Fatalf("unexpected resolved state_file: %s", cfg.StateFile)
	}
	if cfg.RecordsDir != filepath.Join(tmp, "records") {
		t.Fatalf("unexpected resolved records_dir: %s", cfg.RecordsDir)
	}
	if len(cfg.Managers) != 2 {
		t.Fatalf("expected 2 managers, got %d", len(cfg.Managers))
	}
	if cfg.Managers[0].TokenFile != "/run/secrets/ca-1-token" {
		t.Fatalf("absolute token_file should be preserved: %s", cfg.Managers[0].TokenFile)
	}
	if cfg.Managers[0].TLSCAFile != filepath.Join(tmp, "ca-1-site-root.pem") {
		t.Fatalf("unexpected resolved tls_ca_file: %s", cfg.Managers[0].TLSCAFile)
	}
	if cfg.Managers[1].TokenFile != filepath.Join(tmp, "secrets/ca-2-token") {
		t.Fatalf("unexpected resolved token_file[1]: %s", cfg.Managers[1].TokenFile)
	}
	validated, err := ValidateCAManagerConfig(cfg)
	if err != nil {
		t.Fatalf("ValidateCAManagerConfig failed: %v", err)
	}
	if validated.Managers[1].URL != "https://10.21.1.82:9444" {
		t.Fatalf("expected normalized URL, got %s", validated.Managers[1].URL)
	}

	// 2. Nested [ca_manager] section
	nestedPath := filepath.Join(tmp, "nested.toml")
	nestedContent := `
[ca_manager]
enabled = true
project = "Singtel"
environment = "Prod"
instance_id = "myservice-prod-01"
host = "10.21.2.10"
cert_dir = "tls"

[[ca_manager.managers]]
url = "https://10.21.2.82:9443"
token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
root_ca_file = "prod-root.pem"
`
	if err := os.WriteFile(nestedPath, []byte(nestedContent), 0600); err != nil {
		t.Fatal(err)
	}
	nestedCfg, err := LoadFromTOMLFile(nestedPath)
	if err != nil {
		t.Fatalf("LoadFromTOMLFile (nested) failed: %v", err)
	}
	if !nestedCfg.Enabled || nestedCfg.Environment != "Prod" || len(nestedCfg.Managers) != 1 {
		t.Fatalf("unexpected nested TOML config: %+v", nestedCfg)
	}
	if nestedCfg.Dir != filepath.Join(tmp, "tls") {
		t.Fatalf("unexpected resolved cert_dir: %s", nestedCfg.Dir)
	}
	if nestedCfg.Managers[0].RootCAFile != filepath.Join(tmp, "prod-root.pem") {
		t.Fatalf("unexpected resolved root_ca_file: %s", nestedCfg.Managers[0].RootCAFile)
	}
}

func TestOpenEnrollPersistRestoreAndRenew(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	mock := newMockCAManagerServer(t, token)
	defer mock.close()

	tmp := t.TempDir()
	tokenFile := filepath.Join(tmp, "token")
	rootFile := filepath.Join(tmp, "root.pem")
	siteFile := filepath.Join(tmp, "site.pem")
	recordsDir := filepath.Join(tmp, "records")

	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootFile, []byte(mock.ca.rootPEM), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siteFile, []byte(mock.siteCAPEM), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := CAManagerConfig{
		Enabled:     true,
		Project:     "Singtel",
		Environment: "Dev",
		InstanceID:  "svc-dev-01",
		Host:        "127.0.0.1",
		SANs:        []string{"svc.dev.local"},
		Dir:         filepath.Join(tmp, "tls"),
		RecordsDir:  recordsDir,
		Managers: []CAManagerNodeConfig{{
			URL:        mock.server.URL,
			TokenFile:  tokenFile,
			TLSCAFile:  siteFile,
			RootCAFile: rootFile,
		}},
		DefaultHeartbeat: 50 * time.Millisecond,
		MaxBackoff:       200 * time.Millisecond,
		Jitter:           func(d time.Duration) time.Duration { return d },
	}

	mgr, err := OpenCAManagerCertificate(context.Background(), cfg)
	if err != nil {
		t.Fatalf("OpenCAManagerCertificate failed: %v", err)
	}
	initialFP := mgr.CurrentLeafSHA256()
	if initialFP == "" {
		t.Fatal("expected non-empty initial leaf fingerprint")
	}
	if mgr.CurrentRecordPath() == "" {
		t.Fatal("expected issuance record to be written")
	}
	recBytes, err := os.ReadFile(mgr.CurrentRecordPath())
	if err != nil {
		t.Fatalf("read issuance record: %v", err)
	}
	if strings.Contains(string(recBytes), "PRIVATE KEY") {
		t.Fatal("issuance record must not contain private key")
	}

	// Verify dynamic GetCertificate works and contains both SANs
	cert, err := mgr.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil || cert == nil || cert.Leaf == nil {
		t.Fatalf("GetCertificate failed: %v", err)
	}
	if err := cert.Leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Fatalf("expected IP SAN 127.0.0.1: %v", err)
	}
	if err := cert.Leaf.VerifyHostname("svc.dev.local"); err != nil {
		t.Fatalf("expected DNS SAN svc.dev.local: %v", err)
	}

	// Trigger heartbeat renewal
	mock.mu.Lock()
	mock.hbAction = "renew"
	mock.hbRevision = 7
	mock.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mgr.RunRenewal(ctx)
		close(done)
	}()

	deadline := time.After(5 * time.Second)
	for {
		if mgr.CurrentLeafSHA256() != initialFP && mgr.CurrentRenewalRevision() == 7 {
			break
		}
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatalf("timed out waiting for renewal; fp=%s rev=%d", mgr.CurrentLeafSHA256(), mgr.CurrentRenewalRevision())
		case <-time.After(20 * time.Millisecond):
		}
	}
	renewedFP := mgr.CurrentLeafSHA256()
	cancel()
	<-done

	// Shut down CA Manager and verify offline restore from state file succeeds!
	mock.close()
	restored, err := OpenCAManagerCertificate(context.Background(), cfg)
	if err != nil {
		t.Fatalf("offline restore failed: %v", err)
	}
	if restored.CurrentLeafSHA256() != renewedFP {
		t.Fatalf("restored fp %s != renewed fp %s", restored.CurrentLeafSHA256(), renewedFP)
	}
}

func TestDualNodeFailoverAndInlinePEMUpdateConfig(t *testing.T) {
	const token = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	backup := newMockCAManagerServer(t, token)
	defer backup.close()

	// Create a closed local listener for unreachable primary node
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()

	cfg := CAManagerConfig{
		Enabled:     true,
		Project:     "Singtel",
		Environment: "Dev",
		InstanceID:  "svc-failover-01",
		Host:        "127.0.0.1",
		StateFile:   filepath.Join(t.TempDir(), "state.json"),
		Managers: []CAManagerNodeConfig{
			{
				URL:        "https://" + deadAddr,
				TokenValue: token,
				TLSCAPEM:   backup.siteCAPEM,
				RootCAPEM:  backup.ca.rootPEM,
			},
			{
				URL:        backup.server.URL,
				TokenValue: token,
				TLSCAPEM:   backup.siteCAPEM,
				RootCAPEM:  backup.ca.rootPEM,
			},
		},
		EnrollTimeout: 2 * time.Second,
	}

	mgr, err := OpenCAManagerCertificate(context.Background(), cfg)
	if err != nil {
		t.Fatalf("expected failover to backup manager, got error: %v", err)
	}
	if mgr.ActiveManagerURL() != backup.server.URL {
		t.Fatalf("expected active manager %s, got %s", backup.server.URL, mgr.ActiveManagerURL())
	}

	// Simulate Nacos UpdateConfig adding a second root CA PEM without disrupting active cert
	extraCA := newMockCAHierarchy(t, "NextRoot")
	updated := cfg
	updated.Managers = append([]CAManagerNodeConfig(nil), cfg.Managers...)
	updated.Managers[1].RootCAPEM = backup.ca.rootPEM + "\n" + extraCA.rootPEM
	if err := mgr.UpdateConfig(updated); err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	if mgr.ActiveManagerURL() != backup.server.URL {
		t.Fatalf("UpdateConfig lost active manager: got %s", mgr.ActiveManagerURL())
	}
	if cert, err := mgr.GetCertificate(nil); err != nil || cert == nil {
		t.Fatalf("UpdateConfig disrupted active cert: %v", err)
	}
}
