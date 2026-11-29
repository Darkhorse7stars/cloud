// login.go — the sign-in round trip for the deploy plane at cd.hanzo.ai.
//
// THE PROBLEM. Every /v1/deploy route is SuperAdmin-gated on principal.Super, which
// SanitizeIdentity mints ONLY from a validated IAM principal whose org IS the
// reserved admin org. The dashboard SPA is served at cd.hanzo.ai/ and calls this
// plane same-origin — but the IAM session cookie is minted host-only on hanzo.ai,
// so a session established at hanzo.ai or admin.hanzo.ai is never presented to
// cd.hanzo.ai. With no sign-in of its own the whole surface 403s and there is no
// way in. This file IS the way in.
//
//	GET /v1/deploy/login    — start: redirect into IAM's authorize endpoint
//	GET /v1/deploy/callback — finish: exchange the code, mint the session cookie
//	GET /v1/deploy/logout   — clear the session cookie
//
// WHAT IT MINTS — NOT A SECOND SESSION MECHANISM. The callback stores the IAM
// access-token JWT in the `__Host-hanzo_iam_token` cookie: the FIRST name in
// cloud's cookieTokenNames, which SanitizeIdentity already reads, independently
// verifies (signature/issuer/audience/expiry against the IAM JWKS) and turns into
// the same principal a Bearer would. So this adds exactly one thing — a way to PUT
// the token in the browser for this host. The gate, the validation, and the
// SuperAdmin predicate are untouched; a forged cookie is still just an invalid JWT,
// and a forged X-User-IsAdmin header is still stripped on ingress.
//
// MINT ONLY WHAT THIS DEPLOYMENT WILL ACCEPT. The callback runs the exchanged token
// through cloud's OWN validator (cloud.NewTokenValidator — the same JWKS + trusted
// issuer set the boundary uses) BEFORE writing the cookie, and makes the admin-org
// decision on those VERIFIED claims. This is not defence in depth against IAM; it is
// the thing that makes a misconfiguration fail FAST and LOUD. A deployment whose
// trusted-issuer set omits this token's issuer would otherwise mint a cookie the
// boundary refuses on the very next request — 403 → document-bounce to sign-in → IAM
// session still live → instant code → mint → 403, looping until the browser gives up.
// Validating here turns that infinite loop into one clear error naming the real reason.
//
// PUBLIC CLIENT, PKCE. The deploy plane holds no client secret: it drives IAM's
// authorization-code flow with PKCE S256 (RFC 7636), which IAM accepts with an
// empty client_secret when the code carries a challenge. A secret is still sent
// when one is configured, for a deployment that registers a confidential client.
//
// CSRF. The `state` is a fresh 256-bit nonce echoed into a short-lived, HttpOnly,
// Secure, SameSite=Lax cookie alongside the PKCE verifier and the return path. The
// callback accepts a code ONLY when the returned state equals the cookie's nonce
// (constant time), so a login-CSRF — an attacker completing THEIR authorization in
// the victim's browser — is refused. The cookie is the only store, so the flow
// survives any replica handling the callback.

package deploy

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hanzoai/cloud/sdk/env"

	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/authz"
	"github.com/hanzoai/iam/pkg/pkce"
	fiber "github.com/zap-proto/fiber/v3"
	"github.com/zap-proto/zip"
)

const (
	// loginPath / callbackPath / logoutPath are the three routes of the round trip.
	// /v1/deploy/<resource>, like the rest of the plane — never an /api/ prefix.
	loginPath    = dashPrefix + "/login"
	callbackPath = dashPrefix + "/callback"
	logoutPath   = dashPrefix + "/logout"

	// sessionCookie is cloud's EXISTING session cookie name — cookieTokenNames[0]
	// in middleware_identity.go. Writing it here is what makes SanitizeIdentity
	// resolve a principal on the next request. Do not invent a second name.
	//
	// The __Host- prefix is a browser-enforced invariant, not decoration: a cookie
	// so named may only be set Secure, Path=/ and with NO Domain, so a sibling
	// *.hanzo.ai host cannot set a Domain=.hanzo.ai cookie of the same name to
	// shadow this console's session.
	sessionCookie = "__Host-hanzo_iam_token"

	// flowCookie carries the one in-flight OAuth round trip (state nonce, PKCE
	// verifier, return path). It is deleted the moment the callback reads it, and
	// carries the same __Host- guarantee — a shadowed flow cookie would be a way
	// to feed this console someone else's state nonce.
	flowCookie = "__Host-hanzo_deploy_oauth"

	// flowTTL bounds how long an unfinished sign-in stays resumable.
	flowTTL = 10 * time.Minute

	// sessionMaxTTL caps the session cookie regardless of what the token claims.
	// An `exp` far in the future must not become a decade-long cookie; the token is
	// re-validated on every request either way, so a shorter cookie costs only a
	// re-sign-in.
	sessionMaxTTL = 24 * time.Hour

	// defaultClientID is the IAM application whose ORGANIZATION is the admin org,
	// so a sign-in through it resolves users in `admin` — the only org whose
	// members are SuperAdmins. hanzo-cloud is deliberately NOT used: it is owned by
	// admin but its organization is `hanzo`, so it looks admin-org users up in the
	// wrong org and never finds them.
	defaultClientID = "admin-console"
)

// oauth is the sign-in configuration: where IAM is, who we are to it, and which
// org grants SuperAdmin. Resolved once at build time.
type oauth struct {
	issuer       string // IAM origin, e.g. https://hanzo.ai
	clientID     string // IAM application client_id (organization == adminOrg)
	clientSecret string // optional; empty ⟹ public client on PKCE alone
	publicURL    string // REQUIRED public origin of this console; "" disables sign-in
	http         *http.Client

	// verify is cloud's own token validator (NewTokenValidator(issuer).Validate).
	// It is a client so a test can drive the round trip without a live JWKS; in the
	// binary there is exactly one implementation, and a nil verify fails closed.
	verify func(raw string) (cloud.VerifiedIdentity, error)
}

// newOAuth resolves the sign-in configuration from deps + env. The issuer comes
// from the SAME value the identity boundary validates tokens against
// (deps.IAMIssuer), and the verifier is built from that issuer, so a token this
// flow accepts is by construction a token cloud accepts.
func newOAuth(deps cloud.Deps) oauth {
	issuer := strings.TrimRight(cmp.Or(deps.IAMIssuer, env.Or("IAM_ENDPOINT", ""), "https://hanzo.ai"), "/")
	return oauth{
		issuer:       issuer,
		clientID:     env.Or("DEPLOY_IAM_CLIENT_ID", defaultClientID),
		clientSecret: env.Or("DEPLOY_IAM_CLIENT_SECRET", ""),
		publicURL:    strings.TrimRight(cmp.Or(env.Or("DEPLOY_PUBLIC_URL", ""), env.Or("PUBLIC_ORIGIN", "")), "/"),
		http:         &http.Client{Timeout: 15 * time.Second},
		verify:       cloud.NewTokenValidator(cloud.DiscoveryURL(), nil).Validate,
	}
}

// oauthBase is the canonical IAM OAuth base: ${issuer}/v1/iam. IAM mounts
// authorize/token/userinfo under /v1/iam — never at the root, never under /api/.
func (o oauth) oauthBase() string { return o.issuer + "/v1/iam" }

// redirectURI is the OAuth redirect_uri, built from CONFIGURATION ONLY. It must be
// the byte-identical string in login (authorize) and callback (token exchange) —
// IAM compares them — and it must match a URI registered on the application.
//
// It is deliberately NOT derived from the request. Host and X-Forwarded-Proto are
// caller-controlled: behind the gateway Host is the internal cluster host (which
// IAM's allowlist rejects outright), and off-gateway a caller can set either freely.
// Deriving an OAuth redirect from attacker-controlled input is only ever saved by
// the registry's exact-match check — a second lock covering for a broken first one.
// So the public origin is required, and with none configured sign-in fails CLOSED
// with an error naming the knob, rather than guessing an origin from a header.
func (o oauth) redirectURI() (string, error) {
	if o.publicURL == "" {
		return "", fmt.Errorf("sign-in is not configured: set DEPLOY_PUBLIC_URL (or PUBLIC_ORIGIN) " +
			"to this console's public origin, e.g. https://cd.hanzo.ai")
	}
	return o.publicURL + callbackPath, nil
}

// ── the round trip ───────────────────────────────────────────────────────────

// flow is the one in-flight sign-in, carried in flowCookie for the duration of the
// external hop. Nonce is echoed as `state`; Verifier is the PKCE secret that is
// never sent to the browser's address bar; Return is the already-validated
// same-host path to land on.
type flow struct {
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Return   string `json:"r"`
}

// login starts the round trip: mint a nonce + PKCE verifier, remember them in the
// flow cookie, and send the browser to IAM's authorize endpoint.
func login(s *cloud.Service[state], c *zip.Ctx) error {
	redirect, err := s.State.oauth.redirectURI()
	if err != nil {
		s.Log.Error("deploy sign-in unavailable", "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "%v", err)
	}
	nonce, err := randomToken()
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "login: %v", err)
	}
	verifier, err := randomToken()
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "login: %v", err)
	}
	f := flow{Nonce: nonce, Verifier: verifier, Return: safeReturn(c.Query("returnTo"))}
	blob, err := json.Marshal(f)
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "login: %v", err)
	}
	setCookie(c, flowCookie, base64.RawURLEncoding.EncodeToString(blob), int(flowTTL.Seconds()))

	o := s.State.oauth
	q := url.Values{
		"client_id":             {o.clientID},
		"redirect_uri":          {redirect},
		"response_type":         {"code"},
		"scope":                 {"openid profile email"},
		"state":                 {nonce},
		"code_challenge":        {pkce.Challenge(verifier)},
		"code_challenge_method": {pkce.Method},
	}
	return c.Redirect(http.StatusFound, o.oauthBase()+"/oauth/authorize?"+q.Encode())
}

// callback finishes the round trip: verify the state against the flow cookie,
// exchange the code (PKCE), REFUSE a principal that is not in the admin org, then
// write the session cookie and land on the return path.
//
// FAIL CLOSED, TWICE. The admin-org check here is not the authorization decision —
// SanitizeIdentity re-derives it from the verified JWT on every subsequent request,
// and guard() gates on that. It is here so a non-SuperAdmin is told plainly that
// they lack the role instead of being handed a session that silently 403s
// everything, and so no cookie is ever minted for a principal the plane will refuse.
func callback(s *cloud.Service[state], c *zip.Ctx) error {
	redirect, cfgErr := s.State.oauth.redirectURI()
	raw := c.Fiber().Cookies(flowCookie)
	clearCookie(c, flowCookie) // single use: consumed whether or not it validates
	if cfgErr != nil {
		s.Log.Error("deploy sign-in unavailable", "err", cfgErr)
		return zip.Errorf(http.StatusServiceUnavailable, "%v", cfgErr)
	}
	f, err := decodeFlow(raw)
	if err != nil {
		return zip.ErrBadRequest("no sign-in is in progress; start at " + loginPath)
	}
	// CSRF: the code is only accepted for the round trip THIS browser started.
	if subtle.ConstantTimeCompare([]byte(f.Nonce), []byte(c.Query("state"))) != 1 {
		return zip.ErrBadRequest("state mismatch; start again at " + loginPath)
	}
	if e := c.Query("error"); e != "" {
		s.Log.Warn("deploy sign-in refused by IAM", "error", e)
		return zip.ErrUnauthorized("sign-in was not completed")
	}
	code := c.Query("code")
	if code == "" {
		return zip.ErrBadRequest("missing authorization code")
	}

	access, err := s.State.oauth.exchange(c.Context(), code, redirect, f.Verifier)
	if err != nil {
		s.Log.Error("deploy sign-in code exchange failed", "err", err)
		return zip.ErrUnauthorized("sign-in could not be completed")
	}

	// Verify the token the way THIS deployment's identity boundary will, before
	// handing it to a browser. A token that fails here would be refused on the very
	// next request, so minting a cookie for it would produce a sign-in loop rather
	// than a session — fail now, with the real reason.
	if s.State.oauth.verify == nil {
		s.Log.Error("deploy sign-in has no token validator configured")
		return zip.Errorf(http.StatusServiceUnavailable, "sign-in is not configured: no identity validator")
	}
	id, err := s.State.oauth.verify(access)
	if err != nil {
		s.Log.Error("deploy sign-in token failed validation", "err", err,
			"issuer", s.State.oauth.issuer, "client", s.State.oauth.clientID)
		return zip.ErrUnauthorized("the sign-in token was refused by this deployment's identity boundary (" +
			err.Error() + "); check that " + s.State.oauth.clientID +
			" is in the JWT audience allowlist (CLOUD_JWT_AUDIENCES / GATEWAY_ALLOWED_AUDIENCES) " +
			"and that the issuer matches")
	}
	// SuperAdmin ⟺ owner == "admin", asked of the VERIFIED token by the rule the
	// boundary applies on every later request (VerifiedIdentity.Super). Not the
	// `owner` claim, which names the application the token was minted through,
	// and not the `isAdmin` bit, which only says "admin of my own org".
	if !id.Super {
		s.Log.Warn("deploy sign-in refused: not a SuperAdmin", "user", id.User, "org", id.Home())
		return zip.ErrForbidden("SuperAdmin required: this console is limited to users of the " +
			authz.AdminOrg + " organization")
	}

	maxAge := sessionMaxAge(id.Expiry)
	if maxAge <= 0 {
		return zip.ErrUnauthorized("the sign-in token has already expired")
	}
	setCookie(c, sessionCookie, access, maxAge)
	s.Log.Info("deploy sign-in", "user", id.User, "org", id.Home(), "ttl", maxAge)
	return c.Redirect(http.StatusFound, f.Return)
}

// EndDeploySession ends the console session on this host.
//
// It clears this console's session cookie and answers the signed-out state with
// the sign-in URL to start again. IAM's own session is untouched — this ends the
// console session only, so signing back in may not prompt for credentials.
//
// It is a POST because it CHANGES STATE. As a GET it was reachable by a
// cross-site top-level navigation, which a SameSite=Lax cookie still rides, so
// any page could sign a SuperAdmin out; a POST is not carried cross-site by that
// cookie. It reads no request body and takes no argument: the session it ends is
// the one the request already carries.
func (o ops) logout(_ context.Context, _ *cloud.Unit) (*sessionEnded, error) {
	return &sessionEnded{LoggedIn: false, LoginURL: loginPath}, nil
}

// sessionEnded is what the sign-out answers, and it carries the Set-Cookie that
// DOES the signing out — declared on the op (WithResponseHeader) rather than
// written by a handler reaching for the request, so the one header this route
// exists to send appears in the document, the SDKs and the tool schema instead of
// being a side channel no projection describes.
//
// It is a type of its own rather than the sessionUser the bootstrap read answers
// with, even though the two marshal identically here. The cookie is a property of
// THIS answer: hanging ResponseHeaders on sessionUser would clear the session on
// every read of it.
type sessionEnded struct {
	// LoggedIn is always false — this is the answer to having just signed out, so
	// it states the resulting session state rather than reporting the request's
	// outcome. It is not omitempty: false is the whole answer.
	LoggedIn bool `json:"loggedIn"`
	// LoginURL is where to sign in again. Always present, because a caller that
	// has just signed out is exactly the caller who needs it.
	LoginURL string `json:"loginUrl"`
}

// ResponseHeaders clears the console session cookie.
//
// The value is written out LONGHAND rather than through fiber's cookie writer,
// because a typed op states its headers as strings and the wire may not move: it
// is byte-for-byte what `clearCookie(c, sessionCookie)` produced —
// `setCookie(…, "", -1)` on a `__Host-` cookie, measured off the raw handler this
// op replaced. TestSignOutClearsTheSessionCookieVerbatim asserts that exact
// header, so a drift in either writer is a red test rather than a session nobody
// can end.
func (sessionEnded) ResponseHeaders() map[string]string {
	return map[string]string{"Set-Cookie": clearedSessionCookie}
}

// clearedSessionCookie is the Set-Cookie that ends the console session: the
// session cookie with an empty value and an already-elapsed lifetime, carrying
// the same Path/HttpOnly/Secure/SameSite attributes it was set with — a cookie
// that differs in any of those is a DIFFERENT cookie and would not replace it.
const clearedSessionCookie = sessionCookie + "=; max-age=0; path=/; HttpOnly; secure; SameSite=Lax"

// exchange redeems the authorization code at IAM's token endpoint with the PKCE
// verifier. The client secret is sent only when one is configured (IAM accepts an
// empty secret for a code that carries a challenge).
func (o oauth) exchange(ctx context.Context, code, redirect, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirect},
		"client_id":     {o.clientID},
		"code_verifier": {verifier},
	}
	if o.clientSecret != "" {
		form.Set("client_secret", o.clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.oauthBase()+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := o.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("token endpoint: %w", err)
	}
	defer resp.Body.Close()
	// Bound the read: a token response is small, and this body is attacker-
	// influenced only insofar as IAM is reachable — cap it regardless.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("token response: %w", err)
	}
	if out.Error != "" {
		return "", fmt.Errorf("token endpoint: %s", out.Error)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("token endpoint returned no access_token")
	}
	return out.AccessToken, nil
}

// ── pure helpers (unit-tested) ───────────────────────────────────────────────

// safeReturn constrains the post-sign-in landing spot to a path on THIS host: it
// must be absolute-rooted, must not be protocol-relative ("//evil" or "/\evil",
// which browsers resolve as another origin), and must carry no scheme or host.
// Anything else collapses to "/". This is the open-redirect guard.
func safeReturn(raw string) string {
	if raw == "" || raw[0] != '/' {
		return "/"
	}
	if len(raw) > 1 && (raw[1] == '/' || raw[1] == '\\') {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return u.RequestURI()
}

// wantsDocument reports whether a refused request is a BROWSER NAVIGATION, which
// should be bounced to the sign-in page rather than handed a 403 the user cannot
// act on. Everything else — every XHR, every API client, every request that does
// not positively identify as a document GET — keeps the 403, so the API contract
// is unchanged.
//
// It is deliberately conservative and ordered by trustworthiness: Sec-Fetch-Dest /
// Sec-Fetch-Mode are set by the browser and cannot be forged from page JS, so when
// present they DECIDE. Only when both are absent does it fall back to Accept.
// A non-GET is never redirected: bouncing a POST would silently drop a mutation.
func wantsDocument(method, dest, mode, accept, requestedWith string) bool {
	if method != http.MethodGet {
		return false
	}
	if dest != "" {
		return dest == "document"
	}
	if mode != "" {
		return mode == "navigate"
	}
	if strings.EqualFold(requestedWith, "XMLHttpRequest") {
		return false
	}
	if strings.Contains(accept, "application/json") {
		return false
	}
	return strings.Contains(accept, "text/html")
}

// randomToken mints a 256-bit URL-safe secret (the state nonce and the PKCE
// verifier). A failure of the system CSPRNG fails the sign-in — never a weaker one.
func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("entropy unavailable: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// decodeFlow parses the flow cookie. A missing, malformed, or field-empty cookie is
// an error — the callback then has nothing to compare `state` against and refuses.
func decodeFlow(raw string) (flow, error) {
	var f flow
	if raw == "" {
		return f, fmt.Errorf("no flow cookie")
	}
	blob, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return f, fmt.Errorf("flow cookie: %w", err)
	}
	if err := json.Unmarshal(blob, &f); err != nil {
		return f, fmt.Errorf("flow cookie: %w", err)
	}
	if f.Nonce == "" || f.Verifier == "" {
		return f, fmt.Errorf("flow cookie is incomplete")
	}
	// Re-validate on the way out: the return path is re-checked against the same
	// open-redirect rule that admitted it, so a tampered cookie cannot bounce the
	// browser off-host.
	f.Return = safeReturn(f.Return)
	return f, nil
}

// sessionMaxAge is the session cookie's lifetime, derived from the token's VERIFIED
// expiry so the cookie dies with the credential it carries. It is bounded at both
// ends and never guesses:
//
//   - already expired (or no expiry proven) → 0, and the caller refuses the sign-in.
//     There is no "fall back to 8 hours" — a fallback for an expired token mints a
//     cookie that cannot work, which is precisely the mint-then-refuse loop this
//     whole path exists to prevent.
//   - absurdly far future → clamped to sessionMaxTTL, so a mis-issued exp cannot
//     become a decade-long cookie.
func sessionMaxAge(expiry time.Time) int {
	if expiry.IsZero() {
		return 0
	}
	remaining := time.Until(expiry)
	if remaining <= 0 {
		return 0
	}
	if remaining > sessionMaxTTL {
		remaining = sessionMaxTTL
	}
	return int(remaining.Seconds())
}

// ── cookies ──────────────────────────────────────────────────────────────────

// setCookie writes a host-only, HttpOnly, Secure, SameSite=Lax cookie.
//
// HttpOnly: page JS never touches the session token. Secure: it never rides plain
// HTTP. Lax (not Strict): the sign-in lands here via a top-level redirect FROM
// hanzo.ai, and Strict would withhold the cookie on that first cross-site
// navigation, so the user would arrive still signed out. Lax is the correct
// setting for an OAuth round trip and still withholds the cookie from cross-site
// subrequests. No Domain attribute: the cookie stays host-only to this console and
// is never broadcast to sibling *.hanzo.ai hosts.
func setCookie(c *zip.Ctx, name, value string, maxAge int) {
	c.Fiber().Res().Cookie(&fiber.Cookie{
		Name: name, Value: value, Path: "/",
		HTTPOnly: true, Secure: true, SameSite: fiber.CookieSameSiteLaxMode,
		MaxAge: maxAge,
	})
}

func clearCookie(c *zip.Ctx, name string) { setCookie(c, name, "", -1) }
