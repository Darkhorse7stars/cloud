package bus

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	envZAPTLSCert   = "HANZO_ZAP_TLS_CERT"
	envZAPTLSKey    = "HANZO_ZAP_TLS_KEY"
	envZAPTLSCA     = "HANZO_ZAP_TLS_CA"
	envPQTLSDIR     = "HANZO_PQ_TLS_DIR"
	envZAPRequirePQ = "HANZO_ZAP_REQUIRE_PQ"
)

// pqCurves enforces post-quantum TLS 1.3 key exchange with zero classical
// fallback: pure ML-KEM-1024 preferred, X25519MLKEM768 hybrid accepted.
var pqCurves = []tls.CurveID{
	tls.MLKEM1024,
	tls.X25519MLKEM768,
}

// IsPQCurve reports whether c is an approved post-quantum TLS 1.3 key exchange.
func IsPQCurve(c tls.CurveID) bool {
	return c == tls.MLKEM1024 || c == tls.X25519MLKEM768
}

// URLRequiresTLS reports whether rawURL (which may be a comma-separated list of
// NATS URLs) requests TLS (tls://, nats+tls://, wss://).
func URLRequiresTLS(rawURL string) bool {
	for _, part := range strings.Split(rawURL, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		u, err := url.Parse(part)
		if err != nil {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "tls", "nats+tls", "wss", "zt":
			return true
		}
	}
	return false
}

// TLSConfig builds a Pure-PQ TLS 1.3 *tls.Config for dialing pubsub/NATS when
// rawURL uses a TLS scheme (tls://, nats+tls://, wss://) or HANZO_ZAP_REQUIRE_PQ
// is true.
//
// It loads CA and optional client mTLS certs from HANZO_ZAP_TLS_CA,
// HANZO_ZAP_TLS_CERT, and HANZO_ZAP_TLS_KEY (falling back to
// HANZO_PQ_TLS_DIR/{ca.crt,tls.crt,tls.key}). Partial cert/key configuration
// fails closed. Plaintext nats:// URLs return (nil, nil) when
// HANZO_ZAP_REQUIRE_PQ is not true.
func TLSConfig(rawURL string) (*tls.Config, error) {
	requirePQ := parseBoolEnv(envZAPRequirePQ)
	if !URLRequiresTLS(rawURL) && !requirePQ {
		return nil, nil
	}

	certFile, keyFile, caFile, err := resolveTLSEnvPaths()
	if err != nil {
		return nil, err
	}

	cfg := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: append([]tls.CurveID(nil), pqCurves...),
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.Version != tls.VersionTLS13 {
				return fmt.Errorf("bus pq-tls: negotiated TLS version 0x%04x, want TLS 1.3", cs.Version)
			}
			if !IsPQCurve(cs.CurveID) {
				return fmt.Errorf("bus pq-tls: negotiated non-PQ curve %v, want MLKEM1024 or X25519MLKEM768", cs.CurveID)
			}
			return nil
		},
	}

	if caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("bus pq-tls: read CA %s: %w", caFile, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("bus pq-tls: no certificates parsed from CA %s", caFile)
		}
		cfg.RootCAs = pool
	}

	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("bus pq-tls: partial client cert config (%s=%t %s=%t)",
				envZAPTLSCert, certFile != "", envZAPTLSKey, keyFile != "")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("bus pq-tls: load client keypair (%s, %s): %w", certFile, keyFile, err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}

	return cfg, nil
}

func resolveTLSEnvPaths() (certFile, keyFile, caFile string, err error) {
	certFile = strings.TrimSpace(os.Getenv(envZAPTLSCert))
	keyFile = strings.TrimSpace(os.Getenv(envZAPTLSKey))
	caFile = strings.TrimSpace(os.Getenv(envZAPTLSCA))

	if dir := strings.TrimSpace(os.Getenv(envPQTLSDIR)); dir != "" {
		if caFile == "" {
			p := filepath.Join(dir, "ca.crt")
			if _, statErr := os.Stat(p); statErr == nil {
				caFile = p
			}
		}
		if certFile == "" && keyFile == "" {
			c := filepath.Join(dir, "tls.crt")
			k := filepath.Join(dir, "tls.key")
			_, cErr := os.Stat(c)
			_, kErr := os.Stat(k)
			if cErr == nil && kErr == nil {
				certFile, keyFile = c, k
			}
		}
	}

	if (certFile == "") != (keyFile == "") {
		return "", "", "", fmt.Errorf("bus pq-tls: partial client keypair config (%s=%t %s=%t)",
			envZAPTLSCert, certFile != "", envZAPTLSKey, keyFile != "")
	}
	return certFile, keyFile, caFile, nil
}

func parseBoolEnv(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
