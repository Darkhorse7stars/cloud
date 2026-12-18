// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	commercedatastore "hanzo.ai/commerce/datastore"
	cartmodel "hanzo.ai/commerce/models/cart"
	"hanzo.ai/commerce/models/coupon"
	"hanzo.ai/commerce/models/lineitem"
	"hanzo.ai/commerce/models/types/currency"
	commerceorg "hanzo.ai/commerce/pkg/org"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// The shopper surface: what a shopping agent may do with the CALLER'S OWN carts,
// and nothing else. Each test names a promise the surface makes.

// shopper is a signed-in person acting in org.
func shopper(org, user string) context.Context {
	return zip.WithCaller(context.Background(), zip.Caller{Org: org, User: user})
}

// stocked seeds one active cart of user's in org, holding two units of a part priced
// 12000 cents, with no discount.
func stocked(t *testing.T, org, user string) string {
	t.Helper()
	ctx := context.Background()
	o, err := commerceorg.Resolve(ctx, org)
	if err != nil {
		t.Fatalf("resolve %s: %v", org, err)
	}
	c := cartmodel.New(commercedatastore.New(o.Namespaced(ctx)))
	c.Status, c.UserId, c.Currency = cartmodel.Active, user, currency.USD
	li := lineitem.LineItem{ProductId: "p_splitter", ProductName: "Front splitter", ProductSKU: "CF-FS-1", Quantity: 2}
	li.Price = 12000 // a field of the embedded cached values, so set after the literal
	c.Items = []lineitem.LineItem{li}
	if err := c.Create(); err != nil {
		t.Fatalf("seed cart: %v", err)
	}
	return c.Id()
}

func shopStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var h *zip.HTTPError
	if errors.As(err, &h) {
		return h.Status
	}
	return -1
}

func TestAnotherOrgsCallerCannotReadOrChangeACart(t *testing.T) {
	boot(t)
	mine, theirs := fresh("shop-a"), fresh("shop-b")
	id := stocked(t, mine, "ada")
	o := shopOps{}

	stranger := shopper(theirs, "ada") // same user id, other org
	if _, err := o.read(stranger, &CartRef{ID: id}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("read across orgs: %v, want 404", err)
	}
	if _, err := o.set(stranger, &ShopItemSet{ID: id, Variant: "p_splitter", Quantity: 5}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("set across orgs: %v, want 404", err)
	}
	if _, err := o.quote(stranger, &CartRef{ID: id}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("quote across orgs: %v, want 404", err)
	}

	// A different person in the SAME org is no better off: a cart is its shopper's.
	other := shopper(mine, "grace")
	if _, err := o.read(other, &CartRef{ID: id}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("read by another shopper: %v, want 404", err)
	}
	if _, err := o.set(other, &ShopItemSet{ID: id, Product: "p_splitter", Quantity: 9}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("set by another shopper: %v, want 404", err)
	}
	got, err := o.read(shopper(mine, "ada"), &CartRef{ID: id})
	if err != nil || got.Cart.Items[0].Quantity != 2 {
		t.Fatalf("the owner's cart was touched: %+v, %v", got, err)
	}
}

func TestAnUnknownCartOrItemIsAnErrorNotInventedData(t *testing.T) {
	boot(t)
	org := fresh("shop-c")
	id := stocked(t, org, "ada")
	o := shopOps{}
	me := shopper(org, "ada")

	if _, err := o.read(me, &CartRef{ID: "no-such-cart"}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("unknown cart: %v, want 404", err)
	}
	if _, err := o.quote(me, &CartRef{ID: "no-such-cart"}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("quote of unknown cart: %v, want 404", err)
	}
	if _, err := o.set(me, &ShopItemSet{ID: id, Product: "no-such-part", Quantity: 1}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("unknown part: %v, want 400", err)
	}
	got, _ := o.read(me, &CartRef{ID: id})
	if len(got.Cart.Items) != 1 {
		t.Errorf("a refused add left %d lines, want the 1 it had", len(got.Cart.Items))
	}
}

func TestACancelledCallDoesNothing(t *testing.T) {
	boot(t)
	org := fresh("shop-d")
	id := stocked(t, org, "ada")
	o := shopOps{}
	ctx, cancel := context.WithCancel(shopper(org, "ada"))
	cancel()

	if _, err := o.read(ctx, &CartRef{ID: id}); err == nil {
		t.Error("read on a cancelled context answered")
	}
	if _, err := o.set(ctx, &ShopItemSet{ID: id, Product: "p_splitter", Quantity: 7}); err == nil {
		t.Error("set on a cancelled context answered")
	}
	if _, err := o.quote(ctx, &CartRef{ID: id}); err == nil {
		t.Error("quote on a cancelled context answered")
	}
	got, err := o.read(shopper(org, "ada"), &CartRef{ID: id})
	if err != nil || got.Cart.Items[0].Quantity != 2 {
		t.Fatalf("a cancelled set changed the cart: %+v, %v", got, err)
	}
}

func TestEveryAnswerSaysWhereItCameFromAndWhen(t *testing.T) {
	boot(t)
	org := fresh("shop-e")
	id := stocked(t, org, "ada")
	o := shopOps{}
	me := shopper(org, "ada")
	before := time.Now().UTC().Add(-time.Second)

	read, err := o.read(me, &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	list, err := o.list(me, &ShopCartQuery{})
	if err != nil {
		t.Fatal(err)
	}
	quote, err := o.quote(me, &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	set, err := o.set(me, &ShopItemSet{ID: id, Product: "p_splitter", Quantity: 3})
	if err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string][2]string{
		"read": {read.Source, read.AsOf}, "list": {list.Source, list.AsOf},
		"quote": {quote.Source, quote.AsOf}, "set": {set.Source, set.AsOf},
	} {
		if !strings.HasPrefix(a[0], "commerce.cart") {
			t.Errorf("%s source = %q, want the store it was read from", name, a[0])
		}
		ts, err := time.Parse(time.RFC3339, a[1])
		if err != nil || ts.Before(before) {
			t.Errorf("%s as_of = %q (%v), want now", name, a[1], err)
		}
	}
	if list.Count != 1 || len(list.Carts) != 1 || list.Carts[0].ID != id {
		t.Errorf("the shopper's carts = %+v, want just their own", list)
	}
	if set.Cart.Items[0].Quantity != 3 {
		t.Errorf("set quantity = %d, want 3", set.Cart.Items[0].Quantity)
	}
}

func TestAQuoteIsComputedFromTheLinesAndPricesNothingItDoesNotKnow(t *testing.T) {
	boot(t)
	org := fresh("shop-f")
	id := stocked(t, org, "ada")
	q, err := shopOps{}.quote(shopper(org, "ada"), &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if q.MerchandiseCents != 24000 || q.DiscountCents != 0 || q.SubtotalCents != 24000 {
		t.Errorf("quote = %+v, want 24000 - 0 = 24000", q)
	}
	if len(q.Lines) != 1 || q.Lines[0].UnitCents != 12000 || q.Lines[0].LineCents != 24000 || q.Lines[0].Quantity != 2 {
		t.Errorf("quote lines = %+v", q.Lines)
	}
	if q.Final || q.ShippingAndTaxIncluded {
		t.Errorf("a quote claims to be final or to include shipping and tax: %+v", q)
	}
}

func TestACartHeldByNobodyIsNoShoppersCart(t *testing.T) {
	boot(t)
	org := fresh("shop-g")
	guest := stocked(t, org, "")
	if _, err := (shopOps{}).read(shopper(org, "ada"), &CartRef{ID: guest}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("a guest cart read by a shopper: %v, want 404", err)
	}
}

// The group has no way to take money, and no way to grow one by accident: every route
// it registers must be one of the ten below. Another is a decision, made here.
func TestTheShopGroupRegistersExactlyTheAllowedRoutes(t *testing.T) {
	app := zip.New(zip.Config{Logger: luxlog.NewNoOpLogger(), DisableStartupMessage: true})
	exposeShop(app)
	allowed := map[string]bool{
		"GET " + shopPrefix + "/carts":           true,
		"POST " + shopPrefix + "/carts":          true,
		"GET " + shopPrefix + "/carts/:id":       true,
		"POST " + shopPrefix + "/carts/:id/item": true,
		"GET " + shopPrefix + "/carts/:id/quote": true,
		"GET " + shopPrefix + "/fit":             true,
		"GET " + shopPrefix + "/fits":            true,
		"GET " + shopPrefix + "/products/:id":    true,
		"GET " + shopPrefix + "/orders":          true,
		"GET " + shopPrefix + "/orders/:id":      true,
	}
	seen := map[string]bool{}
	for _, r := range app.Fiber().GetRoutes() {
		if r.Path == "" || r.Path == "/" || r.Method == "HEAD" || r.Method == "OPTIONS" {
			continue // the app's own catch-alls, not a route of this group
		}
		key := r.Method + " " + strings.TrimSuffix(r.Path, "/")
		if !strings.HasPrefix(r.Path, shopPrefix) {
			t.Errorf("exposeShop registered %s outside its group", key)
			continue
		}
		if !allowed[key] {
			t.Errorf("shop route %s is not on the allowlist: the model must never authorise payment", key)
		}
		seen[key] = true
	}
	for k := range allowed {
		if !seen[k] {
			t.Errorf("allowed shop route %s is not registered", k)
		}
	}
}

func lineOf(price int64, qty int, cur currency.Type, free bool) lineitem.LineItem {
	li := lineitem.LineItem{ProductId: "p_x", ProductName: "Part", Quantity: qty, Free: free}
	li.Price, li.Currency = currency.Cents(price), cur
	return li
}

// shopSeeded stores a cart of user's in org with exactly these lines, a stale stored tally
// and whatever coupons or discount the test names.
func shopSeeded(t *testing.T, org, user string, cur currency.Type, mutate func(*cartmodel.Cart), lines ...lineitem.LineItem) string {
	t.Helper()
	ctx := context.Background()
	o, err := commerceorg.Resolve(ctx, org)
	if err != nil {
		t.Fatalf("resolve %s: %v", org, err)
	}
	c := cartmodel.New(commercedatastore.New(o.Namespaced(ctx)))
	c.Status, c.UserId, c.Currency, c.Items = cartmodel.Active, user, cur, lines
	c.Subtotal, c.Total, c.LineTotal = 999, 999, 999 // stale: SetItem never refreshes them
	if mutate != nil {
		mutate(c)
	}
	if err := c.Create(); err != nil {
		t.Fatalf("seed cart: %v", err)
	}
	return c.Id()
}

func TestAQuoteRefusesLinesPricedInAnotherCurrency(t *testing.T) {
	boot(t)
	org := fresh("shop-h")
	id := shopSeeded(t, org, "ada", currency.EUR, nil, lineOf(1000, 1, currency.EUR, false), lineOf(1000, 1, currency.USD, false))
	if _, err := (shopOps{}).quote(shopper(org, "ada"), &CartRef{ID: id}); shopStatus(err) != http.StatusUnprocessableEntity {
		t.Errorf("a mixed-currency quote: %v, want 422", err)
	}
}

func TestAnAbsurdQuantityIsRefusedAndAHugeLineCannotOverflowAQuote(t *testing.T) {
	boot(t)
	org := fresh("shop-i")
	id := stocked(t, org, "ada")
	if _, err := (shopOps{}).set(shopper(org, "ada"), &ShopItemSet{ID: id, Product: "p_splitter", Quantity: 1_000_000}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("an absurd quantity: %v, want 400", err)
	}
	huge := shopSeeded(t, org, "ada", currency.USD, nil, lineOf(1<<40, 1<<40, currency.USD, false))
	q, err := shopOps{}.quote(shopper(org, "ada"), &CartRef{ID: huge})
	if shopStatus(err) != http.StatusUnprocessableEntity {
		t.Errorf("an overflowing quote: %+v, %v, want 422 and nothing", q, err)
	}
}

func TestReadingACartAndQuotingItAgree(t *testing.T) {
	boot(t)
	org := fresh("shop-j")
	id := shopSeeded(t, org, "ada", currency.USD, nil, lineOf(5000, 2, currency.USD, false), lineOf(3000, 1, currency.USD, true))
	me := shopper(org, "ada")
	got, err := shopOps{}.read(me, &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	q, err := shopOps{}.quote(me, &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if q.SubtotalCents != 10000 {
		t.Fatalf("quote subtotal = %d, want 10000 (the free line costs nothing)", q.SubtotalCents)
	}
	if !got.Cart.Priced || *got.Cart.SubtotalCents != q.SubtotalCents || *got.Cart.LineTotalCents != q.MerchandiseCents || *got.Cart.TotalCents != q.SubtotalCents {
		t.Errorf("read says %+v, quote says %+v: one cart, two answers (the stored tally is stale)", got.Cart, q)
	}
	list, _ := shopOps{}.list(me, &ShopCartQuery{})
	if list.Carts[0].SubtotalCents == nil || *list.Carts[0].SubtotalCents != q.SubtotalCents {
		t.Errorf("list subtotal = %v, want %d", list.Carts[0].SubtotalCents, q.SubtotalCents)
	}
}

func TestACartWithADiscountOrCouponCannotBeQuoted(t *testing.T) {
	boot(t)
	org := fresh("shop-k")
	disc := shopSeeded(t, org, "ada", currency.USD, func(c *cartmodel.Cart) { c.Discount = 500 }, lineOf(1000, 1, currency.USD, false))
	coup := shopSeeded(t, org, "ada", currency.USD, func(c *cartmodel.Cart) { c.Coupons = []coupon.Coupon{{}} }, lineOf(1000, 1, currency.USD, false))
	for name, id := range map[string]string{"discount": disc, "coupon": coup} {
		if _, err := (shopOps{}).quote(shopper(org, "ada"), &CartRef{ID: id}); shopStatus(err) != http.StatusUnprocessableEntity {
			t.Errorf("%s: quote %v, want 422", name, err)
		}
		got, err := shopOps{}.read(shopper(org, "ada"), &CartRef{ID: id})
		if err != nil || got.Cart.Priced || got.Cart.Unpriced == "" || got.Cart.TotalCents != nil {
			t.Errorf("%s: read %+v, %v, want the cart unpriced, no total published", name, got, err)
		}
	}
}

func TestNoSubjectIsNotTheSubjectOfAGuestCart(t *testing.T) {
	boot(t)
	org := fresh("shop-l")
	guest := stocked(t, org, "")
	nobody := zip.WithCaller(context.Background(), zip.Caller{Org: org, User: ""})
	for name, err := range map[string]error{
		"read":  func() error { _, e := shopOps{}.read(nobody, &CartRef{ID: guest}); return e }(),
		"list":  func() error { _, e := shopOps{}.list(nobody, &ShopCartQuery{}); return e }(),
		"open":  func() error { _, e := shopOps{}.open(nobody, &ShopCartOpen{}); return e }(),
		"quote": func() error { _, e := shopOps{}.quote(nobody, &CartRef{ID: guest}); return e }(),
		"set": func() error {
			_, e := shopOps{}.set(nobody, &ShopItemSet{ID: guest, Product: "p_x", Quantity: 1})
			return e
		}(),
	} {
		if shopStatus(err) != http.StatusForbidden {
			t.Errorf("%s with no subject: %v, want 403", name, err)
		}
	}
}

func TestAnOpenedCartIsTheCallersAndNoOnesElse(t *testing.T) {
	boot(t)
	org := fresh("shop-m")
	me := shopper(org, "ada")
	opened, err := shopOps{}.open(me, &ShopCartOpen{Currency: "EUR"})
	if err != nil {
		t.Fatal(err)
	}
	if opened.Cart.User != "ada" || opened.Cart.Currency != "eur" || opened.Source == "" || opened.AsOf == "" {
		t.Errorf("opened = %+v", opened)
	}
	if got, err := (shopOps{}).read(me, &CartRef{ID: opened.Cart.ID}); err != nil || got.Cart.ID != opened.Cart.ID {
		t.Errorf("the owner cannot read it back: %v", err)
	}
	if _, err := (shopOps{}).read(shopper(org, "grace"), &CartRef{ID: opened.Cart.ID}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("another shopper read it: %v", err)
	}
}

func TestOnlyAnActiveCartCanBeChanged(t *testing.T) {
	boot(t)
	org := fresh("shop-n")
	for _, st := range []cartmodel.Status{cartmodel.Ordered, cartmodel.Discarded} {
		id := shopSeeded(t, org, "ada", currency.USD, func(c *cartmodel.Cart) { c.Status = st }, lineOf(1000, 1, currency.USD, false))
		if _, err := (shopOps{}).set(shopper(org, "ada"), &ShopItemSet{ID: id, Product: "p_x", Quantity: 2}); shopStatus(err) != http.StatusConflict {
			t.Errorf("set on a %s cart: %v, want 409", st, err)
		}
	}
}

// A support session is an operator acting AS the shopper. It may look at what the
// shopper sees; it may not change the shopper's cart.
func TestASupportSessionMayReadButNotWriteAShoppersCart(t *testing.T) {
	boot(t)
	org := fresh("shop-o")
	id := stocked(t, org, "ada")
	support := zip.WithCaller(context.Background(), zip.Caller{Org: org, User: "ada", ActedBy: "admin/z"})
	if _, err := (shopOps{}).read(support, &CartRef{ID: id}); err != nil {
		t.Errorf("a support read: %v", err)
	}
	if _, err := (shopOps{}).set(support, &ShopItemSet{ID: id, Product: "p_splitter", Quantity: 9}); shopStatus(err) != http.StatusForbidden {
		t.Errorf("a support set: %v, want 403", err)
	}
	if _, err := (shopOps{}).open(support, &ShopCartOpen{}); shopStatus(err) != http.StatusForbidden {
		t.Errorf("a support open: %v, want 403", err)
	}
	got, _ := shopOps{}.read(shopper(org, "ada"), &CartRef{ID: id})
	if got.Cart.Items[0].Quantity != 2 {
		t.Errorf("a refused support set changed the cart: %d", got.Cart.Items[0].Quantity)
	}
}

func TestTheListPageCountsOnlyTheCallersCarts(t *testing.T) {
	boot(t)
	org := fresh("shop-p")
	for i := 0; i < 3; i++ {
		stocked(t, org, "ada")
	}
	stocked(t, org, "grace")
	got, err := shopOps{}.list(shopper(org, "ada"), &ShopCartQuery{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 3 || len(got.Carts) != 2 {
		t.Errorf("list = count %d page %d (%v), want 3 owned and a page of 2", got.Count, len(got.Carts), err)
	}
}

// shopWire is what a client parses: v as the JSON map it answers.
func shopWire(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

var totalKeys = []string{"lineTotalCents", "discountCents", "subtotalCents", "shippingCents", "taxCents", "totalCents"}

// An unpriced cart must never read as free: its JSON has no totals at all, and says so,
// whether it is read or listed.
func TestAnUnpricedCartPublishesNoTotalsAndListAgreesWithRead(t *testing.T) {
	boot(t)
	org := fresh("shop-q")
	id := shopSeeded(t, org, "ada", currency.USD, func(c *cartmodel.Cart) { c.Coupons = []coupon.Coupon{{}} }, lineOf(1000, 1, currency.USD, false))
	me := shopper(org, "ada")
	got, err := shopOps{}.read(me, &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	list, err := shopOps{}.list(me, &ShopCartQuery{})
	if err != nil || len(list.Carts) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	read := shopWire(t, got)["cart"].(map[string]any)
	listed := shopWire(t, list)["carts"].([]any)[0].(map[string]any)
	for name, m := range map[string]map[string]any{"read": read, "list": listed} {
		if m["priced"] != false || m["unpriced"] == nil || m["unpriced"] == "" {
			t.Errorf("%s: priced/unpriced = %v/%v, want false and a reason", name, m["priced"], m["unpriced"])
		}
		if m["shipping_and_tax_included"] != false {
			t.Errorf("%s: shipping_and_tax_included = %v, want false", name, m["shipping_and_tax_included"])
		}
		for _, k := range totalKeys {
			if _, there := m[k]; there {
				t.Errorf("%s: an unpriced cart publishes %s", name, k)
			}
		}
	}
}

// A priced cart says what its totals do not include.
func TestAPricedCartSaysShippingAndTaxAreNotIncluded(t *testing.T) {
	boot(t)
	org := fresh("shop-r")
	id := stocked(t, org, "ada")
	m := shopWire(t, mustRead(t, shopper(org, "ada"), id))["cart"].(map[string]any)
	if m["priced"] != true || m["shipping_and_tax_included"] != false || m["subtotalCents"] == nil {
		t.Errorf("priced cart = %v", m)
	}
}

func mustRead(t *testing.T, ctx context.Context, id string) *ShopCart {
	t.Helper()
	got, err := shopOps{}.read(ctx, &CartRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	return got
}
