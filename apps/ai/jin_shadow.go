// Copyright © 2026 Hanzo AI. MIT License.

package ai

// jin_shadow.go — non-mutating Jin 2 shadow-routing telemetry seam for Enso and
// /v1/ai/feedback (HIP-0511 / HIP-0119).
//
// Invariants:
//   - Shadow headers never alter live production routing (route_override == false
//     and live_route_mutated == false are enforced fail-closed).
//   - Cross-tenant shadow tuples (shadow.OrgID != authenticated org) fail closed.
//   - Valid shadow records serialize directly to POST /v1/ai/feedback tuples
//     consumable by offline counterfactual holdout gates.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/valyala/fasthttp"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
)

const (
	// HeaderJinShadow carries a compact non-mutating hanzo.enso.shadow_decision.v1
	// JSON record emitted by the router alongside live responses.
	HeaderJinShadow = "X-Hanzo-Jin-Shadow"

	// ShadowDecisionSchema is the canonical wire schema for Enso shadow telemetry.
	ShadowDecisionSchema = "hanzo.enso.shadow_decision.v1"

	// FeedbackRoute is the canonical /v1/ai/feedback endpoint path (HIP-0119).
	FeedbackRoute = "/v1/ai/feedback"

	maxJinShadowHeaderBytes = 4096
)

// JinShadowDecision is the canonical hanzo.enso.shadow_decision.v1 telemetry record.
type JinShadowDecision struct {
	Schema            string `json:"schema"`
	RequestID         string `json:"request_id"`
	OrgID             string `json:"org_id"`
	ProjectID         string `json:"project_id"`
	LiveModel         string `json:"live_model"`
	ShadowModel       string `json:"shadow_model"`
	Diverged          bool   `json:"diverged"`
	JinBundleSHA256   string `json:"jin_bundle_sha256"`
	JinLatencyUS      uint64 `json:"jin_latency_us"`
	RouteOverride     bool   `json:"route_override"`
	LiveRouteMutated  bool   `json:"live_route_mutated"`
	CalibrationStatus string `json:"calibration_status"`
	FallbackReason    string `json:"fallback_reason,omitempty"`
}

// ShadowFeedbackTuple is the canonical POST /v1/ai/feedback payload emitted from a
// validated shadow observation for offline counterfactual holdout evaluation.
type ShadowFeedbackTuple struct {
	Schema            string  `json:"schema"`
	RequestID         string  `json:"request_id"`
	OrgID             string  `json:"org_id"`
	ProjectID         string  `json:"project_id"`
	Model             string  `json:"model"`
	LiveModel         string  `json:"live_model"`
	ShadowModel       string  `json:"shadow_model"`
	Diverged          bool    `json:"diverged"`
	JinBundleSHA256   string  `json:"jin_bundle_sha256"`
	JinLatencyUS      uint64  `json:"jin_latency_us"`
	RouteOverride     bool    `json:"route_override"`
	LiveRouteMutated  bool    `json:"live_route_mutated"`
	CalibrationStatus string  `json:"calibration_status"`
	FallbackReason    string  `json:"fallback_reason,omitempty"`
	Task              string  `json:"task"`
	Reward            float64 `json:"reward"`
	At                string  `json:"at"`
}

func isLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// Validate enforces fail-closed invariants on a shadow decision record.
func (d *JinShadowDecision) Validate() error {
	if d == nil {
		return errors.New("jin_shadow: nil shadow decision")
	}
	if d.Schema != ShadowDecisionSchema {
		return fmt.Errorf("jin_shadow: invalid schema %q (expected %q)", d.Schema, ShadowDecisionSchema)
	}
	if d.RouteOverride {
		return errors.New("jin_shadow: route_override_forbidden (must be false in shadow mode)")
	}
	if d.LiveRouteMutated {
		return errors.New("jin_shadow: live_route_mutated must be false in shadow mode")
	}
	if strings.TrimSpace(d.OrgID) == "" {
		return errors.New("jin_shadow: org_id is required")
	}
	if strings.TrimSpace(d.LiveModel) == "" || strings.TrimSpace(d.ShadowModel) == "" {
		return errors.New("jin_shadow: live_model and shadow_model are required")
	}
	if d.JinBundleSHA256 != "" && !isLowerHexSHA256(d.JinBundleSHA256) {
		return errors.New("jin_shadow: jin_bundle_sha256 must be 64 lowercase hex characters")
	}
	if d.CalibrationStatus != "uncalibrated" && d.CalibrationStatus != "calibrated" {
		return fmt.Errorf("jin_shadow: unsupported calibration_status %q", d.CalibrationStatus)
	}
	return nil
}

// ParseJinShadowHeader strictly decodes and validates an X-Hanzo-Jin-Shadow header.
func ParseJinShadowHeader(raw string) (*JinShadowDecision, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("jin_shadow: empty header")
	}
	if len(trimmed) > maxJinShadowHeaderBytes {
		return nil, errors.New("jin_shadow: header exceeds byte budget")
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
	dec.DisallowUnknownFields()
	var out JinShadowDecision
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("jin_shadow: invalid JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("jin_shadow: unexpected trailing JSON")
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return &out, nil
}

// sanitizeJinShadowHeader returns the canonical header string only when it parses
// and passes every fail-closed invariant (route_override == false, etc.); otherwise
// returns "" so malformed or forged headers never propagate on a receipt.
func sanitizeJinShadowHeader(raw string) string {
	parsed, err := ParseJinShadowHeader(raw)
	if err != nil {
		return ""
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// BuildShadowFeedbackTuple constructs a validated POST /v1/ai/feedback payload
// without mutating live routing.
func BuildShadowFeedbackTuple(shadow *JinShadowDecision, reward float64, task, at string) ([]byte, error) {
	if err := shadow.Validate(); err != nil {
		return nil, err
	}
	if math.IsNaN(reward) || math.IsInf(reward, 0) || reward < 0.0 || reward > 1.0 {
		return nil, errors.New("jin_shadow: reward must be finite in [0.0, 1.0]")
	}
	tuple := ShadowFeedbackTuple{
		Schema:            shadow.Schema,
		RequestID:         shadow.RequestID,
		OrgID:             shadow.OrgID,
		ProjectID:         shadow.ProjectID,
		Model:             shadow.LiveModel,
		LiveModel:         shadow.LiveModel,
		ShadowModel:       shadow.ShadowModel,
		Diverged:          shadow.Diverged,
		JinBundleSHA256:   shadow.JinBundleSHA256,
		JinLatencyUS:      shadow.JinLatencyUS,
		RouteOverride:     false,
		LiveRouteMutated:  false,
		CalibrationStatus: shadow.CalibrationStatus,
		FallbackReason:    shadow.FallbackReason,
		Task:              strings.TrimSpace(task),
		Reward:            reward,
		At:                strings.TrimSpace(at),
	}
	return json.Marshal(tuple)
}

// ForwardShadowFeedback replays a validated shadow feedback tuple to POST /v1/ai/feedback
// against the process's router under the caller's authenticated headers, enforcing
// fail-closed tenant org matching and route_override == false.
func ForwardShadowFeedback(
	ctx context.Context,
	serve func(*fasthttp.Request) (*fasthttp.Response, error),
	authenticatedOrg string,
	shadow *JinShadowDecision,
	reward float64,
	task, at string,
) error {
	if serve == nil {
		return zip.ErrInternal("jin_shadow: router serve callback is required")
	}
	if err := shadow.Validate(); err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	if strings.TrimSpace(authenticatedOrg) == "" || shadow.OrgID != authenticatedOrg {
		return zip.ErrForbidden("jin_shadow: scope_mismatch between authenticated org and shadow tuple")
	}
	body, err := BuildShadowFeedbackTuple(shadow, reward, task, at)
	if err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	c, ok := cloud.Request(ctx)
	if !ok {
		return zip.ErrUnauthorized("sign in to submit shadow routing feedback")
	}
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	c.Fiber().Request().CopyTo(req)
	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(FeedbackRoute)
	req.Header.Del(fasthttp.HeaderContentEncoding)
	req.Header.Del(fasthttp.HeaderAcceptEncoding)
	req.Header.Set(fasthttp.HeaderAccept, "application/json")
	req.Header.SetContentType("application/json")
	req.ResetBody()
	req.SetBody(body)

	resp, err := serve(req)
	if err != nil {
		return zip.Errorf(http.StatusBadGateway, "jin_shadow: feedback dispatch failed: %v", err)
	}
	defer fasthttp.ReleaseResponse(resp)
	if resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
		return zip.Errorf(resp.StatusCode(), "jin_shadow: feedback rejected (HTTP %d)", resp.StatusCode())
	}
	return nil
}
