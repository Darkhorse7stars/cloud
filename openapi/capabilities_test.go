package openapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

func TestPlacementConfigResolution(t *testing.T) {
	cases := []struct {
		name string
		cfg  openapi.PlacementConfig
		want string
	}{
		{
			name: "default_cloud",
			cfg:  openapi.PlacementConfig{},
			want: openapi.PlacementCloud,
		},
		{
			name: "explicit_hybrid",
			cfg:  openapi.PlacementConfig{Placement: "HYBRID"},
			want: openapi.PlacementHybrid,
		},
		{
			name: "explicit_private",
			cfg:  openapi.PlacementConfig{Placement: "private"},
			want: openapi.PlacementPrivate,
		},
		{
			name: "explicit_sovereign",
			cfg:  openapi.PlacementConfig{Placement: "sovereign"},
			want: openapi.PlacementSovereign,
		},
		{
			name: "local_only_clamps_cloud_to_private",
			cfg:  openapi.PlacementConfig{Placement: "cloud", LocalOnly: true},
			want: openapi.PlacementPrivate,
		},
		{
			name: "local_only_clamps_hybrid_to_private",
			cfg:  openapi.PlacementConfig{Placement: "hybrid", LocalOnly: true},
			want: openapi.PlacementPrivate,
		},
		{
			name: "local_only_preserves_sovereign",
			cfg:  openapi.PlacementConfig{Placement: "sovereign", LocalOnly: true},
			want: openapi.PlacementSovereign,
		},
		{
			name: "airgapped_forces_sovereign_over_cloud",
			cfg:  openapi.PlacementConfig{Placement: "cloud", Airgapped: true},
			want: openapi.PlacementSovereign,
		},
		{
			name: "unknown_value_never_echoed",
			cfg:  openapi.PlacementConfig{Placement: "http://127.0.0.1:9653/internal"},
			want: openapi.PlacementCloud,
		},
		{
			name: "unknown_value_with_local_only",
			cfg:  openapi.PlacementConfig{Placement: "bogus", LocalOnly: true},
			want: openapi.PlacementPrivate,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EffectivePlacement(); got != tc.want {
				t.Fatalf("EffectivePlacement() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCapabilitiesDynamicDerivation(t *testing.T) {
	doc := &spec.Document{
		OpenAPI: "3.1.0",
		Paths: map[string]spec.PathItem{
			"/v1/ai/chat/completions": {
				"post": {
					OperationID: "post_ai_chat_completions",
					Tags:        []string{"ai"},
					Public:      true,
					RequestBody: map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"$ref": "#/components/schemas/ChatRequest",
								},
							},
						},
					},
				},
			},
			"/v1/agent/sessions/stream": {
				"get": {
					OperationID: "get_agent_sessions_stream",
					Tags:        []string{"agent"},
					Public:      true,
				},
			},
			"/v1/studio/runs/{id}/events": {
				"get": {
					OperationID: "get_studio_runs_events",
					Tags:        []string{"studio"},
					Public:      true,
					Responses: map[string]any{
						"200": map[string]any{
							"content": map[string]any{
								"text/event-stream": map[string]any{},
							},
						},
					},
				},
			},
			"/v1/kms/health": {
				"get": {
					OperationID: "get_kms_health",
					Tags:        []string{"kms"},
					Public:      true,
				},
			},
			"/v1/admin/secret": {
				"get": {
					OperationID: "get_admin_secret",
					Tags:        []string{"admin"},
					Public:      false,
				},
			},
			"/v1/mcp": {
				"post": {
					OperationID: "post_mcp",
					Tags:        []string{openapi.Self},
					Public:      true,
				},
			},
		},
		Components: &spec.Components{
			Schemas: map[string]any{
				"ChatRequest": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"stream": map[string]any{"type": "boolean"},
					},
				},
			},
		},
	}

	got := openapi.Capabilities(doc, openapi.CapabilitiesOptions{
		Placement: openapi.PlacementConfig{Placement: openapi.PlacementCloud},
		Known:     []string{"ai", "agent", "studio", "kms", "billing"},
	})

	if got.APIVersion != "1" {
		t.Fatalf("api_version = %q, want %q", got.APIVersion, "1")
	}
	if got.Placement != openapi.PlacementCloud {
		t.Fatalf("placement = %q, want %q", got.Placement, openapi.PlacementCloud)
	}

	// Streaming dynamically derived from request schema, path, and SSE response.
	for _, name := range []string{"ai", "agent", "studio"} {
		st, ok := got.Capabilities[name]
		if !ok || !st.Available || !st.Streaming {
			t.Errorf("capability %q = %+v, want available=true streaming=true", name, st)
		}
	}

	// Non-streaming mounted capability.
	if st := got.Capabilities["kms"]; !st.Available || st.Streaming {
		t.Errorf("capability kms = %+v, want available=true streaming=false", st)
	}

	// MCP surfaced dynamically from /v1/mcp.
	if st := got.Capabilities["mcp"]; !st.Available {
		t.Errorf("capability mcp = %+v, want available=true", st)
	}

	// Unmounted known capability reported honestly as not_configured.
	if st := got.Capabilities["billing"]; st.Available || st.Reason != openapi.ReasonNotConfigured {
		t.Errorf("capability billing = %+v, want available=false reason=%q", st, openapi.ReasonNotConfigured)
	}

	// Non-public admin and meta openapi tag must not leak.
	if _, ok := got.Capabilities["admin"]; ok {
		t.Errorf("non-public capability admin leaked into capabilities")
	}
	if _, ok := got.Capabilities[openapi.Self]; ok {
		t.Errorf("meta tag %q leaked into capabilities", openapi.Self)
	}
}

func TestCapabilitiesPlacementAndEgressGating(t *testing.T) {
	doc := &spec.Document{
		OpenAPI: "3.1.0",
		Paths: map[string]spec.PathItem{
			"/v1/ai/models":       {"get": {OperationID: "get_ai_models", Tags: []string{"ai"}, Public: true}},
			"/v1/base/health":     {"get": {OperationID: "get_base_health", Tags: []string{"base"}, Public: true}},
			"/v1/websearch/query": {"post": {OperationID: "post_websearch_query", Tags: []string{"websearch"}, Public: true}},
			"/v1/social/post":     {"post": {OperationID: "post_social_post", Tags: []string{"social"}, Public: true}},
			"/v1/provider/list":   {"get": {OperationID: "get_provider_list", Tags: []string{"provider"}, Public: true}},
		},
	}

	cases := []struct {
		name          string
		cfg           openapi.PlacementConfig
		wantPlacement string
		wantEgressOK  bool
		wantEgressWhy string
	}{
		{
			name:          "cloud_allows_all",
			cfg:           openapi.PlacementConfig{Placement: openapi.PlacementCloud},
			wantPlacement: openapi.PlacementCloud,
			wantEgressOK:  true,
		},
		{
			name:          "hybrid_allows_all",
			cfg:           openapi.PlacementConfig{Placement: openapi.PlacementHybrid},
			wantPlacement: openapi.PlacementHybrid,
			wantEgressOK:  true,
		},
		{
			name:          "airgapped_blocks_egress",
			cfg:           openapi.PlacementConfig{Placement: openapi.PlacementCloud, Airgapped: true},
			wantPlacement: openapi.PlacementSovereign,
			wantEgressOK:  false,
			wantEgressWhy: openapi.ReasonAirgapped,
		},
		{
			name:          "local_only_blocks_egress",
			cfg:           openapi.PlacementConfig{Placement: openapi.PlacementHybrid, LocalOnly: true},
			wantPlacement: openapi.PlacementPrivate,
			wantEgressOK:  false,
			wantEgressWhy: openapi.ReasonLocalOnly,
		},
		{
			name:          "sovereign_blocks_egress",
			cfg:           openapi.PlacementConfig{Placement: openapi.PlacementSovereign},
			wantPlacement: openapi.PlacementSovereign,
			wantEgressOK:  false,
			wantEgressWhy: openapi.ReasonDisabledByPlacement,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := openapi.Capabilities(doc, openapi.CapabilitiesOptions{Placement: tc.cfg})
			if got.Placement != tc.wantPlacement {
				t.Fatalf("placement = %q, want %q", got.Placement, tc.wantPlacement)
			}
			for _, local := range []string{"ai", "base"} {
				if !got.Capabilities[local].Available {
					t.Errorf("local capability %q should remain available in %s", local, tc.name)
				}
			}
			for _, ext := range []string{"websearch", "social", "provider"} {
				st := got.Capabilities[ext]
				if st.Available != tc.wantEgressOK {
					t.Errorf("external capability %q available = %v, want %v", ext, st.Available, tc.wantEgressOK)
				}
				if !tc.wantEgressOK && st.Reason != tc.wantEgressWhy {
					t.Errorf("external capability %q reason = %q, want %q", ext, st.Reason, tc.wantEgressWhy)
				}
				if !tc.wantEgressOK && st.Streaming {
					t.Errorf("unavailable capability %q must not advertise streaming=true", ext)
				}
			}
		})
	}
}

func TestCapabilitiesZeroInfraLeakInvariant(t *testing.T) {
	doc := &spec.Document{
		OpenAPI: "3.1.0",
		Paths: map[string]spec.PathItem{
			"/v1/kms/health": {"get": {OperationID: "get_kms_health", Tags: []string{"kms"}, Public: true}},
			"/v1/s3/health":  {"get": {OperationID: "get_s3_health", Tags: []string{"s3"}, Public: true}},
		},
	}

	got := openapi.Capabilities(doc, openapi.CapabilitiesOptions{
		Placement: openapi.PlacementConfig{Placement: "http://internal-host.svc.cluster.local:8080"},
		Absent: map[string]string{
			"kms": "master key not configured: postgres://admin:supersecret@sql-0.internal:5432/kms",
			"s3":  "dial tcp 10.0.1.5:9000: connection refused Authorization: Bearer sk-live-secret-123",
		},
	})

	if got.Capabilities["kms"].Available || got.Capabilities["kms"].Reason != openapi.ReasonNotConfigured {
		t.Fatalf("kms = %+v, want available=false reason=%q", got.Capabilities["kms"], openapi.ReasonNotConfigured)
	}
	if got.Capabilities["s3"].Available || got.Capabilities["s3"].Reason != openapi.ReasonUnavailable {
		t.Fatalf("s3 = %+v, want available=false reason=%q", got.Capabilities["s3"], openapi.ReasonUnavailable)
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(raw)
	forbidden := []string{
		"http://", "https://", "postgres://", "unix://",
		":8080", ":5432", ":9000", ":9653",
		"10.0.1.5", "127.0.0.1", "localhost",
		"svc.cluster.local", "sql-0", "internal-host",
		"supersecret", "sk-live-secret-123", "Bearer",
	}
	for _, needle := range forbidden {
		if strings.Contains(wire, needle) {
			t.Errorf("capabilities response leaked forbidden infrastructure detail %q in %s", needle, wire)
		}
	}
}

func TestUseCapabilitiesEndpoint(t *testing.T) {
	app := zip.New(zip.Config{DisableStartupMessage: true})
	var kmsBroken atomic.Bool

	openapi.UseCapabilities(app,
		func() ([]openapi.Part, error) {
			return openapi.Subsets([]string{"ai", "kms"}, func(a string) []byte {
				switch a {
				case "ai":
					return subset(t, "/v1/ai/responses/{id}/stream")
				default:
					return subset(t, "/v1/"+a+"/health")
				}
			}, ga)
		},
		[]string{"ai", "kms", "billing"},
		func() map[string]string {
			if kmsBroken.Load() {
				return map[string]string{"kms": "missing master key at /var/run/kms.sock"}
			}
			return nil
		},
	)

	get := func() openapi.CapabilitiesDocument {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, openapi.CapabilitiesPath, nil),
			zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d (%s), want 200", openapi.CapabilitiesPath, resp.StatusCode, body)
		}
		var out openapi.CapabilitiesDocument
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return out
	}

	t.Setenv("HANZO_PLACEMENT", "hybrid")
	first := get()
	if first.Placement != openapi.PlacementHybrid {
		t.Fatalf("placement = %q, want hybrid", first.Placement)
	}
	if !first.Capabilities["ai"].Available || !first.Capabilities["ai"].Streaming {
		t.Errorf("ai = %+v, want available+streaming", first.Capabilities["ai"])
	}
	if !first.Capabilities["kms"].Available {
		t.Errorf("kms = %+v, want available", first.Capabilities["kms"])
	}
	if first.Capabilities["billing"].Available || first.Capabilities["billing"].Reason != openapi.ReasonNotConfigured {
		t.Errorf("billing = %+v, want unavailable not_configured", first.Capabilities["billing"])
	}

	// Live runtime state change reflected on next request without restart.
	kmsBroken.Store(true)
	t.Setenv("HANZO_AIRGAPPED", "true")
	second := get()
	if second.Placement != openapi.PlacementSovereign {
		t.Fatalf("airgapped placement = %q, want sovereign", second.Placement)
	}
	if second.Capabilities["kms"].Available || second.Capabilities["kms"].Reason != openapi.ReasonNotConfigured {
		t.Errorf("broken kms = %+v, want unavailable not_configured", second.Capabilities["kms"])
	}
}
