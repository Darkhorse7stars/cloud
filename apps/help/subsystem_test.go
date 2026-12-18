package help

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/internal/planetest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// mountPublic mounts the framework engine + the /v1/help public plane, pinning the
// public-center org via the env override so the test is hermetic (independent of any
// ambient CLOUD_HELP_PUBLIC_ORG or brand). An empty publicOrg exercises fail-closed.
func mountPublic(t *testing.T, publicOrg string) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_HELP_PUBLIC_ORG", publicOrg)
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	deps := cloud.Deps{}
	// The lane is enabled for every org here; the gate is tested in apps/framework.
	planetest.Manager(t)
	planetest.Entitled(t, func(_, product string) bool { return product == Module })
	if err := framework.Use(app, deps); err != nil {
		t.Fatalf("mount framework: %v", err)
	}
	if err := Use(app, deps); err != nil {
		t.Fatalf("mount help: %v", err)
	}
	t.Cleanup(func() { _ = framework.Shutdown() })
	return app
}

// seedArticle installs help in org (owner-seeding the caller as System Manager) and
// creates one article through the generic role-gated surface — the agent authoring
// path — so the public-plane read tests read real, agent-authored data.
func seedArticle(t *testing.T, app *zip.App, org, slug, title, status string, public bool) {
	t.Helper()
	call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)
	body := map[string]any{"title": title, "slug": slug, "status": status, "is_public": public, "body": "BODY:" + slug}
	if code, raw := call(t, app, http.MethodPost, "/v1/framework/"+DTArticle.String(), org, body); code != http.StatusCreated {
		t.Fatalf("seed article %q want 201, got %d (%s)", slug, code, raw)
	}
}

// anon issues an UNAUTHENTICATED request to the public plane, optionally with a
// spoofed X-Org-Id/X-User-Id to prove the plane ignores client-supplied identity.
func anon(t *testing.T, app *zip.App, method, path string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// anonRaw is anon for a body that is NOT valid JSON — the input a typed op's
// decoder would otherwise refuse before the handler's own gates ran.
func anonRaw(t *testing.T, app *zip.App, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func dataArray(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var res struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode {data:[]}: %v (%s)", err, raw)
	}
	return res.Data
}

// TestPublicKB_PublishedOnly proves the public knowledge base exposes ONLY
// status=Published AND is_public=1 articles — a Draft or an internal (agent-only)
// article never appears in the list and 404s on a direct fetch.
func TestPublicKB_PublishedOnly(t *testing.T) {
	const org = "acme"
	app := mountPublic(t, org)
	seedArticle(t, app, org, "getting-started", "Getting Started", "Published", true) // visible
	seedArticle(t, app, org, "internal-runbook", "Runbook", "Published", false)       // published but PRIVATE
	seedArticle(t, app, org, "draft-note", "Draft Note", "Draft", true)               // public flag but DRAFT

	code, raw := anon(t, app, http.MethodGet, "/v1/help/articles", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list articles want 200, got %d (%s)", code, raw)
	}
	list := dataArray(t, raw)
	if len(list) != 1 || list[0]["slug"] != "getting-started" {
		t.Fatalf("public KB must show ONLY the published+public article, got %+v", list)
	}
	// list projection must NOT carry the body (light card).
	if _, hasBody := list[0]["body"]; hasBody {
		t.Fatalf("list card must not include body, got %+v", list[0])
	}

	// The visible article: detail has the body.
	if code, raw := anon(t, app, http.MethodGet, "/v1/help/articles/getting-started", nil, nil); code != http.StatusOK {
		t.Fatalf("get public article want 200, got %d (%s)", code, raw)
	} else {
		var d map[string]any
		_ = json.Unmarshal(raw, &d)
		if d["body"] != "BODY:getting-started" {
			t.Fatalf("public article detail must include body, got %+v", d)
		}
	}

	// The private and the draft articles: 404 on direct fetch (fail-closed).
	for _, slug := range []string{"internal-runbook", "draft-note"} {
		if code, _ := anon(t, app, http.MethodGet, "/v1/help/articles/"+slug, nil, nil); code != http.StatusNotFound {
			t.Fatalf("non-public article %q must 404 on direct fetch, got %d", slug, code)
		}
	}
}

// TestPublicKB_CrossTenantIsolation proves the public plane serves EXACTLY the
// configured public org — never another tenant's data — and that a spoofed
// X-Org-Id/X-User-Id is ignored (the org is server-fixed, not client-chosen).
func TestPublicKB_CrossTenantIsolation(t *testing.T) {
	const pub = "acme"
	app := mountPublic(t, pub)
	seedArticle(t, app, pub, "acme-doc", "Acme Doc", "Published", true)
	// A DIFFERENT tenant with its OWN published+public article — must never surface.
	seedArticle(t, app, "evil", "evil-doc", "Evil Doc", "Published", true)

	// Spoofed identity headers pointing at the other tenant must be IGNORED.
	spoof := map[string]string{"X-Org-Id": "evil", "X-User-Id": "u_evil"}
	code, raw := anon(t, app, http.MethodGet, "/v1/help/articles", nil, spoof)
	if code != http.StatusOK {
		t.Fatalf("list want 200, got %d (%s)", code, raw)
	}
	list := dataArray(t, raw)
	if len(list) != 1 || list[0]["slug"] != "acme-doc" {
		t.Fatalf("public plane must serve ONLY the configured org (acme), never spoofed evil; got %+v", list)
	}
	// evil's article, by its real slug, must 404 on the public plane (wrong tenant).
	if code, _ := anon(t, app, http.MethodGet, "/v1/help/articles/evil-doc", nil, spoof); code != http.StatusNotFound {
		t.Fatalf("cross-tenant article must 404, got %d", code)
	}
}

// TestPublicIntake_CreatesTicketAndThread proves an anonymous customer submission
// lands a ticket (Open, source portal, customer email) in the public org AND an
// opening conversation message linked to it — verified through the agent surface.
func TestPublicIntake_CreatesTicketAndThread(t *testing.T) {
	const org = "acme"
	app := mountPublic(t, org)
	// Install help in the public org (owner-seed the agent identity used below to verify).
	call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)

	code, raw := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{
		"subject": "Cannot sign in", "email": "bob@example.com", "description": "the login button does nothing",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("file ticket want 201, got %d (%s)", code, raw)
	}
	var res struct {
		Ticket string `json:"ticket"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &res)
	if res.Status != "Open" {
		t.Fatalf("intake must return Open status, got %+v", res)
	}
	// The customer-facing ref is opaque + random — NEVER the monotonic internal name,
	// so an anonymous submitter cannot read the org's ticket volume (German-tank).
	if !strings.HasPrefix(res.Ticket, "tkt_") {
		t.Fatalf("intake must return an opaque tkt_ reference, got %q", res.Ticket)
	}
	if strings.HasPrefix(res.Ticket, "hd-tkt-") {
		t.Fatalf("intake must NOT return the monotonic internal name, got %q", res.Ticket)
	}

	// Resolve the ticket on the agent surface by its public_ref: it is Open,
	// portal-sourced, carries the customer email, and its INTERNAL name is the hidden
	// monotonic id (never handed to the customer).
	_, traw := call(t, app, http.MethodGet, `/v1/framework/`+DTTicket.String()+`?filters={"public_ref":"`+res.Ticket+`"}`, org, nil)
	tickets := dataArray(t, traw)
	if len(tickets) != 1 {
		t.Fatalf("exactly one ticket must carry the public_ref, got %+v", tickets)
	}
	tk := tickets[0]
	if tk["status"] != "Open" || tk["source"] != "portal" || tk["customer"] != "bob@example.com" {
		t.Fatalf("filed ticket must be Open/portal/bob, got %+v", tk)
	}
	name, _ := tk["name"].(string)
	if !strings.HasPrefix(name, "hd-tkt-") {
		t.Fatalf("internal ticket name must be the monotonic series, got %q", name)
	}

	// And an opening conversation message linked to that ticket (by INTERNAL name),
	// from the customer.
	_, craw := call(t, app, http.MethodGet, `/v1/framework/`+DTCommunication.String()+`?filters={"ticket":"`+name+`"}`, org, nil)
	comms := dataArray(t, craw)
	if len(comms) != 1 || comms[0]["sender_type"] != "customer" || comms[0]["sender"] != "bob@example.com" {
		t.Fatalf("intake must record ONE opening customer message, got %+v", comms)
	}
}

// TestPublicIntake_Validation proves the intake rejects a missing subject or email
// with 400 (an unauthenticated write must validate its input).
func TestPublicIntake_Validation(t *testing.T) {
	const org = "acme"
	app := mountPublic(t, org)
	call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)

	if code, _ := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{"email": "x@y.z"}, nil); code != http.StatusBadRequest {
		t.Fatalf("missing subject want 400, got %d", code)
	}
	if code, _ := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{"subject": "hi"}, nil); code != http.StatusBadRequest {
		t.Fatalf("missing email want 400, got %d", code)
	}
}

// TestPublicIntake_FailsClosedNotConfigured proves that when the public org has NOT
// installed the help module, intake fails closed with 503 (not a 500, not a silent
// success) — the desk is simply not configured for that org.
func TestPublicIntake_FailsClosedNotConfigured(t *testing.T) {
	app := mountPublic(t, "acme") // public org set, but help NEVER installed in it
	code, _ := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{
		"subject": "hi", "email": "x@y.z", "description": "hello",
	}, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("intake with help not installed want 503, got %d", code)
	}
}

// TestPublicPlaneServesTheBrandsOrg states what an unconfigured deployment does:
// with no CLOUD_HELP_PUBLIC_ORG, publicOrg falls back to the BRAND, and the brand
// always resolves — cloud.Brand answers DefaultBrand when nothing is set — so the
// plane is live under that org rather than inert.
//
// It replaces a test that asserted the opposite. That one built its state by
// handing Use an empty Deps.Brand, which no deployment could produce (cfg.Brand
// has always been environ.Or("CLOUD_BRAND", DefaultBrand)), so the fail-closed
// branch it pinned was already unreachable in production. Making the plane require
// an explicit org is a decision about exposure and belongs in the code, not here.
func TestPublicPlaneServesTheBrandsOrg(t *testing.T) {
	app := mountPublic(t, "") // no override → publicOrg falls back to the brand
	if code, _ := anon(t, app, http.MethodGet, "/v1/help/articles", nil, nil); code != http.StatusOK {
		t.Fatalf("articles under the brand's org want 200, got %d", code)
	}
	if code, _ := anon(t, app, http.MethodGet, "/v1/help/categories", nil, nil); code != http.StatusOK {
		t.Fatalf("categories under the brand's org want 200, got %d", code)
	}
	// Intake answers 503, not 404: the org is named, so the plane is live and the
	// refusal is the Help model not being installed for it — a different gate, and
	// the one apps/framework owns.
	if code, _ := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{"subject": "hi", "email": "x@y.z", "description": "d"}, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("intake under the brand's org want 503 (model not installed), got %d", code)
	}
}

// TestPublicPlane_NoSharedBucketGlobalThrottle proves the public plane does NOT impose
// an app-level per-IP rate limit. Behind hanzoai/ingress every customer shares ONE
// socket peer (the ingress), so a per-IP limiter would key them all to one bucket and
// globally throttle the whole KB + intake (a trivial DoS). Edge limiting is the
// ingress's job; the app must not re-throttle. Far more requests than the OLD app
// limits (120 reads / 10 intakes per minute) succeed from a single peer.
func TestPublicPlane_NoSharedBucketGlobalThrottle(t *testing.T) {
	const org = "acme"
	app := mountPublic(t, org)
	call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)
	seedArticle(t, app, org, "kb-1", "KB One", "Published", true)

	// Reads: 200 (> the old 120/min shared cap) must all avoid 429.
	for i := range 200 {
		if code, _ := anon(t, app, http.MethodGet, "/v1/help/articles", nil, nil); code == http.StatusTooManyRequests {
			t.Fatalf("public read #%d returned 429 — a shared-bucket global throttle is back", i)
		}
	}
	// Intake: 40 (> the old 10/min shared cap) must all succeed (201), never 429.
	for i := range 40 {
		code, raw := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{
			"subject": "s", "email": "x@y.z", "description": "d",
		}, nil)
		if code == http.StatusTooManyRequests {
			t.Fatalf("intake #%d returned 429 — a shared-bucket global throttle is back", i)
		}
		if code != http.StatusCreated {
			t.Fatalf("intake #%d want 201, got %d (%s)", i, code, raw)
		}
	}
}

// TestPublicKB_CategoriesGatedToPublicArticles proves /categories exposes ONLY sections
// that front a Published + public article — an internal category (no public article, or
// only Draft/private ones) never leaks its name or description.
func TestPublicKB_CategoriesGatedToPublicArticles(t *testing.T) {
	const org = "acme"
	app := mountPublic(t, org)
	call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)

	mkCategory(t, app, org, "guides", "Public guides")
	mkCategory(t, app, org, "internal-ops", "Secret internal runbooks")

	// A published+public article fronts "guides"; "internal-ops" holds only a
	// published-but-PRIVATE article, so it has NO public article.
	seedArticleIn(t, app, org, "welcome", "Welcome", "Published", true, "guides")
	seedArticleIn(t, app, org, "oncall", "Oncall", "Published", false, "internal-ops")

	code, raw := anon(t, app, http.MethodGet, "/v1/help/categories", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("categories want 200, got %d (%s)", code, raw)
	}
	cats := dataArray(t, raw)
	if len(cats) != 1 || cats[0]["name"] != "guides" {
		t.Fatalf("only the category fronting a public article may show; got %+v", cats)
	}
	// The internal category's name AND description must be absent from the bytes.
	if bytes.Contains(raw, []byte("internal-ops")) || bytes.Contains(raw, []byte("Secret internal runbooks")) {
		t.Fatalf("internal category leaked into /categories: %s", raw)
	}
}

// TestPublicIntake_RejectsOversizedBody proves the intake caps the whole body far under
// the 4 MiB server limit, so an anonymous write cannot force a large parse.
func TestPublicIntake_RejectsOversizedBody(t *testing.T) {
	const org = "acme"
	app := mountPublic(t, org)
	call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)

	huge := strings.Repeat("A", maxIntakeBytes+1)
	code, _ := anon(t, app, http.MethodPost, "/v1/help/tickets", map[string]any{
		"subject": "s", "email": "x@y.z", "description": huge,
	}, nil)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized intake body want 413, got %d", code)
	}
}

// mkCategory creates a KB category through the agent (generic) surface.
func mkCategory(t *testing.T, app *zip.App, org, name, desc string) {
	t.Helper()
	body := map[string]any{"category_name": name, "description": desc}
	if code, raw := call(t, app, http.MethodPost, "/v1/framework/"+DTCategory.String(), org, body); code != http.StatusCreated {
		t.Fatalf("seed category %q want 201, got %d (%s)", name, code, raw)
	}
}

// seedArticleIn creates one article Linked to a category, through the agent surface.
func seedArticleIn(t *testing.T, app *zip.App, org, slug, title, status string, public bool, category string) {
	t.Helper()
	body := map[string]any{"title": title, "slug": slug, "status": status, "is_public": public, "body": "BODY:" + slug, "category": category}
	if code, raw := call(t, app, http.MethodPost, "/v1/framework/"+DTArticle.String(), org, body); code != http.StatusCreated {
		t.Fatalf("seed article %q want 201, got %d (%s)", slug, code, raw)
	}
}

// A help center that never installed the model publishes nothing: its knowledge
// base is empty, which is a list with nothing in it — not a server error a
// visitor's every page view files as a fault.
func TestPublicKB_NotInstalledIsAnEmptyCenter(t *testing.T) {
	app := mountPublic(t, "acme") // public org set, but help NEVER installed in it
	for _, path := range []string{"/v1/help/articles", "/v1/help/categories"} {
		code, raw := anon(t, app, http.MethodGet, path, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s with help not installed: want 200, got %d (%s)", path, code, raw)
		}
		var out struct {
			Data []json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.Data == nil || len(out.Data) != 0 {
			t.Fatalf("GET %s: want {\"data\":[]}, got %s (%v)", path, raw, err)
		}
	}
}

func TestPublicFeedback_SubmitsBugAndException(t *testing.T) {
	t.Run("works even before help module is installed", func(t *testing.T) {
		app := mountPublic(t, "acme")
		code, raw := anon(t, app, http.MethodPost, "/v1/help/feedback", map[string]any{
			"kind":  "exception",
			"app":   "pay",
			"page":  "https://hanzo.ai/pay",
			"error": "TypeError: cannot read properties of undefined",
			"stack": "at Plan (Plan.tsx:42:1)",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("POST /v1/help/feedback want 201, got %d (%s)", code, raw)
		}
		var out helpFeedbackReceipt
		if err := json.Unmarshal(raw, &out); err != nil || !strings.HasPrefix(out.ID, "fb_") || out.Status != "received" || out.Kind != "exception" {
			t.Fatalf("unexpected feedback receipt: %s (%v)", raw, err)
		}
	})

	t.Run("files a support ticket when help module is installed", func(t *testing.T) {
		const org = "acme"
		app := mountPublic(t, org)
		call(t, app, http.MethodPost, "/v1/framework/modules/help/install", org, nil)

		code, raw := anon(t, app, http.MethodPost, "/v1/help/feedback", map[string]any{
			"kind":    "billing",
			"email":   "user@example.com",
			"app":     "app",
			"page":    "/settings/usage",
			"message": "Usage meter showed unexpected charge",
			"context": map[string]string{"plan": "pro-3x"},
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("POST /v1/help/feedback want 201, got %d (%s)", code, raw)
		}
		var out helpFeedbackReceipt
		if err := json.Unmarshal(raw, &out); err != nil || !strings.HasPrefix(out.ID, "tkt_") || out.Status != "received" || out.Kind != "billing" {
			t.Fatalf("unexpected ticket receipt: %s (%v)", raw, err)
		}
	})

	t.Run("rejects empty submission", func(t *testing.T) {
		app := mountPublic(t, "acme")
		code, _ := anon(t, app, http.MethodPost, "/v1/help/feedback", map[string]any{"kind": "bug"}, nil)
		if code != http.StatusBadRequest {
			t.Fatalf("empty feedback want 400, got %d", code)
		}
	})
}
