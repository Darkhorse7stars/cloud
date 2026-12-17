// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package pq provides the single canonical post-quantum TLS / ZAP configuration
// primitive shared by all internal storage and messaging drivers (kv, postgres,
// datastore, s3) and exported at internal/driver.
//
// All TLS pinning and handshake verification delegates directly to
// zap-proto.io/go/transport (TLS 1.3 + X25519MLKEM768, fail-closed).
package pq

import (
	"crypto/tls"
	"fmt"
	"os"
	"strconv"
	"strings"

	"zap-proto.io/go/transport"
)

// RequirePQEnv is the process-wide switch enforcing fail-closed post-quantum
// TLS/ZAP across all drivers. When true, dialing without a TLS configuration
// is rejected with ErrPQRequired instead of falling back to plaintext.
const RequirePQEnv = "HANZO_ZAP_REQUIRE_PQ"

// ErrPQRequired is returned fail-closed when a peer fails to negotiate TLS 1.3
// with X25519MLKEM768 or when RequirePQ is enabled without a TLS configuration.
var ErrPQRequired = transport.ErrPQRequired

// RequirePQ reports whether HANZO_ZAP_REQUIRE_PQ is enabled.
func RequirePQ() bool {
	v := strings.TrimSpace(os.Getenv(RequirePQEnv))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// PQTLSConfig returns a cloned *tls.Config pinned strictly to TLS 1.3 with
// X25519MLKEM768 hybrid post-quantum key exchange and fail-closed handshake
// verification via zap-proto.io/go/transport.
func PQTLSConfig(base *tls.Config) *tls.Config {
	return transport.PQTLSConfig(base)
}

// VerifyPQTLSState verifies that st negotiated TLS 1.3 with X25519MLKEM768.
// Fails closed with ErrPQRequired on nil state, non-TLS 1.3, or classical-only
// key exchange.
func VerifyPQTLSState(st *tls.ConnectionState) error {
	return transport.VerifyPQTLSState(st)
}

// EnforceTLS applies PQ TLS pinning to base when non-nil, and fails closed with
// ErrPQRequired when base is nil and RequirePQ() is true. When base is nil and
// RequirePQ() is false, it returns (nil, nil) so loopback/dev plaintext configs
// continue to work unchanged.
func EnforceTLS(base *tls.Config) (*tls.Config, error) {
	if base != nil {
		return PQTLSConfig(base), nil
	}
	if RequirePQ() {
		return nil, fmt.Errorf("%w: %s=true requires TLS configuration (fail-closed)", ErrPQRequired, RequirePQEnv)
	}
	return nil, nil
}
