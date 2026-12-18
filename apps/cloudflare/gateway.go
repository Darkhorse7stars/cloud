package cloudflare

// gateway.go — Cloudflare AI Gateway, WIRED (account-scoped:
// /accounts/{id}/ai-gateway/gateways). List and get are reads (authClient — any
// org member); create and delete are mutations (authWrite — org admin). Each
// resolves the caller-org's KMS-sealed Cloudflare token and account id, then
// relays Cloudflare's response verbatim.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"zap-proto.io/zip"
)

// aiGatewayIDRE bounds a Cloudflare AI Gateway slug: 1 to 64 letters, digits,
// hyphens, or underscores, starting with an alphanumeric character. No `/` or
// `.`, so a caller-supplied id can never smuggle path structure into the
// upstream Cloudflare URL.
var aiGatewayIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func aiGatewayPath(acct string) string {
	return "/accounts/" + acct + "/ai-gateway/gateways"
}

// aiGatewaysIn pages and filters the AI Gateway list. Every field is optional
// and rides the query string; each is forwarded to Cloudflare under the same
// name.
type aiGatewaysIn struct {
	// Page is the 1-based page of AI Gateways to return.
	Page string `json:"page"`
	// PerPage is how many AI Gateways one page holds.
	PerPage string `json:"per_page"`
	// Search filters gateways whose id contains this substring.
	Search string `json:"search"`
}

// AIGatewayList lists the Cloudflare AI Gateways on the org's Cloudflare
// account. Any org member may read.
func (o ops) aiGatewayList(ctx context.Context, in *aiGatewaysIn) (*cfResult, error) {
	cl, acct, err := o.acctClient(ctx)
	if err != nil {
		return nil, err
	}
	q := forward(map[string]string{
		"page":     in.Page,
		"per_page": in.PerPage,
		"search":   in.Search,
	})
	return cl.relay(ctx, http.MethodGet, aiGatewayPath(acct)+q, nil)
}

// AIGatewayCreate describes a Cloudflare AI Gateway to create. The named fields
// document Cloudflare's primary create parameters while the caller's exact JSON
// body is forwarded verbatim so additional Cloudflare gateway options survive
// unchanged.
type AIGatewayCreate struct {
	// ID is the gateway slug: 1 to 64 letters, digits, hyphens, or underscores.
	ID string `json:"id"`
	// CacheInvalidateOnUpdate invalidates cached responses when gateway settings change.
	CacheInvalidateOnUpdate *bool `json:"cache_invalidate_on_update,omitempty"`
	// CacheTTL is the default response cache lifetime in seconds (0 disables caching).
	CacheTTL *int `json:"cache_ttl,omitempty"`
	// CollectLogs controls whether request and response logs are collected by the gateway.
	CollectLogs *bool `json:"collect_logs,omitempty"`
	// RateLimitingInterval is the rate-limit window duration in seconds.
	RateLimitingInterval *int `json:"rate_limiting_interval,omitempty"`
	// RateLimitingLimit is the maximum requests allowed per rate-limit interval.
	RateLimitingLimit *int `json:"rate_limiting_limit,omitempty"`
	// RateLimitingTechnique selects the rate-limiting algorithm ("fixed" or "sliding").
	RateLimitingTechnique string `json:"rate_limiting_technique,omitempty"`
	// Authentication requires a valid cf-aig-authorization token on gateway requests.
	Authentication *bool `json:"authentication,omitempty"`

	// body is the caller's own bytes, unexported so it reaches no schema.
	body json.RawMessage
}

// UnmarshalJSON keeps the caller's bytes and fills the named fields without
// refusing malformed JSON shapes ahead of the org-admin gate.
func (in *AIGatewayCreate) UnmarshalJSON(b []byte) error {
	type plain AIGatewayCreate
	var p plain
	_ = json.Unmarshal(b, &p)
	*in = AIGatewayCreate(p)
	in.body = bytes.Clone(b)
	return nil
}

// AIGatewayCreate creates a Cloudflare AI Gateway on the org's Cloudflare
// account and relays Cloudflare's gateway record. Requires org admin.
//
// Example: {"id": "prod-llm", "cache_invalidate_on_update": true, "cache_ttl": 300, "collect_logs": true}
func (o ops) aiGatewayCreate(ctx context.Context, in *AIGatewayCreate) (*cfResult, error) {
	cl, org, err := o.authWrite(ctx)
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if len(bytes.TrimSpace(in.body)) > 0 {
		if err := json.Unmarshal(in.body, &obj); err != nil || obj == nil {
			return nil, zip.ErrBadRequest("body must be a JSON object")
		}
	}
	id := strings.TrimSpace(in.ID)
	if !aiGatewayIDRE.MatchString(id) {
		return nil, zip.ErrBadRequest("id is required: 1 to 64 letters, digits, hyphens, or underscores")
	}
	acct, err := cl.resolveAccount(ctx, org)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	encodedID, _ := json.Marshal(id)
	obj["id"] = encodedID
	return cl.relay(ctx, http.MethodPost, aiGatewayPath(acct), obj)
}

// aiGatewayRef addresses one Cloudflare AI Gateway by id, from the path.
type aiGatewayRef struct {
	// ID is the Cloudflare AI Gateway slug.
	ID string `json:"id"`
}

// AIGatewayGet reads one Cloudflare AI Gateway on the org's Cloudflare account.
// Any org member may read.
//
// Example: {"id": "prod-llm"}
func (o ops) aiGatewayGet(ctx context.Context, in *aiGatewayRef) (*cfResult, error) {
	cl, org, err := o.authClient(ctx)
	if err != nil {
		return nil, err
	}
	id, err := seg("id", in.ID, aiGatewayIDRE)
	if err != nil {
		return nil, err
	}
	acct, err := cl.resolveAccount(ctx, org)
	if err != nil {
		return nil, err
	}
	return cl.relay(ctx, http.MethodGet, aiGatewayPath(acct)+"/"+id, nil)
}

// AIGatewayDelete deletes a Cloudflare AI Gateway from the org's Cloudflare
// account. Requires org admin.
//
// Example: {"id": "prod-llm"}
func (o ops) aiGatewayDelete(ctx context.Context, in *aiGatewayRef) (*cfResult, error) {
	cl, org, err := o.authWrite(ctx)
	if err != nil {
		return nil, err
	}
	id, err := seg("id", in.ID, aiGatewayIDRE)
	if err != nil {
		return nil, err
	}
	acct, err := cl.resolveAccount(ctx, org)
	if err != nil {
		return nil, err
	}
	return cl.relay(ctx, http.MethodDelete, aiGatewayPath(acct)+"/"+id, nil)
}
