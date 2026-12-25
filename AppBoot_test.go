package AppCommon

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/tauruscorpius/appcommon/CAManager"
	"github.com/tauruscorpius/appcommon/Log"
	"github.com/tauruscorpius/appcommon/Lookup/LookupArgs"
	"github.com/tauruscorpius/appcommon/Lookup/LookupConsts"
)

func startBootTestCAManager(t *testing.T, token string) (serverURL, siteCAPEM, rootCAPEM string, cleanup func()) {
	t.Helper()
	now := time.Now().Add(-time.Hour)

	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "BootTest Root CA"},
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
	rootCAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}))

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/issue/Singtel/Dev", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var req struct {
			CSRPEM string `json:"csr_pem"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
			return
		}
		blk, _ := pem.Decode([]byte(req.CSRPEM))
		csr, err := x509.ParseCertificateRequest(blk.Bytes)
		if err != nil {
			http.Error(w, `{"error":"bad csr"}`, http.StatusBadRequest)
			return
		}
		leafTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(10),
			Subject:      csr.Subject,
			DNSNames:     csr.DNSNames,
			IPAddresses:  csr.IPAddresses,
			NotBefore:    now,
			NotAfter:     now.Add(30 * 24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, rootCert, csr.PublicKey, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(leafDER)
		leafPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":               "boot-cert-1",
			"certificate_pem":  leafPEM,
			"tls_chain_pem":    leafPEM,
			"root_ca_pem":      rootCAPEM,
			"renewal_revision": 1,
			"leaf_sha256":      hex.EncodeToString(sum[:]),
		})
	})
	mux.HandleFunc("/api/v1/heartbeat/Singtel/Dev", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"next_heartbeat_seconds": 60,
			"action":                 "none",
		})
	})

	srv := httptest.NewTLSServer(mux)
	siteCAPEM = string(pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	}))
	return srv.URL, siteCAPEM, rootCAPEM, srv.Close
}

func TestBootInitVariadicConfigs(t *testing.T) {
	args := LookupArgs.GetLookupAppArgs()
	args.ServerHost = "127.0.0.1:18080"
	args.Identifier = "127001_18080"
	args.NodeLookup = []string{"127.0.0.1:19000"}

	logDir := t.TempDir()
	logCfg := &Log.RollingLogConfig{Dir: logDir}

	// 1. Only RollingLogConfig (backward compatible)
	if !BootInit(LookupConsts.ServiceNodeType("testsvc"), logCfg) {
		t.Fatal("BootInit with RollingLogConfig should succeed")
	}
	if GetCAManagerCertificate() != nil {
		t.Fatal("expected nil CAManagerCertificate when not configured")
	}

	// 2. Unsupported config type returns false
	if BootInit(LookupConsts.ServiceNodeType("testsvc"), logCfg, "unsupported") {
		t.Fatal("BootInit with unsupported config type should fail")
	}

	// 3. CAManagerConfig with Enabled=false does not activate CA Manager
	disabledCA := &CAManager.CAManagerConfig{Enabled: false}
	if !BootInit(LookupConsts.ServiceNodeType("testsvc"), logCfg, disabledCA) {
		t.Fatal("BootInit with disabled CAManagerConfig should succeed")
	}
	if GetCAManagerCertificate() != nil {
		t.Fatal("expected nil CAManagerCertificate when Enabled=false")
	}

	// 4. CAManagerConfig with Enabled=true + RollingLogConfig initializes CA Manager
	const token = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	srvURL, siteCAPEM, rootCAPEM, cleanup := startBootTestCAManager(t, token)
	defer cleanup()
	defer resetCAManagerCertificate()

	caCfg := &CAManager.CAManagerConfig{
		Enabled:     true,
		Project:     "Singtel",
		Environment: "Dev",
		Dir:         filepath.Join(t.TempDir(), "ca-state"),
		Managers: []CAManager.CAManagerNodeConfig{{
			URL:        srvURL,
			TokenValue: token,
			TLSCAPEM:   siteCAPEM,
			RootCAPEM:  rootCAPEM,
		}},
	}
	// Pass CAManagerConfig before RollingLogConfig to verify order-independence
	if !BootInit(LookupConsts.ServiceNodeType("testsvc"), caCfg, logCfg) {
		t.Fatal("BootInit with enabled CAManagerConfig should succeed")
	}
	certMgr := GetCAManagerCertificate()
	if certMgr == nil {
		t.Fatal("expected active CAManagerCertificate")
	}
	if certMgr.CurrentLeafSHA256() == "" {
		t.Fatal("expected enrolled leaf certificate")
	}
	cert, err := certMgr.GetCertificate(nil)
	if err != nil || cert == nil || cert.Leaf == nil {
		t.Fatalf("GetCertificate failed: %v", err)
	}
	if err := cert.Leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Fatalf("expected Host defaulted from LookupArgs.ServerHost (127.0.0.1): %v", err)
	}
}
