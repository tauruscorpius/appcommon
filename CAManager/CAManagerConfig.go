package CAManager

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

const (
	caManagerDefaultHeartbeat        = 5 * time.Second
	caManagerDefaultMaxBackoff       = 30 * time.Second
	caManagerDefaultEnrollTimeout    = 35 * time.Second
	caManagerDefaultHeartbeatTimeout = 10 * time.Second
	caManagerMaxResponseBytes        = 256 * 1024
	caManagerMaxTrustedRoots         = 16
	caManagerDefaultRenewalWindow    = 7 * 24 * time.Hour
)

var caManagerScopeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)

// CAManagerNodeConfig configures one CA Manager endpoint.
type CAManagerNodeConfig struct {
	URL        string `json:"url" yaml:"url" toml:"url"`
	TokenFile  string `json:"token_file" yaml:"token-file" toml:"token_file"`
	TokenValue string `json:"-" yaml:"token" toml:"token"`                 // Optional inline token (e.g. encrypted config source); never serialized or logged.
	TLSCAFile  string `json:"tls_ca_file" yaml:"tls-ca-file" toml:"tls_ca_file"` // Optional HTTPS site root CA PEM file; empty uses OS trust store.
	TLSCAPEM   string `json:"tls_ca_pem" yaml:"tls-ca-pem" toml:"tls_ca_pem"`   // Optional inline HTTPS site root CA PEM (e.g. Nacos).
	RootCAFile string `json:"root_ca_file" yaml:"root-ca-file" toml:"root_ca_file"`
	RootCAPEM  string `json:"root_ca_pem" yaml:"root-ca-pem" toml:"root_ca_pem"` // Optional inline business root CA PEM (e.g. Nacos; may contain multiple roots).
}

// CAManagerConfig configures automatic TLS certificate management via CA Manager.
type CAManagerConfig struct {
	Enabled     bool                  `json:"enabled" yaml:"enabled" toml:"enabled"`
	Project     string                `json:"project" yaml:"project" toml:"project"`
	Environment string                `json:"environment" yaml:"environment" toml:"environment"`
	InstanceID  string                `json:"instance_id" yaml:"instance-id" toml:"instance_id"`
	Host        string                `json:"host" yaml:"host" toml:"host"`
	SANs        []string              `json:"sans" yaml:"sans" toml:"sans"`
	Dir         string                `json:"cert_dir" yaml:"cert-dir" toml:"cert_dir"`
	StateFile   string                `json:"state_file" yaml:"state-file" toml:"state_file"`
	RecordsDir  string                `json:"records_dir" yaml:"records-dir" toml:"records_dir"`
	Managers    []CAManagerNodeConfig `json:"managers" yaml:"managers" toml:"managers"`

	// Optional tunables for tests; zero values use production defaults.
	Now              func() time.Time                  `json:"-" yaml:"-" toml:"-"`
	DefaultHeartbeat time.Duration                     `json:"-" yaml:"-" toml:"-"`
	MaxBackoff       time.Duration                     `json:"-" yaml:"-" toml:"-"`
	EnrollTimeout    time.Duration                     `json:"-" yaml:"-" toml:"-"`
	HeartbeatTimeout time.Duration                     `json:"-" yaml:"-" toml:"-"`
	Jitter           func(time.Duration) time.Duration `json:"-" yaml:"-" toml:"-"`
}

// LoadFromJSONFile loads a CAManagerConfig from a JSON file and resolves relative paths
// against the directory containing the JSON file.
func LoadFromJSONFile(path string) (CAManagerConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return CAManagerConfig{}, err
	}
	var cfg CAManagerConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return CAManagerConfig{}, err
	}
	resolveRelativePaths(&cfg, filepath.Dir(path))
	return cfg, nil
}

// LoadFromTOMLFile loads a CAManagerConfig from a TOML file (e.g. ca-managers.toml)
// and resolves relative paths against the directory containing the TOML file.
// Supports both top-level keys and nested [ca_manager] / [ca-manager] tables.
func LoadFromTOMLFile(path string) (CAManagerConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return CAManagerConfig{}, err
	}
	var wrapper struct {
		CAManagerSnake *CAManagerConfig `toml:"ca_manager"`
		CAManagerKebab *CAManagerConfig `toml:"ca-manager"`
	}
	if err := toml.Unmarshal(raw, &wrapper); err != nil {
		return CAManagerConfig{}, err
	}
	var cfg CAManagerConfig
	switch {
	case wrapper.CAManagerSnake != nil:
		cfg = *wrapper.CAManagerSnake
	case wrapper.CAManagerKebab != nil:
		cfg = *wrapper.CAManagerKebab
	default:
		if err := toml.Unmarshal(raw, &cfg); err != nil {
			return CAManagerConfig{}, err
		}
	}
	resolveRelativePaths(&cfg, filepath.Dir(path))
	return cfg, nil
}

func resolveRelativePaths(cfg *CAManagerConfig, baseDir string) {
	resolveRel := func(p string) string {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || filepath.IsAbs(trimmed) {
			return trimmed
		}
		return filepath.Join(baseDir, trimmed)
	}
	cfg.Dir = resolveRel(cfg.Dir)
	cfg.StateFile = resolveRel(cfg.StateFile)
	cfg.RecordsDir = resolveRel(cfg.RecordsDir)
	for i := range cfg.Managers {
		cfg.Managers[i].TokenFile = resolveRel(cfg.Managers[i].TokenFile)
		cfg.Managers[i].TLSCAFile = resolveRel(cfg.Managers[i].TLSCAFile)
		cfg.Managers[i].RootCAFile = resolveRel(cfg.Managers[i].RootCAFile)
	}
}

// IsValidCAManagerScopeName reports whether s satisfies the CA Manager ScopeName schema.
func IsValidCAManagerScopeName(s string) bool {
	return caManagerScopeNamePattern.MatchString(s)
}

// DefaultInstanceID builds a deterministic ScopeName-compliant instance_id.
func DefaultInstanceID(prefix, identifier string) string {
	raw := strings.TrimSpace(prefix)
	id := strings.TrimSpace(identifier)
	switch {
	case raw != "" && id != "":
		raw = raw + "_" + id
	case raw == "":
		raw = id
	}

	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "appcommon"
	}
	first := out[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		out = "a" + out
	}
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

// NormalizeCAManagerURL validates and normalizes a CA Manager address (host:port or https://host:port).
func NormalizeCAManagerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty CA Manager address")
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "http://") {
		return "", fmt.Errorf("CA Manager address %q must use HTTPS", raw)
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid CA Manager address %q: %w", raw, err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", fmt.Errorf("CA Manager address %q must use HTTPS", raw)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("CA Manager address %q is missing host", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("CA Manager address %q must not contain path, query, or fragment", raw)
	}
	parsed.Scheme = "https"
	parsed.Path = ""
	return parsed.String(), nil
}

// ValidateCAManagerConfig checks and normalizes a CAManagerConfig.
func ValidateCAManagerConfig(cfg CAManagerConfig) (CAManagerConfig, error) {
	sans := collectSANs(cfg.Host, cfg.SANs)
	if len(sans) == 0 {
		return cfg, errors.New("CA Manager certificate requires an advertised host or sans")
	}
	cfg.Host = sans[0]
	cfg.SANs = sans

	cfg.StateFile = strings.TrimSpace(cfg.StateFile)
	cfg.Dir = strings.TrimSpace(cfg.Dir)
	cfg.RecordsDir = strings.TrimSpace(cfg.RecordsDir)
	if cfg.StateFile == "" && cfg.Dir == "" {
		return cfg, errors.New("CA Manager certificate requires a state_file or cert_dir")
	}
	if cfg.StateFile == "" {
		cfg.StateFile = filepath.Join(cfg.Dir, caManagerStateFileName)
	} else if cfg.Dir == "" {
		cfg.Dir = filepath.Dir(cfg.StateFile)
	}

	cfg.Project = strings.TrimSpace(cfg.Project)
	cfg.Environment = strings.TrimSpace(cfg.Environment)
	cfg.InstanceID = strings.TrimSpace(cfg.InstanceID)
	if !IsValidCAManagerScopeName(cfg.Project) {
		return cfg, fmt.Errorf("invalid CA Manager project %q", cfg.Project)
	}
	if !IsValidCAManagerScopeName(cfg.Environment) {
		return cfg, fmt.Errorf("invalid CA Manager environment %q", cfg.Environment)
	}
	if !IsValidCAManagerScopeName(cfg.InstanceID) {
		return cfg, fmt.Errorf("invalid CA Manager instance_id %q", cfg.InstanceID)
	}

	if len(cfg.Managers) == 0 {
		return cfg, errors.New("at least one CA Manager node is required")
	}
	seen := make(map[string]struct{}, len(cfg.Managers))
	managers := make([]CAManagerNodeConfig, len(cfg.Managers))
	for i, m := range cfg.Managers {
		normURL, err := NormalizeCAManagerURL(m.URL)
		if err != nil {
			return cfg, err
		}
		if _, dup := seen[normURL]; dup {
			return cfg, fmt.Errorf("duplicate CA Manager address %q", normURL)
		}
		seen[normURL] = struct{}{}

		tokenFile := strings.TrimSpace(m.TokenFile)
		tokenVal := strings.TrimSpace(m.TokenValue)
		if tokenFile == "" && tokenVal == "" {
			return cfg, fmt.Errorf("CA Manager %s requires a token_file or token", normURL)
		}
		rootCAFile := strings.TrimSpace(m.RootCAFile)
		rootCAPEM := strings.TrimSpace(m.RootCAPEM)
		if rootCAFile == "" && rootCAPEM == "" {
			return cfg, fmt.Errorf("CA Manager %s requires a business root_ca_file or root_ca_pem", normURL)
		}

		managers[i] = CAManagerNodeConfig{
			URL:        normURL,
			TokenFile:  tokenFile,
			TokenValue: tokenVal,
			TLSCAFile:  strings.TrimSpace(m.TLSCAFile),
			TLSCAPEM:   strings.TrimSpace(m.TLSCAPEM),
			RootCAFile: rootCAFile,
			RootCAPEM:  rootCAPEM,
		}
	}
	cfg.Managers = managers

	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.DefaultHeartbeat <= 0 {
		cfg.DefaultHeartbeat = caManagerDefaultHeartbeat
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = caManagerDefaultMaxBackoff
	}
	if cfg.EnrollTimeout <= 0 {
		cfg.EnrollTimeout = caManagerDefaultEnrollTimeout
	}
	if cfg.HeartbeatTimeout <= 0 {
		cfg.HeartbeatTimeout = caManagerDefaultHeartbeatTimeout
	}
	return cfg, nil
}

func collectSANs(host string, sans []string) []string {
	seen := make(map[string]struct{}, len(sans)+1)
	out := make([]string, 0, len(sans)+1)
	add := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	add(host)
	for _, s := range sans {
		add(s)
	}
	return out
}
