// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultPQTLSPath is the canonical directory holding a workload's Pure-PQ
	// mTLS 1.3 bundle ({tls.crt, tls.key, ca.crt}) across Hanzo services,
	// matching zap-proto/go transport.DefaultPQTLSPath.
	DefaultPQTLSPath = "/etc/hanzo/pq-zap-tls"

	// DefaultPQTLSServerName is the canonical TLS ServerName verified on peer
	// ML-DSA-65 mesh certificates when no explicit override is set.
	DefaultPQTLSServerName = MeshInternalSNI

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDir         = "HANZO_PQ_TLS_DIR"
)

// defaultPQTLSPath is overridable in tests via SetDefaultPQTLSPathForTest to
// exercise default-path resolution without mutating /etc/hanzo/pq-zap-tls.
var defaultPQTLSPath = DefaultPQTLSPath

// SetDefaultPQTLSPathForTest overrides the canonical default PQ TLS directory
// for the duration of a test and returns a restore function.
func SetDefaultPQTLSPathForTest(dir string) func() {
	prev := defaultPQTLSPath
	defaultPQTLSPath = dir
	return func() { defaultPQTLSPath = prev }
}

// PQTLSFiles describes resolved Pure-PQ mTLS 1.3 bundle file paths.
type PQTLSFiles struct {
	CertFile   string
	KeyFile    string
	CAFile     string
	ServerName string
}

// ResolvePQTLSFiles resolves Pure-PQ mTLS 1.3 bundle paths with deterministic
// precedence (highest to lowest):
//  1. Explicit fields in opts (e.g. service-specific S3_ZAP_TLS_* / KV_ZAP_TLS_*).
//  2. Generic env vars (HANZO_ZAP_TLS_CERT, HANZO_ZAP_TLS_KEY, HANZO_ZAP_TLS_CA,
//     HANZO_ZAP_TLS_SERVER_NAME).
//  3. Explicit HANZO_PQ_TLS_DIR/{tls.crt, tls.key, ca.crt} when files exist.
//  4. Canonical zero-config default DefaultPQTLSPath (/etc/hanzo/pq-zap-tls)
//     when no explicit path or HANZO_PQ_TLS_DIR override was set and files exist.
//
// Partial client keypair config (cert without key or key without cert) fails
// closed with an error. When no explicit env is set and the default bundle
// directory does not exist, returns an empty PQTLSFiles and nil error.
func ResolvePQTLSFiles(opts PQTLSFiles) (PQTLSFiles, error) {
	return resolvePQTLSFiles(opts, os.Getenv, defaultPQTLSPath)
}

func resolvePQTLSFiles(opts PQTLSFiles, lookup func(string) string, defaultDir string) (PQTLSFiles, error) {
	get := func(k string) string {
		if lookup == nil {
			return ""
		}
		return strings.TrimSpace(lookup(k))
	}

	out := PQTLSFiles{
		CertFile:   strings.TrimSpace(opts.CertFile),
		KeyFile:    strings.TrimSpace(opts.KeyFile),
		CAFile:     strings.TrimSpace(opts.CAFile),
		ServerName: strings.TrimSpace(opts.ServerName),
	}
	if out.CertFile == "" {
		out.CertFile = get(envHanzoZAPTLSCert)
	}
	if out.KeyFile == "" {
		out.KeyFile = get(envHanzoZAPTLSKey)
	}
	if out.CAFile == "" {
		out.CAFile = get(envHanzoZAPTLSCA)
	}
	if out.ServerName == "" {
		out.ServerName = get(envHanzoZAPTLSServerName)
	}

	envDir := get(envHanzoPQTLSDir)
	if envDir != "" {
		if err := fillPQTLSFromDir(&out, envDir, false); err != nil {
			return PQTLSFiles{}, err
		}
	} else if out.CertFile == "" && out.KeyFile == "" && out.CAFile == "" && strings.TrimSpace(defaultDir) != "" {
		if err := fillPQTLSFromDir(&out, defaultDir, true); err != nil {
			return PQTLSFiles{}, err
		}
	}

	if (out.CertFile == "") != (out.KeyFile == "") {
		return PQTLSFiles{}, fmt.Errorf("pq-tls: partial client keypair config (cert=%t key=%t)", out.CertFile != "", out.KeyFile != "")
	}
	return out, nil
}

func fillPQTLSFromDir(out *PQTLSFiles, dir string, failOnPartialKeypair bool) error {
	if out.CAFile == "" {
		p := filepath.Join(dir, "ca.crt")
		if _, err := os.Stat(p); err == nil {
			out.CAFile = p
		}
	}
	if out.CertFile == "" && out.KeyFile == "" {
		c := filepath.Join(dir, "tls.crt")
		k := filepath.Join(dir, "tls.key")
		_, cErr := os.Stat(c)
		_, kErr := os.Stat(k)
		switch {
		case cErr == nil && kErr == nil:
			out.CertFile, out.KeyFile = c, k
		case failOnPartialKeypair && ((cErr == nil) != (kErr == nil)):
			return fmt.Errorf("pq-tls: partial bundle in %s (tls.crt=%t tls.key=%t)", dir, cErr == nil, kErr == nil)
		case failOnPartialKeypair && cErr != nil && !errors.Is(cErr, os.ErrNotExist):
			return fmt.Errorf("pq-tls: stat %s: %w", c, cErr)
		case failOnPartialKeypair && kErr != nil && !errors.Is(kErr, os.ErrNotExist):
			return fmt.Errorf("pq-tls: stat %s: %w", k, kErr)
		}
	}
	return nil
}

// systemCertPoolWithDefaultPQCA returns a copy of the system cert pool
// augmented with the canonical Pure-PQ CA bundle (HANZO_ZAP_TLS_CA,
// HANZO_PQ_TLS_DIR/ca.crt, or DefaultPQTLSPath/ca.crt) when present, so pods
// trust the internal mesh CA without setting SSL_CERT_DIR.
func systemCertPoolWithDefaultPQCA() (*x509.CertPool, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if roots == nil {
		roots = x509.NewCertPool()
	}
	files, err := ResolvePQTLSFiles(PQTLSFiles{})
	if err != nil || files.CAFile == "" {
		return roots, nil
	}
	if pemBytes, readErr := os.ReadFile(files.CAFile); readErr == nil && len(pemBytes) > 0 {
		roots.AppendCertsFromPEM(pemBytes)
	}
	return roots, nil
}
