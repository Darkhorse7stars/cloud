// Copyright © 2026 Hanzo AI. MIT License.

package commerce

// THE STOREFRONT READ SURFACE — all 12 typed GET /v1/commerce/store/* catalog,
// region, collection, category, variant, locale, payment-provider, shipping and
// search-index endpoints.
//
// Each operation is registered as a first-class zip typed op (REST route, OpenAPI
// schema + prose, MCP tool, CLI command and typed SDK method) and delegates to
// hanzo.ai/commerce/api/store's exported value-taking core functions so there is
// one single implementation of catalog filtering, pricing, pagination and caching.
//
// AUTHENTICATION & TENANT ISOLATION:
//   - Every HTTP route sits behind commercemid.TokenRequired(Admin, Published,
//     ReadStore) and commercemid.Namespace(). Unauthenticated requests answer 401;
//     tokens lacking read permission answer 403.
//   - A publishable storefront key (x-publishable-api-key) binds strictly to the
//     key's owning organization — any forged X-Org-Id header is ignored.
//   - Authenticated IAM JWT callers and non-HTTP typed callers (MCP / call plane)
//     resolve only the caller's validated organization via existingOrgOf and never
//     create an organization on a pure read.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	commercestore "hanzo.ai/commerce/api/store"
	commercemid "hanzo.ai/commerce/middleware"
	"hanzo.ai/commerce/middleware/iammiddleware"
	"hanzo.ai/commerce/models/organization"
	"hanzo.ai/commerce/util/permission"
	"zap-proto.io/zip"
)

// storefrontCtxKey carries request-scoped storefront auth and cache metadata from
// the HTTP middleware into typed handlers without leaking *zip.Ctx into the core.
type storefrontCtxKey struct{}

type storefrontHTTPMeta struct {
	org           *organization.Organization
	hasAuthHeader bool
	host          string
	path          string
	acceptLang    string
	ifNoneMatch   string
	rawIDs        []string
	rawCollIDs    []string
	rawCatIDs     []string
	rawLimit      string
	rawOffset     string
}

func storefrontMetaFrom(ctx context.Context) (storefrontHTTPMeta, bool) {
	m, ok := ctx.Value(storefrontCtxKey{}).(storefrontHTTPMeta)
	return m, ok
}

func collectQueryValues(c *zip.Ctx, keys ...string) []string {
	var vals []string
	add := func(v string) {
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				vals = append(vals, s)
			}
		}
	}
	for _, k := range keys {
		if v := c.Query(k); v != "" {
			add(v)
		}
		base := strings.TrimSuffix(k, "[]")
		for i := 0; i < 20; i++ {
			if v := c.Query(fmt.Sprintf("%s[%d]", base, i)); v != "" {
				add(v)
			}
		}
	}
	return vals
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func mergeStrings(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

// storefrontBridge copies the authenticated org (validated by TokenRequired +
// Namespace) and tenant-safe caching dimensions onto the request context before
// the typed handler executes.
func storefrontBridge() zip.Handler {
	return func(c *zip.Ctx) error {
		org := commercemid.GetOrganization(c)
		if org == nil {
			return zip.ErrUnauthorized("storefront: organization authentication is required")
		}
		host := strings.TrimSpace(c.Header("X-Forwarded-Host"))
		if host == "" {
			host = strings.TrimSpace(c.Header("Host"))
		} else if i := strings.IndexByte(host, ','); i >= 0 {
			host = strings.TrimSpace(host[:i])
		}
		meta := storefrontHTTPMeta{
			org:           org,
			hasAuthHeader: strings.TrimSpace(c.Header("Cookie")) != "" ||
				strings.TrimSpace(c.Header("Authorization")) != "",
			host:          host,
			path:          c.Path(),
			acceptLang:    c.Header("Accept-Language"),
			ifNoneMatch:   strings.TrimSpace(c.Header("If-None-Match")),
			rawIDs:        collectQueryValues(c, "id", "id[]"),
			rawCollIDs:    collectQueryValues(c, "collection_id", "collection_id[]"),
			rawCatIDs:     collectQueryValues(c, "category_id", "category_id[]"),
			rawLimit:      c.Query("limit"),
			rawOffset:     c.Query("offset"),
		}
		c.SetContext(context.WithValue(c.Context(), storefrontCtxKey{}, meta))
		if err := c.Next(); err != nil {
			return err
		}
		if !meta.hasAuthHeader && meta.ifNoneMatch != "" {
			resp := c.Fiber().Response()
			if resp != nil && resp.StatusCode() == http.StatusOK {
				if etag := strings.TrimSpace(string(resp.Header.Peek("ETag"))); etag != "" && storefrontETagMatches(meta.ifNoneMatch, etag) {
					resp.SetStatusCode(http.StatusNotModified)
					resp.ResetBody()
				}
			}
		}
		return nil
	}
}

// storefrontOrgOf resolves the authenticated organization for a storefront read:
//   - On HTTP requests, returns the org validated by TokenRequired + Namespace
//     (publishable key or IAM JWT; forged X-Org-Id headers are never honoured).
//   - On non-HTTP typed calls (MCP / call plane), resolves the caller's validated
//     organization through existingOrgOf without creating an org on a pure read.
func storefrontOrgOf(ctx context.Context, op string) (*organization.Organization, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, cancelled(err)
	}
	if meta, ok := storefrontMetaFrom(ctx); ok {
		if meta.org == nil {
			return nil, false, zip.ErrUnauthorized(op + ": organization authentication is required")
		}
		return meta.org, true, nil
	}
	return existingOrgOf(ctx, op)
}

func storefrontCacheHeaders(ctx context.Context, orgKey, catalogVersion, q, regionID, collectionID, categoryID string, limit, offset int, order string, maxAgeSec int) map[string]string {
	meta, ok := storefrontMetaFrom(ctx)
	if !ok {
		return nil
	}
	hdrs := map[string]string{
		"Vary":              "Host, x-publishable-api-key, Authorization, Accept-Encoding, Accept-Language",
		"CDN-Cache-Control": "no-store",
	}
	if meta.hasAuthHeader {
		hdrs["Cache-Control"] = "no-store, private"
		return hdrs
	}
	hdrs["Cache-Control"] = fmt.Sprintf("private, max-age=%d, stale-while-revalidate=60", maxAgeSec)
	if catalogVersion != "" {
		limStr := meta.rawLimit
		if limStr == "" && limit > 0 {
			limStr = strconv.Itoa(limit)
		}
		offStr := meta.rawOffset
		if offStr == "" && offset > 0 {
			offStr = strconv.Itoa(offset)
		}
		etag := commercestore.StorefrontCatalogETag(
			orgKey, catalogVersion,
			meta.host, meta.path,
			q, regionID, collectionID, categoryID,
			limStr, offStr, order,
			meta.acceptLang,
		)
		hdrs["ETag"] = etag
		hdrs["X-Catalog-Version"] = catalogVersion
	}
	return hdrs
}

// ---- Request types ----

// StoreEmptyQuery is the empty query input for parameterless storefront reads.
type StoreEmptyQuery struct{}

// StorePageQuery pages a storefront list endpoint.
type StorePageQuery struct {
	// Limit is the maximum number of items to return per page; absent defaults to 20, clamped to [1, 100].
	Limit int `json:"limit,omitempty"`
	// Offset is the zero-based starting index into the sorted result set; absent defaults to 0.
	Offset int `json:"offset,omitempty"`
}

// StoreHandlePageQuery filters a storefront list by handle or id and pages the result.
type StoreHandlePageQuery struct {
	// Handle filters the list to records whose URL handle/slug or id matches (case-insensitive); absent lists all.
	Handle string `json:"handle,omitempty"`
	// Limit is the maximum number of items to return per page; absent defaults to 20, clamped to [1, 100].
	Limit int `json:"limit,omitempty"`
	// Offset is the zero-based starting index into the sorted result set; absent defaults to 0.
	Offset int `json:"offset,omitempty"`
}

// StoreRegionRef identifies a single storefront region in the path.
type StoreRegionRef struct {
	// RegionID is the storefront region identifier from the path segment.
	RegionID string `json:"regionid"`
}

// StoreProductRef identifies a single storefront product in the path.
type StoreProductRef struct {
	// ProductID is the product identifier or URL slug from the path segment.
	ProductID string `json:"productid"`
}

// StoreCollectionRef identifies a single storefront collection in the path.
type StoreCollectionRef struct {
	// CollectionID is the collection identifier or URL slug from the path segment.
	CollectionID string `json:"collectionid"`
}

// StoreVariantRef identifies a single storefront product variant in the path.
type StoreVariantRef struct {
	// VariantID is the product variant identifier from the path segment.
	VariantID string `json:"variantid"`
}

// StoreProductsQuery filters, sorts, and pages published storefront products.
type StoreProductsQuery struct {
	// RegionID selects a storefront region whose ISO 4217 currency prices products lacking their own currency; absent uses the store default region.
	RegionID string `json:"region_id,omitempty"`
	// Handle matches a single product by URL slug or id (case-insensitive); absent does not filter by handle.
	Handle string `json:"handle,omitempty"`
	// Q is a whitespace-separated keyword filter matched case-insensitively across title, slug, description, SKU, headline and collection; absent matches all.
	Q string `json:"q,omitempty"`
	// Order sets sort order: "title", "-title", "created_at", or default newest-first ("-created_at").
	Order string `json:"order,omitempty"`
	// ID is a comma-separated list of product ids or slugs to include; absent includes all products.
	ID string `json:"id,omitempty"`
	// CollectionID is a comma-separated list of collection ids or slugs to filter by; absent includes all collections.
	CollectionID string `json:"collection_id,omitempty"`
	// CategoryID is a comma-separated list of category ids or handles to filter by; absent includes all categories.
	CategoryID string `json:"category_id,omitempty"`
	// Limit is the maximum number of products to return per page; absent defaults to 20, clamped to [1, 100].
	Limit int `json:"limit,omitempty"`
	// Offset is the zero-based starting index into the filtered product list; absent defaults to 0.
	Offset int `json:"offset,omitempty"`
}

// ---- Response DTOs (every exported field documented for OpenAPI/SDK/MCP) ----

// StoreCountry is one country enabled within a storefront sales region.
type StoreCountry struct {
	// ID is the country's stable storefront identifier (lowercase ISO 3166-1 alpha-2 code).
	ID string `json:"id"`
	// ISO2 is the lowercase two-letter ISO 3166-1 alpha-2 country code (e.g. "us", "ie").
	ISO2 string `json:"iso_2"`
	// ISO3 is the lowercase three-letter ISO 3166-1 alpha-3 country code when configured; absent if unrecorded.
	ISO3 string `json:"iso_3,omitempty"`
	// NumCode is the ISO 3166-1 numeric country code (e.g. 840 for US); omitted when zero.
	NumCode int `json:"num_code,omitempty"`
	// Name is the uppercase canonical country name.
	Name string `json:"name"`
	// DisplayName is the human-readable country label rendered in storefront selectors.
	DisplayName string `json:"display_name"`
	// RegionID is the parent storefront region identifier this country belongs to.
	RegionID string `json:"region_id"`
}

// StoreRegion is a storefront sales region defining currency, tax behaviour and enabled countries.
type StoreRegion struct {
	// ID is the storefront region identifier.
	ID string `json:"id"`
	// Name is the display name of the sales region (e.g. "Europe", "United States").
	Name string `json:"name"`
	// CurrencyCode is the lowercase ISO 4217 currency code used to price items in this region (e.g. "usd", "eur").
	CurrencyCode string `json:"currency_code"`
	// AutomaticTaxes reports whether taxes are calculated automatically for orders in this region.
	AutomaticTaxes bool `json:"automatic_taxes"`
	// Countries is the list of countries served by this sales region.
	Countries []StoreCountry `json:"countries"`
	// Metadata holds optional merchant-defined key/value attributes attached to the region; absent when empty.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// StoreRegionsOut is a paginated page of storefront sales regions.
type StoreRegionsOut struct {
	// Regions is the page of storefront sales regions for the caller's organization.
	Regions []StoreRegion `json:"regions"`
	// Count is the total number of regions in the organization before pagination.
	Count int `json:"count"`
	// Limit is the effective page size applied (clamped to [1, 100]).
	Limit int `json:"limit"`
	// Offset is the zero-based offset applied to this page.
	Offset int `json:"offset"`
}

// StoreRegionOut wraps a single storefront region response.
type StoreRegionOut struct {
	// Region is the resolved storefront sales region.
	Region StoreRegion `json:"region"`
}

// StoreImage is a product or variant media image URL.
type StoreImage struct {
	// ID is the deterministic storefront image identifier within its product or variant.
	ID string `json:"id"`
	// URL is the absolute or storefront-relative image URL.
	URL string `json:"url"`
}

// StoreOptionValue is one selectable value of a product option.
type StoreOptionValue struct {
	// ID is the deterministic storefront identifier for this option value.
	ID string `json:"id"`
	// Value is the human-readable option value (e.g. "Large", "Matte Carbon").
	Value string `json:"value"`
	// OptionID identifies the parent option this value belongs to.
	OptionID string `json:"option_id"`
}

// StoreProductOption is a configurable option axis on a storefront product.
type StoreProductOption struct {
	// ID is the deterministic storefront identifier for this option axis.
	ID string `json:"id"`
	// Title is the display name of the option axis (e.g. "Size", "Finish").
	Title string `json:"title"`
	// Values is the ordered list of selectable values for this option axis.
	Values []StoreOptionValue `json:"values"`
}

// StoreCalculatedPriceDetail identifies the price-list tier applied to a calculated price.
type StoreCalculatedPriceDetail struct {
	// PriceListType is "default" for standard catalog pricing or "sale" when OriginalAmount exceeds CalculatedAmount.
	PriceListType string `json:"price_list_type"`
}

// StoreCalculatedPrice is a storefront price expressed in major currency units (e.g. dollars or euros, or whole units for zero-decimal currencies).
type StoreCalculatedPrice struct {
	// CalculatedAmount is the current selling price in major currency units (never negative).
	CalculatedAmount float64 `json:"calculated_amount"`
	// OriginalAmount is the compare-at / MSRP price in major currency units, equal to CalculatedAmount when not on sale.
	OriginalAmount float64 `json:"original_amount"`
	// CurrencyCode is the lowercase ISO 4217 currency code for CalculatedAmount and OriginalAmount.
	CurrencyCode string `json:"currency_code"`
	// CalculatedPrice carries metadata indicating whether the active price is a default or sale price.
	CalculatedPrice StoreCalculatedPriceDetail `json:"calculated_price"`
}

// StoreVariant is a sellable product variant exposed on the storefront.
type StoreVariant struct {
	// ID is the variant identifier (or the parent product id for synthesized default variants).
	ID string `json:"id"`
	// Title is the display title of the variant (defaults to "Default" when unnamed).
	Title string `json:"title"`
	// SKU is the variant's stock-keeping unit when configured; absent when unrecorded.
	SKU string `json:"sku,omitempty"`
	// InventoryQuantity is the available unit count on hand for this variant (0 when untracked or out of stock).
	InventoryQuantity int `json:"inventory_quantity"`
	// ManageInventory is true when inventory tracking is active (InventoryQuantity > 0).
	ManageInventory bool `json:"manage_inventory"`
	// AllowBackorder is true when the parent product permits preorder/backorder purchases.
	AllowBackorder bool `json:"allow_backorder"`
	// Options is the list of option values selecting this variant.
	Options []StoreOptionValue `json:"options"`
	// Images holds optional variant-specific media images; absent when the variant uses parent product media only.
	Images []StoreImage `json:"images,omitempty"`
	// CalculatedPrice is the variant's storefront selling price in major currency units; absent only when unpriced.
	CalculatedPrice *StoreCalculatedPrice `json:"calculated_price,omitempty"`
}

// StoreProductTag is one display tag attached to a storefront product.
type StoreProductTag struct {
	// ID is the deterministic storefront identifier for this tag entry.
	ID string `json:"id"`
	// Value is the tag text label.
	Value string `json:"value"`
}

// StoreProduct is a published, non-hidden catalog product projected for the storefront.
type StoreProduct struct {
	// ID is the canonical product identifier.
	ID string `json:"id"`
	// Title is the product's display name.
	Title string `json:"title"`
	// Subtitle is the product's one-line headline/pitch when configured; absent if empty.
	Subtitle string `json:"subtitle,omitempty"`
	// Handle is the URL slug addressing this product (falls back to ID when no slug is set).
	Handle string `json:"handle"`
	// Description is the product's catalog description when present; absent if empty.
	Description string `json:"description,omitempty"`
	// Thumbnail is the URL of the primary image (Images[0].URL); absent when the product has no images.
	Thumbnail string `json:"thumbnail,omitempty"`
	// Status is the publication state of the product on the storefront ("published").
	Status string `json:"status"`
	// CollectionID is the primary collection identifier containing this product; absent when uncategorized.
	CollectionID string `json:"collection_id,omitempty"`
	// Images is the ordered deduplicated gallery of product media URLs.
	Images []StoreImage `json:"images"`
	// Options is the list of configurable option axes offered on this product.
	Options []StoreProductOption `json:"options"`
	// Variants is the non-empty list of sellable variants (includes a synthesized default variant when none are stored).
	Variants []StoreVariant `json:"variants"`
	// Tags is the list of storefront display tags attached to this product.
	Tags []StoreProductTag `json:"tags"`
	// Metadata holds optional merchant-defined key/value attributes; absent when empty.
	Metadata map[string]any `json:"metadata,omitempty"`
	// CreatedAt is when the product was created, RFC3339 UTC; absent if unrecorded.
	CreatedAt string `json:"created_at,omitempty"`
	// UpdatedAt is when the product was last updated, RFC3339 UTC; absent if unrecorded.
	UpdatedAt string `json:"updated_at,omitempty"`
}

// StoreProductsOut is a filtered, sorted page of published storefront products.
type StoreProductsOut struct {
	// Products is the page of visible storefront products matching the query.
	Products []StoreProduct `json:"products"`
	// Count is the total number of matching visible products before pagination.
	Count int `json:"count"`
	// Limit is the effective page size applied (clamped to [1, 100]).
	Limit int `json:"limit"`
	// Offset is the zero-based offset applied to this page.
	Offset int `json:"offset"`

	headers map[string]string
}

// ResponseHeaders returns tenant-safe HTTP caching headers for listStoreProducts.
func (o *StoreProductsOut) ResponseHeaders() map[string]string { return o.headers }

// StoreProductOut wraps a single storefront product response.
type StoreProductOut struct {
	// Product is the resolved published storefront product.
	Product StoreProduct `json:"product"`
}

// StoreSearchItem is one compact product entry in the storefront client search index.
type StoreSearchItem struct {
	// ID is the canonical product identifier.
	ID string `json:"id"`
	// Title is the compact product title ("t").
	Title string `json:"t"`
	// Handle is the compact product URL slug ("h").
	Handle string `json:"h"`
	// SKU is the product or default variant stock-keeping unit ("s"); absent when empty.
	SKU string `json:"s,omitempty"`
	// Price is the selling price in major currency units ("p").
	Price float64 `json:"p"`
	// Orig is the higher compare-at/MSRP price in major currency units ("o") when on sale; absent otherwise.
	Orig float64 `json:"o,omitempty"`
	// Currency is the lowercase ISO 4217 currency code ("c").
	Currency string `json:"c"`
	// Thumb is the thumbnail image URL ("img"); absent when the product has no media.
	Thumb string `json:"img,omitempty"`
	// CollID is the primary collection identifier ("cid"); absent when unassigned.
	CollID string `json:"cid,omitempty"`
	// Coll is the primary collection display title ("col"); absent when unassigned.
	Coll string `json:"col,omitempty"`
	// CatID is the category identifier ("cat"); absent when unassigned.
	CatID string `json:"cat,omitempty"`
	// CatH is the category handle ("ch"); absent when unassigned.
	CatH string `json:"ch,omitempty"`
	// VarID is the default variant identifier ("vid"); absent when unavailable.
	VarID string `json:"vid,omitempty"`
	// Created is the product creation timestamp in RFC3339 UTC ("cr"); absent if unrecorded.
	Created string `json:"cr,omitempty"`
	// Tags is the list of tag values ("tg") for client-side faceting; absent when none.
	Tags []string `json:"tg,omitempty"`
}

// StoreSearchIndexOut is the compact tenant-scoped search index snapshot for storefront instant search.
type StoreSearchIndexOut struct {
	// Version is a deterministic 16-hex content hash of the organization's visible catalog snapshot.
	Version string `json:"version"`
	// Count is the total number of visible products in Items.
	Count int `json:"count"`
	// Items is the newest-first list of compact search index entries.
	Items []StoreSearchItem `json:"items"`

	headers map[string]string
}

// ResponseHeaders returns tenant-safe HTTP caching headers for getStoreSearchIndex.
func (o *StoreSearchIndexOut) ResponseHeaders() map[string]string { return o.headers }

// StoreCollection is a curated storefront product collection.
type StoreCollection struct {
	// ID is the collection identifier.
	ID string `json:"id"`
	// Title is the collection's display name.
	Title string `json:"title"`
	// Handle is the URL slug addressing this collection (falls back to ID when empty).
	Handle string `json:"handle"`
	// Description is the trimmed collection description; absent when empty.
	Description string `json:"description,omitempty"`
	// Image is the primary media URL of the collection; absent when no media is attached.
	Image string `json:"image,omitempty"`
	// ProductCount is the number of product ids associated with this collection.
	ProductCount int `json:"product_count"`
	// Metadata holds derived collection metadata (product_count, description, image, images); absent when empty.
	Metadata map[string]any `json:"metadata,omitempty"`
	// CreatedAt is when the collection was created, RFC3339 UTC; absent if unrecorded.
	CreatedAt string `json:"created_at,omitempty"`
	// UpdatedAt is when the collection was last updated, RFC3339 UTC; absent if unrecorded.
	UpdatedAt string `json:"updated_at,omitempty"`
}

// StoreCollectionsOut is a paginated page of storefront product collections.
type StoreCollectionsOut struct {
	// Collections is the page of collections ordered by ProductCount descending, then Title ascending.
	Collections []StoreCollection `json:"collections"`
	// Count is the total number of matching collections before pagination.
	Count int `json:"count"`
	// Limit is the effective page size applied (clamped to [1, 100]).
	Limit int `json:"limit"`
	// Offset is the zero-based offset applied to this page.
	Offset int `json:"offset"`
}

// StoreCollectionOut wraps a single storefront collection response.
type StoreCollectionOut struct {
	// Collection is the resolved storefront product collection.
	Collection StoreCollection `json:"collection"`
}

// StoreCategory is an active, public storefront product category.
type StoreCategory struct {
	// ID is the product category identifier.
	ID string `json:"id"`
	// Name is the display name of the category.
	Name string `json:"name"`
	// Handle is the URL slug of the category.
	Handle string `json:"handle"`
	// Description is the category description when present; absent if empty.
	Description string `json:"description,omitempty"`
	// ParentCategoryID is the parent category identifier for nested categories; absent for root categories.
	ParentCategoryID string `json:"parent_category_id,omitempty"`
	// Rank is the ascending display sort rank of this category.
	Rank int `json:"rank"`
	// CategoryChildren lists child categories when expanded (empty slice in flat listings).
	CategoryChildren []StoreCategory `json:"category_children"`
	// Metadata holds optional merchant-defined key/value attributes; absent when empty.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// StoreCategoriesOut is a paginated page of active public product categories.
type StoreCategoriesOut struct {
	// ProductCategories is the page of active non-internal categories ordered by Rank ascending.
	ProductCategories []StoreCategory `json:"product_categories"`
	// Count is the total number of matching categories before pagination.
	Count int `json:"count"`
	// Limit is the effective page size applied (clamped to [1, 100]).
	Limit int `json:"limit"`
	// Offset is the zero-based offset applied to this page.
	Offset int `json:"offset"`
}

// StoreVariantOut wraps a single storefront variant response.
type StoreVariantOut struct {
	// Variant is the resolved storefront product variant.
	Variant StoreVariant `json:"variant"`
}

// StoreLocale is a storefront display locale derived from configured region countries.
type StoreLocale struct {
	// Code is the BCP 47 locale tag (e.g. "en-US", "en-IE", "en-GB").
	Code string `json:"code"`
	// Name is the human-readable locale label (e.g. "English (US)").
	Name string `json:"name"`
}

// StoreLocalesOut lists the locales supported by the organization's storefront.
type StoreLocalesOut struct {
	// Locales is the non-empty deduplicated list of supported storefront locales.
	Locales []StoreLocale `json:"locales"`
}

// StorePaymentProvider is a payment provider advertised to the storefront checkout.
type StorePaymentProvider struct {
	// ID is the provider identifier (e.g. "pp_system_default").
	ID string `json:"id"`
	// IsEnabled reports whether this payment provider is active for the storefront.
	IsEnabled bool `json:"is_enabled"`
}

// StorePaymentProvidersOut lists enabled storefront payment providers.
type StorePaymentProvidersOut struct {
	// PaymentProviders is the list of storefront payment providers.
	PaymentProviders []StorePaymentProvider `json:"payment_providers"`
	// Count is the number of entries in PaymentProviders.
	Count int `json:"count"`
}

// StoreShippingOption is one shipping method offered by the storefront.
type StoreShippingOption struct {
	// ID is the shipping option identifier.
	ID string `json:"id"`
	// Name is the customer-facing shipping option name.
	Name string `json:"name"`
	// PriceType is the pricing model of the shipping option (e.g. "flat_rate", "calculated").
	PriceType string `json:"price_type"`
	// Amount is the shipping cost in major currency units of the store's default region.
	Amount float64 `json:"amount"`
	// ProviderID is the fulfillment provider identifier when configured; absent if unspecified.
	ProviderID string `json:"provider_id,omitempty"`
}

// StoreShippingOptionsOut lists available storefront shipping options.
type StoreShippingOptionsOut struct {
	// ShippingOptions is the list of non-deleted shipping options sorted by Amount ascending, then Name ascending.
	ShippingOptions []StoreShippingOption `json:"shipping_options"`
	// Count is the number of entries in ShippingOptions.
	Count int `json:"count"`
}

// ---- Conversions from commerce/api/store DTOs ----

func toStoreRegion(d commercestore.StoreRegionDTO) StoreRegion {
	countries := make([]StoreCountry, len(d.Countries))
	for i, c := range d.Countries {
		countries[i] = StoreCountry{
			ID:          c.ID,
			ISO2:        c.ISO2,
			ISO3:        c.ISO3,
			NumCode:     c.NumCode,
			Name:        c.Name,
			DisplayName: c.DisplayName,
			RegionID:    c.RegionID,
		}
	}
	return StoreRegion{
		ID:             d.ID,
		Name:           d.Name,
		CurrencyCode:   d.CurrencyCode,
		AutomaticTaxes: d.AutomaticTaxes,
		Countries:      countries,
		Metadata:       d.Metadata,
	}
}

func toStoreVariant(d commercestore.StoreVariantDTO) StoreVariant {
	opts := make([]StoreOptionValue, len(d.Options))
	for i, o := range d.Options {
		opts[i] = StoreOptionValue{ID: o.ID, Value: o.Value, OptionID: o.OptionID}
	}
	var imgs []StoreImage
	if len(d.Images) > 0 {
		imgs = make([]StoreImage, len(d.Images))
		for i, im := range d.Images {
			imgs[i] = StoreImage{ID: im.ID, URL: im.URL}
		}
	}
	var cp *StoreCalculatedPrice
	if d.CalculatedPrice != nil {
		cp = &StoreCalculatedPrice{
			CalculatedAmount: d.CalculatedPrice.CalculatedAmount,
			OriginalAmount:   d.CalculatedPrice.OriginalAmount,
			CurrencyCode:     d.CalculatedPrice.CurrencyCode,
			CalculatedPrice: StoreCalculatedPriceDetail{
				PriceListType: d.CalculatedPrice.CalculatedPrice.PriceListType,
			},
		}
	}
	return StoreVariant{
		ID:                d.ID,
		Title:             d.Title,
		SKU:               d.SKU,
		InventoryQuantity: d.InventoryQuantity,
		ManageInventory:   d.ManageInventory,
		AllowBackorder:    d.AllowBackorder,
		Options:           opts,
		Images:            imgs,
		CalculatedPrice:   cp,
	}
}

func toStoreProduct(d commercestore.StoreProductDTO) StoreProduct {
	imgs := make([]StoreImage, len(d.Images))
	for i, im := range d.Images {
		imgs[i] = StoreImage{ID: im.ID, URL: im.URL}
	}
	opts := make([]StoreProductOption, len(d.Options))
	for i, o := range d.Options {
		vals := make([]StoreOptionValue, len(o.Values))
		for j, v := range o.Values {
			vals[j] = StoreOptionValue{ID: v.ID, Value: v.Value, OptionID: v.OptionID}
		}
		opts[i] = StoreProductOption{ID: o.ID, Title: o.Title, Values: vals}
	}
	vars := make([]StoreVariant, len(d.Variants))
	for i, v := range d.Variants {
		vars[i] = toStoreVariant(v)
	}
	tags := make([]StoreProductTag, len(d.Tags))
	for i, tg := range d.Tags {
		tags[i] = StoreProductTag{ID: tg["id"], Value: tg["value"]}
	}
	return StoreProduct{
		ID:           d.ID,
		Title:        d.Title,
		Subtitle:     d.Subtitle,
		Handle:       d.Handle,
		Description:  d.Description,
		Thumbnail:    d.Thumbnail,
		Status:       d.Status,
		CollectionID: d.CollectionID,
		Images:       imgs,
		Options:      opts,
		Variants:     vars,
		Tags:         tags,
		Metadata:     d.Metadata,
		CreatedAt:    d.CreatedAt,
		UpdatedAt:    d.UpdatedAt,
	}
}

func toStoreCollection(d commercestore.StoreCollectionDTO) StoreCollection {
	return StoreCollection{
		ID:           d.ID,
		Title:        d.Title,
		Handle:       d.Handle,
		Description:  d.Description,
		Image:        d.Image,
		ProductCount: d.ProductCount,
		Metadata:     d.Metadata,
		CreatedAt:    d.CreatedAt,
		UpdatedAt:    d.UpdatedAt,
	}
}

func toStoreCategory(d commercestore.StoreCategoryDTO) StoreCategory {
	children := make([]StoreCategory, len(d.CategoryChildren))
	for i, ch := range d.CategoryChildren {
		children[i] = toStoreCategory(ch)
	}
	return StoreCategory{
		ID:               d.ID,
		Name:             d.Name,
		Handle:           d.Handle,
		Description:      d.Description,
		ParentCategoryID: d.ParentCategoryID,
		Rank:             d.Rank,
		CategoryChildren: children,
		Metadata:         d.Metadata,
	}
}

// ---- Registration ----

// storefrontOps binds the 12 typed storefront catalog read operations. Methods
// on a receiver type so cmd/zipdoc lifts their doc comments into zipdoc_gen.go.
type storefrontOps struct{}

// exposeStorefront mounts all 12 typed GET /v1/commerce/store/* catalog read
// endpoints onto app at the literal /v1/commerce/store prefix (so zipdoc lifts
// every op and field comment under the full served address) behind the commerce
// request/IAM chain and the storefront read gate (Admin, Published or ReadStore
// token + org namespace isolation).
func exposeStorefront(app *zip.App) {
	o := storefrontOps{}
	listingRead := commercemid.PublicStorefrontOrToken(permission.Admin, permission.Published, permission.ReadStore)
	namespaced := commercemid.Namespace()

	g := app.Group("/v1/commerce/store",
		commercemid.AddHost(),
		commercemid.RequestContext(),
		commerceErrorScope(),
		iammiddleware.IAMTokenRequired(),
		listingRead,
		namespaced,
		storefrontBridge(),
	)
	g.Get("/regions", o.regions,
		zip.WithOperationID("listStoreRegions"),
		zip.WithSummary("List the storefront's sales regions and currencies"),
		zip.WithTags("storefront"))
	g.Get("/regions/:regionid", o.region,
		zip.WithOperationID("getStoreRegion"),
		zip.WithSummary("Fetch one storefront sales region by id"),
		zip.WithTags("storefront"))
	g.Get("/products", o.products,
		zip.WithOperationID("listStoreProducts"),
		zip.WithSummary("List published storefront products with filtering, sorting and region pricing"),
		zip.WithTags("storefront"),
		zip.WithResponseHeader("Vary", "Cache-Control", "CDN-Cache-Control", "ETag", "X-Catalog-Version"))
	g.Get("/products/:productid", o.product,
		zip.WithOperationID("getStoreProduct"),
		zip.WithSummary("Fetch one published storefront product by id or slug"),
		zip.WithTags("storefront"))
	g.Get("/search-index", o.searchIndex,
		zip.WithOperationID("getStoreSearchIndex"),
		zip.WithSummary("Read the compact storefront catalog search index"),
		zip.WithTags("storefront"),
		zip.WithResponseHeader("Vary", "Cache-Control", "CDN-Cache-Control", "ETag", "X-Catalog-Version"))
	g.Get("/collections", o.collections,
		zip.WithOperationID("listStoreCollections"),
		zip.WithSummary("List the storefront's product collections"),
		zip.WithTags("storefront"))
	g.Get("/collections/:collectionid", o.collection,
		zip.WithOperationID("getStoreCollection"),
		zip.WithSummary("Fetch one storefront product collection by id or slug"),
		zip.WithTags("storefront"))
	g.Get("/product-categories", o.categories,
		zip.WithOperationID("listStoreCategories"),
		zip.WithSummary("List active public storefront product categories"),
		zip.WithTags("storefront"))
	g.Get("/product-variants/:variantid", o.variant,
		zip.WithOperationID("getStoreVariant"),
		zip.WithSummary("Fetch one storefront product variant by id"),
		zip.WithTags("storefront"))
	g.Get("/locales", o.locales,
		zip.WithOperationID("listStoreLocales"),
		zip.WithSummary("List display locales supported by the storefront"),
		zip.WithTags("storefront"))
	g.Get("/payment-providers", o.paymentProviders,
		zip.WithOperationID("listStorePaymentProviders"),
		zip.WithSummary("List payment providers enabled for the storefront"),
		zip.WithTags("storefront"))
	g.Get("/shipping-options", o.shippingOptions,
		zip.WithOperationID("listStoreShippingOptions"),
		zip.WithSummary("List shipping options offered by the storefront"),
		zip.WithTags("storefront"))
}

// ---- Typed Handlers ----

// Lists the organization's storefront sales regions, currencies and enabled countries.
//
// Reads strictly from the authenticated organization's own namespaced store, falling back to
// a derived region from the store's configured currency when no explicit region records exist.
// Requires an Admin, Published (x-publishable-api-key) or ReadStore credential; anonymous
// requests are refused 401 and forged X-Org-Id headers cannot cross tenant boundaries.
func (storefrontOps) regions(ctx context.Context, in *StorePageQuery) (*StoreRegionsOut, error) {
	const op = "list store regions"
	limit, offset := commercestore.NormalizePage(in.Limit, in.Offset)
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreRegionsOut{Regions: []StoreRegion{}, Count: 0, Limit: limit, Offset: offset}, nil
	}
	raw, count, err := commercestore.StorefrontRegions(ctx, org, limit, offset)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := make([]StoreRegion, len(raw))
	for i, r := range raw {
		out[i] = toStoreRegion(r)
	}
	return &StoreRegionsOut{Regions: out, Count: count, Limit: limit, Offset: offset}, nil
}

// Reads one storefront sales region by its identifier inside the authenticated organization.
//
// Answers 404 when the region does not exist in the caller organization's namespace (never
// leaking another tenant's region ids). Requires an Admin, Published (x-publishable-api-key)
// or ReadStore credential; anonymous requests are refused 401.
func (storefrontOps) region(ctx context.Context, in *StoreRegionRef) (*StoreRegionOut, error) {
	const op = "get store region"
	id := strings.TrimSpace(in.RegionID)
	if id == "" {
		return nil, zip.ErrBadRequest(op + ": region id is required")
	}
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound(fmt.Sprintf("Region %q not found", id))
	}
	r, ok, err := commercestore.StorefrontRegion(ctx, org, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	if !ok || r == nil {
		return nil, zip.ErrNotFound(fmt.Sprintf("Region %q not found", id))
	}
	return &StoreRegionOut{Region: toStoreRegion(*r)}, nil
}

// Lists published, non-hidden storefront products for the authenticated organization.
//
// Supports filtering by region_id (currency fallback), handle, q (multi-token keyword search),
// id, collection_id and category_id, sorting via order (title, -title, created_at or newest
// first), and pagination via limit/offset. Hidden and deleted products are never returned.
// Emits tenant-safe cache headers (no-store for authenticated sessions, private + Vary + ETag
// for publishable-key catalog reads). Requires an Admin, Published or ReadStore credential.
func (storefrontOps) products(ctx context.Context, in *StoreProductsQuery) (*StoreProductsOut, error) {
	const op = "list store products"
	limit, offset := commercestore.NormalizePage(in.Limit, in.Offset)
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreProductsOut{Products: []StoreProduct{}, Count: 0, Limit: limit, Offset: offset}, nil
	}
	meta, _ := storefrontMetaFrom(ctx)
	q := commercestore.StorefrontProductsQuery{
		RegionID:      in.RegionID,
		Handle:        in.Handle,
		Q:             in.Q,
		Order:         in.Order,
		IDs:           mergeStrings(splitCSV(in.ID), meta.rawIDs),
		CollectionIDs: mergeStrings(splitCSV(in.CollectionID), meta.rawCollIDs),
		CategoryIDs:   mergeStrings(splitCSV(in.CategoryID), meta.rawCatIDs),
		Limit:         limit,
		Offset:        offset,
	}
	res, err := commercestore.StorefrontProducts(ctx, org, q)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	items := make([]StoreProduct, len(res.Products))
	for i, p := range res.Products {
		items[i] = toStoreProduct(p)
	}
	hdrs := storefrontCacheHeaders(ctx, res.OrgKey, res.CatalogVersion, in.Q, in.RegionID, in.CollectionID, in.CategoryID, res.Limit, res.Offset, in.Order, 30)
	return &StoreProductsOut{
		Products: items,
		Count:    res.Count,
		Limit:    res.Limit,
		Offset:   res.Offset,
		headers:  hdrs,
	}, nil
}

// Reads one published storefront product by its identifier or URL slug inside the authenticated organization.
//
// Hidden, deleted or foreign-tenant products all answer 404 so product ids cannot be probed
// across tenants. Prices are projected in major currency units with region currency fallback.
// Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
func (storefrontOps) product(ctx context.Context, in *StoreProductRef) (*StoreProductOut, error) {
	const op = "get store product"
	id := strings.TrimSpace(in.ProductID)
	if id == "" {
		return nil, zip.ErrBadRequest(op + ": product id is required")
	}
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound(fmt.Sprintf("Product %q not found", id))
	}
	p, ok, err := commercestore.StorefrontProduct(ctx, org, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	if !ok || p == nil {
		return nil, zip.ErrNotFound(fmt.Sprintf("Product %q not found", id))
	}
	return &StoreProductOut{Product: toStoreProduct(*p)}, nil
}

// Returns the compact storefront catalog search index for instant client-side search.
//
// Built from a per-organization cached snapshot of visible (non-deleted, non-hidden) products
// ordered newest first, carrying a deterministic catalog version hash. Emits tenant-safe cache
// headers (no-store for authenticated sessions, private + Vary + ETag for publishable-key reads).
// Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
func (storefrontOps) searchIndex(ctx context.Context, _ *StoreEmptyQuery) (*StoreSearchIndexOut, error) {
	const op = "get store search index"
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreSearchIndexOut{Version: "", Count: 0, Items: []StoreSearchItem{}}, nil
	}
	res, err := commercestore.StorefrontSearchIndex(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	items := make([]StoreSearchItem, len(res.Items))
	for i, it := range res.Items {
		items[i] = StoreSearchItem{
			ID:       it.ID,
			Title:    it.Title,
			Handle:   it.Handle,
			SKU:      it.SKU,
			Price:    it.Price,
			Orig:     it.Orig,
			Currency: it.Currency,
			Thumb:    it.Thumb,
			CollID:   it.CollID,
			Coll:     it.Coll,
			CatID:    it.CatID,
			CatH:     it.CatH,
			VarID:    it.VarID,
			Created:  it.Created,
			Tags:     it.Tags,
		}
	}
	hdrs := storefrontCacheHeaders(ctx, res.OrgKey, res.Version, "", "", "", "", 0, 0, "", 60)
	return &StoreSearchIndexOut{
		Version: res.Version,
		Count:   res.Count,
		Items:   items,
		headers: hdrs,
	}, nil
}

// Lists the authenticated organization's storefront product collections.
//
// Optionally filters by handle or id, sorted by product count descending then title ascending,
// and paginated via limit/offset. Deleted collections are omitted. Strictly scoped to the
// authenticated organization's own namespace. Requires an Admin, Published or ReadStore credential.
func (storefrontOps) collections(ctx context.Context, in *StoreHandlePageQuery) (*StoreCollectionsOut, error) {
	const op = "list store collections"
	limit, offset := commercestore.NormalizePage(in.Limit, in.Offset)
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreCollectionsOut{Collections: []StoreCollection{}, Count: 0, Limit: limit, Offset: offset}, nil
	}
	raw, count, err := commercestore.StorefrontCollections(ctx, org, in.Handle, limit, offset)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := make([]StoreCollection, len(raw))
	for i, co := range raw {
		out[i] = toStoreCollection(co)
	}
	return &StoreCollectionsOut{Collections: out, Count: count, Limit: limit, Offset: offset}, nil
}

// Reads one storefront product collection by its identifier or URL slug.
//
// Answers 404 when the collection is deleted, unknown, or belongs to another organization.
// Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
func (storefrontOps) collection(ctx context.Context, in *StoreCollectionRef) (*StoreCollectionOut, error) {
	const op = "get store collection"
	id := strings.TrimSpace(in.CollectionID)
	if id == "" {
		return nil, zip.ErrBadRequest(op + ": collection id is required")
	}
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound(fmt.Sprintf("Collection %q not found", id))
	}
	co, ok, err := commercestore.StorefrontCollection(ctx, org, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	if !ok || co == nil {
		return nil, zip.ErrNotFound(fmt.Sprintf("Collection %q not found", id))
	}
	return &StoreCollectionOut{Collection: toStoreCollection(*co)}, nil
}

// Lists active, non-internal product categories for the authenticated organization's storefront.
//
// Inactive, internal, and deleted categories are excluded. Optionally filters by handle or id,
// sorted by Rank ascending, and paginated via limit/offset. Strictly scoped to the authenticated
// organization's namespace. Requires an Admin, Published or ReadStore credential.
func (storefrontOps) categories(ctx context.Context, in *StoreHandlePageQuery) (*StoreCategoriesOut, error) {
	const op = "list store categories"
	limit, offset := commercestore.NormalizePage(in.Limit, in.Offset)
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreCategoriesOut{ProductCategories: []StoreCategory{}, Count: 0, Limit: limit, Offset: offset}, nil
	}
	raw, count, err := commercestore.StorefrontCategories(ctx, org, in.Handle, limit, offset)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := make([]StoreCategory, len(raw))
	for i, cat := range raw {
		out[i] = toStoreCategory(cat)
	}
	return &StoreCategoriesOut{ProductCategories: out, Count: count, Limit: limit, Offset: offset}, nil
}

// Reads one sellable storefront product variant by its identifier.
//
// Answers 404 when the variant is deleted, unknown, or belongs to another organization.
// Pricing is projected in major currency units using the variant's currency or the store's
// default region currency. Requires an Admin, Published or ReadStore credential.
func (storefrontOps) variant(ctx context.Context, in *StoreVariantRef) (*StoreVariantOut, error) {
	const op = "get store variant"
	id := strings.TrimSpace(in.VariantID)
	if id == "" {
		return nil, zip.ErrBadRequest(op + ": variant id is required")
	}
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound(fmt.Sprintf("Variant %q not found", id))
	}
	v, ok, err := commercestore.StorefrontVariant(ctx, org, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	if !ok || v == nil {
		return nil, zip.ErrNotFound(fmt.Sprintf("Variant %q not found", id))
	}
	return &StoreVariantOut{Variant: toStoreVariant(*v)}, nil
}

// Lists the display locales derived from the authenticated organization's storefront regions.
//
// Maps configured region countries to BCP 47 locale tags (e.g. en-IE, en-GB, en-US), falling
// back to en-US when no mapped country is present. Requires an Admin, Published or ReadStore
// credential.
func (storefrontOps) locales(ctx context.Context, _ *StoreEmptyQuery) (*StoreLocalesOut, error) {
	const op = "list store locales"
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreLocalesOut{Locales: []StoreLocale{{Code: "en-US", Name: "English"}}}, nil
	}
	raw, err := commercestore.StorefrontLocales(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := make([]StoreLocale, len(raw))
	for i, l := range raw {
		out[i] = StoreLocale{Code: l.Code, Name: l.Name}
	}
	return &StoreLocalesOut{Locales: out}, nil
}

// Lists the payment providers enabled for the authenticated organization's storefront.
//
// Strictly read-only and exposes only provider identifiers and enabled flags (never secrets
// or credentials). Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
func (storefrontOps) paymentProviders(ctx context.Context, _ *StoreEmptyQuery) (*StorePaymentProvidersOut, error) {
	const op = "list store payment providers"
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		providers := []StorePaymentProvider{{ID: "pp_system_default", IsEnabled: true}}
		return &StorePaymentProvidersOut{PaymentProviders: providers, Count: len(providers)}, nil
	}
	raw, err := commercestore.StorefrontPaymentProviders(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := make([]StorePaymentProvider, len(raw))
	for i, p := range raw {
		out[i] = StorePaymentProvider{ID: p.ID, IsEnabled: p.IsEnabled}
	}
	return &StorePaymentProvidersOut{PaymentProviders: out, Count: len(out)}, nil
}

// Lists non-deleted shipping options offered by the authenticated organization's storefront.
//
// Amounts are projected in major currency units of the store's default region and sorted by
// amount ascending, then name ascending. Strictly scoped to the authenticated organization's
// namespace. Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
func (storefrontOps) shippingOptions(ctx context.Context, _ *StoreEmptyQuery) (*StoreShippingOptionsOut, error) {
	const op = "list store shipping options"
	org, found, err := storefrontOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return &StoreShippingOptionsOut{ShippingOptions: []StoreShippingOption{}, Count: 0}, nil
	}
	raw, err := commercestore.StorefrontShippingOptions(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := make([]StoreShippingOption, len(raw))
	for i, s := range raw {
		out[i] = StoreShippingOption{
			ID:         s.ID,
			Name:       s.Name,
			PriceType:  s.PriceType,
			Amount:     s.Amount,
			ProviderID: s.ProviderID,
		}
	}
	return &StoreShippingOptionsOut{ShippingOptions: out, Count: len(out)}, nil
}

// storefrontETagMatches implements RFC 9110 §13.1.2 weak comparison for
// If-None-Match so both exact strong ETags ("...") and proxy-weakened ETags
// (W/"...") trigger 304 Not Modified without a response body.
func storefrontETagMatches(header, etag string) bool {
	if strings.TrimSpace(header) == "*" {
		return true
	}
	want := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	if want == "" {
		return false
	}
	for part := range strings.SplitSeq(header, ",") {
		got := strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if got == want {
			return true
		}
	}
	return false
}
