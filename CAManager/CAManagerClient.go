package CAManager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type issueRequest struct {
	CSRPEM                  string `json:"csr_pem"`
	RequiredRenewalRevision *int64 `json:"required_renewal_revision,omitempty"`
}

type issuedCertificateResponse struct {
	ID              string `json:"id"`
	CertificatePEM  string `json:"certificate_pem"`
	TLSChainPEM     string `json:"tls_chain_pem"`
	RootCAPEM       string `json:"root_ca_pem"`
	NotBefore       string `json:"not_before"`
	NotAfter        string `json:"not_after"`
	RenewalRevision int64  `json:"renewal_revision"`
	LeafSHA256      string `json:"leaf_sha256"`
}

type heartbeatRequest struct {
	InstanceID        string   `json:"instance_id"`
	LeafSHA256        string   `json:"leaf_sha256,omitempty"`
	TrustedRootSHA256 []string `json:"trusted_root_sha256,omitempty"`
	RenewalState      string   `json:"renewal_state,omitempty"`
}

type heartbeatResponse struct {
	NextHeartbeatSeconds     int    `json:"next_heartbeat_seconds"`
	RequiredRenewalRevision  int64  `json:"required_renewal_revision"`
	Action                   string `json:"action"`
	ActiveRootSHA256         string `json:"active_root_sha256,omitempty"`
	ActiveIntermediateSHA256 string `json:"active_intermediate_sha256,omitempty"`
	RenewAfterSeconds        int    `json:"renew_after_seconds,omitempty"`
}

type caManagerErrorBody struct {
	Error string `json:"error"`
}

type caManagerAPIError struct {
	StatusCode int
	Message    string
	RetryAfter time.Duration
	ManagerURL string
}

func (e *caManagerAPIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("CA Manager %s returned HTTP %d: %s", e.ManagerURL, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("CA Manager %s returned HTTP %d", e.ManagerURL, e.StatusCode)
}

type cachedTransport struct {
	hash      [32]byte
	hasCA     bool
	transport *http.Transport
}

type caManagerTransportPool struct {
	mu    sync.Mutex
	items map[string]*cachedTransport
}

func newCAManagerTransportPool() *caManagerTransportPool {
	return &caManagerTransportPool{
		items: make(map[string]*cachedTransport),
	}
}

func (p *caManagerTransportPool) get(node CAManagerNodeConfig) (*http.Transport, error) {
	var (
		caPEM  []byte
		caHash [32]byte
		hasCA  bool
	)
	switch {
	case node.TLSCAPEM != "":
		caPEM = []byte(node.TLSCAPEM)
		caHash = sha256.Sum256(caPEM)
		hasCA = true
	case node.TLSCAFile != "":
		var err error
		caPEM, err = os.ReadFile(node.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA Manager TLS CA file %s: %w", node.TLSCAFile, err)
		}
		caHash = sha256.Sum256(caPEM)
		hasCA = true
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if existing, ok := p.items[node.URL]; ok && existing.hasCA == hasCA && existing.hash == caHash {
		return existing.transport, nil
	}

	var rootCAs *x509.CertPool
	if hasCA {
		certs, err := parsePEMCertificates(caPEM)
		if err != nil {
			return nil, fmt.Errorf("parse CA Manager TLS CA for %s: %w", node.URL, err)
		}
		rootCAs = x509.NewCertPool()
		for _, c := range certs {
			rootCAs.AddCert(c)
		}
	}

	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
		},
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if old, ok := p.items[node.URL]; ok {
		old.transport.CloseIdleConnections()
	}
	p.items[node.URL] = &cachedTransport{
		hash:      caHash,
		hasCA:     hasCA,
		transport: tr,
	}
	return tr, nil
}

func (p *caManagerTransportPool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range p.items {
		item.transport.CloseIdleConnections()
	}
	p.items = make(map[string]*cachedTransport)
}

func (p *caManagerTransportPool) postJSON(
	ctx context.Context,
	node CAManagerNodeConfig,
	endpointPath string,
	timeout time.Duration,
	reqBody any,
	expectedStatus int,
	respOut any,
) error {
	token, err := loadNodeToken(node)
	if err != nil {
		return fmt.Errorf("load token for %s: %w", node.URL, err)
	}
	transport, err := p.get(node)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullURL := node.URL + endpointPath
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, fullURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request %s failed: %w", node.URL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, caManagerMaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response from %s: %w", node.URL, err)
	}
	if len(body) > caManagerMaxResponseBytes {
		return fmt.Errorf("response from %s exceeded %d bytes", node.URL, caManagerMaxResponseBytes)
	}

	if resp.StatusCode != expectedStatus {
		apiErr := &caManagerAPIError{
			StatusCode: resp.StatusCode,
			ManagerURL: node.URL,
		}
		var errBody caManagerErrorBody
		if json.Unmarshal(body, &errBody) == nil && errBody.Error != "" {
			apiErr.Message = errBody.Error
		}
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, convErr := strconv.Atoi(ra); convErr == nil && secs > 0 {
				apiErr.RetryAfter = time.Duration(secs) * time.Second
			}
		}
		return apiErr
	}

	if respOut != nil {
		if err := json.Unmarshal(body, respOut); err != nil {
			return fmt.Errorf("decode response from %s: %w", node.URL, err)
		}
	}
	return nil
}

func loadNodeToken(node CAManagerNodeConfig) (string, error) {
	if token := strings.TrimSpace(node.TokenValue); token != "" {
		if strings.ContainsAny(token, "\r\n") {
			return "", errors.New("inline token contains multiple lines")
		}
		return token, nil
	}
	return readTokenFile(node.TokenFile)
}

func readTokenFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	if strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("token file %s contains multiple lines", path)
	}
	return token, nil
}

func certSHA256Hex(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func parsePEMCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, errors.New("no PEM certificates found")
	}
	return certs, nil
}

func loadTrustedRoots(node CAManagerNodeConfig) (*x509.CertPool, map[string]*x509.Certificate, []string, error) {
	var (
		data []byte
		err  error
	)
	if node.RootCAPEM != "" {
		data = []byte(node.RootCAPEM)
	} else {
		data, err = os.ReadFile(node.RootCAFile)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read business root CA file %s: %w", node.RootCAFile, err)
		}
	}
	certs, err := parsePEMCertificates(data)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse business root CA for %s: %w", node.URL, err)
	}
	pool := x509.NewCertPool()
	byFP := make(map[string]*x509.Certificate, len(certs))
	fingerprints := make([]string, 0, len(certs))
	for _, cert := range certs {
		fp := certSHA256Hex(cert)
		if _, dup := byFP[fp]; dup {
			continue
		}
		pool.AddCert(cert)
		byFP[fp] = cert
		if len(fingerprints) < caManagerMaxTrustedRoots {
			fingerprints = append(fingerprints, fp)
		}
	}
	return pool, byFP, fingerprints, nil
}
