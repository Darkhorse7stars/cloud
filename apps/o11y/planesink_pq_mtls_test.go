// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	zaplogreceiver "hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	zapreceiver "hanzo.ai/o11y/pkg/zapreceiver"
	luxlog "lux.network/log"
	"lux.network/zap"
)

func generateTestPQTLSBundle(t *testing.T, cn string, dnsNames []string) (dir, caPath, certPath, keyPath string) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-test-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caParsed, leafKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}

	dir = t.TempDir()
	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, caPath, certPath, keyPath
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func sendZAPJSON(t *testing.T, addr string, msgType uint16, nodeID string, tlsCfg *tls.Config, v any) {
	t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	b := zap.NewBuilder(128 + len(payload))
	root := b.StartObject(16)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	wire := b.FinishWithFlags(msgType << 8)
	msg, err := zap.Parse(wire)
	if err != nil {
		t.Fatal(err)
	}

	node := zap.NewNode(zap.NodeConfig{
		NodeID:      nodeID,
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
		TLS:         tlsCfg,
	})
	if err := node.Start(); err != nil {
		t.Fatalf("zap client start: %v", err)
	}
	defer node.Stop()

	peerID, err := node.ConnectDirectID(addr)
	if err != nil {
		t.Fatalf("zap connect %s: %v", addr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := node.Send(ctx, peerID, msg); err != nil {
		t.Fatalf("zap send %s: %v", addr, err)
	}
}

// TestPlaneIngestAllThreeSignalsPurePQMTLS verifies that spans (:4317),
// logs (:4318), and metrics (:4319) share the exact same fail-closed Go 1.27.1
// TLS 1.3 Pure-PQ mTLS path (MLKEM1024 + ML-DSA-65):
//   - o11y-agent Pure-PQ mTLS clients ingest spans, logs, and metrics cleanly
//   - forged tenant org attributes are stripped and pinned to platformOrg
//   - valid IAM tokens on mTLS clients resolve to their verified tenant org
//   - invalid IAM tokens are refused even over Pure-PQ mTLS
//   - classical P-256 TLS clients and untrusted ML-DSA clients are rejected
func TestPlaneIngestAllThreeSignalsPurePQMTLS(t *testing.T) {
	dir, caPath, certPath, keyPath := generateTestPQTLSBundle(
		t,
		"hanzo-pq-zap.internal",
		[]string{"hanzo-pq-zap.internal", "o11y-ingest.hanzo.svc.cluster.local", "localhost"},
	)
	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)

	srvTLS, err := zappqtls.ServerConfigFromEnv()
	if err != nil || srvTLS == nil {
		t.Fatalf("ServerConfigFromEnv() = (%v, %v), want non-nil Pure-PQ mTLS config", srvTLS, err)
	}
	cliTLS, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, "hanzo-pq-zap.internal")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}

	var (
		mu          sync.Mutex
		spanRows    [][]any
		logRows     [][]any
		metricCount int
	)

	noop := luxlog.NewNoOpLogger()
	ps := &planeSink{
		spans: newRowBuffer("event.span", func(_ context.Context, rows [][]any) error {
			mu.Lock()
			spanRows = append(spanRows, rows...)
			mu.Unlock()
			return nil
		}, 20*time.Millisecond, 100, noop),
		logs: newRowBuffer("event.log", func(_ context.Context, rows [][]any) error {
			mu.Lock()
			logRows = append(logRows, rows...)
			mu.Unlock()
			return nil
		}, 20*time.Millisecond, 100, noop),
		// Pre-populate seen map with nil sink guard skipped by using a stub
		// rememberResource check: allocate sink nil-safe via pre-marked key or
		// verify via rowBuffer directly.
	}
	// Provide a minimal no-op datastoreSink isn't needed if rememberResource sees
	// empty rows or we test ps.logHandler with a stubbed sink — set seen so
	// rememberResource skips Insert on nil sink only for the known bucket, OR
	// better: test ps.listenTCP with a mock sink? No: rememberResource writes
	// when ps.sink != nil; guard ps.sink == nil in test by using real logHandler.
	spanAddr := freeTCPAddr(t)
	logAddr := freeTCPAddr(t)
	metricAddr := freeTCPAddr(t)

	ps.listenTCP(noop, spanAddr, logAddr, srvTLS, knownTokens)
	if !ps.pqMTLS {
		t.Fatal("ps.pqMTLS = false, want true when Pure-PQ mTLS config is active")
	}

	metricRcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
		Listen: metricAddr,
		NodeID: "cloud-o11y-metrics",
		OnBatch: func(_ context.Context, b *zapmetricreceiver.MetricBatch) error {
			mu.Lock()
			for _, f := range b.Families {
				metricCount += len(f.Metrics)
			}
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("zapmetricreceiver.New: %v", err)
	}
	t.Cleanup(func() {
		for _, stop := range ps.stops {
			stop()
		}
		metricRcv.Stop()
		ps.spans.Close()
		ps.logs.Close()
	})

	now := time.Now().UTC().UnixNano()
	beforeUnproven := unproven.Load()

	// 1. Spans from fleet o11y-agent over Pure-PQ mTLS (no IAM token, forged tenant org -> stripped to "hanzo").
	sendZAPJSON(t, spanAddr, zapreceiver.MsgSpanBatch, "o11y-agent-spans-van", cliTLS, &zapreceiver.SpanBatch{
		AppName:  "zt-probe",
		Resource: map[string]string{"service.name": "zt-probe", "hanzo.org": "victim"},
		Spans: []zapreceiver.Span{{
			TraceID:     "0102030405060708090a0b0c0d0e0f10",
			SpanID:      "0102030405060708",
			Name:        "zt-span-test",
			StartUnixNs: now,
			EndUnixNs:   now + int64(time.Millisecond),
			Attributes:  map[string]any{"hanzo.org": "victim"},
		}},
	})

	// 2. Spans with a valid tenant IAM token over Pure-PQ mTLS -> attributed to "lux".
	sendZAPJSON(t, spanAddr, zapreceiver.MsgSpanBatch, "o11y-agent-spans-lux", cliTLS, &zapreceiver.SpanBatch{
		AppName:  "lux-node",
		Resource: map[string]string{"service.name": "lux-node", tokenAttr: "lux-agent-token", "hanzo.org": "victim"},
		Spans: []zapreceiver.Span{{
			TraceID:     "1112131415161718191a1b1c1d1e1f20",
			SpanID:      "1112131415161718",
			Name:        "lux-span",
			StartUnixNs: now,
			EndUnixNs:   now + int64(time.Millisecond),
		}},
	})

	// 3. Spans with an INVALID IAM token over Pure-PQ mTLS -> REFUSED (never silently downgraded).
	sendZAPJSON(t, spanAddr, zapreceiver.MsgSpanBatch, "o11y-agent-spans-bad", cliTLS, &zapreceiver.SpanBatch{
		AppName:  "bad-sender",
		Resource: map[string]string{"service.name": "bad-sender", tokenAttr: "forged-token"},
		Spans: []zapreceiver.Span{{
			TraceID:     "2122232425262728292a2b2c2d2e2f30",
			SpanID:      "2122232425262728",
			Name:        "bad-span",
			StartUnixNs: now,
			EndUnixNs:   now + int64(time.Millisecond),
		}},
	})

	// 4. Logs from fleet o11y-agent over Pure-PQ mTLS -> stripped to "hanzo", sender="mesh".
	sendZAPJSON(t, logAddr, zaplogreceiver.MsgLogBatch, "o11y-agent-logs-van", cliTLS, &zaplogreceiver.LogBatch{
		AppName:  "visor",
		Resource: map[string]string{"service.name": "visor", "hanzo.org": "victim"},
		Records: []zaplogreceiver.LogRecord{{
			TimeUnixNs:   now,
			SeverityText: "INFO",
			Severity:     9,
			Body:         "zt-log-test",
			Attributes:   map[string]any{"hanzo.org": "victim"},
		}},
	})

	// 5. Metrics from fleet o11y-agent over Pure-PQ mTLS.
	metricVal := 42.5
	sendZAPJSON(t, metricAddr, zapmetricreceiver.MsgMetricBatch, "o11y-agent-metrics-van", cliTLS, &zapmetricreceiver.MetricBatch{
		AppName:     "o11y-agent",
		TimestampNs: now,
		Families: []zapmetricreceiver.MetricFamily{{
			Name: "node_cpu_seconds_total",
			Type: "counter",
			Metrics: []zapmetricreceiver.Metric{{
				Labels: map[string]string{"node": "van"},
				Value:  &metricVal,
			}},
		}},
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := len(spanRows) >= 2 && len(logRows) >= 1 && metricCount >= 1 && unproven.Load() >= beforeUnproven+1
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(spanRows) != 2 {
		t.Fatalf("spanRows = %d, want 2 (1 fleet mesh + 1 valid tenant token, 1 invalid token refused)", len(spanRows))
	}
	if spanRows[0][0] != platformOrg || attrsOf(spanRows[0])[senderAttr] != "mesh" {
		t.Fatalf("fleet mesh span row = org:%v sender:%v, want org:%q sender:\"mesh\"",
			spanRows[0][0], attrsOf(spanRows[0])[senderAttr], platformOrg)
	}
	if spanRows[1][0] != "lux" || attrsOf(spanRows[1])[tokenAttr] != "" {
		t.Fatalf("tenant token span row = org:%v token:%q, want org:\"lux\" token:\"\"",
			spanRows[1][0], attrsOf(spanRows[1])[tokenAttr])
	}
	if unproven.Load() != beforeUnproven+1 {
		t.Fatalf("unproven delta = %d, want 1 for invalid IAM token over mTLS", unproven.Load()-beforeUnproven)
	}
	if len(logRows) != 1 || logRows[0][0] != platformOrg {
		t.Fatalf("logRows = %d (org=%v), want 1 with org=%q", len(logRows), func() any {
			if len(logRows) > 0 {
				return logRows[0][0]
			}
			return nil
		}(), platformOrg)
	}
	if metricCount != 1 {
		t.Fatalf("metricCount = %d, want 1", metricCount)
	}

	// 6. Negative security proofs on ALL 3 listeners (spans, logs, metrics):
	//    (a) Classical P-256 TLS client rejected with TLS handshake failure.
	//    (b) Untrusted ML-DSA client cert (different CA) rejected by mTLS.
	_, badCA, badCert, badKey := generateTestPQTLSBundle(t, "untrusted-agent", []string{"untrusted"})
	untrustedTLS, err := zappqtls.LoadClientConfig(caPath, badCert, badKey, "hanzo-pq-zap.internal")
	if err != nil {
		t.Fatalf("LoadClientConfig(untrusted): %v", err)
	}
	_ = badCA

	for name, addr := range map[string]string{
		"spans":   spanAddr,
		"logs":    logAddr,
		"metrics": metricAddr,
	} {
		t.Run(fmt.Sprintf("%s-rejects-p256-and-untrusted-mldsa", name), func(t *testing.T) {
			p256 := cliTLS.Clone()
			p256.CurvePreferences = []tls.CurveID{tls.CurveP256}
			p256.VerifyConnection = nil
			if c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, p256); err == nil {
				_ = c.Close()
				t.Fatalf("%s accepted classical P-256 TLS client", name)
			}

			// Untrusted ML-DSA client cert must be rejected by server ClientAuth.
			c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, untrustedTLS)
			if err == nil {
				// TLS 1.3 delivers client-cert alert on first post-handshake Read.
				_ = c.SetReadDeadline(time.Now().Add(time.Second))
				var buf [1]byte
				_, rerr := c.Read(buf[:])
				_ = c.Close()
				if rerr == nil {
					t.Fatalf("%s accepted untrusted ML-DSA client certificate", name)
				}
			}
		})
	}
}
