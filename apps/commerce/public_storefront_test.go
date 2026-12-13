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
	"hanzo.ai/commerce/models/collection"
	"hanzo.ai/commerce/models/fitment"
	"hanzo.ai/commerce/models/organization"
	"hanzo.ai/commerce/models/product"
	"hanzo.ai/commerce/models/productcategory"
	"hanzo.ai/commerce/models/region"
	storemodel "hanzo.ai/commerce/models/store"
	"hanzo.ai/commerce/models/types/currency"
	"hanzo.ai/commerce/models/vehicle"
	"hanzo.ai/commerce/util/permission"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

type stubSitesResolver struct {
	byKey map[string]sites.Site
}

func (s stubSitesResolver) Resolve(_ context.Context, key string) (sites.Site, bool, error) {
	site, ok := s.byKey[key]
	return site, ok, nil
}

func (s stubSitesResolver) ResolveOrg(_ context.Context, org, slug string) (sites.Site, bool, error) {
	site, ok := s.byKey[slug]
	if !ok || site.Org != org {
		return sites.Site{}, false, nil
	}
	return site, true, nil
}

func TestCloudPublicStorefrontCarbonRecoveryAndAuthBoundaries(t *testing.T) {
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

	// Seed Carbon District org with rotated storefront token, IE + UK regions,
	// published product, hidden draft product, collection, category, vehicle & fitment.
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
	ukReg := region.New(carbonDB)
	ukReg.Name = "United Kingdom"
	ukReg.CurrencyCode = "gbp"
	ukReg.Countries = []region.Country{{ISO2: "gb", ISO3: "gbr", NumCode: 826, Name: "UNITED KINGDOM", DisplayName: "United Kingdom"}}
	if err := ukReg.Create(); err != nil {
		t.Fatalf("create UK region: %v", err)
	}

	coll := collection.New(carbonDB)
	coll.Name = "BMW G80"
	coll.Slug = "bmw-g80"
	coll.Published = true
	if err := coll.Create(); err != nil {
		t.Fatalf("create collection: %v", err)
	}

	cat := productcategory.New(carbonDB)
	cat.Name = "Front Lips"
	cat.Handle = "front-lips"
	cat.IsActive = true
	if err := cat.Create(); err != nil {
		t.Fatalf("create category: %v", err)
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
	coll.ProductIds = []string{pubProd.Id()}
	if err := coll.Update(); err != nil {
		t.Fatalf("link collection: %v", err)
	}

	hiddenProd := product.New(carbonDB)
	hiddenProd.Name = "Unpublished Supplier Draft"
	hiddenProd.Slug = "unpublished-supplier-draft"
	hiddenProd.Hidden = true
	if err := hiddenProd.Create(); err != nil {
		t.Fatalf("create hidden product: %v", err)
	}

	veh, err := vehicle.Create(carbonDB, vehicle.Spec{
		Make:          "BMW",
		Model:         "M3",
		Generation:    "G80",
		BodyStyle:     "Saloon",
		Trim:          "Competition",
		BumperVariant: "M",
		Market:        "EU",
		YearFrom:      2021,
	}, time.Now())
	if err != nil {
		t.Fatalf("create vehicle: %v", err)
	}
	if _, err := fitment.Record(carbonDB, fitment.Input{
		ProductId: pubProd.Id(),
		VehicleId: veh.Id(),
		Verdict:   "verified",
		Evidence:  []fitment.Evidence{{Kind: "supplier_spec", Source: "https://internal.supplier/sheet", Note: "private"}},
	}, "james", time.Now()); err != nil {
		t.Fatalf("record fitment: %v", err)
	}

	// Seed unpublished privateorg store.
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

	doReqHeaders := func(method, host, path, body string, headers map[string]string) (int, http.Header, string) {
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
		return resp.StatusCode, resp.Header.Clone(), string(b)
	}
	doReq := func(method, host, path, body string, headers map[string]string) (int, string) {
		t.Helper()
		code, _, bodyStr := doReqHeaders(method, host, path, body, headers)
		return code, bodyStr
	}

	// 1. All 6 formerly-401 public storefront requests + fitment eligibility return 200
	//    unauthenticated AND with the stale rotated storefront token on IE, UK, and carbon.hanzo.app.
	sixEndpoints := []string{
		"/v1/commerce/store/search-index",
		"/v1/commerce/store/regions",
		"/v1/commerce/store/collections?limit=250&offset=0",
		"/v1/commerce/store/product-categories?limit=100",
		"/v1/commerce/vehicle",
		"/v1/commerce/store/products?limit=12&offset=0",
		"/v1/commerce/fitment/eligible?vehicle_id=" + veh.Id() + "&include_unknown=false",
	}
	for _, host := range []string{"carbon.hanzo.app", "carbondistrict.ie", "carbondistrict.co.uk"} {
		for _, ep := range sixEndpoints {
			code, hdrAnon, body := doReqHeaders(http.MethodGet, host, ep, "", nil)
			if code != http.StatusOK {
				t.Fatalf("anon@%s GET %s = %d %s, want 200", host, ep, code, body)
			}
			if strings.Contains(body, "Unpublished Supplier Draft") {
				t.Fatalf("anon@%s GET %s leaked hidden product: %s", host, ep, body)
			}
			if ep == "/v1/commerce/store/search-index" {
				if cc := hdrAnon.Get("Cache-Control"); !strings.Contains(cc, "max-age=") {
					t.Fatalf("anon@%s GET %s Cache-Control=%q, want max-age", host, ep, cc)
				}
			}
			code2, hdrAuth, body2 := doReqHeaders(http.MethodGet, host, ep, "", map[string]string{
				"x-publishable-api-key": stalePub,
				"Authorization":         "Bearer " + stalePub,
			})
			if code2 != http.StatusOK {
				t.Fatalf("stale-pub@%s GET %s = %d %s, want 200", host, ep, code2, body2)
			}
			if ep == "/v1/commerce/store/search-index" {
				if cc := hdrAuth.Get("Cache-Control"); !strings.Contains(strings.ToLower(cc), "no-store") {
					t.Fatalf("auth@%s GET %s Cache-Control=%q, want no-store", host, ep, cc)
				}
				if cdn := hdrAuth.Get("CDN-Cache-Control"); strings.ToLower(strings.TrimSpace(cdn)) != "no-store" {
					t.Fatalf("auth@%s GET %s CDN-Cache-Control=%q, want no-store", host, ep, cdn)
				}
			}
		}
	}

	// Confirm both IE (eur) and UK (gbp) regions are returned.
	code, regBody := doReq(http.MethodGet, "carbondistrict.co.uk", "/v1/commerce/store/regions", "", nil)
	if code != http.StatusOK {
		t.Fatalf("regions = %d %s", code, regBody)
	}
	var regDoc struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(regBody), &regDoc); err != nil || regDoc.Count != 2 || !strings.Contains(regBody, `"eur"`) || !strings.Contains(regBody, `"gbp"`) {
		t.Fatalf("expected IE EUR + UK GBP regions, got: %s", regBody)
	}

	// 2. Draft site, unpublished store, and API apex MUST fail closed (401/403).
	if c, b := doReq(http.MethodGet, "draftshop.hanzo.app", "/v1/commerce/store/products", "", nil); c != http.StatusUnauthorized {
		t.Fatalf("draft site GET /store/products = %d %s, want 401", c, b)
	}
	if c, b := doReq(http.MethodGet, "privshop.hanzo.app", "/v1/commerce/store/products", "", nil); c != http.StatusForbidden {
		t.Fatalf("unpublished store GET /store/products = %d %s, want 403", c, b)
	}
	if c, b := doReq(http.MethodGet, "api.hanzo.ai", "/v1/commerce/store/products", "", map[string]string{"X-Org-Id": "carbon"}); c != http.StatusUnauthorized {
		t.Fatalf("api.hanzo.ai spoofed X-Org-Id GET /store/products = %d %s, want 401", c, b)
	}

	// 3. Unpublished/private inventory and merchant mutations MUST STILL return 401/403
	//    even on carbon.hanzo.app.
	merchantEndpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/v1/commerce/inventoryitem", ""},
		{http.MethodGet, "/v1/commerce/inventorylevel", ""},
		{http.MethodGet, "/v1/commerce/stocklocation", ""},
		{http.MethodGet, "/v1/commerce/product", ""},
		{http.MethodGet, "/v1/commerce/store", ""},
		{http.MethodGet, "/v1/commerce/store/current", ""},
		{http.MethodPost, "/v1/commerce/product", `{"name":"Hack"}`},
		{http.MethodPost, "/v1/commerce/store", `{"name":"Hack"}`},
		{http.MethodPost, "/v1/commerce/store/token", ""},
		{http.MethodPost, "/v1/commerce/vehicle", `{"make":"BMW","model":"M3","generation":"G80","yearFrom":2021}`},
		{http.MethodPost, "/v1/commerce/inventoryitem", `{"sku":"HACK"}`},
	}
	for _, tc := range merchantEndpoints {
		c, b := doReq(tc.method, "carbon.hanzo.app", tc.path, tc.body, nil)
		if c != http.StatusUnauthorized && c != http.StatusForbidden {
			t.Fatalf("anon@carbon.hanzo.app %s %s = %d %s, want 401 or 403", tc.method, tc.path, c, b)
		}
	}
}
