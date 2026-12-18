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
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

func assertRoundTrip[T FactPayload](t *testing.T, name string, f Fact[T]) {
	t.Helper()
	// 1. Direct native binary ZAP round-trip: Fact[T].MarshalZAP -> UnmarshalZAP (zero JSON).
	wire, err := f.MarshalZAP()
	if err != nil {
		t.Fatalf("%s MarshalZAP: %v", name, err)
	}
	if !bytes.HasPrefix(wire, []byte("ZAP")) {
		t.Fatalf("%s MarshalZAP did not emit native binary ZAP framing: prefix=%q", name, wire[:min(4, len(wire))])
	}
	var gotZAP Fact[T]
	if err := gotZAP.UnmarshalZAP(wire); err != nil {
		t.Fatalf("%s UnmarshalZAP: %v", name, err)
	}
	if !reflect.DeepEqual(gotZAP, f) {
		t.Fatalf("%s native ZAP round-trip mismatch:\ngot:  %+v\nwant: %+v", name, gotZAP, f)
	}

	// 2. Type-erased RawFact native binary ZAP round-trip: Fact[T] -> RawFact -> ZAP -> RawFact -> Fact[T].
	raw, err := f.ToRaw()
	if err != nil {
		t.Fatalf("%s ToRaw: %v", name, err)
	}
	if raw.Schema != f.Data.FactSchema() {
		t.Fatalf("%s schema = %q, want %q", name, raw.Schema, f.Data.FactSchema())
	}
	if !bytes.HasPrefix(raw.Data, []byte("ZAP")) {
		t.Fatalf("%s RawFact.Data is not native binary ZAP: prefix=%q", name, raw.Data[:min(4, len(raw.Data))])
	}
	rawWire, err := raw.MarshalZAP()
	if err != nil {
		t.Fatalf("%s RawFact.MarshalZAP: %v", name, err)
	}
	var decodedRaw RawFact
	if err := decodedRaw.UnmarshalZAP(rawWire); err != nil {
		t.Fatalf("%s RawFact.UnmarshalZAP: %v", name, err)
	}
	gotRaw, err := FromRaw[T](decodedRaw)
	if err != nil {
		t.Fatalf("%s FromRaw: %v", name, err)
	}
	if !reflect.DeepEqual(gotRaw, f) {
		t.Fatalf("%s RawFact ZAP round-trip mismatch:\ngot:  %+v\nwant: %+v", name, gotRaw, f)
	}

	// 3. Fact[T] -> CaptureEvent -> FactFromCapture[T]
	ce, err := f.ToCapture()
	if err != nil {
		t.Fatalf("%s ToCapture: %v", name, err)
	}
	gotCap, err := FactFromCapture[T](f.Org, f.Project, f.RecordedAt, ce)
	if err != nil {
		t.Fatalf("%s FactFromCapture: %v", name, err)
	}
	if !reflect.DeepEqual(gotCap, f) {
		t.Fatalf("%s CaptureEvent round-trip mismatch:\ngot:  %+v\nwant: %+v", name, gotCap, f)
	}

	// 4. Fact[T] -> internal columnar fact -> factFromRow[T]
	row, err := f.toFact()
	if err != nil {
		t.Fatalf("%s toFact: %v", name, err)
	}
	gotRow, err := factFromRow[T](row)
	if err != nil {
		t.Fatalf("%s factFromRow: %v", name, err)
	}
	if !reflect.DeepEqual(gotRow, f) {
		t.Fatalf("%s internal fact round-trip mismatch:\ngot:  %+v\nwant: %+v", name, gotRow, f)
	}
}

func TestTypedFact_CanonicalPayloadsRoundTrip(t *testing.T) {
	t0 := time.Date(2026, 6, 15, 12, 0, 0, 123456000, time.UTC)
	tRec := t0.Add(25 * time.Millisecond)
	winStart := t0.Add(-time.Minute)
	winEnd := t0
	temp := 0.2
	handled := false
	passed := true

	mk := func(id string) (string, string, string, string, string) {
		return id, "hanzo", "console", "user-42", "trace-abc"
	}

	t.Run("PageView", func(t *testing.T) {
		id, org, proj, subj, trace := mk("pv-1")
		assertRoundTrip(t, "PageView", Fact[PageView]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaPageView,
			Data: PageView{
				URL: "https://hanzo.ai/pricing", Path: "/pricing",
				Referrer: "https://github.com/hanzoai", Title: "Pricing",
				Product: "web", UTM: UTM{Source: "github", Medium: "readme", Campaign: "launch"},
				DurationMS: 4200, Attributes: map[string]string{"locale": "en-US"},
			},
		})
	})

	t.Run("ModelGeneration", func(t *testing.T) {
		id, org, proj, subj, trace := mk("mg-1")
		assertRoundTrip(t, "ModelGeneration", Fact[ModelGeneration]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaModelGeneration,
			Data: ModelGeneration{
				SpanID: "sp-gen-1", ParentSpanID: "sp-root", SpanKind: "client", Status: "ok",
				Provider: "zen", Model: "zen5.8-coder", Operation: "chat",
				InputTokens: 1200, OutputTokens: 450, CachedTokens: 300, ReasoningTokens: 100, TotalTokens: 1650,
				CostUSD: 0.0124, CostCents: 1.24, LatencyMS: 820, DurationNS: 820_000_000, TimeToFirstTokenMS: 110,
				FinishReason: "stop", Temperature: &temp,
				Attributes: map[string]string{"route": "chat"},
			},
		})
	})

	t.Run("ToolCall", func(t *testing.T) {
		id, org, proj, subj, trace := mk("tc-1")
		assertRoundTrip(t, "ToolCall", Fact[ToolCall]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaToolCall,
			Data: ToolCall{
				SpanID: "sp-tool-1", ParentSpanID: "sp-gen-1", SpanKind: "internal", Status: "ok",
				ToolName: "code_search", ToolCallID: "call_99", Provider: "hanzo-mcp",
				DurationNS: 45_000_000, Success: true, InputBytes: 128, OutputBytes: 4096,
				Attributes: map[string]string{"repo": "hanzoai/cloud"},
			},
		})
	})

	t.Run("MetricSample", func(t *testing.T) {
		id, org, proj, subj, trace := mk("ms-1")
		assertRoundTrip(t, "MetricSample", Fact[MetricSample]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaMetricSample,
			Data: MetricSample{
				Name: "gen_ai.client.token.usage", Unit: "token", Instrument: "counter",
				Temporality: TemporalityDelta, Value: 1650,
				Labels:      map[string]string{"model": "zen5.8-coder", "type": "total"},
				WindowStart: &winStart, WindowEnd: &winEnd,
			},
		})
	})

	t.Run("Exception", func(t *testing.T) {
		id, org, proj, subj, trace := mk("ex-1")
		assertRoundTrip(t, "Exception", Fact[Exception]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaException,
			Data: Exception{
				Type: "TypeError", Message: "cannot read properties of undefined",
				Stack: "at render (app.js:42:10)", Handled: &handled,
				Frames: []Frame{{Function: "render", File: "https://hanzo.ai/app.js", Line: 42, Column: 10}},
			},
		})
	})

	t.Run("Purchase", func(t *testing.T) {
		id, org, proj, subj, trace := mk("po-1")
		assertRoundTrip(t, "Purchase", Fact[Purchase]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaPurchase,
			Data: Purchase{
				OrderID: "ord_123", ProductID: "plan_pro", Quantity: 2,
				Amount: 98.0, Revenue: 98.0, Currency: "USD", Channel: "web", RefCode: "ref-1",
				Attributes: map[string]string{"tier": "pro"},
			},
		})
	})

	t.Run("ExperimentExposure", func(t *testing.T) {
		id, org, proj, subj, trace := mk("exp-1")
		assertRoundTrip(t, "ExperimentExposure", Fact[ExperimentExposure]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaExperimentExposure,
			Data: ExperimentExposure{
				ExperimentID: "checkout_cta", FlagKey: "exp_checkout_cta",
				SubjectID: "user-42", Variant: "treatment", PolicyVersion: 1,
				RolloutHash: "a1b2c3d4", Payload: json.RawMessage(`{"cta":"Get started"}`),
				Attributes: map[string]string{"surface": "web"},
			},
		})
	})

	t.Run("EvaluationScore", func(t *testing.T) {
		id, org, proj, subj, trace := mk("eval-1")
		assertRoundTrip(t, "EvaluationScore", Fact[EvaluationScore]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaEvaluationScore,
			Data: EvaluationScore{
				SpanID: "sp-eval-1", ParentSpanID: "sp-gen-1",
				EvalID: "ev-42", DatasetID: "ds-codegen", MetricName: "pass_at_1",
				Score: 0.94, Passed: &passed, Label: "pass",
				Model: "zen5.8-coder", Evaluator: "kai-1", Rationale: "all unit tests green",
				Attributes: map[string]string{"suite": "go"},
			},
		})
	})

	t.Run("ReplaySegment", func(t *testing.T) {
		id, org, proj, subj, trace := mk("rep-1")
		assertRoundTrip(t, "ReplaySegment", Fact[ReplaySegment]{
			ID: id, Org: org, Project: proj, Subject: subj,
			OccurredAt: t0, RecordedAt: tRec, Trace: trace, Session: "sess-1",
			Schema: SchemaReplaySegment,
			Data: ReplaySegment{
				Bucket: "hanzo-replays", ObjectKey: "hanzo/sess-1/0001.rrweb.zst",
				ObjectURI: "s3://hanzo-replays/hanzo/sess-1/0001.rrweb.zst",
				Bytes:     184320, DurationNS: 15_000_000_000, Sequence: 1,
				ContentType: "application/x-rrweb+zstd", Codec: "zstd",
				URL: "https://hanzo.ai/console", Path: "/console", Checksum: "sha256:deadbeef",
				Attributes: map[string]string{"viewport": "1440x900"},
			},
		})
	})
}

func TestFromRaw_RejectsSchemaMismatch(t *testing.T) {
	f := NewFact("hanzo", "console", "u1", time.Now().UTC(), PageView{URL: "https://hanzo.ai/"})
	raw, err := f.ToRaw()
	if err != nil {
		t.Fatalf("ToRaw: %v", err)
	}
	if _, err := FromRaw[Purchase](raw); err == nil {
		t.Fatal("expected schema mismatch error decoding PageView RawFact as Purchase")
	}
}

func TestOps_PurityAndDeterminism(t *testing.T) {
	base := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	input := []Fact[MetricSample]{
		{ID: "f3", Org: "hanzo", Subject: "u1", OccurredAt: base.Add(7 * time.Minute), Schema: SchemaMetricSample, Data: MetricSample{Name: "lat", Value: 30}},
		{ID: "f1", Org: "hanzo", Subject: "u1", OccurredAt: base.Add(1 * time.Minute), Schema: SchemaMetricSample, Data: MetricSample{Name: "lat", Value: 10}},
		{ID: "f2", Org: "hanzo", Subject: "u2", OccurredAt: base.Add(1 * time.Minute), Schema: SchemaMetricSample, Data: MetricSample{Name: "lat", Value: 20}},
	}
	snapshot := slices.Clone(input)

	// Map
	doubled := Map(input, func(f Fact[MetricSample]) Fact[MetricSample] {
		f.Data.Value *= 2
		return f
	})
	if !reflect.DeepEqual(input, snapshot) {
		t.Fatal("Map mutated input slice")
	}
	if doubled[0].Data.Value != 60 || doubled[1].Data.Value != 20 {
		t.Fatalf("Map unexpected output: %+v", doubled)
	}

	// Filter
	filtered := Filter(input, func(f Fact[MetricSample]) bool { return f.Subject == "u1" })
	if !reflect.DeepEqual(input, snapshot) || len(filtered) != 2 {
		t.Fatalf("Filter failed purity/result: len=%d", len(filtered))
	}

	// Fold
	sum := Fold(input, 0.0, func(acc float64, f Fact[MetricSample]) float64 { return acc + f.Data.Value })
	if sum != 60 {
		t.Fatalf("Fold sum = %v, want 60", sum)
	}

	// Group
	grouped := Group(input, func(f Fact[MetricSample]) string { return f.Subject })
	if len(grouped["u1"]) != 2 || len(grouped["u2"]) != 1 {
		t.Fatalf("Group mismatch: %+v", grouped)
	}

	// Window determinism (including tie-break by ID on identical OccurredAt)
	w1 := Window(input, 5*time.Minute)
	w2 := Window(input, 5*time.Minute)
	if !reflect.DeepEqual(input, snapshot) {
		t.Fatal("Window mutated input slice")
	}
	if !reflect.DeepEqual(w1, w2) {
		t.Fatal("Window output is not deterministic")
	}
	if len(w1) != 2 {
		t.Fatalf("want 2 windows, got %d", len(w1))
	}
	if !w1[0].Start.Equal(base) || len(w1[0].Facts) != 2 || w1[0].Facts[0].ID != "f1" || w1[0].Facts[1].ID != "f2" {
		t.Fatalf("first window ordering wrong: %+v", w1[0])
	}
	if !w1[1].Start.Equal(base.Add(5*time.Minute)) || len(w1[1].Facts) != 1 || w1[1].Facts[0].ID != "f3" {
		t.Fatalf("second window wrong: %+v", w1[1])
	}
	if empty := Window(input, 0); len(empty) != 0 {
		t.Fatalf("non-positive window size must return empty slice, got %d", len(empty))
	}

	// Project
	ids := Project(input, func(f Fact[MetricSample]) string { return f.ID })
	if !reflect.DeepEqual(ids, []string{"f3", "f1", "f2"}) {
		t.Fatalf("Project order wrong: %v", ids)
	}
}

// TestOps_ComposableLLMCostAttributionAndAnomalyPipeline composes
// Filter -> Window -> Group -> Fold -> Project over typed Fact[ModelGeneration]
// streams to compute per-window, per-model token/cost attribution and flag
// latency and spend anomalies deterministically.
func TestOps_ComposableLLMCostAttributionAndAnomalyPipeline(t *testing.T) {
	base := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)
	stream := []Fact[ModelGeneration]{
		// Window 0 [14:00, 14:05): normal traffic for hanzo
		{ID: "g1", Org: "hanzo", Project: "chat", Subject: "u1", OccurredAt: base.Add(30 * time.Second), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen5.8", Status: "ok", InputTokens: 500, OutputTokens: 200, TotalTokens: 700, CostUSD: 0.010, LatencyMS: 320}},
		{ID: "g2", Org: "hanzo", Project: "chat", Subject: "u2", OccurredAt: base.Add(2 * time.Minute), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen5.8", Status: "ok", InputTokens: 600, OutputTokens: 300, TotalTokens: 900, CostUSD: 0.015, LatencyMS: 410}},
		{ID: "g3", Org: "hanzo", Project: "chat", Subject: "u3", OccurredAt: base.Add(3 * time.Minute), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen6", Status: "ok", InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500, CostUSD: 0.050, LatencyMS: 700}},
		// Filtered out: other org & failed request
		{ID: "g-other", Org: "other", Project: "chat", Subject: "x1", OccurredAt: base.Add(1 * time.Minute), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen6", Status: "ok", TotalTokens: 99999, CostUSD: 99.0, LatencyMS: 9999}},
		{ID: "g-err", Org: "hanzo", Project: "chat", Subject: "u4", OccurredAt: base.Add(2 * time.Minute), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen5.8", Status: "error", TotalTokens: 0, CostUSD: 0, LatencyMS: 50}},
		// Window 1 [14:05, 14:10): cost + latency anomaly on zen6
		{ID: "g4", Org: "hanzo", Project: "chat", Subject: "u1", OccurredAt: base.Add(6 * time.Minute), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen6", Status: "ok", InputTokens: 40000, OutputTokens: 10000, TotalTokens: 50000, CostUSD: 2.50, LatencyMS: 6200}},
		{ID: "g5", Org: "hanzo", Project: "chat", Subject: "u2", OccurredAt: base.Add(7 * time.Minute), Schema: SchemaModelGeneration,
			Data: ModelGeneration{Provider: "zen", Model: "zen5.8", Status: "ok", InputTokens: 400, OutputTokens: 100, TotalTokens: 500, CostUSD: 0.008, LatencyMS: 290}},
	}

	type modelAgg struct {
		requests     int
		inputTokens  int64
		outputTokens int64
		totalTokens  int64
		costUSD      float64
		maxLatencyMS uint64
	}
	type attributionSummary struct {
		WindowStart  time.Time `json:"windowStart"`
		Model        string    `json:"model"`
		Requests     int       `json:"requests"`
		TotalTokens  int64     `json:"totalTokens"`
		CostUSD      float64   `json:"costUsd"`
		MaxLatencyMS uint64    `json:"maxLatencyMs"`
		Anomaly      bool      `json:"anomaly"`
		Reason       string    `json:"reason,omitempty"`
	}

	runPipeline := func(in []Fact[ModelGeneration]) []attributionSummary {
		// 1. Filter: org == "hanzo" and status == "ok"
		eligible := Filter(in, func(f Fact[ModelGeneration]) bool {
			return f.Org == "hanzo" && f.Data.Status == "ok"
		})
		// 2. Window: 5-minute UTC tumbling windows
		windows := Window(eligible, 5*time.Minute)

		var summaryFacts []Fact[attributionSummary]
		for _, w := range windows {
			// 3. Group: by model within each window
			byModel := Group(w.Facts, func(f Fact[ModelGeneration]) string { return f.Data.Model })
			models := make([]string, 0, len(byModel))
			for m := range byModel {
				models = append(models, m)
			}
			slices.Sort(models)

			for _, model := range models {
				// 4. Fold: aggregate tokens, spend, and peak latency
				agg := Fold(byModel[model], modelAgg{}, func(acc modelAgg, f Fact[ModelGeneration]) modelAgg {
					acc.requests++
					acc.inputTokens += f.Data.InputTokens
					acc.outputTokens += f.Data.OutputTokens
					acc.totalTokens += f.Data.TotalTokens
					acc.costUSD += f.Data.CostUSD
					if f.Data.LatencyMS > acc.maxLatencyMS {
						acc.maxLatencyMS = f.Data.LatencyMS
					}
					return acc
				})
				anomaly := false
				reason := ""
				if agg.costUSD >= 1.0 {
					anomaly = true
					reason = "cost_spike"
				} else if agg.maxLatencyMS >= 5000 {
					anomaly = true
					reason = "latency_spike"
				}
				summaryFacts = append(summaryFacts, Fact[attributionSummary]{
					ID:         w.Start.Format(time.RFC3339) + ":" + model,
					Org:        "hanzo",
					OccurredAt: w.Start,
					Schema:     "event.llm_window_summary.v1",
					Data: attributionSummary{
						WindowStart:  w.Start,
						Model:        model,
						Requests:     agg.requests,
						TotalTokens:  agg.totalTokens,
						CostUSD:      math.Round(agg.costUSD*1e6) / 1e6,
						MaxLatencyMS: agg.maxLatencyMS,
						Anomaly:      anomaly,
						Reason:       reason,
					},
				})
			}
		}
		// 5. Project: typed summary facts into final attribution records
		return Project(summaryFacts, func(f Fact[attributionSummary]) attributionSummary {
			return f.Data
		})
	}

	got1 := runPipeline(stream)
	got2 := runPipeline(stream)
	if !reflect.DeepEqual(got1, got2) {
		t.Fatal("pipeline output is not deterministic across runs")
	}
	if len(got1) != 4 {
		t.Fatalf("want 4 window-model summaries, got %d: %+v", len(got1), got1)
	}

	// Window 0: zen5.8 (2 reqs, 1600 tokens, $0.025, no anomaly) & zen6 (1 req, 1500 tokens, $0.050, no anomaly)
	if got1[0].Model != "zen5.8" || got1[0].Requests != 2 || got1[0].TotalTokens != 1600 || got1[0].CostUSD != 0.025 || got1[0].Anomaly {
		t.Fatalf("unexpected window 0 zen5.8 summary: %+v", got1[0])
	}
	if got1[1].Model != "zen6" || got1[1].Requests != 1 || got1[1].TotalTokens != 1500 || got1[1].CostUSD != 0.05 || got1[1].Anomaly {
		t.Fatalf("unexpected window 0 zen6 summary: %+v", got1[1])
	}
	// Window 1: zen5.8 normal; zen6 triggers cost_spike anomaly ($2.50, 50k tokens, 6200ms)
	if got1[2].Model != "zen5.8" || got1[2].Anomaly {
		t.Fatalf("unexpected window 1 zen5.8 summary: %+v", got1[2])
	}
	if got1[3].Model != "zen6" || !got1[3].Anomaly || got1[3].Reason != "cost_spike" || got1[3].TotalTokens != 50000 || got1[3].CostUSD != 2.5 {
		t.Fatalf("expected window 1 zen6 cost_spike anomaly, got: %+v", got1[3])
	}
}
