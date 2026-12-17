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
	Issuer   string
	Audience string
	// Advertised is true when Audience is the forge's own answer, false when the
	// forge predates the field and Audience is the origin that was dialed.
	Advertised bool
}

// Discover asks the forge at host which IAM it trusts and which audience it
// answers to. The question is asked anonymously, before any token exists: no
// credential reaches a host until it has named issuer as its authority, and the
// token is then minted for the audience the forge named rather than the address
// that reached it (factory.hanzo.ai is a door to the forge whose ROOT_URL is
// git.hanzo.ai).
//
// It fails closed. A host that is not an https origin (loopback excepted), a
// forge that is not hanzo-iam or names another issuer, and an audience that is
// empty, not an origin, or outside the dialed host's parent domain are errors. A
// forge that answers without the field is an older forge, and only then is the
// dialed origin the audience. Which of the two was used is logged once per change.
func Discover(ctx context.Context, h *http.Client, host, issuer string) (Authority, error) {
	dial, err := origin(host)
	if err != nil {
		return Authority{}, err
	}
	if h == nil {
		h = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dial.String()+API+"/identity-authority", nil)
	if err != nil {
		return Authority{}, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := h.Do(req)
	if err != nil {
		return Authority{}, errors.New("forge: identity authority is unreachable")
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return Authority{}, fmt.Errorf("forge: identity authority requires sign-in (HTTP %d); it must answer anonymously", res.StatusCode)
	default:
		return Authority{}, fmt.Errorf("forge: identity authority answered HTTP %d", res.StatusCode)
	}
	var said struct {
		Authority string  `json:"authority"`
		Issuer    string  `json:"issuer"`
		Audience  *string `json:"audience"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&said) != nil || said.Authority != "hanzo-iam" || !brand.Trusts(issuer, strings.TrimRight(said.Issuer, "/")) {
		return Authority{}, errors.New("forge: identity authority is not ready or does not match IAM")
	}
	a := Authority{Issuer: issuer, Audience: dial.String()}
	if said.Audience != nil {
		aud, err := audience(dial, *said.Audience)
		if err != nil {
			return Authority{}, err
		}
		a.Audience, a.Advertised = aud, true
	}
	tell(dial.String(), a)
	return a, nil
}

// audience is the forge's advertised audience as an origin, refused unless it is
// exactly an origin (scheme://host, a trailing slash allowed) that the forge at
// dial may name for itself: the dialed host, a host under the dialed host's parent
// domain, or, for a loopback forge, another loopback origin.
func audience(dial *url.URL, said string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(said))
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("forge: advertised audience %q is not an origin", said)
	}
	aud, err := origin(u.String())
	if err != nil {
		return "", fmt.Errorf("forge: advertised audience %q: %w", said, err)
	}
	if !sameSite(dial.Hostname(), aud.Hostname()) {
		return "", fmt.Errorf("forge: %s advertised audience %q outside its own domain", dial.Host, said)
	}
	aud.Host = strings.ToLower(aud.Host)
	return aud.String(), nil
}

// sameSite reports whether a forge reached at dial may name host as its audience.
func sameSite(dial, host string) bool {
	dial, host = strings.ToLower(dial), strings.ToLower(host)
	if dial == host {
		return true
	}
	if loopback(dial) {
		return loopback(host)
	}
	_, parent, _ := strings.Cut(dial, ".")
	return strings.Contains(parent, ".") && strings.HasSuffix(host, "."+parent)
}

func loopback(host string) bool { return host == "localhost" || host == "127.0.0.1" }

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
