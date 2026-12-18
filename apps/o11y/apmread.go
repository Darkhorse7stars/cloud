package o11y

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/datastore"
	luxlog "lux.network/log"
)

// apmread.go serves the tenant-isolated APM and trace-detail reads over
// event.span so authenticated org members and org admins can read their own
// service map, dependency graph, top operations, and trace spans without
// platform SuperAdmin privileges.
//
// Every query filters by `org = ?` bound to the server-minted X-Org-Id for
// non-SuperAdmin callers. SuperAdmin callers may inspect a specific org
// (X-Org-Id or ?org=<slug>) or platform-wide (empty X-Org-Id or ?allOrgs=true).
// An org with zero telemetry returns HTTP 200 with an empty list, never 403.

const (
	apmQueryTimeout = 10 * time.Second
	apmDefaultRange = time.Hour
	apmMaxRange     = 7 * 24 * time.Hour
	maxQueryBodyLen = 1 << 20 // 1 MiB
)

// Seams swapped in unit tests; production binds datastore.Ready / datastore.Query.
var (
	apmStoreReady = datastore.Ready
	apmStoreQuery = datastore.Query
)

// isOrgScopedAPMPath reports whether (method, rawPath) is one of the event.span
// APM or trace-detail reads handled directly with strict org isolation.
func isOrgScopedAPMPath(method, rawPath string) bool {
	p := strings.ToLower(path.Clean("/" + rawPath))
	switch {
	case method == http.MethodPost && p == o11yPrefix+"/services":
		return true
	case method == http.MethodGet && p == o11yPrefix+"/services/list":
		return true
	case method == http.MethodPost && p == o11yPrefix+"/dependency_graph":
		return true
	case method == http.MethodPost && (p == o11yPrefix+"/service/top_operations" ||
		p == o11yPrefix+"/service/entry_point_operations" ||
		p == o11yPrefix+"/service/top_level_operations"):
		return true
	case method == http.MethodGet && isTraceDetailPath(rawPath):
		return true
	default:
		return false
	}
}

// isTraceDetailPath reports whether rawPath is GET /v1/o11y/traces/{traceId}
// (exactly one non-empty segment after /v1/o11y/traces/, excluding "fields").
func isTraceDetailPath(rawPath string) bool {
	p := path.Clean("/" + rawPath)
	lower := strings.ToLower(p)
	prefix := o11yPrefix + "/traces/"
	if !strings.HasPrefix(lower, prefix) {
		return false
	}
	rest := p[len(prefix):]
	if rest == "" || strings.Contains(rest, "/") {
		return false
	}
	return strings.ToLower(rest) != "fields"
}

// traceIDFromPath extracts the raw {traceId} segment from /v1/o11y/traces/{traceId}.
func traceIDFromPath(rawPath string) string {
	p := path.Clean("/" + rawPath)
	prefix := o11yPrefix + "/traces/"
	if len(p) <= len(prefix) {
		return ""
	}
	return strings.TrimSpace(p[len(prefix):])
}

// isOrgScopedRuntimeRead reports whether an authenticated org member may reach
// the embedded o11y runtime for this request because the runtime itself binds
// `org = ?` from validated X-Org-Id via authtypes.TenantFromContext.
func isOrgScopedRuntimeRead(r *http.Request) bool {
	p := strings.ToLower(path.Clean("/" + r.URL.Path))
	// GET /v1/o11y/logs -> DatastoreReader.GetRecentLogs binds WHERE org = ?.
	if r.Method == http.MethodGet && p == o11yPrefix+"/logs" {
		return true
	}
	// POST /v1/o11y/query_range -> v5 telemetrylogs / telemetrytraces statement
	// builders bind querybuilder.TenantCondition (AND org = ?). Raw SQL, PromQL,
	// and metrics builder queries do NOT bind org = ? and stay SuperAdmin-only.
	if r.Method == http.MethodPost && p == o11yPrefix+"/query_range" {
		return isOrgScopedQueryRangeBody(r)
	}
	return false
}

// isOrgScopedQueryRangeBody peeks and restores r.Body and returns true iff
// every query in compositeQuery.queries is an org-scoped logs/traces builder
// query, trace_operator, or formula combining them.
func isOrgScopedQueryRangeBody(r *http.Request) bool {
	if r.Body == nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxQueryBodyLen+1))
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil || len(raw) == 0 || len(raw) > maxQueryBodyLen {
		return false
	}
	var payload struct {
		CompositeQuery struct {
			Queries []struct {
				Type string `json:"type"`
				Spec struct {
					Signal string `json:"signal"`
				} `json:"spec"`
			} `json:"queries"`
		} `json:"compositeQuery"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	if len(payload.CompositeQuery.Queries) == 0 {
		return false
	}
	hasDataQuery := false
	for _, q := range payload.CompositeQuery.Queries {
		switch strings.ToLower(strings.TrimSpace(q.Type)) {
		case "builder_query":
			sig := strings.ToLower(strings.TrimSpace(q.Spec.Signal))
			if sig != "logs" && sig != "traces" {
				return false
			}
			hasDataQuery = true
		case "trace_operator":
			hasDataQuery = true
		case "formula":
			// Combines other queries in the same request; safe when every data query is org-scoped.
		default:
			return false
		}
	}
	return hasDataQuery
}

// serveOrgScopedAPM enforces authentication and org scoping, then dispatches
// to the matching event.span reader.
func serveOrgScopedAPM(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if strings.TrimSpace(r.Header.Get("X-User-Id")) == "" {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	isSuper := superAdmin(r)
	org := orgOf(r)
	if isSuper {
		q := r.URL.Query()
		if strings.EqualFold(strings.TrimSpace(q.Get("allOrgs")), "true") {
			org = ""
		} else if target := strings.TrimSpace(q.Get("org")); target != "" {
			org = target
		}
	} else if org == "" {
		refuse(w, "an org-scoped principal is required")
		return
	}

	if !apmStoreReady() {
		if isSuper && next != nil {
			next.ServeHTTP(w, r)
			return
		}
		writeJSONError(w, http.StatusServiceUnavailable, "telemetry store not connected")
		return
	}

	p := strings.ToLower(path.Clean("/" + r.URL.Path))
	switch {
	case r.Method == http.MethodPost && p == o11yPrefix+"/services":
		handleAPMServices(w, r, org)
	case r.Method == http.MethodGet && p == o11yPrefix+"/services/list":
		handleAPMServicesList(w, r, org)
	case r.Method == http.MethodPost && p == o11yPrefix+"/dependency_graph":
		handleAPMDependencyGraph(w, r, org)
	case r.Method == http.MethodPost && (p == o11yPrefix+"/service/top_operations" || p == o11yPrefix+"/service/entry_point_operations"):
		handleAPMTopOperations(w, r, org)
	case r.Method == http.MethodPost && p == o11yPrefix+"/service/top_level_operations":
		handleAPMTopLevelOperations(w, r, org)
	case r.Method == http.MethodGet && isTraceDetailPath(r.URL.Path):
		handleAPMTraceSpans(w, r, org, traceIDFromPath(r.URL.Path))
	default:
		refuse(w, "unsupported observability path")
	}
}

type apmWindowReq struct {
	Start       json.RawMessage `json:"start"`
	End         json.RawMessage `json:"end"`
	Service     string          `json:"service"`
	ServiceName string          `json:"serviceName"`
	Limit       int             `json:"limit"`
}

func decodeAPMReq(r *http.Request) apmWindowReq {
	var req apmWindowReq
	if r.Body == nil {
		return req
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxQueryBodyLen))
	if err != nil || len(raw) == 0 {
		return req
	}
	_ = json.Unmarshal(raw, &req)
	return req
}

func resolveAPMWindow(startRaw, endRaw json.RawMessage, now time.Time) (startNs, endNs int64, windowSec float64) {
	endNs = parseEpochNs(endRaw, now)
	if endNs <= 0 {
		endNs = now.UnixNano()
	}
	startNs = parseEpochNs(startRaw, time.Unix(0, endNs).Add(-apmDefaultRange))
	if startNs <= 0 || startNs >= endNs {
		startNs = endNs - int64(apmDefaultRange)
	}
	if endNs-startNs > int64(apmMaxRange) {
		startNs = endNs - int64(apmMaxRange)
	}
	windowSec = float64(endNs-startNs) / 1e9
	if windowSec < 1 {
		windowSec = 1
	}
	return startNs, endNs, windowSec
}

func parseEpochNs(raw json.RawMessage, fallback time.Time) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == `""` {
		return fallback.UnixNano()
	}
	s = strings.Trim(s, `"`)
	if s == "" {
		return fallback.UnixNano()
	}
	var v int64
	if parsed, err := strconv.ParseInt(s, 10, 64); err == nil {
		v = parsed
	} else if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		v = int64(f)
	} else {
		return fallback.UnixNano()
	}
	if v <= 0 {
		return fallback.UnixNano()
	}
	switch {
	case v < 1e12:
		return v * 1e9 // seconds
	case v < 1e15:
		return v * 1e6 // milliseconds
	case v < 1e18:
		return v * 1e3 // microseconds
	default:
		return v // nanoseconds
	}
}

func orgWhere(org string) (string, []any) {
	if org == "" {
		return "", nil
	}
	return "org = ? AND ", []any{org}
}

type apmServiceWarning struct {
	TopLevelOps []string `json:"topLevelOps"`
}

type apmServiceRow struct {
	ServiceName string            `json:"serviceName"`
	P99         float64           `json:"p99"`
	AvgDuration float64           `json:"avgDuration"`
	NumCalls    uint64            `json:"numCalls"`
	CallRate    float64           `json:"callRate"`
	NumErrors   uint64            `json:"numErrors"`
	ErrorRate   float64           `json:"errorRate"`
	Num4XX      uint64            `json:"num4XX"`
	FourXXRate  float64           `json:"fourXXRate"`
	DataWarning apmServiceWarning `json:"dataWarning"`
}

func handleAPMServices(w http.ResponseWriter, r *http.Request, org string) {
	req := decodeAPMReq(r)
	startNs, endNs, windowSec := resolveAPMWindow(req.Start, req.End, time.Now().UTC())
	startAt, endAt := time.Unix(0, startNs).UTC(), time.Unix(0, endNs).UTC()

	orgCond, args := orgWhere(org)
	args = append(args, startAt, endAt)
	sql := "SELECT service, " +
		"quantile(0.99)(duration) AS p99, " +
		"avg(duration) AS avg_duration, " +
		"count() AS num_calls, " +
		"countIf(status = 'error' OR toInt32OrZero(attributes['http.response.status_code']) >= 500) AS num_errors, " +
		"countIf(toInt32OrZero(attributes['http.response.status_code']) >= 400 AND toInt32OrZero(attributes['http.response.status_code']) < 500) AS num_4xx " +
		"FROM event.span " +
		"WHERE " + orgCond + "service != '' AND time >= ? AND time <= ? " +
		"GROUP BY service ORDER BY num_calls DESC LIMIT 200"

	ctx, cancel := context.WithTimeout(r.Context(), apmQueryTimeout)
	defer cancel()
	rows, err := apmStoreQuery(ctx, sql, args...)
	if err != nil {
		luxlog.Default().Warn("o11y apm query failed", "op", "services", "org", org, "err", err)
		writeJSONError(w, http.StatusBadGateway, "query services failed")
		return
	}

	out := make([]apmServiceRow, 0, len(rows))
	for _, row := range rows {
		svc := asString(row["service"])
		if svc == "" {
			continue
		}
		calls := uint64(max(asInt64(row["num_calls"]), 0))
		errs := uint64(max(asInt64(row["num_errors"]), 0))
		n4xx := uint64(max(asInt64(row["num_4xx"]), 0))
		var errRate, fourXXRate float64
		if calls > 0 {
			errRate = (float64(errs) / float64(calls)) * 100
			fourXXRate = (float64(n4xx) / float64(calls)) * 100
		}
		out = append(out, apmServiceRow{
			ServiceName: svc,
			P99:         finiteFloat(asFloat(row["p99"])),
			AvgDuration: finiteFloat(asFloat(row["avg_duration"])),
			NumCalls:    calls,
			CallRate:    float64(calls) / windowSec,
			NumErrors:   errs,
			ErrorRate:   errRate,
			Num4XX:      n4xx,
			FourXXRate:  fourXXRate,
			DataWarning: apmServiceWarning{TopLevelOps: []string{}},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "data": out})
}

func handleAPMServicesList(w http.ResponseWriter, r *http.Request, org string) {
	orgCond, args := orgWhere(org)
	sql := "SELECT DISTINCT service FROM event.span " +
		"WHERE " + orgCond + "service != '' AND time >= now64(9) - toIntervalDay(1) " +
		"ORDER BY service ASC LIMIT 500"

	ctx, cancel := context.WithTimeout(r.Context(), apmQueryTimeout)
	defer cancel()
	rows, err := apmStoreQuery(ctx, sql, args...)
	if err != nil {
		luxlog.Default().Warn("o11y apm query failed", "op", "services_list", "org", org, "err", err)
		writeJSONError(w, http.StatusBadGateway, "query service list failed")
		return
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if svc := asString(row["service"]); svc != "" {
			names = append(names, svc)
		}
	}
	writeJSON(w, http.StatusOK, names)
}

type apmDependencyRow struct {
	Parent    string  `json:"parent"`
	Child     string  `json:"child"`
	CallCount uint64  `json:"callCount"`
	CallRate  float64 `json:"callRate"`
	ErrorRate float64 `json:"errorRate"`
	P99       float64 `json:"p99"`
	P95       float64 `json:"p95"`
	P90       float64 `json:"p90"`
	P75       float64 `json:"p75"`
	P50       float64 `json:"p50"`
}

func handleAPMDependencyGraph(w http.ResponseWriter, r *http.Request, org string) {
	req := decodeAPMReq(r)
	startNs, endNs, windowSec := resolveAPMWindow(req.Start, req.End, time.Now().UTC())
	startAt, endAt := time.Unix(0, startNs).UTC(), time.Unix(0, endNs).UTC()

	orgCond, args := orgWhere(org)
	args = append(args, startAt, endAt)
	sql := "WITH spans AS (" +
		"SELECT trace_id, span_id, parent, service, duration, status, " +
		"toInt32OrZero(attributes['http.response.status_code']) AS http_status " +
		"FROM event.span " +
		"WHERE " + orgCond + "service != '' AND time >= ? AND time <= ?" +
		") " +
		"SELECT p.service AS parent, c.service AS child, " +
		"count() AS call_count, " +
		"countIf(c.status = 'error' OR c.http_status >= 500) AS error_count, " +
		"quantile(0.5)(c.duration) AS p50, " +
		"quantile(0.75)(c.duration) AS p75, " +
		"quantile(0.9)(c.duration) AS p90, " +
		"quantile(0.95)(c.duration) AS p95, " +
		"quantile(0.99)(c.duration) AS p99 " +
		"FROM spans AS c " +
		"INNER JOIN spans AS p ON c.trace_id = p.trace_id AND c.parent = p.span_id " +
		"WHERE c.parent != '' AND p.service != c.service " +
		"GROUP BY p.service, c.service ORDER BY call_count DESC LIMIT 200"

	ctx, cancel := context.WithTimeout(r.Context(), apmQueryTimeout)
	defer cancel()
	rows, err := apmStoreQuery(ctx, sql, args...)
	if err != nil {
		luxlog.Default().Warn("o11y apm query failed", "op", "dependency_graph", "org", org, "err", err)
		writeJSONError(w, http.StatusBadGateway, "query dependency graph failed")
		return
	}
	edges := make([]apmDependencyRow, 0, len(rows))
	for _, row := range rows {
		parent := asString(row["parent"])
		child := asString(row["child"])
		if parent == "" || child == "" {
			continue
		}
		calls := uint64(max(asInt64(row["call_count"]), 0))
		errs := uint64(max(asInt64(row["error_count"]), 0))
		var errRate float64
		if calls > 0 {
			errRate = (float64(errs) / float64(calls)) * 100
		}
		edges = append(edges, apmDependencyRow{
			Parent:    parent,
			Child:     child,
			CallCount: calls,
			CallRate:  float64(calls) / windowSec,
			ErrorRate: errRate,
			P99:       finiteFloat(asFloat(row["p99"])),
			P95:       finiteFloat(asFloat(row["p95"])),
			P90:       finiteFloat(asFloat(row["p90"])),
			P75:       finiteFloat(asFloat(row["p75"])),
			P50:       finiteFloat(asFloat(row["p50"])),
		})
	}
	writeJSON(w, http.StatusOK, edges)
}

type apmOperationRow struct {
	Name       string  `json:"name"`
	P50        float64 `json:"p50"`
	P95        float64 `json:"p95"`
	P99        float64 `json:"p99"`
	NumCalls   uint64  `json:"numCalls"`
	ErrorCount uint64  `json:"errorCount"`
}

func handleAPMTopOperations(w http.ResponseWriter, r *http.Request, org string) {
	req := decodeAPMReq(r)
	svc := strings.TrimSpace(req.Service)
	if svc == "" {
		svc = strings.TrimSpace(req.ServiceName)
	}
	if svc == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "success", "data": []apmOperationRow{}})
		return
	}
	startNs, endNs, _ := resolveAPMWindow(req.Start, req.End, time.Now().UTC())
	startAt, endAt := time.Unix(0, startNs).UTC(), time.Unix(0, endNs).UTC()
	limit := req.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}

	orgCond, args := orgWhere(org)
	args = append(args, svc, startAt, endAt, uint64(limit))
	sql := "SELECT name, " +
		"quantile(0.5)(duration) AS p50, " +
		"quantile(0.95)(duration) AS p95, " +
		"quantile(0.99)(duration) AS p99, " +
		"count() AS num_calls, " +
		"countIf(status = 'error' OR toInt32OrZero(attributes['http.response.status_code']) >= 500) AS error_count " +
		"FROM event.span " +
		"WHERE " + orgCond + "service = ? AND name != '' AND time >= ? AND time <= ? " +
		"GROUP BY name ORDER BY p99 DESC LIMIT ?"

	ctx, cancel := context.WithTimeout(r.Context(), apmQueryTimeout)
	defer cancel()
	rows, err := apmStoreQuery(ctx, sql, args...)
	if err != nil {
		luxlog.Default().Warn("o11y apm query failed", "op", "top_operations", "org", org, "err", err)
		writeJSONError(w, http.StatusBadGateway, "query top operations failed")
		return
	}
	ops := make([]apmOperationRow, 0, len(rows))
	for _, row := range rows {
		name := asString(row["name"])
		if name == "" {
			continue
		}
		ops = append(ops, apmOperationRow{
			Name:       name,
			P50:        finiteFloat(asFloat(row["p50"])),
			P95:        finiteFloat(asFloat(row["p95"])),
			P99:        finiteFloat(asFloat(row["p99"])),
			NumCalls:   uint64(max(asInt64(row["num_calls"]), 0)),
			ErrorCount: uint64(max(asInt64(row["error_count"]), 0)),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "data": ops})
}

func handleAPMTopLevelOperations(w http.ResponseWriter, r *http.Request, org string) {
	req := decodeAPMReq(r)
	startNs, endNs, _ := resolveAPMWindow(req.Start, req.End, time.Now().UTC())
	startAt, endAt := time.Unix(0, startNs).UTC(), time.Unix(0, endNs).UTC()
	svc := strings.TrimSpace(req.Service)

	orgCond, args := orgWhere(org)
	sql := "SELECT DISTINCT service, name FROM event.span WHERE " + orgCond + "service != '' AND name != '' AND parent = '' "
	if svc != "" {
		sql += "AND service = ? "
		args = append(args, svc)
	}
	sql += "AND time >= ? AND time <= ? ORDER BY service, name LIMIT 500"
	args = append(args, startAt, endAt)

	ctx, cancel := context.WithTimeout(r.Context(), apmQueryTimeout)
	defer cancel()
	rows, err := apmStoreQuery(ctx, sql, args...)
	if err != nil {
		luxlog.Default().Warn("o11y apm query failed", "op", "top_level_operations", "org", org, "err", err)
		writeJSONError(w, http.StatusBadGateway, "query top level operations failed")
		return
	}
	res := map[string][]string{}
	for _, row := range rows {
		s := asString(row["service"])
		n := asString(row["name"])
		if s == "" || n == "" {
			continue
		}
		res[s] = append(res[s], n)
	}
	writeJSON(w, http.StatusOK, res)
}

type apmTraceSpanWindow struct {
	StartTimestampMillis uint64   `json:"startTimestampMillis"`
	EndTimestampMillis   uint64   `json:"endTimestampMillis"`
	Columns              []string `json:"columns"`
	Events               [][]any  `json:"events"`
	IsSubTree            bool     `json:"isSubTree"`
}

func handleAPMTraceSpans(w http.ResponseWriter, r *http.Request, org, traceID string) {
	columns := []string{
		"__time", "SpanId", "TraceId", "ServiceName", "Name", "Kind",
		"DurationNano", "TagsKeys", "TagsValues", "References", "Events",
		"HasError", "StatusMessage", "StatusCodeString", "SpanKind",
	}
	if traceID == "" {
		writeJSON(w, http.StatusOK, []apmTraceSpanWindow{{Columns: columns, Events: [][]any{}}})
		return
	}
	orgCond, args := orgWhere(org)
	args = append(args, traceID)
	sql := "SELECT time, span_id, trace_id, service, name, kind, duration, parent, status " +
		"FROM event.span WHERE " + orgCond + "trace_id = ? ORDER BY time ASC LIMIT 2000"

	ctx, cancel := context.WithTimeout(r.Context(), apmQueryTimeout)
	defer cancel()
	rows, err := apmStoreQuery(ctx, sql, args...)
	if err != nil {
		luxlog.Default().Warn("o11y apm query failed", "op", "trace_spans", "org", org, "err", err)
		writeJSONError(w, http.StatusBadGateway, "query trace spans failed")
		return
	}

	win := apmTraceSpanWindow{
		Columns: columns,
		Events:  make([][]any, 0, len(rows)),
	}
	for _, row := range rows {
		ts := asTime(row["time"]).UTC()
		ms := uint64(max(ts.UnixMilli(), 0))
		dur := uint64(max(asInt64(row["duration"]), 0))
		endMs := ms + dur/1_000_000
		if win.StartTimestampMillis == 0 || (ms > 0 && ms < win.StartTimestampMillis) {
			win.StartTimestampMillis = ms
		}
		if endMs > win.EndTimestampMillis {
			win.EndTimestampMillis = endMs
		}
		parent := asString(row["parent"])
		refs := []map[string]string{}
		if parent != "" {
			refs = append(refs, map[string]string{
				"traceId": asString(row["trace_id"]),
				"spanId":  parent,
				"refType": "CHILD_OF",
			})
		}
		status := asString(row["status"])
		hasErr := strings.EqualFold(status, "error")
		win.Events = append(win.Events, []any{
			ms,
			asString(row["span_id"]),
			asString(row["trace_id"]),
			asString(row["service"]),
			asString(row["name"]),
			0,
			dur,
			[]string{},
			[]string{},
			refs,
			[]any{},
			hasErr,
			"",
			status,
			asString(row["kind"]),
		})
	}
	writeJSON(w, http.StatusOK, []apmTraceSpanWindow{win})
}

func finiteFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"status": "error", "msg": msg})
}
