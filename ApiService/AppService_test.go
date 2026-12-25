package ApiService

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"testing"
	"time"
)

type staticCertProvider struct {
	cert *tls.Certificate
}

func (p staticCertProvider) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return p.cert, nil
}

func makeSelfSignedCert(t *testing.T) (*tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}, pool
}

func TestStartHttpApi_DynamicCertificateProvider(t *testing.T) {
	cert, pool := makeSelfSignedCert(t)

	// Pick an available ephemeral port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	svc := &AppService{}
	svc.SetCertificateProvider(staticCertProvider{cert: cert})
	svc.AddMapping("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pong"))
	})

	result := svc.StartHttpApi(addr, false)
	if err := result.Check(); err != nil {
		t.Fatalf("StartHttpApi with dynamic cert provider failed: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
		Timeout: 2 * time.Second,
	}
	resp, err := client.Get("https://" + addr + "/ping")
	if err != nil {
		t.Fatalf("HTTPS request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
}

func TestStartHttpApi_InvalidListenAddressReturnsError(t *testing.T) {
	svc := &AppService{}
	result := svc.StartHttpApi("127.0.0.1:notaport", false)

	select {
	case err, ok := <-result.Err:
		if !ok || err == nil {
			t.Fatalf("expected listen error, got err=%v ok=%v", err, ok)
		}
	case <-result.Ready:
		t.Fatal("ready should not close when listen address is invalid")
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for listen error")
	}
}

func TestHttpApiStartResult_CheckReturnsStartError(t *testing.T) {
	svc := &AppService{}
	result := svc.StartHttpApi("127.0.0.1:notaport", false)

	if err := result.Check(); err == nil {
		t.Fatal("expected start error")
	}
}

func TestStartHttpApi_InvalidAddrAnyAddressReturnsError(t *testing.T) {
	svc := &AppService{}
	result := svc.StartHttpApi("invalid-address", true)

	select {
	case err, ok := <-result.Err:
		if !ok || err == nil {
			t.Fatalf("expected addrAny split error, got err=%v ok=%v", err, ok)
		}
	case <-result.Ready:
		t.Fatal("ready should not close when addrAny address is invalid")
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for addrAny error")
	}
}
