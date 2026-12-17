// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package driver

import (
	"crypto/tls"

	"hanzo.ai/cloud/internal/driver/pq"
)

// RequirePQEnv is the canonical environment variable enforcing fail-closed
// post-quantum TLS/ZAP across all drivers.
const RequirePQEnv = pq.RequirePQEnv

// ErrPQRequired is returned fail-closed when post-quantum TLS 1.3
// (X25519MLKEM768) is required but missing or not negotiated.
var ErrPQRequired = pq.ErrPQRequired

// RequirePQ reports whether HANZO_ZAP_REQUIRE_PQ is enabled.
func RequirePQ() bool { return pq.RequirePQ() }

// PQTLSConfig returns a cloned *tls.Config pinned strictly to TLS 1.3 with
// X25519MLKEM768 hybrid post-quantum key exchange and fail-closed handshake
// verification via zap-proto.io/go/transport.
func PQTLSConfig(base *tls.Config) *tls.Config { return pq.PQTLSConfig(base) }

// VerifyPQTLSState verifies that st negotiated TLS 1.3 with X25519MLKEM768.
func VerifyPQTLSState(st *tls.ConnectionState) error { return pq.VerifyPQTLSState(st) }

// EnforceTLS pins PQ TLS onto base when non-nil and fails closed with
// ErrPQRequired when base is nil and RequirePQ() is true.
func EnforceTLS(base *tls.Config) (*tls.Config, error) { return pq.EnforceTLS(base) }
