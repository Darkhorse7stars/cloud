package ingress

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/fqdn"
	luxlog "lux.network/log"
)

const (
	localCALeafTTL     = 7 * 24 * time.Hour
	localCARenewMargin = 24 * time.Hour
	localCACacheLimit  = 1024
)

var errLocalCAForbiddenInProd = errors.New("ingress local-ca: disabled in production CLOUD_ENV")

// isProductionEnv reports whether CLOUD_ENV names a production/mainnet
// deployment. Local dev CA activation fails closed when true.
func isProductionEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLOUD_ENV"))) {
	case "mainnet", "prod", "production":
		return true
	default:
		return false
	}
}

type cachedLeaf struct {
	cert     *tls.Certificate
	notAfter time.Time
}

// localCA is a local-development-only TLS certificate authority that mints
// short-lived ECDSA P-256 leaf certificates on demand for loopback and local
// dev domains (*.zt, *.hanzo.zt, *.hanzo.local, *.localhost) plus hosts
// configured in Engine.TLSHost. It NEVER activates in production CLOUD_ENV.
type localCA struct {
	cert     *x509.Certificate
	certPEM  []byte
	key      crypto.Signer
	certPath string
	engine   *Engine

	mu    sync.RWMutex
	cache map[string]*cachedLeaf
}

// localCAFromEnv resolves the local dev CA from environment variables:
//   - CLOUD_INGRESS_LOCAL_CA=1 (or true), OR
//   - CLOUD_INGRESS_LOCAL_CA_CERT + CLOUD_INGRESS_LOCAL_CA_KEY both set.
//
// Always returns (nil, nil) when CLOUD_ENV is mainnet, prod, or production
// (fail-closed) or when neither trigger is configured.
func localCAFromEnv(engine *Engine, dataDir string, log luxlog.Logger) (*localCA, error) {
	enabled := boolEnv("CLOUD_INGRESS_LOCAL_CA")
	certPath := strings.TrimSpace(os.Getenv("CLOUD_INGRESS_LOCAL_CA_CERT"))
	keyPath := strings.TrimSpace(os.Getenv("CLOUD_INGRESS_LOCAL_CA_KEY"))
	dir := strings.TrimSpace(os.Getenv("CLOUD_INGRESS_LOCAL_CA_DIR"))

	hasPair := certPath != "" && keyPath != ""
	hasPartialPair := (certPath != "") != (keyPath != "")
	if !enabled && !hasPair {
		if hasPartialPair && !isProductionEnv() && log != nil {
			log.Warn("ingress: ignoring incomplete local CA config (both CLOUD_INGRESS_LOCAL_CA_CERT and CLOUD_INGRESS_LOCAL_CA_KEY are required)")
		}
		return nil, nil
	}

	if isProductionEnv() {
		if log != nil {
			log.Warn("ingress: refusing to activate local dev CA in production CLOUD_ENV")
		}
		return nil, nil
	}

	if hasPartialPair {
		return nil, errors.New("ingress local-ca: both CLOUD_INGRESS_LOCAL_CA_CERT and CLOUD_INGRESS_LOCAL_CA_KEY must be set")
	}
	if hasPair {
		return loadLocalCAFiles(certPath, keyPath, engine)
	}
	if dir == "" {
		if dataDir == "" {
			return nil, errors.New("ingress local-ca: CLOUD_INGRESS_LOCAL_CA_DIR or DataDir is required")
		}
		dir = filepath.Join(dataDir, "local-ca")
	}
	return loadOrCreateLocalCA(dir, engine)
}

func loadLocalCAFiles(certPath, keyPath string, engine *Engine) (*localCA, error) {
	if isProductionEnv() {
		return nil, errLocalCAForbiddenInProd
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: read cert: %w", err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: read key: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: load key pair: %w", err)
	}
	caCert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: parse cert: %w", err)
	}
	if !caCert.IsCA {
		return nil, errors.New("ingress local-ca: certificate is not a CA")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errors.New("ingress local-ca: private key does not implement crypto.Signer")
	}
	return &localCA{
		cert:     caCert,
		certPEM:  certPEM,
		key:      signer,
		certPath: certPath,
		engine:   engine,
		cache:    make(map[string]*cachedLeaf),
	}, nil
}

func loadOrCreateLocalCA(dir string, engine *Engine) (*localCA, error) {
	if isProductionEnv() {
		return nil, errLocalCAForbiddenInProd
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("ingress local-ca: mkdir %q: %w", dir, err)
	}
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")

	if _, certErr := os.Stat(certPath); certErr == nil {
		if _, keyErr := os.Stat(keyPath); keyErr == nil {
			ca, err := loadLocalCAFiles(certPath, keyPath, engine)
			if err == nil && time.Now().Add(localCARenewMargin).Before(ca.cert.NotAfter) {
				return ca, nil
			}
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: generate key: %w", err)
	}
	serial, err := randomCertSerial()
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: serial: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: marshal pubkey: %w", err)
	}
	ski := sha256.Sum256(pubDER)

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "Hanzo Local Dev Root CA",
			Organization: []string{"Hanzo Local Dev"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		SubjectKeyId:          ski[:20],
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: create root cert: %w", err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: parse root cert: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("ingress local-ca: marshal key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("ingress local-ca: write key: %w", err)
	}
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return nil, fmt.Errorf("ingress local-ca: write cert: %w", err)
	}

	return &localCA{
		cert:     caCert,
		certPEM:  certPEM,
		key:      key,
		certPath: certPath,
		engine:   engine,
		cache:    make(map[string]*cachedLeaf),
	}, nil
}

// GetCertificate implements tls.Config.GetCertificate, returning an in-memory
// cached ECDSA P-256 leaf certificate (7-day TTL) signed by the local dev CA
// for permitted loopback, *.zt, *.hanzo.local, *.localhost, and Engine.TLSHost
// names.
func (c *localCA) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello == nil {
		return nil, errors.New("ingress local-ca: nil ClientHelloInfo")
	}
	if isProductionEnv() {
		return nil, errLocalCAForbiddenInProd
	}

	host := hello.ServerName
	// Per RFC 6066, TLS clients omit IP literals from SNI. When a client dials
	// a loopback IP directly (e.g. https://127.0.0.1 or https://[::1]), fall
	// back to the accepted loopback local address.
	if host == "" && hello.Conn != nil && hello.Conn.LocalAddr() != nil {
		if lh, _, err := net.SplitHostPort(hello.Conn.LocalAddr().String()); err == nil {
			if ip := net.ParseIP(lh); ip != nil && ip.IsLoopback() {
				host = ip.String()
			}
		}
	}

	canonical, ip, ok := parseLocalCAHost(host, c.engine)
	if !ok {
		return nil, fmt.Errorf("ingress local-ca: host %q not permitted", host)
	}
	return c.certFor(canonical, ip)
}

func (c *localCA) certFor(canonical string, ip net.IP) (*tls.Certificate, error) {
	now := time.Now()
	c.mu.RLock()
	if entry, ok := c.cache[canonical]; ok && now.Add(localCARenewMargin).Before(entry.notAfter) {
		c.mu.RUnlock()
		return entry.cert, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.cache[canonical]; ok && now.Add(localCARenewMargin).Before(entry.notAfter) {
		return entry.cert, nil
	}

	leaf, notAfter, err := c.mintLeaf(canonical, ip, now)
	if err != nil {
		return nil, err
	}
	if len(c.cache) >= localCACacheLimit {
		c.cache = make(map[string]*cachedLeaf, 64)
	}
	c.cache[canonical] = &cachedLeaf{cert: leaf, notAfter: notAfter}
	return leaf, nil
}

func (c *localCA) mintLeaf(canonical string, ip net.IP, now time.Time) (*tls.Certificate, time.Time, error) {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("ingress local-ca: generate leaf key: %w", err)
	}
	serial, err := randomCertSerial()
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("ingress local-ca: leaf serial: %w", err)
	}
	notAfter := now.Add(localCALeafTTL)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: canonical},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	if ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{canonical}
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &leafKey.PublicKey, c.key)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("ingress local-ca: sign leaf for %q: %w", canonical, err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("ingress local-ca: parse leaf for %q: %w", canonical, err)
	}
	cert := &tls.Certificate{
		Certificate: [][]byte{der, c.cert.Raw},
		PrivateKey:  leafKey,
		Leaf:        parsed,
	}
	return cert, notAfter, nil
}

// parseLocalCAHost strictly validates raw as a permitted local CA target:
//   - loopback: localhost, 127.0.0.1, ::1
//   - local dev domains: *.zt (including *.hanzo.zt), *.hanzo.local, *.localhost
//   - any valid DNS host allowed by engine.TLSHost(host)
//
// Rejects wildcards, whitespace, control characters, ports, paths, non-loopback
// IPs, and unconfigured external domains.
func parseLocalCAHost(raw string, engine *Engine) (canonical string, ip net.IP, ok bool) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/\\*") {
		return "", nil, false
	}
	ipCandidate := raw
	if strings.HasPrefix(ipCandidate, "[") && strings.HasSuffix(ipCandidate, "]") {
		ipCandidate = ipCandidate[1 : len(ipCandidate)-1]
	}
	if parsed := net.ParseIP(ipCandidate); parsed != nil {
		if parsed.Equal(net.IPv4(127, 0, 0, 1)) {
			return "127.0.0.1", net.IPv4(127, 0, 0, 1), true
		}
		if parsed.Equal(net.IPv6loopback) {
			return "::1", net.IPv6loopback, true
		}
		return "", nil, false
	}
	if strings.Contains(raw, ":") {
		return "", nil, false
	}
	host := strings.TrimSuffix(strings.ToLower(raw), ".")
	if host == "localhost" {
		return "localhost", nil, true
	}
	if !fqdn.Valid(host) {
		return "", nil, false
	}
	if strings.HasSuffix(host, ".zt") ||
		strings.HasSuffix(host, ".hanzo.local") ||
		strings.HasSuffix(host, ".localhost") {
		return host, nil, true
	}
	if engine != nil && engine.TLSHost(host) {
		return host, nil, true
	}
	return "", nil, false
}

func randomCertSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, err
	}
	if n.Sign() <= 0 {
		n.SetInt64(1)
	}
	return n, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".localca-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
