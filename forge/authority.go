package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/brand"
)

// Authority is what a forge says of itself at GET /v1/identity-authority: the IAM
// whose tokens it verifies, and the one audience it accepts an application token
// for (its ROOT_URL origin). Every token this deployment mints for the forge, its
// own ([Source]) and a build's, names Audience as its RFC 8707 resource.
type Authority struct {
	Issuer string
	// Origin is the origin that was dialed: where the forge is reached.
	Origin string
	// Audience is the origin the forge answers to: where its tokens are bound.
	// Discover takes no answer but Origin, so the two are one origin.
	Audience string
	// Advertised is true when Audience is the forge's own answer, false when the
	// forge predates the field and Audience is the origin that was dialed.
	Advertised bool
}

// said is one answer of GET /v1/identity-authority.
type said struct {
	Authority string  `json:"authority"`
	Issuer    string  `json:"issuer"`
	Audience  *string `json:"audience"`
}

// Discover asks the forge at host which IAM it trusts and which audience it
// answers to. The question is asked anonymously, before any token exists: no
// credential reaches a host until it has named issuer as its authority.
//
// The audience is the origin that was dialed. A forge that advertises one names
// its ROOT_URL origin, which must be that same origin: the token is bound to the
// address the deployment reaches the forge at (CLOUD_FACTORY_HOST) and nowhere
// else, so a forge moved behind another name is a deployment change made on both
// sides, never a token addressed to a host this process does not dial.
//
// It fails closed. A host that is not an https origin (loopback excepted), a
// forge that is not hanzo-iam or names another issuer, and an advertised audience
// that is not exactly the dialed origin are errors. A forge that answers without
// the field is an older forge, and the dialed origin is its audience. Which of
// the two was used is logged once per change.
func Discover(ctx context.Context, h *http.Client, host, issuer string) (Authority, error) {
	dial, err := origin(host)
	if err != nil {
		return Authority{}, err
	}
	dial.Host = strings.ToLower(dial.Host)
	if h == nil {
		h = &http.Client{Timeout: 15 * time.Second}
		if isZAPScheme(dial.Scheme) {
			h.Transport = defaultZAPTransport
		}
	}
	got, err := ask(ctx, h, dial, issuer)
	if err != nil {
		return Authority{}, err
	}
	a := Authority{Issuer: issuer, Origin: dial.String(), Audience: dial.String()}
	if got.Audience != nil {
		aud, err := audience(*got.Audience)
		if err != nil {
			return Authority{}, err
		}
		if aud.String() != dial.String() {
			return Authority{}, fmt.Errorf("forge: %s names audience %s; a forge token is bound to the origin it is reached at", dial.Host, aud)
		}
		a.Advertised = true
	}
	tell(dial.String(), a)
	return a, nil
}

// ask is one anonymous GET of at's identity authority, refused unless it answers
// 200 as hanzo-iam for issuer.
func ask(ctx context.Context, h *http.Client, at *url.URL, issuer string) (said, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at.String()+API+"/identity-authority", nil)
	if err != nil {
		return said{}, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := h.Do(req)
	if err != nil {
		return said{}, errors.New("forge: identity authority is unreachable")
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return said{}, fmt.Errorf("forge: identity authority requires sign-in (HTTP %d); it must answer anonymously", res.StatusCode)
	default:
		return said{}, fmt.Errorf("forge: identity authority answered HTTP %d", res.StatusCode)
	}
	var got said
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&got) != nil || got.Authority != "hanzo-iam" || !brand.Trusts(issuer, strings.TrimRight(got.Issuer, "/")) {
		return said{}, errors.New("forge: identity authority is not ready or does not match IAM")
	}
	got.Issuer = strings.TrimRight(got.Issuer, "/")
	return got, nil
}

// audience is an advertised audience as an origin, refused unless it is exactly
// an origin (scheme://host, a trailing slash allowed) over https, or loopback.
func audience(s string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("forge: advertised audience %q is not an origin", s)
	}
	aud, err := origin(u.String())
	if err != nil {
		return nil, fmt.Errorf("forge: advertised audience %q: %w", s, err)
	}
	aud.Host = strings.ToLower(aud.Host)
	return aud, nil
}

// told is the audience last logged per dialed origin, so a process says it once
// per change rather than once per mint.
var told sync.Map

func tell(dial string, a Authority) {
	if prev, ok := told.Swap(dial, a.Audience); ok && prev == a.Audience {
		return
	}
	if a.Advertised {
		slog.Info("forge audience", "forge", dial, "audience", a.Audience, "from", "identity-authority")
		return
	}
	slog.Warn("forge names no audience; tokens are minted for the dialed origin", "forge", dial, "audience", a.Audience)
}
