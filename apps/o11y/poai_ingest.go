// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	ds "github.com/hanzo-ds/go"
	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"hanzo.ai/o11y/pkg/poaireceipt"
	"zap-proto.io/zip"
)

const poaiIngestPath = o11yPrefix + "/poai/ingest"

func init() {
	spec.Describe(poaiIngestPath, http.MethodPost,
		"Ingest verified Proof-of-AI compute receipts, epoch commitments, and settlements",
		"Accepts canonical JSON ingest frames (`{\"table\":\"event.compute_receipt\"|"+
			"\"event.poai_epoch_commitment\"|\"event.poai_settlement\",\"row\":{...}}`) "+
			"and writes them to the unified Hanzo Datastore event plane via "+
			"`hanzo.ai/o11y/pkg/poaireceipt.IngestHandler`.\n\n"+
			"Authenticated and fail-closed: callers must present a validated Hanzo IAM "+
			"principal (an org-scoped credential or platform SuperAdmin), and any "+
			"compute receipt claiming `verified: true` is independently re-verified "+
			"against its FIPS 204 ML-DSA-65 signature and optional node/model registries "+
			"before landing. Tampered or unauthorized receipts are rejected with 422 "+
			"Unprocessable Entity; an uninitialized datastore sink fails closed with 503.")
}

var (
	poaiIngestMu sync.RWMutex
	poaiSink     poaireceipt.Sink
)

// datastorePoAISink wraps poaireceipt.Writer so schema DDL is ensured once
// (retrying lazily if Datastore was briefly unavailable at boot) and landed
// rows are reported through cloud's row counter.
type datastorePoAISink struct {
	writer *poaireceipt.Writer

	schemaMu    sync.Mutex
	schemaReady bool
}

func newDatastorePoAISink(conn ds.Conn) *datastorePoAISink {
	return &datastorePoAISink{writer: poaireceipt.NewWriter(conn)}
}

func (s *datastorePoAISink) ensureSchema(ctx context.Context) error {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	if s.schemaReady {
		return nil
	}
	if err := s.writer.EnsureSchema(ctx); err != nil {
		return err
	}
	s.schemaReady = true
	return nil
}

func (s *datastorePoAISink) WriteReceipt(ctx context.Context, row poaireceipt.ComputeReceiptRow) error {
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	if err := s.writer.WriteReceipt(ctx, row); err != nil {
		return err
	}
	host.ObserveRows(poaireceipt.DBName+"."+poaireceipt.TableComputeReceipt, 1)
	return nil
}

func (s *datastorePoAISink) WriteCommitment(ctx context.Context, row poaireceipt.EpochCommitmentRow) error {
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	if err := s.writer.WriteCommitment(ctx, row); err != nil {
		return err
	}
	host.ObserveRows(poaireceipt.DBName+"."+poaireceipt.TableEpochCommitment, 1)
	return nil
}

func (s *datastorePoAISink) WriteSettlement(ctx context.Context, row poaireceipt.SettlementRow) error {
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	if err := s.writer.WriteSettlement(ctx, row); err != nil {
		return err
	}
	host.ObserveRows(poaireceipt.DBName+"."+poaireceipt.TableSettlement, 1)
	return nil
}

// installPoAISink wires the native Datastore writer behind /v1/o11y/poai/ingest
// using the plane ingest connection already opened by mountPlaneIngest.
func installPoAISink(conn ds.Conn, log luxlog.Logger) {
	if conn == nil {
		return
	}
	s := newDatastorePoAISink(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.ensureSchema(ctx)
	cancel()
	if err != nil {
		log.Warn("poai ingest schema init deferred; will retry on first write", "err", err)
	}
	poaiIngestMu.Lock()
	poaiSink = s
	poaiIngestMu.Unlock()
}

// clearPoAISink detaches the Datastore writer during shutdown so in-flight
// requests fail closed with 503 instead of writing to a closing connection.
func clearPoAISink() {
	poaiIngestMu.Lock()
	poaiSink = nil
	poaiIngestMu.Unlock()
}

func currentPoAISink() poaireceipt.Sink {
	poaiIngestMu.RLock()
	defer poaiIngestMu.RUnlock()
	return poaiSink
}

type poaiIngestConfig struct {
	network        string
	allowedNodes   map[string]string
	approvedModels map[string]string
}

func loadPoAIIngestConfig() (poaiIngestConfig, error) {
	cfg := poaiIngestConfig{
		network: strings.TrimSpace(env.Or("O11Y_POAI_NETWORK", "")),
	}
	if raw := strings.TrimSpace(env.Or("O11Y_POAI_ALLOWED_NODES", "")); raw != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return poaiIngestConfig{}, fmt.Errorf("O11Y_POAI_ALLOWED_NODES: %w", err)
		}
		cfg.allowedNodes = m
	}
	if raw := strings.TrimSpace(env.Or("O11Y_POAI_APPROVED_MODELS", "")); raw != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return poaiIngestConfig{}, fmt.Errorf("O11Y_POAI_APPROVED_MODELS: %w", err)
		}
		cfg.approvedModels = m
	}
	return cfg, nil
}

// mountPoAIIngest registers POST /v1/o11y/poai/ingest on the o11y app router
// before module.Use(a) so PoAI compute receipts, epoch commitments, and
// settlements land on the unified event plane through poaireceipt.IngestHandler.
func mountPoAIIngest(a *zip.App) {
	g := a.Group(o11yPrefix)
	g.Raw(http.MethodPost, "/poai/ingest", poaiIngestHandler)
}

// poaiIngestHandler authenticates the caller via the cloud identity boundary,
// fails closed when the Datastore sink or registry configuration is invalid,
// and delegates verbatim to poaireceipt.IngestHandler.
func poaiIngestHandler(c *zip.Ctx) error {
	if !principal.Validated(c) {
		return principal.Refused(c)
	}
	if _, ok := principal.Org(c); !ok && !principal.Super(c) {
		return principal.Refused(c)
	}

	sink := currentPoAISink()
	if sink == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "poai ingest datastore not initialized")
	}

	cfg, err := loadPoAIIngestConfig()
	if err != nil {
		luxlog.Default().New("subsystem", "o11y-poai-ingest").Error("invalid poai ingest policy config; failing closed", "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "poai ingest policy misconfigured")
	}

	h := poaireceipt.IngestHandler(sink, cfg.network, cfg.allowedNodes, cfg.approvedModels)

	req, err := http.NewRequestWithContext(c.Context(), http.MethodPost, poaiIngestPath, bytes.NewReader(c.Body()))
	if err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	req.RequestURI = poaiIngestPath
	req.Host = c.Host()
	req.RemoteAddr = c.Fiber().RequestCtx().RemoteAddr().String()
	c.Fiber().Request().Header.VisitAll(func(name, value []byte) {
		req.Header.Add(string(name), string(value))
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := c.Fiber().Response()
	for name, values := range rec.Header() {
		if strings.EqualFold(name, "Content-Length") {
			continue
		}
		for _, v := range values {
			res.Header.Add(name, v)
		}
	}
	return c.Bytes(rec.Code, rec.Body.Bytes())
}
