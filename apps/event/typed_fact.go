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

// typed_fact.go — the strongly-typed Fact[T] envelope, canonical payload
// vocabulary, and native binary ZAP (lux.network/zap) wire codecs over the
// event plane.
//
// Every internal wire representation uses zero-copy binary ZAP framing — no
// JSON on internal wires. JSON stays strictly at the public HTTP/OpenAPI
// adapter boundary.

package event

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"lux.network/zap"
	"zap-proto.io/zip"
)

// Canonical fact schema identifiers.
const (
	SchemaPageView           = "event.page_view.v1"
	SchemaModelGeneration    = "event.model_generation.v1"
	SchemaToolCall           = "event.tool_call.v1"
	SchemaMetricSample       = "event.metric_sample.v1"
	SchemaException          = "event.exception.v1"
	SchemaPurchase           = "event.purchase.v1"
	SchemaExperimentExposure = "event.experiment_exposure.v1"
	SchemaEvaluationScore    = "event.evaluation_score.v1"
	SchemaReplaySegment      = "event.replay_segment.v1"
)

// Envelope metadata keys preserved when projecting Fact[T] onto the string-keyed
// CaptureEvent property bag or columnar fact attributes so conversions remain
// lossless while keeping binary ZAP encoding intact.
const (
	attrFactSchema     = "$fact_schema"
	attrFactZAP        = "$fact_zap"
	attrFactRecordedAt = "$fact_recorded_at"
	attrFactProject    = "$fact_project"
)

// FactPayload is implemented by every canonical typed payload to declare its
// versioned schema discriminator and native binary ZAP wire codec.
type FactPayload interface {
	FactSchema() string
}

// ZAPMarshaler encodes a value into a native binary ZAP message.
type ZAPMarshaler interface {
	MarshalZAP() ([]byte, error)
}

// ZAPUnmarshaler decodes a value from a native binary ZAP message.
type ZAPUnmarshaler interface {
	UnmarshalZAP([]byte) error
}

// Fact is the strongly-typed immutable fact envelope for the event plane.
type Fact[T any] struct {
	ID         string    `json:"id"`
	Org        string    `json:"org"`
	Project    string    `json:"project,omitempty"`
	Subject    string    `json:"subject,omitempty"`
	OccurredAt time.Time `json:"occurredAt"`
	RecordedAt time.Time `json:"recordedAt"`
	Trace      string    `json:"trace,omitempty"`
	Session    string    `json:"session,omitempty"`
	Schema     string    `json:"schema"`
	Data       T         `json:"data"`
}

// RawFact is the type-erased native ZAP wire representation of Fact[T], carrying
// Data as binary ZAP payload bytes across transport, queue, and storage
// boundaries without JSON serialization.
type RawFact = Fact[[]byte]

var _ zip.Wire = (*RawFact)(nil)

// NewFact constructs a typed Fact[T] stamped with its canonical schema, UTC
// timestamps, and a fresh server-minted ID.
func NewFact[T FactPayload](org, project, subject string, occurredAt time.Time, data T) Fact[T] {
	now := time.Now().UTC()
	if occurredAt.IsZero() {
		occurredAt = now
	} else {
		occurredAt = occurredAt.UTC()
	}
	return Fact[T]{
		ID:         randID(),
		Org:        strings.TrimSpace(org),
		Project:    strings.TrimSpace(project),
		Subject:    strings.TrimSpace(subject),
		OccurredAt: occurredAt,
		RecordedAt: now,
		Schema:     data.FactSchema(),
		Data:       data,
	}
}

// ── Canonical typed payloads ─────────────────────────────────────────────────

// PageView records a page navigation or screen view with campaign attribution.
type PageView struct {
	URL        string            `json:"url"`
	Path       string            `json:"path,omitempty"`
	Referrer   string            `json:"referrer,omitempty"`
	Title      string            `json:"title,omitempty"`
	Product    string            `json:"product,omitempty"`
	UTM        UTM               `json:"utm,omitempty"`
	DurationMS uint64            `json:"durationMs,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for PageView.
func (PageView) FactSchema() string { return SchemaPageView }

// ModelGeneration records an LLM or foundation model inference span following
// OpenTelemetry GenAI semantic conventions and span parent/child relationships.
type ModelGeneration struct {
	SpanID             string            `json:"spanId,omitempty"`
	ParentSpanID       string            `json:"parentSpanId,omitempty"`
	SpanKind           string            `json:"spanKind,omitempty"`
	Status             string            `json:"status,omitempty"`
	Provider           string            `json:"provider"`
	Model              string            `json:"model"`
	Operation          string            `json:"operation,omitempty"`
	InputTokens        int64             `json:"inputTokens"`
	OutputTokens       int64             `json:"outputTokens"`
	CachedTokens       int64             `json:"cachedTokens,omitempty"`
	ReasoningTokens    int64             `json:"reasoningTokens,omitempty"`
	TotalTokens        int64             `json:"totalTokens"`
	CostUSD            float64           `json:"costUsd,omitempty"`
	CostCents          float64           `json:"costCents,omitempty"`
	LatencyMS          uint64            `json:"latencyMs,omitempty"`
	DurationNS         uint64            `json:"durationNs,omitempty"`
	TimeToFirstTokenMS uint64            `json:"timeToFirstTokenMs,omitempty"`
	FinishReason       string            `json:"finishReason,omitempty"`
	Temperature        *float64          `json:"temperature,omitempty"`
	Attributes         map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for ModelGeneration.
func (ModelGeneration) FactSchema() string { return SchemaModelGeneration }

// ToolCall records an agent or application tool invocation with OpenTelemetry
// span linkage and execution outcome.
type ToolCall struct {
	SpanID       string            `json:"spanId,omitempty"`
	ParentSpanID string            `json:"parentSpanId,omitempty"`
	SpanKind     string            `json:"spanKind,omitempty"`
	Status       string            `json:"status,omitempty"`
	ToolName     string            `json:"toolName"`
	ToolCallID   string            `json:"toolCallId,omitempty"`
	Provider     string            `json:"provider,omitempty"`
	DurationNS   uint64            `json:"durationNs,omitempty"`
	Success      bool              `json:"success"`
	ErrorCode    string            `json:"errorCode,omitempty"`
	InputBytes   int64             `json:"inputBytes,omitempty"`
	OutputBytes  int64             `json:"outputBytes,omitempty"`
	Attributes   map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for ToolCall.
func (ToolCall) FactSchema() string { return SchemaToolCall }

// MetricTemporality encodes OpenTelemetry metric aggregation temporality.
type MetricTemporality string

const (
	TemporalityDelta      MetricTemporality = "delta"
	TemporalityCumulative MetricTemporality = "cumulative"
)

// MetricSample records one numeric measurement with native OpenTelemetry
// instrument semantics, unit, temporality, and aggregation window.
type MetricSample struct {
	Name        string            `json:"name"`
	Unit        string            `json:"unit,omitempty"`
	Instrument  string            `json:"instrument,omitempty"`
	Temporality MetricTemporality `json:"temporality,omitempty"`
	Value       float64           `json:"value"`
	Labels      map[string]string `json:"labels,omitempty"`
	WindowStart *time.Time        `json:"windowStart,omitempty"`
	WindowEnd   *time.Time        `json:"windowEnd,omitempty"`
}

// FactSchema returns the canonical schema identifier for MetricSample.
func (MetricSample) FactSchema() string { return SchemaMetricSample }

// FactSchema declares Exception (defined in publishable.go) as a canonical
// typed fact payload while preserving 100% wire compatibility for existing
// CaptureEvent.Error callers.
func (Exception) FactSchema() string { return SchemaException }

// Purchase records a completed commerce order or payment transaction.
type Purchase struct {
	OrderID    string            `json:"orderId"`
	ProductID  string            `json:"productId,omitempty"`
	Quantity   uint32            `json:"quantity,omitempty"`
	Amount     float64           `json:"amount,omitempty"`
	Revenue    float64           `json:"revenue"`
	Currency   string            `json:"currency"`
	Channel    string            `json:"channel,omitempty"`
	RefCode    string            `json:"refCode,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for Purchase.
func (Purchase) FactSchema() string { return SchemaPurchase }

// ExperimentExposure records an immutable subject-to-variant exposure under a
// specific monotonic experiment policy version.
type ExperimentExposure struct {
	ExperimentID  string            `json:"experimentId"`
	FlagKey       string            `json:"flagKey,omitempty"`
	SubjectID     string            `json:"subjectId"`
	Variant       string            `json:"variant"`
	PolicyVersion uint64            `json:"policyVersion"`
	RolloutHash   string            `json:"rolloutHash,omitempty"`
	Payload       json.RawMessage   `json:"payload,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for ExperimentExposure.
func (ExperimentExposure) FactSchema() string { return SchemaExperimentExposure }

// EvaluationScore records an automated or human quality/safety score attached
// to a trace, span, model generation, or dataset item.
type EvaluationScore struct {
	SpanID       string            `json:"spanId,omitempty"`
	ParentSpanID string            `json:"parentSpanId,omitempty"`
	EvalID       string            `json:"evalId"`
	DatasetID    string            `json:"datasetId,omitempty"`
	MetricName   string            `json:"metricName"`
	Score        float64           `json:"score"`
	Passed       *bool             `json:"passed,omitempty"`
	Label        string            `json:"label,omitempty"`
	Model        string            `json:"model,omitempty"`
	Evaluator    string            `json:"evaluator,omitempty"`
	Rationale    string            `json:"rationale,omitempty"`
	Attributes   map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for EvaluationScore.
func (EvaluationScore) FactSchema() string { return SchemaEvaluationScore }

// ReplaySegment indexes a session-replay recording chunk stored in S3 object
// storage. Binary payloads live in S3; the fact carries only the object address,
// byte size, duration, and integrity metadata.
type ReplaySegment struct {
	Bucket      string            `json:"bucket,omitempty"`
	ObjectKey   string            `json:"objectKey"`
	ObjectURI   string            `json:"objectUri,omitempty"`
	Bytes       uint64            `json:"bytes"`
	DurationNS  uint64            `json:"durationNs"`
	Sequence    uint32            `json:"sequence,omitempty"`
	ContentType string            `json:"contentType,omitempty"`
	Codec       string            `json:"codec,omitempty"`
	URL         string            `json:"url,omitempty"`
	Path        string            `json:"path,omitempty"`
	Checksum    string            `json:"checksum,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
}

// FactSchema returns the canonical schema identifier for ReplaySegment.
func (ReplaySegment) FactSchema() string { return SchemaReplaySegment }

// ── Native binary ZAP helpers ────────────────────────────────────────────────

const (
	zapKVKeyOff = 0
	zapKVValOff = 8
	zapKVSize   = 16
)

func buildKVList(b *zap.Builder, m map[string]string) (offset, length int) {
	if len(m) == 0 {
		return 0, 0
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	ptrs := make([]int, len(keys))
	for i, k := range keys {
		ob := b.StartObject(zapKVSize)
		ob.SetText(zapKVKeyOff, k)
		ob.SetText(zapKVValOff, m[k])
		ptrs[i] = ob.Finish()
	}
	lb := b.StartList(4)
	for _, p := range ptrs {
		lb.AddObjectPtr(p)
	}
	return lb.Finish()
}

func readKVList(o zap.Object, fieldOffset int) map[string]string {
	l := o.List(fieldOffset)
	n := l.Len()
	if n == 0 {
		return nil
	}
	out := make(map[string]string, n)
	for i := range n {
		kv := l.ObjectPtr(i)
		out[strings.Clone(kv.Text(zapKVKeyOff))] = strings.Clone(kv.Text(zapKVValOff))
	}
	return out
}

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// ── Native ZAP codecs for Fact[T] envelope ───────────────────────────────────

const (
	factIDOff          = 0
	factOrgOff         = 8
	factProjectOff     = 16
	factSubjectOff     = 24
	factOccurredOff    = 32
	factRecordedOff    = 40
	factTraceOff       = 48
	factSessionOff     = 56
	factSchemaOff      = 64
	factDataOff        = 72
	factHasOccurredOff = 80
	factHasRecordedOff = 81
	factSize           = 88
)

func encodePayloadZAP[T any](v T) ([]byte, error) {
	if raw, ok := any(v).([]byte); ok {
		return cloneBytes(raw), nil
	}
	if m, ok := any(v).(ZAPMarshaler); ok {
		return m.MarshalZAP()
	}
	if m, ok := any(&v).(ZAPMarshaler); ok {
		return m.MarshalZAP()
	}
	return nil, fmt.Errorf("event: payload type %T does not implement ZAPMarshaler", v)
}

func decodePayloadZAP[T any](data []byte) (T, error) {
	var out T
	if _, ok := any(out).([]byte); ok {
		return any(cloneBytes(data)).(T), nil
	}
	if u, ok := any(&out).(ZAPUnmarshaler); ok {
		if len(data) == 0 {
			return out, nil
		}
		if err := u.UnmarshalZAP(data); err != nil {
			return out, err
		}
		return out, nil
	}
	return out, fmt.Errorf("event: payload type %T does not implement ZAPUnmarshaler", out)
}

// MarshalZAP encodes Fact[T] (envelope + typed Data payload) into a native
// binary ZAP message with zero JSON serialization.
func (f *Fact[T]) MarshalZAP() ([]byte, error) {
	if f == nil {
		return nil, nil
	}
	payload, err := encodePayloadZAP(f.Data)
	if err != nil {
		return nil, fmt.Errorf("event: marshal fact payload: %w", err)
	}
	schema := schemaOf(f.Data, f.Schema)
	b := zap.NewBuilder(zap.HeaderSize + factSize + len(f.ID) + len(f.Org) + len(f.Project) +
		len(f.Subject) + len(f.Trace) + len(f.Session) + len(schema) + len(payload) + 64)
	ob := b.StartObject(factSize)
	ob.SetText(factIDOff, f.ID)
	ob.SetText(factOrgOff, f.Org)
	ob.SetText(factProjectOff, f.Project)
	ob.SetText(factSubjectOff, f.Subject)
	if !f.OccurredAt.IsZero() {
		ob.SetInt64(factOccurredOff, f.OccurredAt.UTC().UnixNano())
		ob.SetBool(factHasOccurredOff, true)
	}
	if !f.RecordedAt.IsZero() {
		ob.SetInt64(factRecordedOff, f.RecordedAt.UTC().UnixNano())
		ob.SetBool(factHasRecordedOff, true)
	}
	ob.SetText(factTraceOff, f.Trace)
	ob.SetText(factSessionOff, f.Session)
	ob.SetText(factSchemaOff, schema)
	ob.SetBytes(factDataOff, payload)
	ob.FinishAsRoot()
	return b.Finish(), nil
}

// UnmarshalZAP decodes Fact[T] from a native binary ZAP message. When T
// implements FactPayload and the wire schema is set, schema mismatch returns an
// error.
func (f *Fact[T]) UnmarshalZAP(data []byte) error {
	if f == nil || len(data) == 0 {
		return nil
	}
	m, err := zap.Parse(data)
	if err != nil {
		return fmt.Errorf("event: parse fact ZAP: %w", err)
	}
	o := m.Root()
	schema := strings.Clone(o.Text(factSchemaOff))
	var zero T
	if p, ok := any(zero).(FactPayload); ok {
		want := p.FactSchema()
		if schema != "" && schema != want {
			return fmt.Errorf("event: schema mismatch: got %q, want %q", schema, want)
		}
	}
	decoded, err := decodePayloadZAP[T](o.Bytes(factDataOff))
	if err != nil {
		return fmt.Errorf("event: decode fact payload (%s): %w", schema, err)
	}
	f.ID = strings.Clone(o.Text(factIDOff))
	f.Org = strings.Clone(o.Text(factOrgOff))
	f.Project = strings.Clone(o.Text(factProjectOff))
	f.Subject = strings.Clone(o.Text(factSubjectOff))
	if o.Bool(factHasOccurredOff) {
		f.OccurredAt = time.Unix(0, o.Int64(factOccurredOff)).UTC()
	} else {
		f.OccurredAt = time.Time{}
	}
	if o.Bool(factHasRecordedOff) {
		f.RecordedAt = time.Unix(0, o.Int64(factRecordedOff)).UTC()
	} else {
		f.RecordedAt = time.Time{}
	}
	f.Trace = strings.Clone(o.Text(factTraceOff))
	f.Session = strings.Clone(o.Text(factSessionOff))
	f.Schema = schemaOf(decoded, schema)
	f.Data = decoded
	return nil
}

// ── Native ZAP codecs for all 9 canonical payloads ───────────────────────────

// 1. PageView
const (
	pvURLOff      = 0
	pvPathOff     = 8
	pvRefOff      = 16
	pvTitleOff    = 24
	pvProdOff     = 32
	pvUTMSrcOff   = 40
	pvUTMMedOff   = 48
	pvUTMCampOff  = 56
	pvUTMTermOff  = 64
	pvUTMContOff  = 72
	pvDurMSOff    = 80
	pvAttrsOff    = 88
	pvSize        = 96
)

func (p PageView) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	attrOff, attrLen := buildKVList(b, p.Attributes)
	ob := b.StartObject(pvSize)
	ob.SetText(pvURLOff, p.URL)
	ob.SetText(pvPathOff, p.Path)
	ob.SetText(pvRefOff, p.Referrer)
	ob.SetText(pvTitleOff, p.Title)
	ob.SetText(pvProdOff, p.Product)
	ob.SetText(pvUTMSrcOff, p.UTM.Source)
	ob.SetText(pvUTMMedOff, p.UTM.Medium)
	ob.SetText(pvUTMCampOff, p.UTM.Campaign)
	ob.SetText(pvUTMTermOff, p.UTM.Term)
	ob.SetText(pvUTMContOff, p.UTM.Content)
	ob.SetUint64(pvDurMSOff, p.DurationMS)
	if attrLen > 0 {
		ob.SetList(pvAttrsOff, attrOff, attrLen)
	}
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (p *PageView) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	*p = PageView{
		URL:      strings.Clone(o.Text(pvURLOff)),
		Path:     strings.Clone(o.Text(pvPathOff)),
		Referrer: strings.Clone(o.Text(pvRefOff)),
		Title:    strings.Clone(o.Text(pvTitleOff)),
		Product:  strings.Clone(o.Text(pvProdOff)),
		UTM: UTM{
			Source:   strings.Clone(o.Text(pvUTMSrcOff)),
			Medium:   strings.Clone(o.Text(pvUTMMedOff)),
			Campaign: strings.Clone(o.Text(pvUTMCampOff)),
			Term:     strings.Clone(o.Text(pvUTMTermOff)),
			Content:  strings.Clone(o.Text(pvUTMContOff)),
		},
		DurationMS: o.Uint64(pvDurMSOff),
		Attributes: readKVList(o, pvAttrsOff),
	}
	return nil
}

// 2. ModelGeneration
const (
	mgSpanIDOff       = 0
	mgParentSpanIDOff = 8
	mgSpanKindOff     = 16
	mgStatusOff       = 24
	mgProviderOff     = 32
	mgModelOff        = 40
	mgOpOff           = 48
	mgInputTokOff     = 56
	mgOutputTokOff    = 64
	mgCachedTokOff    = 72
	mgReasonTokOff    = 80
	mgTotalTokOff     = 88
	mgCostUSDOff      = 96
	mgCostCentsOff    = 104
	mgLatencyMSOff    = 112
	mgDurationNSOff   = 120
	mgTTFTMSOff       = 128
	mgFinishOff       = 136
	mgTempOff         = 144
	mgAttrsOff        = 152
	mgHasTempOff      = 160
	mgSize            = 168
)

func (g ModelGeneration) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(384)
	attrOff, attrLen := buildKVList(b, g.Attributes)
	ob := b.StartObject(mgSize)
	ob.SetText(mgSpanIDOff, g.SpanID)
	ob.SetText(mgParentSpanIDOff, g.ParentSpanID)
	ob.SetText(mgSpanKindOff, g.SpanKind)
	ob.SetText(mgStatusOff, g.Status)
	ob.SetText(mgProviderOff, g.Provider)
	ob.SetText(mgModelOff, g.Model)
	ob.SetText(mgOpOff, g.Operation)
	ob.SetInt64(mgInputTokOff, g.InputTokens)
	ob.SetInt64(mgOutputTokOff, g.OutputTokens)
	ob.SetInt64(mgCachedTokOff, g.CachedTokens)
	ob.SetInt64(mgReasonTokOff, g.ReasoningTokens)
	ob.SetInt64(mgTotalTokOff, g.TotalTokens)
	ob.SetFloat64(mgCostUSDOff, g.CostUSD)
	ob.SetFloat64(mgCostCentsOff, g.CostCents)
	ob.SetUint64(mgLatencyMSOff, g.LatencyMS)
	ob.SetUint64(mgDurationNSOff, g.DurationNS)
	ob.SetUint64(mgTTFTMSOff, g.TimeToFirstTokenMS)
	ob.SetText(mgFinishOff, g.FinishReason)
	if g.Temperature != nil {
		ob.SetFloat64(mgTempOff, *g.Temperature)
		ob.SetBool(mgHasTempOff, true)
	}
	if attrLen > 0 {
		ob.SetList(mgAttrsOff, attrOff, attrLen)
	}
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (g *ModelGeneration) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	var temp *float64
	if o.Bool(mgHasTempOff) {
		v := o.Float64(mgTempOff)
		temp = &v
	}
	*g = ModelGeneration{
		SpanID:             strings.Clone(o.Text(mgSpanIDOff)),
		ParentSpanID:       strings.Clone(o.Text(mgParentSpanIDOff)),
		SpanKind:           strings.Clone(o.Text(mgSpanKindOff)),
		Status:             strings.Clone(o.Text(mgStatusOff)),
		Provider:           strings.Clone(o.Text(mgProviderOff)),
		Model:              strings.Clone(o.Text(mgModelOff)),
		Operation:          strings.Clone(o.Text(mgOpOff)),
		InputTokens:        o.Int64(mgInputTokOff),
		OutputTokens:       o.Int64(mgOutputTokOff),
		CachedTokens:       o.Int64(mgCachedTokOff),
		ReasoningTokens:    o.Int64(mgReasonTokOff),
		TotalTokens:        o.Int64(mgTotalTokOff),
		CostUSD:            o.Float64(mgCostUSDOff),
		CostCents:          o.Float64(mgCostCentsOff),
		LatencyMS:          o.Uint64(mgLatencyMSOff),
		DurationNS:         o.Uint64(mgDurationNSOff),
		TimeToFirstTokenMS: o.Uint64(mgTTFTMSOff),
		FinishReason:       strings.Clone(o.Text(mgFinishOff)),
		Temperature:        temp,
		Attributes:         readKVList(o, mgAttrsOff),
	}
	return nil
}

// 3. ToolCall
const (
	tcSpanIDOff       = 0
	tcParentSpanIDOff = 8
	tcSpanKindOff     = 16
	tcStatusOff       = 24
	tcToolNameOff     = 32
	tcToolCallIDOff   = 40
	tcProviderOff     = 48
	tcDurationNSOff   = 56
	tcErrorCodeOff    = 64
	tcInputBytesOff   = 72
	tcOutputBytesOff  = 80
	tcAttrsOff        = 88
	tcSuccessOff      = 96
	tcSize            = 104
)

func (t ToolCall) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	attrOff, attrLen := buildKVList(b, t.Attributes)
	ob := b.StartObject(tcSize)
	ob.SetText(tcSpanIDOff, t.SpanID)
	ob.SetText(tcParentSpanIDOff, t.ParentSpanID)
	ob.SetText(tcSpanKindOff, t.SpanKind)
	ob.SetText(tcStatusOff, t.Status)
	ob.SetText(tcToolNameOff, t.ToolName)
	ob.SetText(tcToolCallIDOff, t.ToolCallID)
	ob.SetText(tcProviderOff, t.Provider)
	ob.SetUint64(tcDurationNSOff, t.DurationNS)
	ob.SetText(tcErrorCodeOff, t.ErrorCode)
	ob.SetInt64(tcInputBytesOff, t.InputBytes)
	ob.SetInt64(tcOutputBytesOff, t.OutputBytes)
	if attrLen > 0 {
		ob.SetList(tcAttrsOff, attrOff, attrLen)
	}
	ob.SetBool(tcSuccessOff, t.Success)
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (t *ToolCall) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	*t = ToolCall{
		SpanID:       strings.Clone(o.Text(tcSpanIDOff)),
		ParentSpanID: strings.Clone(o.Text(tcParentSpanIDOff)),
		SpanKind:     strings.Clone(o.Text(tcSpanKindOff)),
		Status:       strings.Clone(o.Text(tcStatusOff)),
		ToolName:     strings.Clone(o.Text(tcToolNameOff)),
		ToolCallID:   strings.Clone(o.Text(tcToolCallIDOff)),
		Provider:     strings.Clone(o.Text(tcProviderOff)),
		DurationNS:   o.Uint64(tcDurationNSOff),
		Success:      o.Bool(tcSuccessOff),
		ErrorCode:    strings.Clone(o.Text(tcErrorCodeOff)),
		InputBytes:   o.Int64(tcInputBytesOff),
		OutputBytes:  o.Int64(tcOutputBytesOff),
		Attributes:   readKVList(o, tcAttrsOff),
	}
	return nil
}

// 4. MetricSample
const (
	msNameOff       = 0
	msUnitOff       = 8
	msInstrumentOff = 16
	msTempOff       = 24
	msValueOff      = 32
	msLabelsOff     = 40
	msWinStartOff   = 48
	msWinEndOff     = 56
	msHasStartOff   = 64
	msHasEndOff     = 65
	msSize          = 72
)

func (ms MetricSample) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	labOff, labLen := buildKVList(b, ms.Labels)
	ob := b.StartObject(msSize)
	ob.SetText(msNameOff, ms.Name)
	ob.SetText(msUnitOff, ms.Unit)
	ob.SetText(msInstrumentOff, ms.Instrument)
	ob.SetText(msTempOff, string(ms.Temporality))
	ob.SetFloat64(msValueOff, ms.Value)
	if labLen > 0 {
		ob.SetList(msLabelsOff, labOff, labLen)
	}
	if ms.WindowStart != nil {
		ob.SetInt64(msWinStartOff, ms.WindowStart.UTC().UnixNano())
		ob.SetBool(msHasStartOff, true)
	}
	if ms.WindowEnd != nil {
		ob.SetInt64(msWinEndOff, ms.WindowEnd.UTC().UnixNano())
		ob.SetBool(msHasEndOff, true)
	}
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (ms *MetricSample) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	var ws, we *time.Time
	if o.Bool(msHasStartOff) {
		t := time.Unix(0, o.Int64(msWinStartOff)).UTC()
		ws = &t
	}
	if o.Bool(msHasEndOff) {
		t := time.Unix(0, o.Int64(msWinEndOff)).UTC()
		we = &t
	}
	*ms = MetricSample{
		Name:        strings.Clone(o.Text(msNameOff)),
		Unit:        strings.Clone(o.Text(msUnitOff)),
		Instrument:  strings.Clone(o.Text(msInstrumentOff)),
		Temporality: MetricTemporality(strings.Clone(o.Text(msTempOff))),
		Value:       o.Float64(msValueOff),
		Labels:      readKVList(o, msLabelsOff),
		WindowStart: ws,
		WindowEnd:   we,
	}
	return nil
}

// 5. Exception (defined in publishable.go)
const (
	exTypeOff       = 0
	exMessageOff    = 8
	exStackOff      = 16
	exFramesOff     = 24
	exHandledOff    = 32
	exHasHandledOff = 33
	exSize          = 40

	frFuncOff = 0
	frFileOff = 8
	frLineOff = 16
	frColOff  = 20
	frSize    = 24
)

func (e Exception) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	var frOff, frLen int
	if len(e.Frames) > 0 {
		ptrs := make([]int, len(e.Frames))
		for i, fr := range e.Frames {
			fb := b.StartObject(frSize)
			fb.SetText(frFuncOff, fr.Function)
			fb.SetText(frFileOff, fr.File)
			fb.SetUint32(frLineOff, fr.Line)
			fb.SetUint32(frColOff, fr.Column)
			ptrs[i] = fb.Finish()
		}
		lb := b.StartList(4)
		for _, p := range ptrs {
			lb.AddObjectPtr(p)
		}
		frOff, frLen = lb.Finish()
	}
	ob := b.StartObject(exSize)
	ob.SetText(exTypeOff, e.Type)
	ob.SetText(exMessageOff, e.Message)
	ob.SetText(exStackOff, e.Stack)
	if frLen > 0 {
		ob.SetList(exFramesOff, frOff, frLen)
	}
	if e.Handled != nil {
		ob.SetBool(exHandledOff, *e.Handled)
		ob.SetBool(exHasHandledOff, true)
	}
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (e *Exception) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	var handled *bool
	if o.Bool(exHasHandledOff) {
		v := o.Bool(exHandledOff)
		handled = &v
	}
	var frames []Frame
	fl := o.List(exFramesOff)
	if n := fl.Len(); n > 0 {
		frames = make([]Frame, n)
		for i := range n {
			fo := fl.ObjectPtr(i)
			frames[i] = Frame{
				Function: strings.Clone(fo.Text(frFuncOff)),
				File:     strings.Clone(fo.Text(frFileOff)),
				Line:     fo.Uint32(frLineOff),
				Column:   fo.Uint32(frColOff),
			}
		}
	}
	*e = Exception{
		Type:    strings.Clone(o.Text(exTypeOff)),
		Message: strings.Clone(o.Text(exMessageOff)),
		Stack:   strings.Clone(o.Text(exStackOff)),
		Handled: handled,
		Frames:  frames,
	}
	return nil
}

// 6. Purchase
const (
	poOrderIDOff   = 0
	poProductIDOff = 8
	poAmountOff    = 16
	poRevenueOff   = 24
	poCurrencyOff  = 32
	poChannelOff   = 40
	poRefCodeOff   = 48
	poAttrsOff     = 56
	poQuantityOff  = 64
	poSize         = 72
)

func (p Purchase) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	attrOff, attrLen := buildKVList(b, p.Attributes)
	ob := b.StartObject(poSize)
	ob.SetText(poOrderIDOff, p.OrderID)
	ob.SetText(poProductIDOff, p.ProductID)
	ob.SetFloat64(poAmountOff, p.Amount)
	ob.SetFloat64(poRevenueOff, p.Revenue)
	ob.SetText(poCurrencyOff, p.Currency)
	ob.SetText(poChannelOff, p.Channel)
	ob.SetText(poRefCodeOff, p.RefCode)
	if attrLen > 0 {
		ob.SetList(poAttrsOff, attrOff, attrLen)
	}
	ob.SetUint32(poQuantityOff, p.Quantity)
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (p *Purchase) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	*p = Purchase{
		OrderID:    strings.Clone(o.Text(poOrderIDOff)),
		ProductID:  strings.Clone(o.Text(poProductIDOff)),
		Quantity:   o.Uint32(poQuantityOff),
		Amount:     o.Float64(poAmountOff),
		Revenue:    o.Float64(poRevenueOff),
		Currency:   strings.Clone(o.Text(poCurrencyOff)),
		Channel:    strings.Clone(o.Text(poChannelOff)),
		RefCode:    strings.Clone(o.Text(poRefCodeOff)),
		Attributes: readKVList(o, poAttrsOff),
	}
	return nil
}

// 7. ExperimentExposure
const (
	eeExpIDOff    = 0
	eeFlagKeyOff  = 8
	eeSubjIDOff   = 16
	eeVariantOff  = 24
	eePolicyVOff  = 32
	eeHashOff     = 40
	eePayloadOff  = 48
	eeAttrsOff    = 56
	eeSize        = 64
)

func (e ExperimentExposure) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	attrOff, attrLen := buildKVList(b, e.Attributes)
	ob := b.StartObject(eeSize)
	ob.SetText(eeExpIDOff, e.ExperimentID)
	ob.SetText(eeFlagKeyOff, e.FlagKey)
	ob.SetText(eeSubjIDOff, e.SubjectID)
	ob.SetText(eeVariantOff, e.Variant)
	ob.SetUint64(eePolicyVOff, e.PolicyVersion)
	ob.SetText(eeHashOff, e.RolloutHash)
	ob.SetBytes(eePayloadOff, e.Payload)
	if attrLen > 0 {
		ob.SetList(eeAttrsOff, attrOff, attrLen)
	}
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (e *ExperimentExposure) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	*e = ExperimentExposure{
		ExperimentID:  strings.Clone(o.Text(eeExpIDOff)),
		FlagKey:       strings.Clone(o.Text(eeFlagKeyOff)),
		SubjectID:     strings.Clone(o.Text(eeSubjIDOff)),
		Variant:       strings.Clone(o.Text(eeVariantOff)),
		PolicyVersion: o.Uint64(eePolicyVOff),
		RolloutHash:   strings.Clone(o.Text(eeHashOff)),
		Payload:       json.RawMessage(cloneBytes(o.Bytes(eePayloadOff))),
		Attributes:    readKVList(o, eeAttrsOff),
	}
	return nil
}

// 8. EvaluationScore
const (
	evSpanIDOff       = 0
	evParentSpanIDOff = 8
	evEvalIDOff       = 16
	evDatasetIDOff    = 24
	evMetricNameOff   = 32
	evScoreOff        = 40
	evLabelOff        = 48
	evModelOff        = 56
	evEvaluatorOff    = 64
	evRationaleOff    = 72
	evAttrsOff        = 80
	evPassedOff       = 88
	evHasPassedOff    = 89
	evSize            = 96
)

func (e EvaluationScore) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	attrOff, attrLen := buildKVList(b, e.Attributes)
	ob := b.StartObject(evSize)
	ob.SetText(evSpanIDOff, e.SpanID)
	ob.SetText(evParentSpanIDOff, e.ParentSpanID)
	ob.SetText(evEvalIDOff, e.EvalID)
	ob.SetText(evDatasetIDOff, e.DatasetID)
	ob.SetText(evMetricNameOff, e.MetricName)
	ob.SetFloat64(evScoreOff, e.Score)
	ob.SetText(evLabelOff, e.Label)
	ob.SetText(evModelOff, e.Model)
	ob.SetText(evEvaluatorOff, e.Evaluator)
	ob.SetText(evRationaleOff, e.Rationale)
	if attrLen > 0 {
		ob.SetList(evAttrsOff, attrOff, attrLen)
	}
	if e.Passed != nil {
		ob.SetBool(evPassedOff, *e.Passed)
		ob.SetBool(evHasPassedOff, true)
	}
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (e *EvaluationScore) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	var passed *bool
	if o.Bool(evHasPassedOff) {
		v := o.Bool(evPassedOff)
		passed = &v
	}
	*e = EvaluationScore{
		SpanID:       strings.Clone(o.Text(evSpanIDOff)),
		ParentSpanID: strings.Clone(o.Text(evParentSpanIDOff)),
		EvalID:       strings.Clone(o.Text(evEvalIDOff)),
		DatasetID:    strings.Clone(o.Text(evDatasetIDOff)),
		MetricName:   strings.Clone(o.Text(evMetricNameOff)),
		Score:        o.Float64(evScoreOff),
		Passed:       passed,
		Label:        strings.Clone(o.Text(evLabelOff)),
		Model:        strings.Clone(o.Text(evModelOff)),
		Evaluator:    strings.Clone(o.Text(evEvaluatorOff)),
		Rationale:    strings.Clone(o.Text(evRationaleOff)),
		Attributes:   readKVList(o, evAttrsOff),
	}
	return nil
}

// 9. ReplaySegment
const (
	rsBucketOff      = 0
	rsObjectKeyOff   = 8
	rsObjectURIOff   = 16
	rsBytesOff       = 24
	rsDurationNSOff  = 32
	rsContentTypeOff = 40
	rsCodecOff       = 48
	rsURLOff         = 56
	rsPathOff        = 64
	rsChecksumOff    = 72
	rsAttrsOff       = 80
	rsSeqOff         = 88
	rsSize           = 96
)

func (r ReplaySegment) MarshalZAP() ([]byte, error) {
	b := zap.NewBuilder(256)
	attrOff, attrLen := buildKVList(b, r.Attributes)
	ob := b.StartObject(rsSize)
	ob.SetText(rsBucketOff, r.Bucket)
	ob.SetText(rsObjectKeyOff, r.ObjectKey)
	ob.SetText(rsObjectURIOff, r.ObjectURI)
	ob.SetUint64(rsBytesOff, r.Bytes)
	ob.SetUint64(rsDurationNSOff, r.DurationNS)
	ob.SetText(rsContentTypeOff, r.ContentType)
	ob.SetText(rsCodecOff, r.Codec)
	ob.SetText(rsURLOff, r.URL)
	ob.SetText(rsPathOff, r.Path)
	ob.SetText(rsChecksumOff, r.Checksum)
	if attrLen > 0 {
		ob.SetList(rsAttrsOff, attrOff, attrLen)
	}
	ob.SetUint32(rsSeqOff, r.Sequence)
	ob.FinishAsRoot()
	return b.Finish(), nil
}

func (r *ReplaySegment) UnmarshalZAP(data []byte) error {
	m, err := zap.Parse(data)
	if err != nil {
		return err
	}
	o := m.Root()
	*r = ReplaySegment{
		Bucket:      strings.Clone(o.Text(rsBucketOff)),
		ObjectKey:   strings.Clone(o.Text(rsObjectKeyOff)),
		ObjectURI:   strings.Clone(o.Text(rsObjectURIOff)),
		Bytes:       o.Uint64(rsBytesOff),
		DurationNS:  o.Uint64(rsDurationNSOff),
		Sequence:    o.Uint32(rsSeqOff),
		ContentType: strings.Clone(o.Text(rsContentTypeOff)),
		Codec:       strings.Clone(o.Text(rsCodecOff)),
		URL:         strings.Clone(o.Text(rsURLOff)),
		Path:        strings.Clone(o.Text(rsPathOff)),
		Checksum:    strings.Clone(o.Text(rsChecksumOff)),
		Attributes:  readKVList(o, rsAttrsOff),
	}
	return nil
}

// ── Lossless wire conversions (native binary ZAP) ────────────────────────────

func schemaOf[T any](v T, explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if p, ok := any(v).(FactPayload); ok {
		return p.FactSchema()
	}
	return ""
}

// ToRaw encodes Fact[T] into a type-erased native binary ZAP RawFact.
func (f Fact[T]) ToRaw() (RawFact, error) {
	b, err := encodePayloadZAP(f.Data)
	if err != nil {
		return RawFact{}, fmt.Errorf("event: encode fact payload ZAP: %w", err)
	}
	return RawFact{
		ID:         f.ID,
		Org:        f.Org,
		Project:    f.Project,
		Subject:    f.Subject,
		OccurredAt: f.OccurredAt.UTC(),
		RecordedAt: f.RecordedAt.UTC(),
		Trace:      f.Trace,
		Session:    f.Session,
		Schema:     schemaOf(f.Data, f.Schema),
		Data:       b,
	}, nil
}

// FromRaw decodes a type-erased binary ZAP RawFact back into Fact[T]. When T
// implements FactPayload and raw.Schema is populated, schema mismatch returns
// an error rather than silently decoding into the wrong type.
func FromRaw[T any](raw RawFact) (Fact[T], error) {
	var zero T
	if p, ok := any(zero).(FactPayload); ok {
		want := p.FactSchema()
		if raw.Schema != "" && raw.Schema != want {
			return Fact[T]{}, fmt.Errorf("event: schema mismatch: got %q, want %q", raw.Schema, want)
		}
	}
	data, err := decodePayloadZAP[T](raw.Data)
	if err != nil {
		return Fact[T]{}, fmt.Errorf("event: decode fact payload ZAP (%s): %w", raw.Schema, err)
	}
	return Fact[T]{
		ID:         raw.ID,
		Org:        raw.Org,
		Project:    raw.Project,
		Subject:    raw.Subject,
		OccurredAt: raw.OccurredAt.UTC(),
		RecordedAt: raw.RecordedAt.UTC(),
		Trace:      raw.Trace,
		Session:    raw.Session,
		Schema:     schemaOf(data, raw.Schema),
		Data:       data,
	}, nil
}

// ToCapture projects a typed Fact[T] onto the CaptureEvent boundary shape while
// preserving the native binary ZAP payload bytes (base64url-encoded for the
// string-valued attribute map) so FactFromCapture recovers Fact[T] losslessly
// without JSON payload serialization.
func (f Fact[T]) ToCapture() (CaptureEvent, error) {
	raw, err := f.ToRaw()
	if err != nil {
		return CaptureEvent{}, err
	}
	props := map[string]any{
		attrFactSchema: raw.Schema,
		attrFactZAP:    base64.RawURLEncoding.EncodeToString(raw.Data),
	}
	if !raw.RecordedAt.IsZero() {
		props[attrFactRecordedAt] = raw.RecordedAt.UTC().Format(time.RFC3339Nano)
	}
	if raw.Project != "" {
		props[attrFactProject] = raw.Project
	}
	ce := CaptureEvent{
		MessageID:  raw.ID,
		Type:       "event",
		Event:      raw.Schema,
		DistinctID: raw.Subject,
		SessionID:  raw.Session,
		TraceID:    raw.Trace,
		Product:    raw.Project,
		Properties: props,
	}
	if !raw.OccurredAt.IsZero() {
		ce.Timestamp = raw.OccurredAt.UTC().Format(time.RFC3339Nano)
	}
	switch d := any(f.Data).(type) {
	case PageView:
		ce.Type = "pageview"
		ce.Event = namePageView
		ce.URL = d.URL
		ce.Path = d.Path
		ce.Referrer = d.Referrer
		ce.UTM = d.UTM
		if d.Product != "" {
			ce.Product = d.Product
		}
	case ModelGeneration:
		ce.Type = "span"
		ce.Event = cmp.Or(d.Operation, "model_generation")
		ce.SpanID = d.SpanID
		ce.Span = &SpanBody{
			ID:       d.SpanID,
			Trace:    raw.Trace,
			Parent:   d.ParentSpanID,
			Kind:     cmp.Or(d.SpanKind, "client"),
			Status:   cmp.Or(d.Status, "ok"),
			Duration: cmp.Or(d.DurationNS, d.LatencyMS*uint64(time.Millisecond)),
		}
		props["gen_ai.system"] = d.Provider
		props["gen_ai.request.model"] = d.Model
		props["gen_ai.usage.input_tokens"] = d.InputTokens
		props["gen_ai.usage.output_tokens"] = d.OutputTokens
	case ToolCall:
		ce.Type = "span"
		ce.Event = cmp.Or(d.ToolName, "tool_call")
		ce.SpanID = d.SpanID
		status := d.Status
		if status == "" {
			if d.Success {
				status = "ok"
			} else {
				status = "error"
			}
		}
		ce.Span = &SpanBody{
			ID:       d.SpanID,
			Trace:    raw.Trace,
			Parent:   d.ParentSpanID,
			Kind:     cmp.Or(d.SpanKind, kindInternal),
			Status:   status,
			Duration: d.DurationNS,
		}
	case MetricSample:
		ce.Type = "metric"
		ce.Event = d.Name
		labels := make(map[string]any, len(d.Labels)+2)
		for k, v := range d.Labels {
			labels[k] = v
		}
		if d.Unit != "" {
			labels["unit"] = d.Unit
		}
		if d.Temporality != "" {
			labels["temporality"] = string(d.Temporality)
		}
		ce.Metric = &MetricBody{Name: d.Name, Value: d.Value, Labels: labels}
	case Exception:
		ex := d
		ce.Type = "error"
		ce.Event = nameError
		ce.Error = &ex
	case Purchase:
		ce.Type = "event"
		ce.Event = "order_completed"
		ce.ProductID = d.ProductID
		ce.Quantity = d.Quantity
		ce.Revenue = d.Revenue
		ce.Currency = d.Currency
		ce.Channel = d.Channel
		ce.RefCode = d.RefCode
	case ExperimentExposure:
		ce.Type = "event"
		ce.Event = "experiment_exposure"
		if ce.DistinctID == "" {
			ce.DistinctID = d.SubjectID
		}
		props["experiment_id"] = d.ExperimentID
		props["variant"] = d.Variant
		props["policy_version"] = strconv.FormatUint(d.PolicyVersion, 10)
	case EvaluationScore:
		ce.Type = "event"
		ce.Event = "evaluation_score"
		ce.SpanID = d.SpanID
		props["eval_id"] = d.EvalID
		props["metric_name"] = d.MetricName
	case ReplaySegment:
		ce.Type = "clip"
		ce.Event = nameClip
		ce.URL = d.URL
		ce.Path = d.Path
		obj := cmp.Or(d.ObjectURI, d.ObjectKey)
		if obj == "" && d.Bucket != "" {
			obj = "s3://" + d.Bucket
		}
		ce.Clip = &ClipBody{
			Object:   obj,
			Bytes:    d.Bytes,
			Duration: d.DurationNS,
		}
	}
	return ce, nil
}

// FactFromCapture restores a typed Fact[T] from a CaptureEvent produced by
// ToCapture (carrying native binary ZAP bytes in $fact_zap).
func FactFromCapture[T any](org, project string, recordedAt time.Time, e CaptureEvent) (Fact[T], error) {
	var zapBytes []byte
	schema := ""
	rec := recordedAt.UTC()
	proj := strings.TrimSpace(project)
	if e.Properties != nil {
		if s, ok := e.Properties[attrFactZAP].(string); ok && s != "" {
			decoded, err := base64.RawURLEncoding.DecodeString(s)
			if err != nil {
				return Fact[T]{}, fmt.Errorf("event: decode $fact_zap: %w", err)
			}
			zapBytes = decoded
		}
		if s, ok := e.Properties[attrFactSchema].(string); ok {
			schema = s
		}
		if s, ok := e.Properties[attrFactRecordedAt].(string); ok && s != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
				rec = parsed.UTC()
			}
		}
		if proj == "" {
			if s, ok := e.Properties[attrFactProject].(string); ok {
				proj = s
			}
		}
	}
	if proj == "" {
		proj = strings.TrimSpace(e.Product)
	}
	var occurred time.Time
	if ts := strings.TrimSpace(e.Timestamp); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			occurred = parsed.UTC()
		}
	}
	raw := RawFact{
		ID:         strings.TrimSpace(e.MessageID),
		Org:        strings.TrimSpace(org),
		Project:    proj,
		Subject:    strings.TrimSpace(e.DistinctID),
		OccurredAt: occurred,
		RecordedAt: rec,
		Trace:      strings.TrimSpace(e.TraceID),
		Session:    strings.TrimSpace(e.SessionID),
		Schema:     schema,
		Data:       zapBytes,
	}
	return FromRaw[T](raw)
}

// toFact converts a typed Fact[T] into the internal flat fact row used by the
// bus and warehouse sink, carrying the native binary ZAP payload without losing
// any typed field.
func (f Fact[T]) toFact() (fact, error) {
	ce, err := f.ToCapture()
	if err != nil {
		return fact{}, err
	}
	anchor := f.OccurredAt
	if anchor.IsZero() {
		anchor = time.Now().UTC()
	}
	row, ok := normalize(f.Org, anchor, ce)
	if !ok {
		return fact{}, fmt.Errorf("event: fact %q (%s) is unroutable", f.ID, f.Schema)
	}
	if !f.OccurredAt.IsZero() {
		row.time = f.OccurredAt.UTC()
	}
	raw, err := f.ToRaw()
	if err != nil {
		return fact{}, err
	}
	if row.attributes == nil {
		row.attributes = make(map[string]string, 4)
	} else {
		row.attributes = maps.Clone(row.attributes)
	}
	row.attributes[attrFactSchema] = raw.Schema
	row.attributes[attrFactZAP] = base64.RawURLEncoding.EncodeToString(raw.Data)
	if !raw.RecordedAt.IsZero() {
		row.attributes[attrFactRecordedAt] = raw.RecordedAt.UTC().Format(time.RFC3339Nano)
	}
	if raw.Project != "" {
		row.attributes[attrFactProject] = raw.Project
	}
	return row, nil
}

// factFromRow restores a typed Fact[T] losslessly from an internal flat fact row
// by decoding its native binary ZAP payload bytes.
func factFromRow[T any](row fact) (Fact[T], error) {
	raw := RawFact{
		ID:         row.id,
		Org:        row.org,
		Project:    row.product,
		Subject:    row.distinct,
		OccurredAt: row.time.UTC(),
		Trace:      row.trace,
		Session:    row.session,
	}
	if row.attributes != nil {
		raw.Schema = row.attributes[attrFactSchema]
		if encoded := row.attributes[attrFactZAP]; encoded != "" {
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil {
				return Fact[T]{}, fmt.Errorf("event: decode row $fact_zap: %w", err)
			}
			raw.Data = decoded
		}
		if rec := row.attributes[attrFactRecordedAt]; rec != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, rec); err == nil {
				raw.RecordedAt = parsed.UTC()
			}
		}
		if proj := row.attributes[attrFactProject]; proj != "" {
			raw.Project = proj
		}
	}
	return FromRaw[T](raw)
}
