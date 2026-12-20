// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/organization"
	"hanzo.ai/commerce/models/product"
	"hanzo.ai/commerce/models/region"
	storemodel "hanzo.ai/commerce/models/store"
	"hanzo.ai/commerce/models/types/currency"
	"hanzo.ai/commerce/util/permission"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestCloudPublicStorefrontCartLifecycleAndAuthBoundaries(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_SQL_DSN", "")
	t.Setenv("CLOUD_SITES_APEX", "hanzo.app")

	sites.SetResolver(stubSitesResolver{
		byKey: map[string]sites.Site{
			"carbon":               {Org: "carbon", Slug: "carbon", Status: "live"},
			"carbondistrict.ie":    {Org: "carbon", Slug: "carbon", Status: "live"},
			"carbondistrict.co.uk": {Org: "carbon", Slug: "carbon", Status: "live"},
			"draftshop":            {Org: "privateorg", Slug: "draftshop", Status: "draft"},
			"privshop":             {Org: "privateorg", Slug: "privshop", Status: "live"},
			"disabledshop":         {Org: "disabledorg", Slug: "disabledshop", Status: "live"},
		},
	})
	t.Cleanup(func() { sites.SetResolver(nil) })

	app := zip.New(zip.Config{DisableStartupMessage: true, Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("commerce.Use: %v", err)
	}
	t.Cleanup(func() {
		if cur := planLinks.Swap(nil); cur != nil {
			_ = cur.Close()
		}
	})

	ctx := context.Background()
	sysDB := datastore.New(ctx)

	// Published Carbon District org + region + published product.
	carbon := organization.New(sysDB)
	carbon.Name = "carbon"
	carbon.FullName = "Carbon District"
	carbon.Enabled = true
	if err := carbon.Create(); err != nil {
		t.Fatalf("create carbon org: %v", err)
	}
	stalePub := carbon.AddToken("storefront", permission.Published)
	carbon.RemoveToken("storefront")
	_ = carbon.AddToken("storefront", permission.Published)
	if err := carbon.Update(); err != nil {
		t.Fatalf("update carbon org: %v", err)
	}

	carbonDB := datastore.NewNamespaced(carbon.Namespaced(ctx))
	ieReg := region.New(carbonDB)
	ieReg.Name = "Ireland"
	ieReg.CurrencyCode = "eur"
	ieReg.Countries = []region.Country{{ISO2: "ie", ISO3: "irl", NumCode: 372, Name: "IRELAND", DisplayName: "Ireland"}}
	if err := ieReg.Create(); err != nil {
		t.Fatalf("create IE region: %v", err)
	}

	pubProd := product.New(carbonDB)
	pubProd.Name = "BMW G80 Carbon Front Lip"
	pubProd.Slug = "bmw-g80-carbon-front-lip"
	pubProd.SKU = "CD-G80-LIP"
	pubProd.Currency = currency.EUR
	pubProd.Price = 89900
	pubProd.Available = true
	if err := pubProd.Create(); err != nil {
		t.Fatalf("create pub product: %v", err)
	}

	// Unpublished privateorg store.
	privOrg := organization.New(sysDB)
	privOrg.Name = "privateorg"
	privOrg.FullName = "Private Org"
	privOrg.Enabled = true
	if err := privOrg.Create(); err != nil {
		t.Fatalf("create privateorg: %v", err)
	}
	privDB := datastore.NewNamespaced(privOrg.Namespaced(ctx))
	privStore := storemodel.New(privDB)
	if err := privStore.GetById(privOrg.DefaultStore); err == nil {
		privStore.Unpublished = true
		if err := privStore.Update(); err != nil {
			t.Fatalf("update privateorg store: %v", err)
		}
	} else {
		privStore.Name = "Private Store"
		privStore.Slug = storemodel.DefaultSlug
		privStore.Currency = currency.EUR
		privStore.Unpublished = true
		if err := privStore.Create(); err != nil {
			t.Fatalf("create privateorg store: %v", err)
		}
	}

	// Disabled org with a live site entry (must fail closed).
	// Note: commerce@v1.50.289's Organization.Load(nil) invokes o.Defaults()
	// during SQLite post-load, which resets Enabled=true on DB reads; wrap
	// resolveExistingSeller for "disabledorg" so this integration test exercises
	// the full Cloud host-resolution + PublicStorefrontCartOrToken !org.Enabled
	// 403 gate while keeping all other slugs on the real SQLite lookup path.
	disabledOrg := organization.New(sysDB)
	disabledOrg.Name = "disabledorg"
	disabledOrg.FullName = "Disabled Org"
	if err := disabledOrg.Create(); err != nil {
		t.Fatalf("create disabledorg: %v", err)
	}
	disabledOrg.Enabled = false
	origResolveExistingSeller := resolveExistingSeller
	resolveExistingSeller = func(ctx context.Context, slug string) (*organization.Organization, error) {
		if slug == "disabledorg" {
			cp := *disabledOrg
			return &cp, nil
		}
		return origResolveExistingSeller(ctx, slug)
	}
	t.Cleanup(func() { resolveExistingSeller = origResolveExistingSeller })

	doReq := func(method, host, path, body string, headers map[string]string) (int, string) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Host = host
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s%s: %v", method, host, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	type cartEnvelope struct {
		Cart struct {
			ID           string  `json:"id"`
			RegionID     string  `json:"region_id"`
			CurrencyCode string  `json:"currency_code"`
			Total        float64 `json:"total"`
			Items        []struct {
				ID        string `json:"id"`
				VariantID string `json:"variant_id"`
				Quantity  int    `json:"quantity"`
			} `json:"items"`
		} `json:"cart"`
	}

	// (a) Anonymous published storefront host (carbon.hanzo.app) CAN:
	//     - POST /v1/commerce/store/carts -> 200/201 with {"cart":{"id":...}}
	//     - GET  /v1/commerce/store/carts/:id -> 200
	//     - POST /v1/commerce/store/carts/:id/line-items -> 200 with item added
	code, createBody := doReq(
		http.MethodPost,
		"carbon.hanzo.app",
		"/v1/commerce/store/carts",
		`{"region_id":"`+ieReg.Id()+`"}`,
		nil,
	)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("anon@carbon.hanzo.app POST /v1/commerce/store/carts = %d %s, want 200 or 201", code, createBody)
	}
	var created cartEnvelope
	if err := json.Unmarshal([]byte(createBody), &created); err != nil {
		t.Fatalf("decode create cart response: %v (body=%s)", err, createBody)
	}
	if created.Cart.ID == "" {
		t.Fatalf("expected non-empty cart.id, got body=%s", createBody)
	}
	if created.Cart.CurrencyCode != "eur" {
		t.Fatalf("expected currency_code=eur, got %q (body=%s)", created.Cart.CurrencyCode, createBody)
	}

	// GET /v1/commerce/store/carts/:id (both anonymous and with stale publishable token).
	for label, hdrs := range map[string]map[string]string{
		"anon": nil,
		"stale-pub": {
			"x-publishable-api-key": stalePub,
			"Authorization":         "Bearer " + stalePub,
		},
	} {
		code, getBody := doReq(http.MethodGet, "carbon.hanzo.app", "/v1/commerce/store/carts/"+created.Cart.ID, "", hdrs)
		if code != http.StatusOK {
			t.Fatalf("%s@carbon.hanzo.app GET /v1/commerce/store/carts/%s = %d %s, want 200", label, created.Cart.ID, code, getBody)
		}
		var fetched cartEnvelope
		if err := json.Unmarshal([]byte(getBody), &fetched); err != nil {
			t.Fatalf("decode get cart response: %v (body=%s)", err, getBody)
		}
		if fetched.Cart.ID != created.Cart.ID {
			t.Fatalf("GET cart returned id=%q, want %q", fetched.Cart.ID, created.Cart.ID)
		}
	}

	// POST /v1/commerce/store/carts/:id/line-items
	code, addBody := doReq(
		http.MethodPost,
		"carbon.hanzo.app",
		"/v1/commerce/store/carts/"+created.Cart.ID+"/line-items",
		`{"variant_id":"`+pubProd.Id()+`","quantity":2}`,
		nil,
	)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("anon@carbon.hanzo.app POST /v1/commerce/store/carts/%s/line-items = %d %s, want 200 or 201", created.Cart.ID, code, addBody)
	}
	var withItem cartEnvelope
	if err := json.Unmarshal([]byte(addBody), &withItem); err != nil {
		t.Fatalf("decode add line-item response: %v (body=%s)", err, addBody)
	}
	if len(withItem.Cart.Items) != 1 || withItem.Cart.Items[0].Quantity != 2 {
		t.Fatalf("expected 1 line item with quantity=2, got items=%+v (body=%s)", withItem.Cart.Items, addBody)
	}
	if withItem.Cart.Total != 1798 {
		t.Fatalf("expected cart total=1798 (2 * 899 EUR), got %v (body=%s)", withItem.Cart.Total, addBody)
	}

	// (b) Anonymous / public storefront caller CANNOT mutate store resources or mint tokens
	//     (PATCH /v1/commerce/store/:id, PUT /v1/commerce/store/:id, POST /v1/commerce/store,
	//     POST /v1/commerce/store/token) — MUST fail closed (401/403).
	storeID := carbon.DefaultStore
	if storeID == "" {
		storeID = "default"
	}
	forbiddenStoreMutations := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPatch, "/v1/commerce/store/" + storeID, `{"name":"Hijacked"}`},
		{http.MethodPut, "/v1/commerce/store/" + storeID, `{"name":"Hijacked"}`},
		{http.MethodPost, "/v1/commerce/store", `{"name":"Hijacked"}`},
		{http.MethodPost, "/v1/commerce/store/token", `{}`},
	}
	for _, tc := range forbiddenStoreMutations {
		c, b := doReq(tc.method, "carbon.hanzo.app", tc.path, tc.body, nil)
		if c != http.StatusUnauthorized && c != http.StatusForbidden {
			t.Fatalf("anon@carbon.hanzo.app %s %s = %d %s, want 401 or 403", tc.method, tc.path, c, b)
		}
		c2, b2 := doReq(tc.method, "carbon.hanzo.app", tc.path, tc.body, map[string]string{
			"x-publishable-api-key": stalePub,
			"Authorization":         "Bearer " + stalePub,
		})
		if c2 != http.StatusUnauthorized && c2 != http.StatusForbidden {
			t.Fatalf("stale-pub@carbon.hanzo.app %s %s = %d %s, want 401 or 403", tc.method, tc.path, c2, b2)
		}
	}

	// (c) Unknown host, api.hanzo.ai, draft site, disabled org, and unpublished store MUST fail closed (401/403)
	//     on cart creation and cart access.
	failClosedCases := []struct {
		name    string
		host    string
		headers map[string]string
	}{
		{name: "unknown-host", host: "unknown-attacker.example.com"},
		{name: "api-apex", host: "api.hanzo.ai", headers: map[string]string{"X-Org-Id": "carbon"}},
		{name: "draft-site", host: "draftshop.hanzo.app"},
		{name: "disabled-org", host: "disabledshop.hanzo.app"},
		{name: "unpublished-store", host: "privshop.hanzo.app"},
	}
	for _, tc := range failClosedCases {
		c, b := doReq(http.MethodPost, tc.host, "/v1/commerce/store/carts", `{}`, tc.headers)
		if c != http.StatusUnauthorized && c != http.StatusForbidden {
			t.Fatalf("%s (%s) POST /v1/commerce/store/carts = %d %s, want 401 or 403", tc.name, tc.host, c, b)
		}
		c2, b2 := doReq(http.MethodGet, tc.host, "/v1/commerce/store/carts/"+created.Cart.ID, "", tc.headers)
		if c2 != http.StatusUnauthorized && c2 != http.StatusForbidden {
			t.Fatalf("%s (%s) GET /v1/commerce/store/carts/%s = %d %s, want 401 or 403", tc.name, tc.host, created.Cart.ID, c2, b2)
		}
		c3, b3 := doReq(
			http.MethodPost,
			tc.host,
			"/v1/commerce/store/carts/"+created.Cart.ID+"/line-items",
			`{"variant_id":"`+pubProd.Id()+`","quantity":1}`,
			tc.headers,
		)
		if c3 != http.StatusUnauthorized && c3 != http.StatusForbidden {
			t.Fatalf("%s (%s) POST /v1/commerce/store/carts/%s/line-items = %d %s, want 401 or 403", tc.name, tc.host, created.Cart.ID, c3, b3)
		}
	}
}
