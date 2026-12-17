// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"crypto/tls"
	"errors"
	"slices"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/pq"
)

func TestNewKVPQTLSPinningAndFailClosed(t *testing.T) {
	t.Run("kvs pins PQ TLS 1.3 + MLKEM1024/X25519MLKEM768", func(t *testing.T) {
		b, err := newKV("kvs://kv.hanzo.svc:6379", time.Second)
		if err != nil {
			t.Fatalf("newKV(kvs): %v", err)
		}
		defer b.c.Close()
		tc := b.c.Options().TLSConfig
		wantCurves := []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768}
		if tc == nil || tc.MinVersion != tls.VersionTLS13 || !slices.Equal(tc.CurvePreferences, wantCurves) {
			t.Fatalf("kv TLSConfig not PQ-pinned: %+v", tc)
		}
	})

	t.Run("kv fails closed when HANZO_ZAP_REQUIRE_PQ=true", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "true")
		if _, err := newKV("kv://127.0.0.1:6379", time.Second); !errors.Is(err, pq.ErrPQRequired) {
			t.Fatalf("newKV(kv) with RequirePQ=true: err=%v, want pq.ErrPQRequired", err)
		}
	})

	t.Run("kv allowed for loopback/dev when HANZO_ZAP_REQUIRE_PQ unset", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "")
		b, err := newKV("kv://127.0.0.1:6379", time.Second)
		if err != nil {
			t.Fatalf("newKV(kv) with RequirePQ unset: %v", err)
		}
		_ = b.c.Close()
	})
}
