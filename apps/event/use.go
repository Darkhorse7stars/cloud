// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package event

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/datastore"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/types"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const (
	// defaultTop / maxTop bound the /top result cardinality.
	defaultTop = 10
	maxTop     = 100
	// defaultRecent / maxRecent bound the two recent-event reads (/v1/event/errors and
	// /v1/event/insights/events). ONE pair, because both read the same table the same way
	// and a second pair is a second place for them to disagree.
	defaultRecent = 50
	maxRecent     = 200
	// probeTimeout bounds the health-endpoint table-existence probes so an
	// unauthenticated liveness hit can never hang on a slow warehouse.
	probeTimeout = 3 * time.Second
)

// state is analytics' own data: none — it holds no store (it rides the SAME shared
// datastore client the ai subsystem opens). Shared deps live in cloud.Base.
type state struct{}

// Mount wires the analytics surface onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	return cloud.Use(app, deps, "event", build, routes)
}

// build carries no per-subsystem state — analytics reads the shared warehouse. It
// records the informative mount line and brings up the event sink.
func build(b cloud.Base) (state, error) {
	if localEventEnabled() {
		if err := startLocalStore(context.Background()); err != nil {
			return state{}, err
		}
		b.Log.Info("analytics surface", "warehouse", "sqlite", "bus", "in-process", "brand", b.Brand)
		WatchClouds(b.Log)
		exposeCapture()
		exposeEconomic()
		exposeMove()
		bindSourcemaps(cloud.S3(b.Log))
		return state{}, nil
	}
	b.Log.Info("analytics surface", "warehouse", "hanzo", "brand", b.Brand)
	// Dial the warehouse now, so the first request after a mount finds it
	// connecting rather than being the call that starts it.
	datastore.Connect()
	startSink(b.Log)
	// The published cloud ranges Audience reads, loaded now and daily.
	WatchClouds(b.Log)
	// The event endpoint for a peer in another process, published beside the HTTP
	// endpoints and reaching the same write core — see event_rpc.go.
	exposeCapture()
	// The economic event: a rail states a payment between two orgs, and both read
	// it back — see economic.go.
	exposeEconomic()
	// A project changes org and takes its history: the projects app asks here to
	// copy one product's facts across — see move.go.
	exposeMove()
	// Where a build's sourcemaps are kept: the process's one object store, the same
	// blob client every other subsystem stores bytes in (symbolicate.go).
	bindSourcemaps(cloud.S3(b.Log))
	return state{}, nil
}

// sink is the process's ONE warehouse drain (warehouse.go), held at package scope for
// the same reason webhooks holds its dispatcher there: Shutdown has to be able to stop
// what Mount started, and Mount's return value is a router and not a handle.
var sink *drain

// startSink brings the drain up, replacing any previous one. It is what makes a
// published fact LAND: without it the ingest path publishes into a stream nothing
// consumes, every event.* table stays empty, and the plane's tables are queryable in
// name only.
//
// Starting is unconditional and cannot fail a mount — the drain retries its own
// connection forever (drain.run) — so a bus that is down at boot delays landing and
// never delays serving. Replacing rather than stacking makes a second Mount in one
// process (the tests do exactly this) idempotent instead of leaving an orphan consumer
// behind.
func startSink(log luxlog.Logger) {
	stopSink()
	sink = &drain{log: log}
	sink.start()
}

// stopSink tears the drain down and forgets it. Idempotent, and the ONE way the sink
// stops — a test that must be the only writer through the warehouse client calls it for
// the same reason Shutdown does, because a live consumer is a second writer through a
// process-global var.
func stopSink() {
	if sink != nil {
		sink.stop()
		sink = nil
	}
}

// Shutdown stops the sink and releases the ingest connection to the bus. Idempotent.
//
// The order is deliberate: stop CONSUMING before closing the PUBLISHING side, so an
// in-flight insert is never abandoned mid-commit by a connection that went away
// underneath it.
func Shutdown(context.Context) error {
	stopWatchClouds()
	stopSink()
	stopLocalStore()
	closeBus()
	// The replay endpoint's Kafka client (replay.go) is the subsystem's OTHER
	// outbound connection, and it is released here for the same reason the bus is:
	// Mount does not return a handle, so what the package opened the package has to
	// close.
	closeProducer()
	return nil
}

// zipdoc lifts the doc comment off each typed op and off each field of its In and
// Out into zipdoc_gen.go, which is the ONLY way that prose reaches the published
// document and the MCP tool list — Go drops comments at compile time. Run by
// `make -C apps/analytics openapi`.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// routes registers the analytics surface: the TYPED read ops and the health
// probe, and the writes as untyped handlers because their shape cannot be declared.
//
// Health owns /v1/event/health explicitly (not JWT-gated: liveness must be
// probe-able); every read lens is org-gated on the validated principal.

func routes(app cloud.Router, s *cloud.Service[state]) {
	// A typed op receives ONLY a context, so the validated org has to be PARKED
	// there — never carried as an In field, which is caller-supplied and would make
	// a cross-tenant read something the caller asserts for itself. cloud.Bridge
	// parks it, and the COMPOSER installs it, not this subsystem: the fused host
	// once at its root (serve.go), and a plugin program's constructor likewise. An
	// install here would hang middleware on prefixes with no routes beneath them,
	// a program zip refuses to compose.
	o := readOps{s: s}
	// The read lenses, declared on the GROUP: each op's path is the prefix composed
	// with its leaf — the same composition the router does, and the identity every
	// projection (document, MCP tool, CLI command, call plane) keys on. cmd/zipdoc
	// resolves the prefix the same way, so the prose below reaches both surfaces.
	g := app.Group("/v1/event")
	g.Get("/overview", o.overview)
	g.Get("/timeseries", o.timeseries)
	g.Get("/top", o.top)

	// TYPED, declaring BOTH statuses this probe answers with: the report's own
	// StatusCode picks 200 or 503, so the degraded answer CARRIES the degraded
	// report as its body — the pair that kept this route raw before zip could
	// declare a non-2xx with a typed body.
	g.Get("/health", o.health,
		zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable))

	// Capture (WRITE) side — the ingest that fills the event plane. Every ingest
	// endpoint is registered HERE and only here, from endpoints (event.go): one Post per
	// declared endpoint, no hand-written path beside it. An endpoint contributes its
	// WIRE and nothing else — admission (handle) and the write core (ingestEvents)
	// are shared — so this is one pipeline behind N paths, and a path that is not in
	// endpoints is not an ingest endpoint anywhere: not routed, and not carved on a site
	// host either.
	//
	// EVERY endpoint is untyped, and none of them is a candidate. A typed op
	// receives a context and a DECODED In, and admission (handle, event.go) is
	// decided from facts that live only on the request: the presented credential
	// (Authorization / x-hanzo-ingest-key / ?ingest_key=, publishable.go ingestKey),
	// the client IP and the socket peer the anonymous rate caps key on, the
	// DNT/Sec-GPC headers, and the RAW body — whose LENGTH is the anonymous lane's
	// 64 KiB → 413 bound (public.go maxPublicBytes) and whose first non-space BYTE
	// selects the wire. The canonical endpoint also accepts a bare JSON ARRAY body,
	// which cannot decode into any struct In: zip's op.invoke answers 400 on a body
	// it cannot unmarshal, and it answers 200 with a receipt. See LLM.md; each
	// endpoint names its own blocker.
	for _, d := range endpoints {
		app.Group("/v1/event").Raw(http.MethodPost, strings.TrimPrefix(d.path, "/v1/event"), cloud.Handle(s, d.ingest))
	}

	// The tag that feeds the canonical endpoint, on the same origin as the
	// endpoint (tag.go). GET, static, unauthenticated: it is the install path for a
	// surface with no bundler, and the page supplies the key.
	app.Group("/v1/event").Raw(http.MethodGet, "/tag.js", serveTag)

	// A site's default pixel (pixel.go): the project key in an image address, for a
	// page that runs no script.
	app.Group("/v1/event").Raw(http.MethodGet, strings.TrimPrefix(pixelPath, "/v1/event"), servePixel)

	// The session-replay snapshot endpoint (replay.go). Registered HERE, by hand,
	// because it is not an entry in `endpoints`, and it cannot be. An endpoint in that table is a wire that decodes to
	// []CaptureEvent and flows through the ONE write core onto the event plane; a
	// snapshot batch is an opaque rrweb recording bound for a different consumer on
	// a different transport, and it lands no row in the warehouse at all.
	//
	// What it DOES share is the thing worth sharing: admission. replayIngest
	// resolves its credential through eventTenant and refuses through the same
	// cannotAttribute/cannotWrite vocabulary as every endpoint, so there is no second
	// resolver on this surface.
	app.Group("/v1/event").Raw(http.MethodPost, "/replay", cloud.Handle(s, replayIngest))

	// A build's sourcemaps (sourcemap_upload.go): written by the org's own build
	// identity, read back only by the ingest path that maps browser frames
	// (symbolicate.go). Raw, because the body is the .map file itself and the
	// admission reads the credential's kind, which a typed op does not see. There is
	// deliberately no GET beside it: a map is the org's source.
	app.Group("/v1/event").Raw(http.MethodPut, strings.TrimPrefix(sourcemapPath, "/v1/event"), cloud.Handle(s, sourcemapUpload))

	// /v1/event/errors is the type:'error' read lens over the same rows — a validated
	// principal, since a read never accepts the write-only publishable key. MINTING is
	// a different concern and lives on the key resource, not here: POST /v1/keys with
	// {"type":"publishable"}.
	g.Get("/errors", o.errors)

	// /v1/event/economic is the org's own payments on every rail — the economic
	// signal read back by the admins of an org that is party to them — and the one
	// thing a party may add to one: a dispute, which amends nothing (economic.go).
	g.Get("/economic", o.economic)
	g.Post("/economic/dispute", o.dispute)

	// /v1/event/insights — console READS over the SAME engine, and nothing else: the
	// PostHog-wire ingest that used to sit at /v1/insights/e is retired onto the one
	// endpoint, so this group registers no endpoint of its own. Flags live at
	// /v1/flag.
	ig := app.Group("/v1/event/insights")
	ig.Get("/health", o.insightsHealth, zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable))
	ig.Get("/livez", o.insightsLivez, zip.WithStatus(http.StatusOK))
	ig.Get("/readyz", o.insightsHealth, zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable))
	ig.Get("/events", o.insightsEvents)

	// One person's history, visits and recordings, for the platform operator
	// (admin.go) — /v1/admin/event, the address HIP-0139 gives an app's operator
	// surface.
	registerAdmin(app)
}

// readOps binds the service to the typed read ops of the WHOLE package — the three
// warehouse lenses here, the error lens (publishable.go) and the two insights reads
// (insights.go). A TypedHandler is func(context.Context, *In) (*Out, error) with no
// parameter for the service, so it arrives as a RECEIVER and every op is a method
// value, which is also the only bound form cmd/zipdoc can lift prose from.
//
// ONE receiver for the package, because there is one service: a second would be a
// second place for the same binding to be got wrong.
type readOps struct{ s *cloud.Service[state] }

// windowQuery is the [start,end) window the warehouse lenses read from the URL. It
// is the SAME grammar hanzoai/types.ParseWindow gives the console, so analytics and
// the Overview module cannot disagree about what "7d" means.
type windowQuery struct {
	// Range is a relative window: a count and a unit — 24h, 7d, 90d, any <N>h or
	// <N>d — or day, week, month, all. Default 24h. Ignored when both start and
	// end are given. An unknown value, or one past the 730-day horizon, is a 400.
	Range string `json:"range"`
	// Start is the inclusive lower bound of a custom window, RFC3339. Requires end.
	Start string `json:"start"`
	// End is the exclusive upper bound of a custom window, RFC3339. Requires start.
	End string `json:"end"`
}

// lensQuery is windowQuery plus the operator line the product-event lenses read
// across. The window fields are spelled out rather than embedded, for topQuery's
// reason below.
type lensQuery struct {
	// Range is a relative window: a count and a unit — 24h, 7d, 90d, any <N>h or
	// <N>d — or day, week, month, all. Default 24h. Ignored when both start and
	// end are given. An unknown value, or one past the 730-day horizon, is a 400.
	Range string `json:"range"`
	// Start is the inclusive lower bound of a custom window, RFC3339. Requires end.
	Start string `json:"start"`
	// End is the exclusive upper bound of a custom window, RFC3339. Requires start.
	End string `json:"end"`
	// Impersonated is which events the product-event lenses count against the mark
	// a platform operator leaves acting as someone else: exclude (the default, the
	// tenant's own traffic), include, or only. Anything else is a 400.
	Impersonated string `json:"impersonated"`
}

// topQuery is windowQuery plus the result cardinality the ranked lenses take. The
// window fields are spelled out rather than embedded: zip's schema walk publishes
// an embedded type as a nested object property the flat wire does not carry.
type topQuery struct {
	// Range is a relative window: a count and a unit — 24h, 7d, 90d, any <N>h or
	// <N>d — or day, week, month, all. Default 24h. Ignored when both start and
	// end are given. An unknown value, or one past the 730-day horizon, is a 400.
	Range string `json:"range"`
	// Start is the inclusive lower bound of a custom window, RFC3339. Requires end.
	Start string `json:"start"`
	// End is the exclusive upper bound of a custom window, RFC3339. Requires start.
	End string `json:"end"`
	// Limit bounds every ranked lens in the response. Default 10, maximum 100; a
	// value at or below zero, or one that is not a number, takes the default.
	Limit int `json:"limit"`
	// Impersonated is which events the product-event lenses count against the mark
	// a platform operator leaves acting as someone else: exclude (the default, the
	// tenant's own traffic), include, or only. Anything else is a 400.
	Impersonated string `json:"impersonated"`
}

// window resolves the window from the URL-bound query, reusing the SAME
// types.ParseWindow the untyped path uses so the two cannot drift. A bad range is
// the same 400 it has always been.
func (q windowQuery) window() (time.Time, time.Time, types.Interval, string, error) {
	w, err := types.ParseWindow(q.Range, q.Start, q.End, time.Now())
	if err != nil {
		return time.Time{}, time.Time{}, "", "", zip.ErrBadRequest(err.Error())
	}
	return w.Start, w.End, w.Interval, w.Label, nil
}

// window is topQuery's identical resolution — one grammar, read through the one
// parser, whichever In carried the three fields.
func (q topQuery) window() (time.Time, time.Time, types.Interval, string, error) {
	return windowQuery{Range: q.Range, Start: q.Start, End: q.End}.window()
}

// window is lensQuery's, the same one.
func (q lensQuery) window() (time.Time, time.Time, types.Interval, string, error) {
	return windowQuery{Range: q.Range, Start: q.Start, End: q.End}.window()
}

// limit clamps the requested cardinality exactly as the untyped topLimit did: a
// value at or below zero (which is also what an unparseable one binds to) takes the
// default, and anything above maxTop is capped there.
func (q topQuery) limit() int {
	if q.Limit <= 0 {
		return defaultTop
	}
	if q.Limit > maxTop {
		return maxTop
	}
	return q.Limit
}

// limitQuery is the row cap the two recent-event reads take from the URL. ONE type,
// because /v1/event/errors and /v1/event/insights/events bound the same thing the same way.
type limitQuery struct {
	// Limit is how many rows to return, newest first. Default 50, maximum 200; a
	// value at or below zero, or one that is not a number, takes the default.
	Limit int `json:"limit"`
}

// rows clamps the requested row count to [1, maxRecent], defaulting an absent,
// zero, negative or unparseable value — the same clamp both untyped readers held.
func (q limitQuery) rows() int {
	if q.Limit <= 0 {
		return defaultRecent
	}
	if q.Limit > maxRecent {
		return maxRecent
	}
	return q.Limit
}

// ── shared helpers ──────────────────────────────────────────────────────────

// tenant resolves the org — the tenant-isolation KEY — through principal.Org, the
// ONE org accessor. It requires a validated principal (refusing the Phase-1
// no-bearer forged-X-Org-Id data path exactly as clients/s3 does) and returns the
// org used EXACTLY as minted (only trimmed, never case-folded) but CLONED: the org
// keys the cloud_usage ledger PAST request end (telemetry, async meters), and
// c.Org() is a zero-copy view into the reused fasthttp buffer, so it must be a
// stable owned copy — the retained-buffer fix.
func tenant(c *zip.Ctx) (string, bool) {
	return principal.Org(c)
}

// requireDatastore returns the honest 503 when the datastore ledger is not
// connected, rather than fabricating zeros. Mirrors ai/object's read gate.
//
// A client that has not connected YET is waited on for up to warehouseGrace
// first: right after a mount its dial is still in flight, and refusing then
// turned the first events after every start into 503s. A client that connected
// and then lost its connection, or one with no address, answers at once.
func requireDatastore(ctx context.Context) error {
	if warehouseReady() {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, warehouseGrace)
	defer cancel()
	if warehouseWait(wctx) == nil && warehouseReady() {
		return nil
	}
	return zip.Errorf(http.StatusServiceUnavailable, "analytics warehouse unavailable: datastore (datastore) not connected")
}

// warehouseErr maps a datastore query failure to the HONEST HTTP status. A
// connectivity failure — the warehouse became unreachable mid-request (dial /
// i/o timeout / refused / reset / EOF) — is a transient 503 "unavailable", the
// SAME contract requireDatastore() uses when the pool never connected. Only a
// REACHABLE warehouse that rejected the query (bad SQL, protocol error) is a 502
// bad-gateway. This is the fix for /v1/event/* surfacing a raw 502 on a
// datastore `:9000` i/o timeout — the caller now gets an honest 503 it can retry.
func warehouseErr(kind string, err error) error {
	if isWarehouseUnreachable(err) {
		return zip.Errorf(http.StatusServiceUnavailable, "analytics warehouse unavailable: %s: %v", kind, err)
	}
	return zip.Errorf(http.StatusBadGateway, "analytics %s query: %v", kind, err)
}

// isWarehouseUnreachable reports whether err is a transport/connectivity failure
// to datastore (as opposed to a query the warehouse actively rejected). It checks
// the typed context/net signals first, then the connectivity strings the
// datastore-go driver surfaces without a typed net.Error wrapper.
func isWarehouseUnreachable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, sub := range []string{
		"i/o timeout", "timeout", "connection refused", "connection reset",
		"no route to host", "broken pipe", "eof", "network is unreachable",
		"no such host", "dial ", "connect: ", "read: connection", "write: connection",
	} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ── /v1/event/overview ──────────────────────────────────────────────────

// Overview returns the caller org's analytics KPIs for one time window. Three lenses
// over one warehouse: llm is the live per-org LLM usage ledger (requests, tokens,
// spend, models, providers, errors) and is always real; web (pageviews, visitors,
// sessions) and commerce (orders, revenue, AOV) read the product-event table and
// report available=false rather than fabricating zeros when it holds nothing yet.
//
// The web and commerce lenses count the tenant's own traffic: what a platform
// operator did while acting as someone else is left out unless impersonated asks for
// it (include, or only). The LLM lens reads the usage ledger, which carries no such
// mark, and counts every call.
//
// The org is the validated principal's — never a parameter — so a caller can only
// ever read its own tenant. 401 without a validated bearer, 400 on an unknown range
// or impersonated value, 503 when the warehouse is unreachable.
//
// Example: {"range": "7d"}
func (o readOps) overview(ctx context.Context, in *lensQuery) (*Overview, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	start, end, interval, rangeLabel, err := in.window()
	if err != nil {
		return nil, err
	}
	who, err := trafficOf(in.Impersonated)
	if err != nil {
		return nil, err
	}
	if ls := getLocalStore(); ls != nil {
		web, comm, err := ls.overviewCounts(ctx, org, start, end)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "analytics local overview: %v", err)
		}
		return &Overview{
			Range:        rangeLabel,
			Start:        start.UTC().Format(time.RFC3339),
			End:          end.UTC().Format(time.RFC3339),
			Interval:     interval,
			Scope:        Scope{Org: org},
			LLM:          LLMOverview{Available: true, Source: "sqlite:event_fact"},
			Web:          web,
			Commerce:     comm,
			Impersonated: string(who),
		}, nil
	}
	if err := requireDatastore(ctx); err != nil {
		return nil, err
	}
	s := o.s
	// Ensure the ai-owned ledger table exists (idempotent, latched) so a fresh
	// warehouse yields honest zeros, not an error. We NEVER create event.fact —
	// the plane's DDL owner is hanzoai/o11y (exactly the stance this lens has
	// always taken for tables it does not own).
	if err := datastore.EnsureCloudUsage(ctx); err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "analytics warehouse unavailable: %v", err)
	}

	// LLM lens — REAL per-org KPIs.
	where, args := llmWhere(org, start, end)
	llmSQL := "SELECT count() AS requests, sum(total_tokens) AS tokens, " +
		"sum(prompt_tokens) AS prompt_tokens, sum(completion_tokens) AS completion_tokens, " +
		datastore.Billed + " AS cost_cents, uniqExact(model) AS models, uniqExact(provider) AS providers, " +
		"countIf(status = 'error') AS errors FROM " + llmTable + " WHERE " + where
	llmRows, err := datastore.Query(ctx, llmSQL, args...)
	if err != nil {
		return nil, warehouseErr("llm", err)
	}
	llm := buildLLMOverview(firstRow(llmRows))

	// Web/commerce lens — one events query over the plane (webSQL); degrades to
	// honest-empty if event.fact is absent (not yet provisioned) or errors. A pageview
	// is a person's kind='page' row (personPage) and revenue is the
	// numeric read-back of the attributes entry the writer stamped (fact.go
	// attributesOf), so the sum is the same fact forward-era rows carried in a
	// dedicated column.
	ewhere, eargs := eventsWhere(org, start, end, who)
	eventsRows, eerr := datastore.Query(ctx, webSQL(ewhere), eargs...)
	eventsOK := eerr == nil
	if eerr != nil {
		s.Log.Debug("events lens unavailable (honest-empty)", "err", eerr)
	}
	erow := firstRow(eventsRows)

	return &Overview{
		Range:    rangeLabel,
		Start:    start.UTC().Format(time.RFC3339),
		End:      end.UTC().Format(time.RFC3339),
		Interval: interval,
		Scope:    Scope{Org: org},
		LLM:      llm,
		Web:      buildWebOverview(erow, eventsOK),
		Commerce: buildCommerceOverview(erow, eventsOK),
		// Impersonated says which events web and commerce counted.
		Impersonated: string(who),
	}, nil
}

// ── /v1/event/timeseries ────────────────────────────────────────────────

// Timeseries returns the caller org's LLM usage over time as an evenly-spaced series.
// One point per hour or per day — the bucket the window implies, 24h giving hours and
// 7d/30d giving days — carrying requests, total tokens and spend in cents. Empty
// buckets are filled with zeros so a client charts a continuous line.
//
// The org is the validated principal's — never a parameter. 401 without a validated
// bearer, 400 on an unknown range, 503 when the warehouse is unreachable.
//
// Example: {"range": "30d"}
func (o readOps) timeseries(ctx context.Context, in *windowQuery) (*Timeseries, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	start, end, interval, rangeLabel, err := in.window()
	if err != nil {
		return nil, err
	}
	if err := requireDatastore(ctx); err != nil {
		return nil, err
	}
	if err := datastore.EnsureCloudUsage(ctx); err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "analytics warehouse unavailable: %v", err)
	}

	// bucketFn is a CLOSED server-chosen enum, so interpolating it is injection-safe;
	// the org + time bounds stay bound parameters. types.Interval admits only Hour or
	// Day, so the closure is a property of the type rather than of this switch.
	bucketFn := "Hour"
	if interval == types.Day {
		bucketFn = "Day"
	}
	where, args := llmWhere(org, start, end)
	seriesSQL := fmt.Sprintf("SELECT toStartOf%s(timestamp, 'UTC') AS bucket, count() AS requests, "+
		"sum(total_tokens) AS tokens, "+datastore.Billed+" AS cost_cents FROM %s WHERE %s GROUP BY bucket ORDER BY bucket",
		bucketFn, llmTable, where)
	rows, err := datastore.Query(ctx, seriesSQL, args...)
	if err != nil {
		return nil, warehouseErr("timeseries", err)
	}

	return &Timeseries{
		Range:    rangeLabel,
		Start:    start.UTC().Format(time.RFC3339),
		End:      end.UTC().Format(time.RFC3339),
		Interval: interval,
		Scope:    Scope{Org: org},
		Series:   buildSeries(start, end, interval, rows),
		Source:   llmTable,
	}, nil
}

// ── /v1/event/top ───────────────────────────────────────────────────────

// Top returns the caller org's ranked lenses for one window, five of them at once.
// models ranks LLM models by spend and is always real; products ranks commerce orders
// by revenue; topPages ranks requested paths, topReferrers the external referrer
// domains ("(direct)" for a missing or same-origin one) and topSources the utm_source
// campaigns ("(none)" when absent), each by pageviews. Every lens carries each row's
// share of the in-window total, so a top-N honestly shows the long tail.
//
// The four event lenses report available=false rather than fabricating zeros when the
// product-event table holds nothing yet, and count the tenant's own traffic: what a
// platform operator did acting as someone else is left out unless impersonated asks
// for it (include, or only). Models reads the usage ledger, which carries no such
// mark. The org is the validated principal's — never a parameter. 401 without a
// validated bearer, 400 on an unknown range or impersonated value, 503 when the
// warehouse is unreachable.
//
// Example: {"range": "7d", "limit": 25}
func (o readOps) top(ctx context.Context, in *topQuery) (*Top, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	start, end, _, rangeLabel, err := in.window()
	if err != nil {
		return nil, err
	}
	who, err := trafficOf(in.Impersonated)
	if err != nil {
		return nil, err
	}
	if err := requireDatastore(ctx); err != nil {
		return nil, err
	}
	s := o.s
	if err := datastore.EnsureCloudUsage(ctx); err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "analytics warehouse unavailable: %v", err)
	}
	limit := in.limit()

	// Top models — REAL. limit is a validated int (never user text) so %d is safe;
	// org + time stay bound parameters.
	where, args := llmWhere(org, start, end)
	modelSQL := fmt.Sprintf("SELECT model, any(provider) AS provider, count() AS requests, "+
		"sum(total_tokens) AS tokens, "+datastore.Billed+" AS cost_cents FROM %s WHERE %s "+
		"GROUP BY model ORDER BY cost_cents DESC, requests DESC LIMIT %d", llmTable, where, limit)
	modelRows, err := datastore.Query(ctx, modelSQL, args...)
	if err != nil {
		return nil, warehouseErr("top-models", err)
	}

	// Top products — honest-empty until commerce emits order events. product_id,
	// revenue and quantity live in the envelope's attributes map (fact.go
	// attributesOf); the numeric reads parse back exactly what the writer stamped.
	ewhere, eargs := eventsWhere(org, start, end, who)
	prodSQL := fmt.Sprintf("SELECT attributes['product_id'] AS productId, countIf(name = 'order_completed' AND attributes['test'] != 'true') AS orders, "+
		"sum(toFloat64OrZero(attributes['revenue'])) AS revenue, sum(toUInt64OrZero(attributes['quantity'])) AS units "+
		"FROM %s WHERE %s AND attributes['product_id'] != '' "+
		"GROUP BY productId ORDER BY revenue DESC LIMIT %d", factTable, ewhere, limit)
	prodRows, perr := datastore.Query(ctx, prodSQL, eargs...)

	// Behavior lenses over event.fact's act rows — WHERE people go / WHAT they look at
	// (topPages) and where they come FROM (topReferrers organic/referral,
	// topSources campaigns). Each is ONE pageview breakdown that degrades to
	// honest-empty if the events table is absent or the query errors — never a 500
	// (mirrors the overview web lens exactly).
	pageSQL, pageArgs := breakdownSQL(pageKeyExpr, org, start, end, limit, who)
	pageRows, pageErr := datastore.Query(ctx, pageSQL, pageArgs...)
	if pageErr != nil {
		s.Log.Debug("topPages lens unavailable (honest-empty)", "err", pageErr)
	}
	refSQL, refArgs := breakdownSQL(referrerKeyExpr, org, start, end, limit, who)
	refRows, refErr := datastore.Query(ctx, refSQL, refArgs...)
	if refErr != nil {
		s.Log.Debug("topReferrers lens unavailable (honest-empty)", "err", refErr)
	}
	srcSQL, srcArgs := breakdownSQL(sourceKeyExpr, org, start, end, limit, who)
	srcRows, srcErr := datastore.Query(ctx, srcSQL, srcArgs...)
	if srcErr != nil {
		s.Log.Debug("topSources lens unavailable (honest-empty)", "err", srcErr)
	}

	return &Top{
		Range:     rangeLabel,
		Start:     start.UTC().Format(time.RFC3339),
		End:       end.UTC().Format(time.RFC3339),
		Scope:     Scope{Org: org},
		Models:    buildTopModels(modelRows),
		Products:  buildTopProducts(prodRows, perr == nil),
		Pages:     buildBreakdown(pageRows, pageErr == nil),
		Referrers: buildBreakdown(refRows, refErr == nil),
		Sources:   buildBreakdown(srcRows, srcErr == nil),
		// Impersonated says which events the four event lenses counted.
		Impersonated: string(who),
	}, nil
}

// ── /v1/event/health ────────────────────────────────────────────────────

// healthReport is the probe's answer, and it is the SAME object at 200 and at 503:
// the STATUS is the signal and the report is the detail, and the op declares both
// statuses so its own StatusCode says which this answer carries.
type healthReport struct {
	// Service names the subsystem answering, so a probe aggregating several health
	// endpoints can attribute a degraded one.
	Service string `json:"service"`
	// Status is ok or degraded. Degraded is the 503 and means EITHER load-bearing
	// dependency is down — the warehouse this subsystem reads, or the event plane it
	// writes. It is not moved by a missing lens table, which is honest-empty.
	Status string `json:"status"`
	// Datastore reports whether the shared warehouse client has a live connection.
	// It is load-bearing for the READ path: false is one of the two ways this
	// answers 503.
	Datastore bool `json:"datastore"`
	// Warehouse names the datastore database every lens reads.
	Warehouse string `json:"warehouse"`
	// Plane reports the event plane — the bus and the stream every accepted event is
	// published to BEFORE any of it reaches the warehouse. It is load-bearing for the
	// WRITE path: warehouse connectivity alone says nothing about whether a publish
	// can land, so the probe reports the write path from the write path itself.
	Plane healthPlane `json:"plane"`
	// Reason is the human-readable cause, present only on a degraded report.
	Reason string `json:"reason,omitempty"`
	// Lenses is per-lens table availability, probed only when connected — so it is
	// absent from a degraded report, which has nothing to say about tables it could
	// not reach.
	Lenses *healthLenses `json:"lenses,omitempty"`
	// Lost is the count of facts the sink irrecoverably dropped since boot
	// (warehouse.go). It is reported on the DEGRADED report too, and deliberately: a
	// warehouse that is unreachable is exactly when facts start failing their
	// deliveries, so suppressing the number here would hide it precisely when it
	// moves. ANY NON-ZERO VALUE IS AN ALARM — it counts data the endpoint already
	// answered 200 for.
	Lost loss `json:"lost"`
}

// healthLenses is the two read lenses this subsystem serves, named rather than
// keyed: the pair is closed (llm and events are the whole surface), so a struct
// says more than a map and says it in the document too.
type healthLenses struct {
	// LLM is the live per-org usage ledger lens (hanzo.cloud_usage).
	LLM healthLens `json:"llm"`
	// Events is the web/commerce lens (event.fact, signal='act'), honest-empty until the
	// collector emits.
	Events healthLens `json:"events"`
}

// healthPlane is the write path's availability, said in the plane's own vocabulary:
// the bus it dials and the stream it publishes to (bus.go owns both names, so this
// reports them rather than restating them). Ready is the load-bearing bit; Reason
// carries the plane's own error text when it is false, so the probe names the actual
// break — an unbindable stream, an unreachable bus — instead of a bare degraded.
type healthPlane struct {
	// Bus is the address this process reaches the plane at.
	Bus string `json:"bus"`
	// Stream is the JetStream stream every signal lands on.
	Stream string `json:"stream"`
	// Ready reports whether an ingest would succeed right now. False is a 503.
	Ready bool `json:"ready"`
	// Reason is the plane's own failure text, present only when Ready is false.
	Reason string `json:"reason,omitempty"`
}

// healthLens is one lens's provisioning state: the table it reads and whether that
// table exists yet. An unavailable lens is not a failure — the read endpoints answer
// honest-empty — so it never moves the status.
type healthLens struct {
	// Table is the fully-qualified warehouse table the lens reads.
	Table string `json:"table"`
	// Available reports whether that table exists in the warehouse right now.
	Available bool `json:"available"`
}

// StatusCode is how the answer states which of the op's two declared statuses it
// carries: ok is the 200, degraded is the 503.
func (r *healthReport) StatusCode() int {
	if r.Status == "ok" {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

// Health reports whether the event plane can take a write and the warehouse can
// answer a read.
//
// It reports the analytics subsystem's own liveness in BOTH directions: plane is
// the event plane it WRITES (the bus and the JetStream stream every accepted
// event is published to, both named in the report), and datastore is the
// warehouse it READS, with each read lens's table reported as it is provisioned
// (the LLM usage ledger and the product-event table).
//
// EITHER ONE DOWN IS A 503, and the report says WHICH — they are probed
// independently and never collapse into a single bit. A readiness gate on this
// endpoint therefore gates on the write path as well as the read path: it
// answers ready only when POST /v1/event can publish.
//
// plane.ready IS A REAL PROBE and walks the ingest path itself — the same
// connection and the same stream a publish uses — so it cannot answer ready while
// a publish would 503. plane.reason carries the plane's own error text when it is
// false.
//
// datastore IS NOT PROBED WITH A QUERY. It is the state of the process's own
// shared client — established, and not since closed — so a warehouse accepting
// connections and failing reads still reports true. Degraded CARRIES the report
// (status, the failing half, reason) as its body rather than an error envelope,
// so a gate reads the cause off the same object it got at 200.
//
// A MISSING LENS TABLE IS NOT A FAILURE and never moves the status: a lens
// reported available:false answers honest-empty rather than erroring, so a fresh
// deployment whose collector has not emitted yet is legitimately 200 with the
// product-event lens unavailable. The lens block is reported whenever the
// warehouse is REACHABLE — including on a report degraded by the plane, where the
// tables genuinely were probed — and is absent only when the warehouse is not,
// having nothing to say about tables it could not reach.
//
// Unauthenticated on purpose — liveness has to be probe-able — and it reads NO
// tenant data: table existence and stream presence only, never a row and never an
// event.
func (o readOps) health(ctx context.Context, _ *cloud.Unit) (*healthReport, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	if getLocalStore() != nil {
		return &healthReport{
			Service:   "event",
			Status:    "ok",
			Datastore: true,
			Warehouse: "sqlite",
			Plane:     healthPlane{Bus: "in-process", Stream: EventStream, Ready: true},
			Lenses: &healthLenses{
				LLM:    healthLens{Table: llmTable, Available: false},
				Events: healthLens{Table: "event_fact", Available: true},
			},
			Lost: lossReport(),
		}, nil
	}

	connected := datastore.Ready()
	res := &healthReport{Service: "event", Status: "ok", Datastore: connected, Warehouse: "hanzo",
		Plane: healthPlane{Bus: busName(), Stream: EventStream, Ready: true},
		Lost:  lossReport()}
	if err := planeReady(ctx); err != nil {
		res.Plane.Ready, res.Plane.Reason = false, err.Error()
	}
	// Lenses are reported whenever the warehouse is reachable — including on a report
	// degraded by the PLANE, where the tables genuinely were probed and have something
	// true to say. Only an unreachable warehouse leaves them out.
	if connected {
		res.Lenses = &healthLenses{
			LLM:    healthLens{Table: llmTable, Available: tableExists(ctx, llmTable)},
			Events: healthLens{Table: factTable, Available: tableExists(ctx, factTable)},
		}
	}
	switch {
	case !connected:
		res.Status, res.Reason = "degraded", "datastore (datastore) not connected"
	case !res.Plane.Ready:
		res.Status, res.Reason = "degraded", res.Plane.Reason
	}
	return res, nil
}

// tableExists probes datastore for a table's presence. The name is a package
// constant (never user input), so `EXISTS TABLE` is safe. Any error → false
// (honest "not available") rather than surfacing.
func tableExists(ctx context.Context, qualified string) bool {
	rows, err := datastore.Query(ctx, "EXISTS TABLE "+qualified)
	if err != nil || len(rows) == 0 {
		return false
	}
	for _, v := range rows[0] {
		return aInt64(v) == 1
	}
	return false
}

func firstRow(rows []map[string]any) map[string]any {
	if len(rows) == 0 {
		return map[string]any{}
	}
	return rows[0]
}
