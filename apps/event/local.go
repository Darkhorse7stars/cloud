// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package event

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/apps/event/localstore"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
	"zap-proto.io/zip"
)

const eventStoreEnv = "CLOUD_EVENT_STORE"

// localEventEnabled reports whether event runs on embedded encrypted SQLite with
// an in-process bus instead of cluster Datastore + NATS/JetStream. Strictly
// disabled in production and whenever DATASTORE_ADDR or CLOUD_PUBSUB_URL is set.
func localEventEnabled() bool {
	if object.Production() {
		return false
	}
	if env.Or("DATASTORE_ADDR", "") != "" || env.Or("CLOUD_PUBSUB_URL", "") != "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(env.Or(eventStoreEnv, ""))) {
	case "local", "sqlite":
		return true
	default:
		return false
	}
}

type localStore struct {
	s *localstore.Store
}

var (
	localMu sync.RWMutex
	localDB *localStore
)

func getLocalStore() *localStore {
	localMu.RLock()
	defer localMu.RUnlock()
	return localDB
}

func startLocalStore(ctx context.Context) error {
	dir := cloud.DataDir()
	if dir == "" {
		return fmt.Errorf("event: %s=local requires CLOUD_DATA_DIR", eventStoreEnv)
	}
	st, err := localstore.Open(ctx, dir)
	if err != nil {
		return fmt.Errorf("event: open local store: %w", err)
	}
	localMu.Lock()
	prev := localDB
	localDB = &localStore{s: st}
	localMu.Unlock()
	if prev != nil {
		_ = prev.s.Close()
	}
	return nil
}

func stopLocalStore() {
	localMu.Lock()
	st := localDB
	localDB = nil
	localMu.Unlock()
	if st != nil {
		_ = st.s.Close()
	}
}

func (l *localStore) insert(ctx context.Context, facts []fact) error {
	rows := make([]localstore.Row, len(facts))
	for i, f := range facts {
		rows[i] = localstore.Row{
			Org:         f.org,
			Signal:      string(f.signal),
			Time:        f.time,
			ID:          f.id,
			Name:        f.name,
			Kind:        f.kind,
			Message:     f.message,
			Severity:    f.severity,
			Duration:    f.duration,
			Product:     f.product,
			Env:         f.env,
			Service:     f.service,
			Release:     f.release,
			URL:         f.url,
			Path:        f.path,
			DistinctID:  f.distinct,
			AnonymousID: f.anonymous,
			SessionID:   f.session,
			Attributes:  f.attributes,
		}
	}
	if err := l.s.Insert(ctx, rows); err != nil {
		return zip.Errorf(http.StatusServiceUnavailable, "event local store: %v", err)
	}
	return nil
}

func (l *localStore) recentEvents(ctx context.Context, org string, limit int) ([]productEvent, error) {
	rows, err := l.s.Recent(ctx, org, string(signalAct), limit)
	if err != nil {
		return nil, err
	}
	out := make([]productEvent, 0, len(rows))
	for _, r := range rows {
		e := productEvent{
			ID:         r.ID,
			Timestamp:  r.Time.Format(time.RFC3339),
			Event:      r.Name,
			Type:       r.Kind,
			DistinctID: r.DistinctID,
			SessionID:  r.SessionID,
			Product:    r.Product,
			URL:        r.URL,
			Path:       r.Path,
			Properties: attrsJSON(r.Attributes),
		}
		out = append(out, e)
	}
	return out, nil
}

func (l *localStore) recentErrors(ctx context.Context, org string, limit int) ([]capturedError, error) {
	rows, err := l.s.Recent(ctx, org, string(signalError), limit)
	if err != nil {
		return nil, err
	}
	out := make([]capturedError, 0, len(rows))
	for _, r := range rows {
		e := capturedError{
			ID:         r.ID,
			Timestamp:  r.Time.Format(time.RFC3339),
			Event:      r.Name,
			DistinctID: r.DistinctID,
			SessionID:  r.SessionID,
			Product:    r.Product,
			URL:        r.URL,
			Path:       r.Path,
			Library:    r.Attributes["library"],
			LibraryVer: r.Attributes["library_version"],
			Properties: attrsJSON(r.Attributes),
		}
		if ex := r.Attributes["$exception"]; ex != "" && json.Valid([]byte(ex)) {
			e.Exception = json.RawMessage(ex)
		}
		out = append(out, e)
	}
	return out, nil
}

func (l *localStore) overviewCounts(ctx context.Context, org string, start, end time.Time) (WebOverview, CommerceOverview, error) {
	c, err := l.s.Overview(ctx, org, string(signalAct), Bot, Agent, start, end)
	if err != nil {
		return WebOverview{}, CommerceOverview{}, err
	}
	web := WebOverview{Available: true, Pageviews: c.Pageviews, Visitors: c.Visitors, Sessions: c.Sessions, Source: "sqlite:event_fact"}
	var aov float64
	if c.Orders > 0 {
		aov = c.Revenue / float64(c.Orders)
	}
	comm := CommerceOverview{Available: true, Orders: c.Orders, Revenue: c.Revenue, AOV: aov, Source: "sqlite:event_fact"}
	return web, comm, nil
}
