package event

// /v1/event/insights — the UNIFIED native insights surface on the SAME engine.
//
// This file is a WIRE ADAPTER, not a second pipeline: third-party analytics payloads
// (what @hanzo/insights and every PostHog-compatible SDK emit) are mapped onto
// the native CaptureEvent and flow through the ONE capture path (normalize →
// scrub → the event plane), and the console reads recent events back from
// event.fact's act rows through the ONE datastore client. Flags stay at /v1/flag (the
// native flags engine) — this namespace deliberately does not duplicate them.
//
// The PostHog wire had an endpoint of its own here — /v1/event/insights/e — because external
// SDKs emit this shape and insights.hanzo.ai rewrites every PostHog ingest path onto
// it. It is retired: a wire is a SHAPE, and a shape never earned a path, so decodeEvent
// sniffs this one on /v1/event and hands it to decodeInsights below. The wire did not
// move — the ingress rewrite now targets /v1/event — so no caller did either, and this
// file is the whole of the difference between the two shapes.
//
// Routes (org resolved SERVER-SIDE — same tenant gates as the rest):
//
//	GET  /v1/event/insights/events  recent events for the org (console read; limit<=200)
//	GET  /v1/event/insights/livez   process liveness of the unified surface
//	GET  /v1/event/insights/readyz  storage readiness and data freshness probe
//	GET  /v1/event/insights/health  storage readiness and data freshness probe (mode=live for liveness)
//
// SCALE PATH: accept is stateless (any replica); the commit is the JetStream
// publish (bus.go) and the landing is the per-signal durable consumer
// (warehouse.go) — the queue is already between the endpoint and the store, so
// scaling ingest is scaling replicas, no handler changes.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"

	"hanzo.ai/cloud/datastore"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// insightsEvent is the PostHog wire shape (subset that matters for ingest).
// UUID is the top-level per-event id PostHog SDKs mint for idempotency; the rest
// of the identity/attribution the SDKs carry rides inside Properties (mapped in
// toCapture).
type insightsEvent struct {
	UUID       string         `json:"uuid"`
	Event      string         `json:"event"`
	DistinctID string         `json:"distinct_id"`
	Timestamp  string         `json:"timestamp"`
	Properties map[string]any `json:"properties"`
}

// insightsBody accepts both the single-event and batch PostHog shapes.
type insightsBody struct {
	insightsEvent
	Batch []insightsEvent `json:"batch"`
}

// toCapture maps one PostHog event onto the native CaptureEvent. Well-known
// $-properties become first-class columns; the rest stay in properties (the
// scrubber runs downstream in normalize, same as every native event).
func (e insightsEvent) toCapture() CaptureEvent {
	props := e.Properties
	str := func(key string) string {
		if props == nil {
			return ""
		}
		if v, ok := props[key].(string); ok {
			return v
		}
		return ""
	}
	typ := "event"
	if e.Event == "$pageview" {
		typ = "pageview"
	}
	return CaptureEvent{
		// Idempotency id: PostHog SDKs carry a top-level event `uuid`; some send it
		// as an `$insert_id` property instead. Preserve it as the client MessageID so
		// a retried batch (insights-go retries with backoff) keeps a STABLE row id
		// rather than the server minting a fresh one per attempt.
		MessageID:  cmp.Or(strings.TrimSpace(e.UUID), strings.TrimSpace(str("$insert_id"))),
		Type:       typ,
		Event:      e.Event,
		Timestamp:  e.Timestamp,
		DistinctID: e.DistinctID,
		SessionID:  str("$session_id"),
		URL:        str("$current_url"),
		Path:       str("$pathname"),
		Referrer:   str("$referrer"),
		// UTM attribution: PostHog SDKs put campaign params in BARE `utm_*`
		// properties (not $-prefixed — confirmed against the SDK/ingest source).
		// The plane normalizer maps CaptureEvent.UTM into the envelope's
		// attributes['utm_*'] entries (fact.go attributesOf), so surfacing them here
		// is what lets the web/commerce lens attribute traffic to a campaign. They
		// were previously dropped on the PostHog-wire endpoint.
		UTM: UTM{
			Source:   str("utm_source"),
			Medium:   str("utm_medium"),
			Campaign: str("utm_campaign"),
			Term:     str("utm_term"),
			Content:  str("utm_content"),
		},
		Product:    str("product"),
		Library:    str("$lib"),
		LibraryVer: str("$lib_version"),
		Properties: props,
	}
}

// decodeInsights is the PostHog WIRE's decoder — the second and last `decode` in this
// package (decodeIngest is the other). Pure over the raw bytes, exactly like its twin,
// so the ONE pipeline can be handed a wire instead of forking per endpoint: it accepts the
// single-event and {batch:[…]} PostHog shapes and yields the SAME []CaptureEvent the
// write core consumes. An empty/whitespace-only body ⇒ no events (an honest empty
// receipt, not an error), matching decodeIngest.
func decodeInsights(body []byte) ([]CaptureEvent, error) {
	if firstNonWS(body) >= len(body) {
		return nil, nil
	}
	var b insightsBody
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, err
	}
	events := b.Batch
	if len(events) == 0 && b.Event != "" {
		events = []insightsEvent{b.insightsEvent}
	}
	caps := make([]CaptureEvent, len(events))
	for i, e := range events {
		caps[i] = e.toCapture()
	}
	return caps, nil
}

// productEvent is one stored product event as the console reads it back. The columns
// are event.fact's own columns; everything else the caller sent lives in the attributes
// map, returned as the properties object.
type productEvent struct {
	// ID is the row's stable event id — the client's own idempotency id when it sent
	// one, else the server-minted one.
	ID string `json:"id"`
	// Timestamp is when the event happened, RFC3339 UTC.
	Timestamp string `json:"timestamp"`
	// Event is the event name, e.g. page_viewed or signup_completed.
	Event string `json:"event"`
	// Type is the row's kind — the plane's discriminator: page, track, identify or
	// group. (Errors are not here at all: they land on event.error and are read at
	// /v1/event/errors.)
	Type string `json:"type"`
	// DistinctID is the person/visitor the event is attributed to.
	DistinctID string `json:"distinctId"`
	// SessionID groups the events of one visit. Omitted when the client sent none.
	SessionID string `json:"sessionId,omitempty"`
	// Product is the surface that emitted the event. Omitted when absent.
	Product string `json:"product,omitempty"`
	// URL is the full page address the event fired on. Omitted when absent.
	URL string `json:"url,omitempty"`
	// Path is the URL's path component, the key the topPages lens groups by.
	Path string `json:"path,omitempty"`
	// Properties is the row's attributes map as a JSON object (string values — the
	// plane stores Map(String,String), so a nested value the caller sent is a
	// JSON-encoded string). Omitted when the row carries none.
	Properties json.RawMessage `json:"properties,omitempty"`
}

// eventList is a page of stored product events, newest first.
type eventList struct {
	// Data is the events, newest first. Empty rather than absent when there are none.
	Data []productEvent `json:"data"`
}

// recentQuery is the raw event read's query: the row cap, and the operator line.
type recentQuery struct {
	// Limit is how many rows to return, newest first. Default 50, maximum 200; a
	// value at or below zero, or one that is not a number, takes the default.
	Limit int `json:"limit"`
	// Impersonated is which events to return against the mark a platform operator
	// leaves acting as someone else: exclude (the default, the tenant's own
	// traffic), include, or only. Anything else is a 400.
	Impersonated string `json:"impersonated"`
}

// InsightsEvents returns the caller org's most recent product events, newest first.
// The console's raw-event view over event.event — the same table the capture endpoints
// fill — one row per stored event, with the row's attributes returned as the
// properties object.
//
// What a platform operator did acting as someone else is left out unless impersonated
// asks for it; such a row carries impersonated and impersonated_by in its properties.
//
// The org is the validated principal's — never a parameter — and a read requires a
// real bearer, never the write-only publishable key. 401 without a validated bearer,
// 400 on an unknown impersonated value, 503 when the warehouse is unreachable.
//
// Example: {"limit": 100}
func (o readOps) insightsEvents(ctx context.Context, in *recentQuery) (*eventList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	who, err := trafficOf(in.Impersonated)
	if err != nil {
		return nil, err
	}
	if ls := getLocalStore(); ls != nil {
		out, err := ls.recentEvents(ctx, org, limitQuery{Limit: in.Limit}.rows())
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "analytics local events: %v", err)
		}
		return &eventList{Data: out}, nil
	}
	where, args := scope(org, signalAct)
	rows, err := datastore.Query(ctx, `
		SELECT id, time, name, kind, distinct_id, session_id,
		       product, url, path, attributes
		FROM `+factTable+`
		WHERE `+where+who.clause()+`
		ORDER BY time DESC
		LIMIT ?`, append(args, limitQuery{Limit: in.Limit}.rows())...)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "analytics warehouse unavailable: %v", err)
	}
	out := make([]productEvent, 0, len(rows))
	for _, r := range rows {
		e := productEvent{
			ID: asStr(r["id"]), Timestamp: asStr(r["time"]), Event: asStr(r["name"]),
			Type: asStr(r["kind"]), DistinctID: asStr(r["distinct_id"]),
			SessionID: asStr(r["session_id"]), Product: asStr(r["product"]),
			URL: asStr(r["url"]), Path: asStr(r["path"]),
		}
		e.Properties = attrsJSON(aStrMap(r["attributes"]))
		out = append(out, e)
	}
	return &eventList{Data: out}, nil
}

// insightsFreshnessThreshold bounds how stale the newest stored act fact may be
// before readiness marks data freshness degraded.
var insightsFreshnessThreshold = 15 * time.Minute

// insightsNow anchors freshness lag calculation; substituted in unit tests.
var insightsNow = time.Now

// insightsHealthQuery selects between process liveness and storage readiness.
type insightsHealthQuery struct {
	// Mode selects the probe semantics: "live" reports process liveness without
	// querying storage (always 200); empty or "ready" verifies Datastore
	// connectivity and data freshness (503 when storage is unreachable).
	Mode string `json:"mode"`
}

// insightsStatus is the structured liveness, readiness, and freshness answer of
// the unified insights surface.
type insightsStatus struct {
	// OK is true when the requested check passed: always true for liveness, and
	// true for readiness when storage is reachable and data is fresh (or empty).
	OK bool `json:"ok"`
	// Live is always true — reaching this handler proves the process is serving.
	Live bool `json:"live"`
	// Ready reports whether the underlying analytics Datastore answered the
	// bounded readiness query. False on readiness checks yields HTTP 503.
	Ready bool `json:"ready"`
	// Fresh reports whether the latest stored fact is within the freshness
	// threshold (or the table is freshly empty).
	Fresh bool `json:"fresh"`
	// Status summarizes the surface state: "ok" when healthy and fresh,
	// "degraded" when stale or storage is unreachable.
	Status string `json:"status"`
	// Engine names the engine serving the surface: hanzo-analytics.
	Engine string `json:"engine"`
	// Surface is the path prefix this status covers: /v1/event/insights.
	Surface string `json:"surface"`
	// LatestFactAt is the RFC3339 UTC timestamp of the newest stored fact,
	// omitted when the table is empty or unreachable.
	LatestFactAt string `json:"latest_fact_at,omitempty"`
	// LagSeconds is the elapsed seconds between now and LatestFactAt, present
	// when the store answered the readiness query.
	LagSeconds *float64 `json:"lag_seconds,omitempty"`
	// Error carries the human-readable failure or staleness reason when not OK.
	Error string `json:"error,omitempty"`
}

// StatusCode maps readiness failures to HTTP 503 Service Unavailable while
// liveness checks and reachable stores answer HTTP 200 OK.
func (s *insightsStatus) StatusCode() int {
	if s.Ready || (s.Live && s.OK) {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

// InsightsLivez reports pure process liveness for the unified insights surface.
// It reads no tenant data and touches no dependency, so it answers 200
// unconditionally without a principal.
func (o readOps) insightsLivez(_ context.Context, _ *cloud.Unit) (*insightsStatus, error) {
	return &insightsStatus{
		OK:      true,
		Live:    true,
		Status:  "ok",
		Engine:  "hanzo-analytics",
		Surface: "/v1/event/insights",
	}, nil
}

// InsightsHealth reports storage readiness and data freshness for the unified
// insights surface (or pure liveness when mode=live). It runs a bounded-timeout
// query against the analytics Datastore to verify connectivity and inspect the
// newest stored fact timestamp, returning 200 when ready and 503 when storage
// is unreachable. It reads no tenant-specific rows and requires no principal.
func (o readOps) insightsHealth(ctx context.Context, in *insightsHealthQuery) (*insightsStatus, error) {
	if in != nil && strings.EqualFold(strings.TrimSpace(in.Mode), "live") {
		return o.insightsLivez(ctx, nil)
	}
	if getLocalStore() != nil {
		zero := 0.0
		return &insightsStatus{
			OK:         true,
			Live:       true,
			Ready:      true,
			Fresh:      true,
			Status:     "ok",
			Engine:     "sqlite",
			Surface:    "/v1/event/insights",
			LagSeconds: &zero,
		}, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	res := &insightsStatus{
		Live:    true,
		Status:  "degraded",
		Engine:  "hanzo-analytics",
		Surface: "/v1/event/insights",
	}
	if !warehouseReady() {
		res.Error = "analytics warehouse unavailable: datastore not connected"
		return res, nil
	}
	rows, err := warehouseQuery(probeCtx,
		"SELECT count() AS total, max(time) AS latest_fact_at FROM "+factTable+" WHERE signal = ?",
		string(signalAct))
	if err != nil {
		res.Error = fmt.Sprintf("analytics warehouse query failed: %v", err)
		return res, nil
	}

	res.Ready = true
	zero := 0.0
	if len(rows) == 0 || aInt64(rows[0]["total"]) == 0 {
		res.OK = true
		res.Fresh = true
		res.Status = "ok"
		res.LagSeconds = &zero
		return res, nil
	}
	latest, ok := parseRowTime(rows[0]["latest_fact_at"])
	if !ok {
		res.OK = true
		res.Fresh = true
		res.Status = "ok"
		res.LagSeconds = &zero
		return res, nil
	}

	now := insightsNow().UTC()
	lag := max(now.Sub(latest), 0)
	lagSec := math.Round(lag.Seconds()*1000) / 1000
	res.LatestFactAt = latest.UTC().Format(time.RFC3339)
	res.LagSeconds = &lagSec
	if lag > insightsFreshnessThreshold {
		res.OK = false
		res.Fresh = false
		res.Status = "degraded"
		res.Error = fmt.Sprintf("analytics data stale: lag %.1fs exceeds threshold %s", lagSec, insightsFreshnessThreshold)
		return res, nil
	}
	res.OK = true
	res.Fresh = true
	res.Status = "ok"
	return res, nil
}

func parseRowTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		if t.IsZero() || t.Unix() <= 0 {
			return time.Time{}, false
		}
		return t.UTC(), true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
		} {
			if parsed, err := time.Parse(layout, s); err == nil {
				if parsed.IsZero() || parsed.Unix() <= 0 {
					return time.Time{}, false
				}
				return parsed.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

func asStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case time.Time:
		return t.UTC().Format(time.RFC3339)
	case nil:
		return ""
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return ""
		}
		return strings.Trim(string(b), `"`)
	}
}
