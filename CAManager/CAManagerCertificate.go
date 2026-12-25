package CAManager

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tauruscorpius/appcommon/Log"
)

const (
	caManagerStateFileName = "ca-manager-state.json"

	renewalStateIdle    = "idle"
	renewalStateIssuing = "issuing"
	renewalStateFailed  = "failed"

	heartbeatActionNone         = "none"
	heartbeatActionRenew        = "renew"
	heartbeatActionWaitForTrust = "wait_for_trust"
	heartbeatActionUnavailable  = "unavailable"
)

type persistedCAState struct {
	ManagerURL      string `json:"manager_url"`
	Project         string `json:"project"`
	Environment     string `json:"environment"`
	CertificateID   string `json:"certificate_id"`
	RenewalRevision int64  `json:"renewal_revision"`
	LeafSHA256      string `json:"leaf_sha256"`
	RootSHA256      string `json:"root_sha256"`
	NotBefore       string `json:"not_before"`
	NotAfter        string `json:"not_after"`
	CertificatePEM  string `json:"certificate_pem"`
	TLSChainPEM     string `json:"tls_chain_pem"`
	RootCAPEM       string `json:"root_ca_pem"`
	PrivateKeyPEM   string `json:"private_key_pem"`
}

type issuanceRecord struct {
	Project         string `json:"project"`
	Environment     string `json:"environment"`
	ManagerURL      string `json:"manager_url"`
	CertificateID   string `json:"certificate_id"`
	RenewalRevision int64  `json:"renewal_revision"`
	RootSHA256      string `json:"root_sha256"`
	LeafSHA256      string `json:"leaf_sha256"`
	NotBefore       string `json:"not_before"`
	NotAfter        string `json:"not_after"`
	RootCAPEM       string `json:"root_ca_pem"`
	CertificatePEM  string `json:"certificate_pem"`
	TLSChainPEM     string `json:"tls_chain_pem"`
	RecordedAt      string `json:"recorded_at"`
}

// CAManagerCertificate manages a TLS leaf certificate via one or more CA Manager nodes.
type CAManagerCertificate struct {
	statePath  string
	transports *caManagerTransportPool

	mu            sync.Mutex
	cfg           CAManagerConfig
	activeManager int
	state         *persistedCAState
	recordPath    string
	renewalState  string

	current atomic.Pointer[tls.Certificate]
}

// OpenCAManagerCertificate restores a valid persisted certificate or enrolls a new one
// from the configured CA Manager nodes in priority order.
func OpenCAManagerCertificate(ctx context.Context, cfg CAManagerConfig) (*CAManagerCertificate, error) {
	validated, err := ValidateCAManagerConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(validated.StateFile), 0700); err != nil {
		return nil, fmt.Errorf("create CA Manager state directory %s: %w", filepath.Dir(validated.StateFile), err)
	}
	if validated.RecordsDir != "" {
		if err := os.MkdirAll(validated.RecordsDir, 0700); err != nil {
			return nil, fmt.Errorf("create CA Manager records directory %s: %w", validated.RecordsDir, err)
		}
	}

	source := &CAManagerCertificate{
		cfg:          validated,
		statePath:    validated.StateFile,
		transports:   newCAManagerTransportPool(),
		renewalState: renewalStateIdle,
	}

	if err := source.loadPersistedState(); err != nil {
		Log.Warnf("Ignoring persisted CA Manager TLS state at %s: %v\n", source.statePath, err)
	}

	if source.current.Load() == nil {
		if err := source.enrollAcrossManagers(ctx, 0); err != nil {
			source.transports.closeAll()
			return nil, err
		}
	}

	return source, nil
}

// UpdateConfig hot-reloads CA Manager configuration (for example from a Nacos listener)
// without disrupting the currently active TLS certificate.
func (s *CAManagerCertificate) UpdateConfig(next CAManagerConfig) error {
	s.mu.Lock()
	cur := s.cfg
	s.mu.Unlock()

	if strings.TrimSpace(next.Host) == "" && len(next.SANs) == 0 {
		next.Host = cur.Host
		next.SANs = append([]string(nil), cur.SANs...)
	}
	if strings.TrimSpace(next.InstanceID) == "" {
		next.InstanceID = cur.InstanceID
	}
	if strings.TrimSpace(next.StateFile) == "" && strings.TrimSpace(next.Dir) == "" {
		next.StateFile = cur.StateFile
		next.Dir = cur.Dir
	}
	if strings.TrimSpace(next.RecordsDir) == "" {
		next.RecordsDir = cur.RecordsDir
	}
	if next.Now == nil {
		next.Now = cur.Now
	}
	if next.DefaultHeartbeat <= 0 {
		next.DefaultHeartbeat = cur.DefaultHeartbeat
	}
	if next.MaxBackoff <= 0 {
		next.MaxBackoff = cur.MaxBackoff
	}
	if next.EnrollTimeout <= 0 {
		next.EnrollTimeout = cur.EnrollTimeout
	}
	if next.HeartbeatTimeout <= 0 {
		next.HeartbeatTimeout = cur.HeartbeatTimeout
	}
	if next.Jitter == nil {
		next.Jitter = cur.Jitter
	}

	validated, err := ValidateCAManagerConfig(next)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	activeURL := ""
	if s.activeManager >= 0 && s.activeManager < len(s.cfg.Managers) {
		activeURL = s.cfg.Managers[s.activeManager].URL
	}
	s.cfg = validated
	s.activeManager = 0
	for i, node := range validated.Managers {
		if node.URL == activeURL {
			s.activeManager = i
			break
		}
	}
	return nil
}

// GetCertificate returns the currently active TLS certificate for incoming handshakes.
func (s *CAManagerCertificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := s.current.Load()
	if cert == nil {
		return nil, errors.New("no CA Manager TLS certificate is currently loaded")
	}
	return cert, nil
}

// ActiveManagerURL returns the URL of the CA Manager that issued the currently loaded certificate.
func (s *CAManagerCertificate) ActiveManagerURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeManager >= 0 && s.activeManager < len(s.cfg.Managers) {
		return s.cfg.Managers[s.activeManager].URL
	}
	return ""
}

// CurrentLeafSHA256 returns the lowercase hex SHA-256 fingerprint of the active leaf certificate.
func (s *CAManagerCertificate) CurrentLeafSHA256() string {
	cert := s.current.Load()
	if cert == nil || cert.Leaf == nil {
		return ""
	}
	return certSHA256Hex(cert.Leaf)
}

// CurrentRecordPath returns the path of the most recently written issuance record, if enabled.
func (s *CAManagerCertificate) CurrentRecordPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordPath
}

// CurrentRenewalRevision returns the renewal revision recorded for the active certificate.
func (s *CAManagerCertificate) CurrentRenewalRevision() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		return 0
	}
	return s.state.RenewalRevision
}

func (s *CAManagerCertificate) snapshotConfig() (CAManagerConfig, int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfgCopy := s.cfg
	cfgCopy.Managers = append([]CAManagerNodeConfig(nil), s.cfg.Managers...)
	cfgCopy.SANs = append([]string(nil), s.cfg.SANs...)
	idx := s.activeManager
	if idx < 0 || idx >= len(cfgCopy.Managers) {
		idx = 0
	}
	return cfgCopy, idx, s.renewalState
}

func (s *CAManagerCertificate) loadPersistedState() error {
	raw, err := os.ReadFile(s.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.Chmod(s.statePath, 0600); err != nil {
		return err
	}
	var st persistedCAState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("parse state JSON: %w", err)
	}

	cfg, _, _ := s.snapshotConfig()
	if st.Project != cfg.Project || st.Environment != cfg.Environment {
		return fmt.Errorf("persisted state scope %s/%s does not match configured %s/%s",
			st.Project, st.Environment, cfg.Project, cfg.Environment)
	}
	managerIdx := findManagerIndex(cfg.Managers, st.ManagerURL)
	if managerIdx < 0 {
		return fmt.Errorf("persisted issuing manager %q is not in configured managers", st.ManagerURL)
	}
	tlsCert, leafSHA, rootSHA, err := verifyCertificateBundle(
		cfg.Managers[managerIdx],
		st.RootCAPEM,
		st.CertificatePEM,
		st.TLSChainPEM,
		st.PrivateKeyPEM,
		st.LeafSHA256,
		cfg.SANs,
		cfg.Now(),
	)
	if err != nil {
		return fmt.Errorf("verify persisted certificate: %w", err)
	}
	st.LeafSHA256 = leafSHA
	st.RootSHA256 = rootSHA

	s.mu.Lock()
	s.activeManager = managerIdx
	s.state = &st
	s.mu.Unlock()
	s.current.Store(&tlsCert)

	Log.Criticalf("Loaded persisted CA Manager TLS certificate (project=%s env=%s manager=%s id=%s revision=%d leaf_sha256=%s expires=%s)\n",
		cfg.Project, cfg.Environment, st.ManagerURL, st.CertificateID, st.RenewalRevision,
		leafSHA, tlsCert.Leaf.NotAfter.UTC().Format(time.RFC3339))
	return nil
}

func findManagerIndex(managers []CAManagerNodeConfig, managerURL string) int {
	for i, m := range managers {
		if m.URL == managerURL {
			return i
		}
	}
	return -1
}

func (s *CAManagerCertificate) enrollAcrossManagers(ctx context.Context, startIdx int) error {
	cfg, _, _ := s.snapshotConfig()
	var errs []string
	n := len(cfg.Managers)
	for offset := 0; offset < n; offset++ {
		idx := (startIdx + offset) % n
		err := s.enrollWithManager(ctx, idx, nil)
		if err == nil {
			return nil
		}
		Log.Warnf("CA Manager enrollment via %s failed: %v\n", cfg.Managers[idx].URL, err)
		errs = append(errs, fmt.Sprintf("%s: %v", cfg.Managers[idx].URL, err))
	}
	return fmt.Errorf("all CA Manager nodes failed to issue certificate (%s)", strings.Join(errs, "; "))
}

func (s *CAManagerCertificate) enrollWithManager(ctx context.Context, managerIdx int, requiredRevision *int64) error {
	cfg, _, _ := s.snapshotConfig()
	if managerIdx < 0 || managerIdx >= len(cfg.Managers) {
		return fmt.Errorf("invalid CA Manager index %d", managerIdx)
	}
	node := cfg.Managers[managerIdx]

	_, keyPEM, csrPEM, err := generateLeafKeyAndCSR(cfg.SANs)
	if err != nil {
		return fmt.Errorf("generate CSR: %w", err)
	}

	reqBody := issueRequest{
		CSRPEM:                  string(csrPEM),
		RequiredRenewalRevision: requiredRevision,
	}
	endpoint := fmt.Sprintf("/api/v1/issue/%s/%s",
		url.PathEscape(cfg.Project), url.PathEscape(cfg.Environment))

	var resp issuedCertificateResponse
	if err := s.transports.postJSON(ctx, node, endpoint, cfg.EnrollTimeout, reqBody, http.StatusCreated, &resp); err != nil {
		return err
	}

	if requiredRevision != nil && resp.RenewalRevision != *requiredRevision {
		return fmt.Errorf("CA Manager %s issued renewal_revision=%d, want %d",
			node.URL, resp.RenewalRevision, *requiredRevision)
	}

	now := cfg.Now()
	tlsCert, leafSHA, rootSHA, err := verifyCertificateBundle(
		node,
		resp.RootCAPEM,
		resp.CertificatePEM,
		resp.TLSChainPEM,
		string(keyPEM),
		resp.LeafSHA256,
		cfg.SANs,
		now,
	)
	if err != nil {
		return fmt.Errorf("verify certificate from %s (id=%s): %w", node.URL, resp.ID, err)
	}

	var recPath string
	if cfg.RecordsDir != "" {
		rec := issuanceRecord{
			Project:         cfg.Project,
			Environment:     cfg.Environment,
			ManagerURL:      node.URL,
			CertificateID:   resp.ID,
			RenewalRevision: resp.RenewalRevision,
			RootSHA256:      rootSHA,
			LeafSHA256:      leafSHA,
			NotBefore:       tlsCert.Leaf.NotBefore.UTC().Format(time.RFC3339),
			NotAfter:        tlsCert.Leaf.NotAfter.UTC().Format(time.RFC3339),
			RootCAPEM:       resp.RootCAPEM,
			CertificatePEM:  resp.CertificatePEM,
			TLSChainPEM:     resp.TLSChainPEM,
			RecordedAt:      now.UTC().Format(time.RFC3339),
		}
		recPath, err = saveIssuanceRecord(cfg.RecordsDir, rec)
		if err != nil {
			return fmt.Errorf("save issuance record: %w", err)
		}
	}

	newState := &persistedCAState{
		ManagerURL:      node.URL,
		Project:         cfg.Project,
		Environment:     cfg.Environment,
		CertificateID:   resp.ID,
		RenewalRevision: resp.RenewalRevision,
		LeafSHA256:      leafSHA,
		RootSHA256:      rootSHA,
		NotBefore:       tlsCert.Leaf.NotBefore.UTC().Format(time.RFC3339),
		NotAfter:        tlsCert.Leaf.NotAfter.UTC().Format(time.RFC3339),
		CertificatePEM:  resp.CertificatePEM,
		TLSChainPEM:     resp.TLSChainPEM,
		RootCAPEM:       resp.RootCAPEM,
		PrivateKeyPEM:   string(keyPEM),
	}
	stateJSON, err := json.MarshalIndent(newState, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	if err := writeFileAtomic(s.statePath, stateJSON, 0600); err != nil {
		return fmt.Errorf("save state %s: %w", s.statePath, err)
	}

	s.current.Store(&tlsCert)
	s.mu.Lock()
	if idx := findManagerIndex(s.cfg.Managers, node.URL); idx >= 0 {
		s.activeManager = idx
	} else {
		s.activeManager = managerIdx
	}
	s.state = newState
	if recPath != "" {
		s.recordPath = recPath
	}
	s.mu.Unlock()

	Log.Criticalf("Loaded new CA Manager TLS certificate (project=%s env=%s manager=%s id=%s revision=%d leaf_sha256=%s expires=%s)\n",
		cfg.Project, cfg.Environment, node.URL, resp.ID, resp.RenewalRevision,
		leafSHA, tlsCert.Leaf.NotAfter.UTC().Format(time.RFC3339))
	return nil
}

func saveIssuanceRecord(recordsDir string, rec issuanceRecord) (string, error) {
	if err := os.MkdirAll(recordsDir, 0700); err != nil {
		return "", err
	}
	namePrefix := sanitizeFileToken(rec.CertificateID)
	if namePrefix == "" {
		namePrefix = "cert"
	}
	suffix := rec.LeafSHA256
	if len(suffix) > 12 {
		suffix = suffix[:12]
	}
	path := filepath.Join(recordsDir, fmt.Sprintf("%s-%s.json", namePrefix, suffix))
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(path, data, 0600); err != nil {
		return "", err
	}
	return path, nil
}

func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type renewResult struct {
	err error
}

// RunRenewal runs the CA Manager heartbeat and automatic certificate renewal loop until ctx is cancelled.
func (s *CAManagerCertificate) RunRenewal(ctx context.Context) {
	defer s.transports.closeAll()

	renewDoneCh := make(chan renewResult, 1)
	var (
		renewInFlight       bool
		consecutiveHBFails  int
		consecutiveRenFails int
		scheduledRenewAt    time.Time
		scheduledRevision   *int64
		renewBackoffUntil   time.Time
		lastLoggedAction    string
	)

	startRenewal := func(managerIdx int, targetRev *int64, allowFailover bool) {
		renewInFlight = true
		s.setRenewalState(renewalStateIssuing)
		var revCopy *int64
		if targetRev != nil {
			v := *targetRev
			revCopy = &v
		}
		go func() {
			var err error
			if allowFailover {
				err = s.enrollAcrossManagers(ctx, managerIdx)
			} else {
				err = s.enrollWithManager(ctx, managerIdx, revCopy)
			}
			renewDoneCh <- renewResult{err: err}
		}()
	}

	for ctx.Err() == nil {
		cfg, managerIdx, renState := s.snapshotConfig()
		node := cfg.Managers[managerIdx]
		now := cfg.Now()

		resp, hbErr := s.sendHeartbeat(ctx, cfg, node, renState)
		var waitDuration time.Duration

		if hbErr != nil {
			consecutiveHBFails++
			waitDuration = heartbeatBackoff(cfg, consecutiveHBFails, hbErr)
			Log.Warnf("CA Manager heartbeat to %s failed (attempt=%d, retry_in=%s): %v\n",
				node.URL, consecutiveHBFails, waitDuration.Round(time.Millisecond), hbErr)

			// Only failover when the current certificate is actually expired and backup managers exist.
			if !renewInFlight && len(cfg.Managers) > 1 && s.isCurrentExpired(now) && !now.Before(renewBackoffUntil) {
				Log.Warnf("Active TLS certificate expired while %s is unreachable; attempting failover enrollment\n", node.URL)
				startRenewal((managerIdx+1)%len(cfg.Managers), nil, true)
			}
		} else {
			consecutiveHBFails = 0
			baseInterval := cfg.DefaultHeartbeat
			if resp.NextHeartbeatSeconds >= 1 {
				baseInterval = time.Duration(resp.NextHeartbeatSeconds) * time.Second
			}
			waitDuration = applyJitter(cfg, baseInterval)

			if resp.Action != lastLoggedAction {
				if resp.Action != heartbeatActionNone {
					Log.Criticalf("CA Manager %s heartbeat action=%s required_revision=%d renew_after=%ds\n",
						node.URL, resp.Action, resp.RequiredRenewalRevision, resp.RenewAfterSeconds)
				}
				lastLoggedAction = resp.Action
			}

			switch resp.Action {
			case heartbeatActionWaitForTrust, heartbeatActionUnavailable:
				scheduledRenewAt = time.Time{}
				scheduledRevision = nil
			case heartbeatActionRenew:
				targetRev := resp.RequiredRenewalRevision
				if !renewInFlight {
					if resp.RenewAfterSeconds > 0 {
						if scheduledRenewAt.IsZero() || scheduledRevision == nil || *scheduledRevision != targetRev {
							scheduledRenewAt = now.Add(time.Duration(resp.RenewAfterSeconds) * time.Second)
							scheduledRevision = &targetRev
						}
					} else {
						if scheduledRenewAt.IsZero() || scheduledRevision == nil || *scheduledRevision != targetRev {
							scheduledRenewAt = now
							scheduledRevision = &targetRev
						}
					}
					if !scheduledRenewAt.IsZero() && !now.Before(scheduledRenewAt) && !now.Before(renewBackoffUntil) {
						startRenewal(managerIdx, &targetRev, false)
					} else if !scheduledRenewAt.IsZero() && scheduledRenewAt.After(now) {
						if until := scheduledRenewAt.Sub(now); until < waitDuration {
							waitDuration = until
						}
					}
				}
			case heartbeatActionNone:
				scheduledRenewAt = time.Time{}
				scheduledRevision = nil
				if !renewInFlight && s.isExpiryRenewalDue(now) && !now.Before(renewBackoffUntil) {
					Log.Criticalf("Local TLS certificate entered expiry renewal window; renewing via %s\n", node.URL)
					startRenewal(managerIdx, nil, false)
				}
			default:
				Log.Warnf("CA Manager %s returned unknown heartbeat action %q\n", node.URL, resp.Action)
			}
		}

		timer := time.NewTimer(waitDuration)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case res := <-renewDoneCh:
			timer.Stop()
			renewInFlight = false
			if res.err == nil {
				consecutiveRenFails = 0
				renewBackoffUntil = time.Time{}
				scheduledRenewAt = time.Time{}
				scheduledRevision = nil
				lastLoggedAction = ""
				s.setRenewalState(renewalStateIdle)
				// Loop immediately to report the newly loaded leaf_sha256.
				continue
			}

			var apiErr *caManagerAPIError
			if errors.As(res.err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
				Log.Warnf("CA Manager renewal returned 409 Conflict; refreshing heartbeat target: %v\n", res.err)
				scheduledRenewAt = time.Time{}
				scheduledRevision = nil
				s.setRenewalState(renewalStateIdle)
				consecutiveRenFails++
				if consecutiveRenFails > 1 {
					renewBackoffUntil = cfg.Now().Add(time.Second)
				}
				// Loop immediately to refresh heartbeat target.
				continue
			}

			consecutiveRenFails++
			backoff := renewalBackoff(cfg, consecutiveRenFails, res.err)
			renewBackoffUntil = cfg.Now().Add(backoff)
			s.setRenewalState(renewalStateFailed)
			Log.Errorf("CA Manager certificate renewal failed (attempt=%d, retry_in=%s): %v\n",
				consecutiveRenFails, backoff.Round(time.Millisecond), res.err)
		case <-timer.C:
		}
	}
}

func (s *CAManagerCertificate) setRenewalState(state string) {
	s.mu.Lock()
	s.renewalState = state
	s.mu.Unlock()
}

func (s *CAManagerCertificate) sendHeartbeat(ctx context.Context, cfg CAManagerConfig, node CAManagerNodeConfig, renewalState string) (heartbeatResponse, error) {
	_, _, trustedRoots, err := loadTrustedRoots(node)
	if err != nil {
		return heartbeatResponse{}, err
	}
	reqBody := heartbeatRequest{
		InstanceID:        cfg.InstanceID,
		LeafSHA256:        s.CurrentLeafSHA256(),
		TrustedRootSHA256: trustedRoots,
		RenewalState:      renewalState,
	}
	endpoint := fmt.Sprintf("/api/v1/heartbeat/%s/%s",
		url.PathEscape(cfg.Project), url.PathEscape(cfg.Environment))

	var resp heartbeatResponse
	if err := s.transports.postJSON(ctx, node, endpoint, cfg.HeartbeatTimeout, reqBody, http.StatusOK, &resp); err != nil {
		return heartbeatResponse{}, err
	}
	return resp, nil
}

func (s *CAManagerCertificate) isCurrentExpired(now time.Time) bool {
	cert := s.current.Load()
	if cert == nil || cert.Leaf == nil {
		return true
	}
	return !now.Before(cert.Leaf.NotAfter)
}

func (s *CAManagerCertificate) isExpiryRenewalDue(now time.Time) bool {
	cert := s.current.Load()
	if cert == nil || cert.Leaf == nil {
		return true
	}
	return isLeafExpiryRenewalDue(cert.Leaf, now)
}

func isLeafExpiryRenewalDue(leaf *x509.Certificate, now time.Time) bool {
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	threshold := caManagerDefaultRenewalWindow
	if third := lifetime / 3; third < threshold {
		threshold = third
	}
	if threshold < 0 {
		threshold = 0
	}
	return leaf.NotAfter.Sub(now) <= threshold
}

func heartbeatBackoff(cfg CAManagerConfig, attempt int, err error) time.Duration {
	var apiErr *caManagerAPIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return applyJitter(cfg, apiErr.RetryAfter)
	}
	d := 2 * time.Second
	if cfg.DefaultHeartbeat < d {
		d = cfg.DefaultHeartbeat
	}
	for i := 1; i < attempt && d < cfg.MaxBackoff; i++ {
		d *= 2
	}
	if d > cfg.MaxBackoff {
		d = cfg.MaxBackoff
	}
	return applyJitter(cfg, d)
}

func renewalBackoff(cfg CAManagerConfig, attempt int, err error) time.Duration {
	var apiErr *caManagerAPIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return applyJitter(cfg, apiErr.RetryAfter)
	}
	d := cfg.DefaultHeartbeat
	for i := 1; i < attempt && d < cfg.MaxBackoff; i++ {
		d *= 2
	}
	if d > cfg.MaxBackoff {
		d = cfg.MaxBackoff
	}
	return applyJitter(cfg, d)
}

func applyJitter(cfg CAManagerConfig, d time.Duration) time.Duration {
	if cfg.Jitter != nil {
		return cfg.Jitter(d)
	}
	if d <= 0 {
		return d
	}
	maxJitter := d / 10
	if maxJitter <= 0 {
		return d
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return d
	}
	n := binary.LittleEndian.Uint64(buf[:])
	return d + time.Duration(n%uint64(maxJitter))
}

func generateLeafKeyAndCSR(sans []string) (*ecdsa.PrivateKey, []byte, []byte, error) {
	if len(sans) == 0 {
		return nil, nil, nil, errors.New("at least one SAN is required")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: keyDER,
	})

	template := &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: sans[0]},
	}
	for _, san := range sans {
		if ip := net.ParseIP(san); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, san)
		}
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		return nil, nil, nil, err
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE REQUEST",
		Bytes: csrDER,
	})
	return key, keyPEM, csrPEM, nil
}

func verifyCertificateBundle(
	node CAManagerNodeConfig,
	rootCAPEM string,
	certificatePEM string,
	tlsChainPEM string,
	privateKeyPEM string,
	expectedLeafSHA256 string,
	sans []string,
	now time.Time,
) (tls.Certificate, string, string, error) {
	trustedPool, trustedByFP, _, err := loadTrustedRoots(node)
	if err != nil {
		return tls.Certificate{}, "", "", err
	}

	rootCerts, err := parsePEMCertificates([]byte(rootCAPEM))
	if err != nil || len(rootCerts) != 1 {
		return tls.Certificate{}, "", "", errors.New("root_ca_pem must contain exactly one certificate")
	}
	rootFP := certSHA256Hex(rootCerts[0])
	if _, ok := trustedByFP[rootFP]; !ok {
		return tls.Certificate{}, "", "", fmt.Errorf("returned root CA %s is not in trusted roots for %s", rootFP, node.URL)
	}

	leafCerts, err := parsePEMCertificates([]byte(certificatePEM))
	if err != nil || len(leafCerts) != 1 {
		return tls.Certificate{}, "", "", errors.New("certificate_pem must contain exactly one leaf certificate")
	}
	leaf := leafCerts[0]
	leafFP := certSHA256Hex(leaf)
	if expectedLeafSHA256 != "" && !strings.EqualFold(expectedLeafSHA256, leafFP) {
		return tls.Certificate{}, "", "", fmt.Errorf("leaf_sha256 mismatch: got %s, computed %s", expectedLeafSHA256, leafFP)
	}

	chainCerts, err := parsePEMCertificates([]byte(tlsChainPEM))
	if err != nil || len(chainCerts) == 0 {
		return tls.Certificate{}, "", "", errors.New("tls_chain_pem must contain leaf and intermediate certificates")
	}
	if !bytes.Equal(chainCerts[0].Raw, leaf.Raw) {
		return tls.Certificate{}, "", "", errors.New("first certificate in tls_chain_pem does not match certificate_pem")
	}

	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return tls.Certificate{}, "", "", errors.New("leaf certificate is outside its validity period")
	}

	intermediates := x509.NewCertPool()
	for _, c := range chainCerts[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName:       sans[0],
		Roots:         trustedPool,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		CurrentTime:   now,
	}); err != nil {
		return tls.Certificate{}, "", "", fmt.Errorf("certificate chain verification failed: %w", err)
	}
	for _, san := range sans[1:] {
		if err := leaf.VerifyHostname(san); err != nil {
			return tls.Certificate{}, "", "", fmt.Errorf("certificate SAN verification failed for %q: %w", san, err)
		}
	}

	tlsCert, err := tls.X509KeyPair([]byte(tlsChainPEM), []byte(privateKeyPEM))
	if err != nil {
		return tls.Certificate{}, "", "", fmt.Errorf("certificate and private key mismatch: %w", err)
	}
	tlsCert.Leaf = leaf
	return tlsCert, leafFP, rootFP, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".ca-manager-*.tmp")
	if err != nil {
		return err
	}
	tmpName := file.Name()
	defer os.Remove(tmpName)

	if err := file.Chmod(perm); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
