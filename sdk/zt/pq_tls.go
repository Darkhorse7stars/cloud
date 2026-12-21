// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"crypto/x509"

	"hanzo.ai/fabric"
)

const (
	DefaultPQTLSPath       = fabric.DefaultPQTLSPath
	DefaultPQTLSServerName = fabric.DefaultPQTLSServerName

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDir         = "HANZO_PQ_TLS_DIR"
)

// PQTLSFiles describes resolved Pure-PQ mTLS 1.3 bundle file paths.
type PQTLSFiles = fabric.PQTLSFiles

// SetDefaultPQTLSPathForTest overrides the canonical default PQ TLS directory
// for the duration of a test and returns a restore function.
func SetDefaultPQTLSPathForTest(dir string) func() {
	return fabric.SetDefaultPQTLSPathForTest(dir)
}

// ResolvePQTLSFiles resolves Pure-PQ mTLS 1.3 bundle paths.
func ResolvePQTLSFiles(opts PQTLSFiles) (PQTLSFiles, error) {
	return fabric.ResolvePQTLSFiles(opts)
}

// SystemCertPool returns the dual-trust (public OS roots + Pure-PQ CA) pool.
func SystemCertPool() (*x509.CertPool, error) {
	return fabric.SystemCertPool()
}
