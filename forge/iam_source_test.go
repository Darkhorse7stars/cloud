package forge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/secret"
)

const machineJWT = "eyTest.e30.signature"

// pinOnly is a store that holds the forge's host key and nothing else: the
// credential is never a KMS value, so any other read is a test failure.
type pinOnly struct{ reads atomic.Int32 }

func (k *pinOnly) GetSecret(_ context.Context, ref string) ([]byte, error) {
	k.reads.Add(1)
	if ref == HostKeyRef {
		return []byte("forge.test ssh-ed25519 AAAAPINNED"), nil
	}
	return nil, errors.New("the forge credential is not a stored secret: " + ref)
}

// stood is one forge and the IAM issuing for it, on one test server.
type stood struct {
	srv      *httptest.Server
	minted   atomic.Int32
	asked    atomic.Value // the scope the last mint asked for
	resource atomic.Value // the resource (aud) the last mint named
	userHits atomic.Int32
	// audience is what the native answer advertises; "" advertises the server's
	// own URL.
	audience string
	// carried records that discovery was asked with a credential.
	carried atomic.Bool
}

// standForge serves a forge's identity authority and an IAM workload grant that
// grants the scope asked. authority answers /v1/identity-authority; nil is the
// native answer for the server's own issuer, given to an anonymous caller.
func standForge(t *testing.T, ttl int, authority http.HandlerFunc, api http.HandlerFunc) *stood {
	return standForgeAs(t, "", ttl, authority, api)
}

// standForgeAs is standForge whose native answer advertises audience.
func standForgeAs(t *testing.T, audience string, ttl int, authority http.HandlerFunc, api http.HandlerFunc) *stood {
	t.Helper()
	f := &stood{audience: audience}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/iam/oauth/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.Form.Get("assertion") != "projected.assertion" {
				http.Error(w, "bad client", 401)
				return
			}
			f.minted.Add(1)
			f.asked.Store(r.Form.Get("scope"))
			f.resource.Store(r.Form.Get("resource"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": machineJWT, "token_type": "Bearer", "expires_in": ttl, "scope": r.Form.Get("scope")})
		case "/v1/identity-authority":
			if r.Header.Get("Authorization") != "" {
				f.carried.Store(true)
			}
			if authority != nil {
				authority(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": f.srv.URL, "audience": cmp.Or(f.audience, f.srv.URL)})
		case "/v1/user":
			f.userHits.Add(1)
			http.Error(w, "not asked", http.StatusTeapot)
		default:
			if api != nil {
				api(w, r)
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	nativeWorkload(t, f.srv.URL)
	return f
}

// THE CREDENTIAL IS THE DEPLOYMENT'S IAM IDENTITY, AS A BEARER, FOR ITS LIFETIME.
// One mint serves calls inside the token's life, the mint asks for the forge
// scope with the forge's origin as the token's audience, nothing is read from KMS
// but the pin, and the forge is never asked who the token is: what it may do is
// the forge's to enforce on each call.
func TestSourceMintsTheIAMBearerWithTheForgeScopeAndCachesInsideItsLifetime(t *testing.T) {
	f := standForge(t, 120, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/repos/hanzoai/test" || r.Header.Get("Authorization") != "Bearer "+machineJWT {
			http.Error(w, "not a native bearer", 401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "test", "full_name": "hanzoai/test"})
	})
	kms := &pinOnly{}
	source := &Source{Host: f.srv.URL}
	for range 2 {
		c, err := source.Client(t.Context(), kms, "api.hanzo.ai")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Machine().Repo(t.Context(), "hanzoai", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if f.minted.Load() != 1 || source.window > 90*time.Second {
		t.Fatalf("minted=%d ttl=%s", f.minted.Load(), source.window)
	}
	if got := f.asked.Load(); got != Scope {
		t.Fatalf("scope asked = %q, want %q", got, Scope)
	}
	for _, s := range strings.Fields(Scope) {
		if s == "all" || s == "read:admin" {
			t.Fatalf("Scope asks %q: the client names each scope it uses, and admin is write:admin", s)
		}
	}
	if got := f.resource.Load(); got != f.srv.URL {
		t.Fatalf("resource asked = %q, want the forge's origin %q", got, f.srv.URL)
	}
	if kms.reads.Load() != 1 {
		t.Fatalf("KMS reads = %d, want the pin alone", kms.reads.Load())
	}
	if f.userHits.Load() != 0 {
		t.Fatal("the forge was asked about the machine account instead of enforcing the token's scope")
	}
	if f.carried.Load() {
		t.Fatal("discovery carried a credential: no token reaches a forge before it names its authority")
	}
	if ok, why := source.Pinned(); !ok {
		t.Fatalf("pin not configured: %s", why)
	}
}

// A FORGE THAT DOES NOT ANSWER AS IAM IS AN ERROR, NEVER A REASON TO PRESENT
// ANOTHER CREDENTIAL. 404 (no native authority), a 5xx, a foreign authority, a
// mismatched issuer, a discovery that demands sign-in and an audience the forge
// cannot name all fail before IAM is asked, and none reads a stored token or leaks
// what the forge said.
func TestSourceRefusesEveryForgeThatIsNotNativeIAM(t *testing.T) {
	var issuer string
	for name, c := range map[string]struct {
		answer http.HandlerFunc
	}{
		"no native authority": {answer: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }},
		"server error":        {answer: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret-value-never-logged", 500) }},
		"another authority": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "gitea", "issuer": issuer})
		}},
		"another issuer": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": "https://elsewhere.example"})
		}},
		"sign-in required": {answer: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret-value-never-logged", 401) }},
		"sign-in forbidden": {answer: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "secret-value-never-logged", 403)
		}},
		"empty audience": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "audience": ""})
		}},
		"audience elsewhere": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "audience": "https://kms.example"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := standForge(t, 3600, c.answer, nil)
			issuer = f.srv.URL
			kms := &pinOnly{}
			_, err := (&Source{Host: f.srv.URL}).Client(t.Context(), kms, "api.hanzo.ai")
			if err == nil || strings.Contains(err.Error(), "secret-value-never-logged") || strings.Contains(err.Error(), machineJWT) {
				t.Fatalf("a forge that is not native IAM was accepted or leaked: %v", err)
			}
			if f.minted.Load() != 0 {
				t.Fatal("IAM was asked for a token before the forge named it as its authority")
			}
			if kms.reads.Load() != 0 {
				t.Fatal("a refused forge still read KMS")
			}
		})
	}
}

// AN UNDER-GRANTED TOKEN IS REFUSED. IAM drops a scope its application does not
// declare; a token without the forge scope is read by the forge as unscoped, so it
// is never lent.
func TestSourceRefusesATokenWithoutTheForgeScope(t *testing.T) {
	f := standForge(t, 3600, nil, nil)
	under := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": machineJWT, "expires_in": 3600, "scope": "openid read:repository"})
	}))
	defer under.Close()
	t.Setenv("HANZO_IAM_URL", under.URL)
	_, err := (&Source{Host: f.srv.URL}).Client(t.Context(), &pinOnly{}, "api.hanzo.ai")
	if !errors.Is(err, secret.ErrScope) {
		t.Fatalf("err = %v, want secret.ErrScope", err)
	}
}

// NO PROJECTED ASSERTION IS NO IDENTITY, named as such: a local or dev Cloud,
// which a caller reports once rather than retrying as a fault.
func TestSourceWithoutAWorkloadAssertionIsNoIdentity(t *testing.T) {
	f := standForge(t, 3600, nil, nil)
	t.Setenv("HANZO_SA_TOKEN", t.TempDir()+"/absent")
	_, err := (&Source{Host: f.srv.URL}).Client(t.Context(), &pinOnly{}, "api.hanzo.ai")
	if !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("err = %v, want ErrNoIdentity", err)
	}
	if f.minted.Load() != 0 {
		t.Fatal("IAM was asked without an assertion")
	}
}

func nativeWorkload(t *testing.T, issuer string) {
	t.Helper()
	path := t.TempDir() + "/token"
	if err := os.WriteFile(path, []byte("projected.assertion"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", path)
	t.Setenv("HANZO_IAM_URL", issuer)
	t.Setenv("HANZO_IAM_ISSUER", issuer)
}

// THE TOKEN IS MINTED FOR THE AUDIENCE THE FORGE NAMES, NOT THE ADDRESS THAT
// REACHED IT. Cloud dials factory.hanzo.ai and the forge's ROOT_URL is
// git.hanzo.ai; a token addressed to the door is refused by the forge behind it.
func TestSourceMintsForTheAudienceTheForgeAdvertises(t *testing.T) {
	f := standForgeAs(t, "", 3600, nil, nil)
	advertised := strings.Replace(f.srv.URL, "127.0.0.1", "localhost", 1)
	f.audience = advertised
	if _, err := (&Source{Host: f.srv.URL}).Client(t.Context(), &pinOnly{}, "api.hanzo.ai"); err != nil {
		t.Fatal(err)
	}
	if got := f.resource.Load(); got != advertised || advertised == f.srv.URL {
		t.Fatalf("resource = %q, want the advertised audience %q (dialed %q)", got, advertised, f.srv.URL)
	}
}

// AN OLDER FORGE, WHICH NAMES NO AUDIENCE, IS THE ONE CASE THE DIALED ORIGIN IS
// THE AUDIENCE.
func TestSourceFallsBackToTheDialedOriginOnlyWithoutTheField(t *testing.T) {
	var f *stood
	f = standForge(t, 3600, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": f.srv.URL})
	}, nil)
	if _, err := (&Source{Host: f.srv.URL}).Client(t.Context(), &pinOnly{}, "api.hanzo.ai"); err != nil {
		t.Fatal(err)
	}
	if got := f.resource.Load(); got != f.srv.URL {
		t.Fatalf("resource = %q, want the dialed origin %q", got, f.srv.URL)
	}
}

// NO FORGE TOKEN IS MINTED UNBOUND. A host that is not an https origin has no
// audience to bind a token to, so discovery refuses it before anything is asked.
func TestDiscoverRefusesAHostWithNoOrigin(t *testing.T) {
	for _, host := range []string{"", "http://forge.internal:3000"} {
		if _, err := Discover(t.Context(), nil, host, "https://hanzo.id"); err == nil {
			t.Fatalf("Discover(%q) answered; a token for it would carry no forge audience", host)
		}
	}
}

// An advertised audience is exactly an origin over https (loopback excepted):
// no path, query, fragment or credentials, the host case-folded.
func TestAnAdvertisedAudienceIsAnOrigin(t *testing.T) {
	for said, want := range map[string]string{
		"https://git.hanzo.ai/":    "https://git.hanzo.ai",
		"https://git.hanzo.ai":     "https://git.hanzo.ai",
		"https://GIT.hanzo.ai":     "https://git.hanzo.ai",
		"":                         "",
		"git.hanzo.ai":             "",
		"http://git.hanzo.ai":      "",
		"https://git.hanzo.ai/v1":  "",
		"https://git.hanzo.ai?x=1": "",
		"https://git.hanzo.ai#x":   "",
		"https://u@git.hanzo.ai":   "",
	} {
		got, err := audience(said)
		if (err == nil) != (want != "") || (err == nil && got.String() != want) {
			t.Errorf("audience(%q) = %v, %v; want %q", said, got, err, want)
		}
	}
}

// AN AUDIENCE OTHER THAN THE DIALED ORIGIN MUST ATTEST TO ITSELF. The forge at one
// origin names another as its audience; the token is bound there only when that
// origin, asked anonymously, gives the same answer. A forge cannot point a token
// at a host that does not say it is that forge.
func TestAnAudienceElsewhereIsTakenOnlyWhenItAttestsToItself(t *testing.T) {
	const issuer = "http://127.0.0.1:1"
	t.Setenv("HANZO_IAM_ISSUER", issuer)
	var other http.HandlerFunc
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { other(w, r) }))
	defer elsewhere.Close()
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "audience": elsewhere.URL})
	}))
	defer forge.Close()
	doc := func(m map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/identity-authority" || r.Header.Get("Authorization") != "" {
				http.Error(w, "unexpected", http.StatusTeapot)
				return
			}
			_ = json.NewEncoder(w).Encode(m)
		}
	}
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		ok     bool
	}{
		"it names itself":       {answer: doc(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "audience": elsewhere.URL + "/"}), ok: true},
		"it does not answer":    {answer: http.NotFound},
		"it demands sign-in":    {answer: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "Forbidden", 403) }},
		"it names another":      {answer: doc(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "audience": forge.URL})},
		"it names no audience":  {answer: doc(map[string]any{"authority": "hanzo-iam", "issuer": issuer})},
		"it trusts another IAM": {answer: doc(map[string]any{"authority": "hanzo-iam", "issuer": "https://elsewhere.example", "audience": elsewhere.URL})},
		"it is not hanzo-iam":   {answer: doc(map[string]any{"authority": "gitea", "issuer": issuer, "audience": elsewhere.URL})},
	} {
		t.Run(name, func(t *testing.T) {
			other = c.answer
			a, err := Discover(t.Context(), nil, forge.URL, issuer)
			if c.ok {
				if err != nil || a.Audience != elsewhere.URL || a.Origin != forge.URL || !a.Advertised {
					t.Fatalf("Discover = %+v, %v; want audience %s reached at %s", a, err, elsewhere.URL, forge.URL)
				}
				return
			}
			if err == nil {
				t.Fatalf("Discover bound tokens to %s, which did not attest to itself", a.Audience)
			}
		})
	}
}
