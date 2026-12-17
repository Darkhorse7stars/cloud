package git

// A repository whose one home is the forge: read as the forge lets the person
// asking read it, filled under the deployment's own credential, pushed as the
// pusher's own Hanzo sign-in, and moved there from here with its refs proved.
// The forge's API is a stand-in that answers as each person; its git is the TLS
// host the GitHub tests use.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// forgeAPI answers GET /v1/repos/{owner}/{name} as the person a Sudo names:
// 200 for a repository they may read, 404 for any other.
type forgeAPI struct {
	mu      sync.Mutex
	readers map[string]map[string]bool // "owner/name" -> logins
}

func (f *forgeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rest, ok := strings.CutPrefix(r.URL.Path, forge.API+"/repos/")
	if !ok || r.Method != http.MethodGet || !f.readers[rest][r.Header.Get("Sudo")] {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	owner, name, _ := strings.Cut(rest, "/")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "full_name": owner + "/" + name, "private": true})
}

// serveForge stands the forge up: its git on h, its API answering as each
// person, the org acme's namespace there `acme`, and the deployment's
// credential the host's token.
func serveForge(t *testing.T) (*hostServer, *forgeAPI) {
	t.Helper()
	h := serveHost(t)
	providers["127.0.0.1"] = "forge"
	api := &forgeAPI{readers: map[string]map[string]bool{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	wasAs, wasFill, wasWs, wasReceive := forgeAs, forgeFill, madeWorkspace, forgeReceive
	t.Cleanup(func() { forgeAs, forgeFill, madeWorkspace, forgeReceive = wasAs, wasFill, wasWs, wasReceive })
	forgeAs = func(ctx context.Context) (*forge.Client, error) {
		c, err := forge.New(srv.URL, "machine")
		if err != nil {
			return nil, err
		}
		return c.As(zip.CallerOf(ctx).User), nil
	}
	forgeFill = func(context.Context) (gitCred, error) { return gitCred{User: "hanzo", Token: hostToken}, nil }
	madeWorkspace = func(org string, _ bool) (forge.Workspace, error) {
		return forge.Workspace{Owner: org, Made: true}, nil
	}
	forgeReceive = func(ctx context.Context, owner, name, _, branch string,
		move func(context.Context, string, gitCred) error) (string, error) {
		bare := filepath.Join(h.root, owner, name+".git")
		if _, err := os.Stat(bare); err == nil {
			return "", forge.ErrExists
		}
		gitRun(t, "", "init", "-q", "--bare", "-b", branch, bare)
		gitRun(t, "", "--git-dir="+bare, "config", "http.receivepack", "true")
		clone := h.url + "/" + owner + "/" + name + ".git"
		if err := move(ctx, clone, gitCred{User: "hanzo", Token: hostToken}); err != nil {
			_ = os.RemoveAll(bare)
			return "", err
		}
		return clone, nil
	}
	return h, api
}

func (f *forgeAPI) let(repo string, logins ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readers[repo] == nil {
		f.readers[repo] = map[string]bool{}
	}
	for _, l := range logins {
		f.readers[repo][l] = true
	}
}

// A FORGE LINK IS READ AS THE FORGE LETS THE PERSON ASKING: dave, whom the
// forge lets read it, reads through a cache filled under the deployment's
// credential; eve, whom it does not, reads nothing and is told to sign in there;
// the org itself reads its own namespace.
func TestAForgeLinkIsReadAsTheForgeLetsThePersonAsking(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		h, api := serveForge(t)
		src, _ := h.repo(t, "acme", "app", "# app\n", true)
		api.let("acme/app", "dave")
		v := linkAs(t, app, "acme", "dave", "app", src)
		if v.Link == nil || v.Link.Provider != "forge" || v.Link.Owner != "acme" {
			t.Fatalf("link = %+v", v.Link)
		}
		code, body := as(t, app, http.MethodGet, "/v1/git/repos/app/blob?path=README.md", "acme", "dave", nil, nil)
		if code != http.StatusOK || !strings.Contains(string(body), "# app") {
			t.Fatalf("dave: %d %s", code, body)
		}
		code, body = as(t, app, http.MethodGet, "/v1/git/repos/app/blob?path=README.md", "acme", "eve", nil, nil)
		if code != http.StatusNotFound || !strings.Contains(string(body), "sign in") {
			t.Fatalf("eve: %d %s", code, body)
		}
		if err := service(t).State.links.see(cloudFor("acme"), "acme", &link{Provider: "forge", Owner: "acme", Name: "app", CloneURL: src}); err != nil {
			t.Fatalf("the org itself was refused its own namespace: %v", err)
		}
		if err := service(t).State.links.see(cloudFor("acme"), "acme", &link{Provider: "forge", Owner: "other", Name: "app", CloneURL: h.url + "/other/app.git"}); err == nil {
			t.Fatal("the org itself read another namespace")
		}
	})
}

// A PUSH TO A FORGE LINK GOES AS THE PUSHER: their own Hanzo sign-in, exchanged
// at IAM for a token addressed to the forge (write:repository, no longer than a
// relayed push), is the credential the forge takes, the token they signed in
// with never reaches it, and nothing lands here. The audience is asked of the
// Factory host while the clone host refuses /v1 (403), and the push still lands.
// A push with no sign-in to carry (an API key) is refused and reaches nothing.
func TestAPushToAForgeLinkGoesAsThePusher(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountAs(t, principal.Person)
		base := liveServer(t, app)
		h, api := serveForge(t)
		src, _ := h.repo(t, "acme", "app", "# app\n", false)
		api.let("acme/app", "dave")
		ex := exchanging(t, map[string]string{"dave-iam": "dave"})
		h.mu.Lock()
		h.tokens["fx:dave-iam"] = true
		h.mu.Unlock()
		linkAs(t, app, "acme", "dave", "app", src)
		url := base + "/v1/git/acme/app.git"

		work := filepath.Join(t.TempDir(), "work")
		gitRun(t, "", gitAs("acme", "dave", "clone", "-q", url, work)...)
		writeFile(t, work, "NEW.md", "as dave\n")
		gitRun(t, work, "add", "-A")
		gitRun(t, work, "-c", "user.email=t@hanzo.test", "-c", "user.name=t", "commit", "-q", "-m", "dave")
		pushed := gitOut(t, work, "rev-parse", "HEAD")
		if err := gitTry(t, work, gitAs("acme", "dave", "push", "-q", "origin", "main")...); err == nil {
			t.Fatal("a push with no sign-in to carry landed")
		}
		gitRun(t, work, append([]string{"-c", "http.extraHeader=Authorization: Bearer dave-iam"},
			gitAs("acme", "dave", "push", "-q", "origin", "main")...)...)
		if got := h.tip(t, "acme", "app"); got != pushed {
			t.Fatalf("the forge's main is %s, want %s", got, pushed)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		var asDave bool
		for _, s := range h.sent {
			asDave = asDave || (strings.Contains(s, svcReceivePack) && strings.HasSuffix(s, basicOf("hanzo", "fx:dave-iam")))
			if strings.HasSuffix(s, basicOf("hanzo", "dave-iam")) {
				t.Fatalf("the token dave signed in with reached the forge: %s", s)
			}
		}
		if !asDave {
			t.Fatalf("the push did not reach the forge as dave: %v", h.sent)
		}
		ex.mu.Lock()
		defer ex.mu.Unlock()
		if len(ex.asked) == 0 || ex.authorities == 0 {
			t.Fatalf("exchanges %d, Factory authority asked %d times; want both", len(ex.asked), ex.authorities)
		}
		for _, a := range ex.asked {
			if a.client != "hanzo-git" || a.resource != ex.factory || a.scope != forgeScope || a.life <= 0 || a.life > relayTimeout {
				t.Fatalf("exchange asked %+v, want client hanzo-git, resource %s, scope %s, life <= %v", a, ex.factory, forgeScope, relayTimeout)
			}
		}
	})
}

// WHEN THE FORGE ANSWERS 401 TO A PERSON'S PUSH, cloud auto-provisions their forge
// identity from their IAM subject and verified email, and retries the push once.
func TestAPushToAForgeLinkAutoProvisionsOn401(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountAs(t, principal.Person)
		base := liveServer(t, app)
		h, api := serveForge(t)
		exchanging(t, map[string]string{"dave-iam": "dave"})
		src, _ := h.repo(t, "acme", "app", "# app\n", false)
		api.let("acme/app", "dave")
		linkAs(t, app, "acme", "dave", "app", src)
		url := base + "/v1/git/acme/app.git"

		wasSrc, wasEmail := madeSource, madeEmail
		t.Cleanup(func() { madeSource, madeEmail = wasSrc, wasEmail })

		var provisioned bool
		// Mock forge client that succeeds on Provision
		forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/admin/users") {
				provisioned = true
				h.mu.Lock()
				h.tokens["fx:dave-iam"] = true // once provisioned, git server accepts token
				h.mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "dave"})
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		}))
		t.Cleanup(forgeSrv.Close)

		madeSource = func(context.Context) (*forge.Client, error) {
			return forge.New(forgeSrv.URL, "machine")
		}
		madeEmail = func(context.Context) (*client.Email, error) {
			return &client.Email{Address: "dave@example.com", Verified: true, Name: "Dave"}, nil
		}

		work := filepath.Join(t.TempDir(), "work")
		gitRun(t, "", gitAs("acme", "dave", "clone", "-q", url, work)...)
		writeFile(t, work, "NEW.md", "retry works\n")
		gitRun(t, work, "add", "-A")
		gitRun(t, work, "-c", "user.email=dave@example.com", "-c", "user.name=dave", "commit", "-q", "-m", "retry")
		pushed := gitOut(t, work, "rev-parse", "HEAD")

		// Host initially does NOT hold dave-iam token (so first push attempt returns 401)
		err := gitTry(t, work, append([]string{"-c", "http.extraHeader=Authorization: Bearer dave-iam"},
			gitAs("acme", "dave", "push", "-q", "origin", "main")...)...)
		if err != nil {
			h.mu.Lock()
			sent := append([]string(nil), h.sent...)
			h.mu.Unlock()
			t.Fatalf("push failed: %v; provisioned=%v; sent=%v", err, provisioned, sent)
		}

		if !provisioned {
			t.Fatal("push succeeded without auto-provisioning")
		}
		if got := h.tip(t, "acme", "app"); got != pushed {
			t.Fatalf("the forge's main is %s, want %s", got, pushed)
		}
	})
}

// forgeACL is the forge's own ACL over one namespace: accounts bound to an IAM
// subject, the namespace's teams and who sits in each, and the subject each
// Hanzo bearer resolves to. Its API answers the machine calls cloud makes on a
// 401 (find and make an account, find and make a team, seat a person); its gate
// answers the git host as the forge does — 401 to a bearer that resolves to no
// account, 403 to a push by an account no writing team holds.
type forgeACL struct {
	mu       sync.Mutex
	owner    string
	bearers  map[string]string // bearer -> IAM subject
	accounts map[string]string // IAM subject (login_name) -> login
	links    map[string]string // IAM subject -> login, the forge's external links
	edits    []map[string]any  // the admin edits made to accounts
	teams    []*aclTeam
	next     int64
}

type aclTeam struct {
	ID    int64             `json:"id"`
	Name  string            `json:"name"`
	Perm  string            `json:"permission"`
	Units map[string]string `json:"units_map"`
	Make  bool              `json:"can_create_org_repo"`
	seats map[string]bool
}

// serveACL stands the forge's ACL up over owner, holding the two teams a
// repository's owners keep there: `members` and `core`, each writing code. It
// becomes the machine's forge (madeSource) and h's gate.
func serveACL(t *testing.T, h *hostServer, owner string) *forgeACL {
	t.Helper()
	writes := func(id int64, name string) *aclTeam {
		return &aclTeam{ID: id, Name: name, Perm: "write", Units: map[string]string{"repo.code": "write"}, seats: map[string]bool{}}
	}
	f := &forgeACL{owner: owner, bearers: map[string]string{}, accounts: map[string]string{}, links: map[string]string{}, next: 10,
		teams: []*aclTeam{writes(1, "members"), writes(2, "core")}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	was := madeSource
	t.Cleanup(func() { madeSource = was })
	madeSource = func(context.Context) (*forge.Client, error) { return forge.New(srv.URL, "machine") }
	h.mu.Lock()
	h.gate = f.gate
	h.mu.Unlock()
	return f
}

func (f *forgeACL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, forge.API), "/"), "/")
	team := func(id string) *aclTeam {
		for _, t := range f.teams {
			if strconv.FormatInt(t.ID, 10) == id {
				return t
			}
		}
		return nil
	}
	switch {
	case len(parts) == 2 && parts[0] == "admin" && parts[1] == "users" && r.Method == http.MethodGet:
		out := []map[string]any{}
		if login := f.accounts[r.URL.Query().Get("login_name")]; login != "" {
			out = append(out, map[string]any{"login": login, "login_name": r.URL.Query().Get("login_name")})
		}
		_ = json.NewEncoder(w).Encode(out)
	case len(parts) == 2 && parts[0] == "admin" && parts[1] == "users" && r.Method == http.MethodPost:
		var in struct {
			Username  string `json:"username"`
			LoginName string `json:"login_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.accounts[in.LoginName] = in.Username
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"login": in.Username, "login_name": in.LoginName})
	case len(parts) == 4 && parts[0] == "admin" && parts[1] == "users" && parts[3] == "iam" && r.Method == http.MethodPut:
		var in struct {
			Subject string `json:"subject"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.links[in.Subject] = parts[2]
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 3 && parts[0] == "admin" && parts[1] == "users" && r.Method == http.MethodPatch:
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.edits = append(f.edits, in)
		_ = json.NewEncoder(w).Encode(map[string]any{"login": parts[2]})
	case len(parts) == 3 && parts[0] == "orgs" && parts[1] == f.owner && parts[2] == "teams" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(f.teams)
	case len(parts) == 3 && parts[0] == "orgs" && parts[1] == f.owner && parts[2] == "teams" && r.Method == http.MethodPost:
		var in aclTeam
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.next++
		in.ID, in.seats = f.next, map[string]bool{}
		f.teams = append(f.teams, &in)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(in)
	case len(parts) == 4 && parts[0] == "teams" && parts[2] == "members" && team(parts[1]) != nil:
		t := team(parts[1])
		switch {
		case r.Method == http.MethodPut:
			t.seats[parts[3]] = true
			w.WriteHeader(http.StatusNoContent)
		case t.seats[parts[3]]:
			_ = json.NewEncoder(w).Encode(map[string]any{"login": parts[3]})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// gate is the forge's answer to one git request carrying pass.
func (f *forgeACL) gate(pass string, push bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pass == hostToken && !push {
		return 0 // the deployment's credential fills the cache
	}
	login := f.accounts[f.bearers[pass]]
	switch {
	case f.bearers[pass] == "" || login == "":
		return http.StatusUnauthorized
	case push && !f.writes(login):
		return http.StatusForbidden
	}
	return 0
}

// writes reports whether a team that writes code holds login.
func (f *forgeACL) writes(login string) bool {
	for _, t := range f.teams {
		if t.seats[login] && (t.Units["repo.code"] == "write" || t.Perm == "write" || t.Perm == "admin" || t.Perm == "owner") {
			return true
		}
	}
	return false
}

// seats is the teams login sits in, by name.
func (f *forgeACL) seats(login string) map[string]*aclTeam {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]*aclTeam{}
	for _, t := range f.teams {
		if t.seats[login] {
			out[t.Name] = t
		}
	}
	return out
}

// A 401 PUSH LINKS THE PUSHER AND SEATS THEM NOWHERE. dave signed up, so he is
// a member of hanzo (account.SignupOrg), and has no forge account. He pushes to a
// hanzoai repository: the forge answers 401, cloud makes his account bound to his
// subject and places it in no team, and the push is refused 403 and lands
// nothing. Once the repository's owners place him in `core`, a team that writes,
// the same push is 200 and lands.
func TestA401PushLinksThePusherAndSeatsThemNowhere(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		h, acl, _, url := hanzoPush(t, mountAs(t, principal.Person), true)
		bearer := []string{"-c", "http.extraHeader=Authorization: Bearer dave-iam"}

		work := filepath.Join(t.TempDir(), "work")
		gitRun(t, "", append(bearer, gitAs("hanzo", "dave", "clone", "-q", url, work)...)...)
		writeFile(t, work, "NEW.md", "as dave\n")
		gitRun(t, work, "add", "-A")
		gitRun(t, work, "-c", "user.email=dave@example.com", "-c", "user.name=dave", "commit", "-q", "-m", "dave")
		pushed := gitOut(t, work, "rev-parse", "HEAD")
		before := h.tip(t, "hanzoai", "app")

		if code, _ := advertise(t, url); code != http.StatusForbidden {
			t.Fatalf("a member in no team that writes: push answered %d, want 403", code)
		}
		acl.mu.Lock()
		login, linked := acl.accounts["dave"], acl.links["dave"]
		acl.mu.Unlock()
		if login == "" || linked != login {
			t.Fatalf("the 401 made no account bound and linked to dave's subject: account %q, link %q", login, linked)
		}
		if in := acl.seats(login); len(in) != 0 {
			t.Fatalf("dave sits in %v, want no team", keys(in))
		}
		acl.mu.Lock()
		edits := acl.edits
		acl.mu.Unlock()
		if len(edits) == 0 || edits[0]["max_repo_creation"] != float64(0) || edits[0]["allow_create_organization"] != false {
			t.Fatalf("dave's account was not confined: %v", edits)
		}
		if err := gitTry(t, work, append(bearer, gitAs("hanzo", "dave", "push", "-q", "origin", "main")...)...); err == nil {
			t.Fatal("a member in no team that writes pushed")
		}
		if got := h.tip(t, "hanzoai", "app"); got != before {
			t.Fatalf("the forge's main moved to %s on a refused push", got)
		}

		// The repository's owners place him in a team that writes.
		acl.mu.Lock()
		acl.teams[1].seats[login] = true
		acl.mu.Unlock()
		if code, _ := advertise(t, url); code != http.StatusOK {
			t.Fatalf("a member of a team that writes: push answered %d, want 200", code)
		}
		gitRun(t, work, append(bearer, gitAs("hanzo", "dave", "push", "-q", "origin", "main")...)...)
		if got := h.tip(t, "hanzoai", "app"); got != pushed {
			t.Fatalf("the forge's main is %s, want %s", got, pushed)
		}
	})
}

// AN UNPROVED ADDRESS MAKES NO FORGE ACCOUNT. IAM holds dave's address unverified
// while the request states it in X-User-Email: the 401 makes no account, the push
// is refused with the reason, and the forge is asked to make nobody.
func TestAnUnverifiedAddressMakesNoForgeAccount(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		_, acl, _, url := hanzoPush(t, mountAs(t, principal.Person), false)
		code, body := advertise(t, url)
		acl.mu.Lock()
		made := len(acl.accounts)
		acl.mu.Unlock()
		if made != 0 {
			t.Fatalf("%d accounts were made for an unverified address", made)
		}
		if code != http.StatusForbidden || !strings.Contains(body, "verify your email address") {
			t.Fatalf("push answered %d %q, want 403 asking to verify the address", code, body)
		}
	})
}

// ONLY A PERSON'S OWN TOKEN MAKES A FORGE ACCOUNT. A request no boundary
// attested, an IAM as() token held by someone acting for dave, and an API key
// all state dave, and the forge's 401 to each makes no account: the push is
// refused 403.
func TestOnlyAPersonsOwnTokenMakesAForgeAccount(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for name, mount := range map[string]func(*testing.T) *zip.App{
			"unattested": mountApp,
			"acting":     func(t *testing.T) *zip.App { return mountAs(t, principal.Person, false) },
			"key":        func(t *testing.T) *zip.App { return mountAs(t, principal.Key) },
		} {
			t.Run(name, func(t *testing.T) {
				_, acl, ex, url := hanzoPush(t, mount(t), true)
				code, body := advertise(t, url)
				acl.mu.Lock()
				made := len(acl.accounts)
				acl.mu.Unlock()
				if made != 0 {
					t.Fatalf("%d accounts were made for a caller holding no token of their own", made)
				}
				if code != http.StatusForbidden {
					t.Fatalf("push answered %d %q, want 403", code, body)
				}
				ex.mu.Lock()
				defer ex.mu.Unlock()
				if len(ex.asked) != 0 {
					t.Fatalf("a token was exchanged for a caller holding no token of their own: %+v", ex.asked)
				}
			})
		}
	})
}

// hanzoPush links hanzo's `app` on app to hanzoai/app on a forge whose ACL is
// acl, with dave's bearer resolving to his subject and IAM holding his address,
// proved when verified is set. It answers the host, the ACL and the clone address.
func hanzoPush(t *testing.T, app *zip.App, verified bool) (*hostServer, *forgeACL, *exchanged, string) {
	t.Helper()
	base := liveServer(t, app)
	h, api := serveForge(t)
	src, _ := h.repo(t, "hanzoai", "app", "# app\n", true)
	api.let("hanzoai/app", "dave")
	setPaidStanding(t, true, nil)
	acl := serveACL(t, h, "hanzoai")
	acl.mu.Lock()
	acl.bearers["fx:dave-iam"] = "dave"
	acl.mu.Unlock()
	ex := exchanging(t, map[string]string{"dave-iam": "dave"})
	was := madeEmail
	t.Cleanup(func() { madeEmail = was })
	madeEmail = func(context.Context) (*client.Email, error) {
		return &client.Email{Address: "dave@example.com", Verified: verified, Name: "Dave"}, nil
	}
	linkAs(t, app, "hanzo", "dave", "app", src)
	return h, acl, ex, base + "/v1/git/hanzo/app.git"
}

// exchanged records the token exchanges a test's IAM answered.
type exchanged struct {
	mu    sync.Mutex
	asked []exchangeAsk
	// answer, when set, replaces IAM's answer to every exchange.
	answer func(bearer, resource string) (iam.Session, error)
	// factory is the forge's Factory host, whose identity authority names it as
	// the audience; authorities counts the times it was asked.
	factory     string
	authorities int
}

// exchangeAsk is one exchange as IAM was asked it.
type exchangeAsk struct {
	client, bearer, resource, scope string
	life                            time.Duration
}

// exchanging gives the deployment its IAM client (hanzo-git) and answers the
// exchange as IAM does for a person's own token: "fx:"+bearer, for the subject
// subjects names for that bearer, addressed to the resource asked. The forge's
// Factory host (CLOUD_FACTORY_HOST) answers its identity authority as this IAM's,
// naming itself the audience.
func exchanging(t *testing.T, subjects map[string]string) *exchanged {
	t.Helper()
	t.Setenv("IAM_GIT_CLIENT_ID", "hanzo-git")
	t.Setenv("IAM_GIT_CLIENT_SECRET", "shh")
	ex := &exchanged{}
	var factory *httptest.Server
	factory = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != forge.API+"/identity-authority" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ex.mu.Lock()
		ex.authorities++
		ex.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": iam.Issuer(), "audience": factory.URL})
	}))
	t.Cleanup(factory.Close)
	ex.factory = factory.URL
	t.Setenv("CLOUD_FACTORY_HOST", factory.URL)
	wasEx := exchangeFn
	t.Cleanup(func() { exchangeFn = wasEx })
	exchangeFn = func(_ context.Context, _, id, _, bearer string, life time.Duration, resource, scope string) (iam.Session, error) {
		ex.mu.Lock()
		ex.asked = append(ex.asked, exchangeAsk{client: id, bearer: bearer, resource: resource, scope: scope, life: life})
		answer := ex.answer
		ex.mu.Unlock()
		if answer != nil {
			return answer(bearer, resource)
		}
		sub, ok := subjects[bearer]
		if !ok {
			return iam.Session{}, errors.New("iam exchange refused: invalid_grant")
		}
		return iam.Session{Token: "fx:" + bearer, Subject: sub, Audience: []string{resource}, Scope: scope}, nil
	}
	return ex
}

// advertise asks for the push advertisement of url as dave, stating his address
// in X-User-Email, and answers the status and the body.
func advertise(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url+"/info/refs?service="+svcReceivePack, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Org-Id", "hanzo")
	req.Header.Set("X-User-Id", "dave")
	req.Header.Set("X-User-Email", "dave@example.com")
	req.Header.Set("Authorization", "Bearer dave-iam")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func keys(m map[string]*aclTeam) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A REPOSITORY MOVES TO THE FORGE with its refs proved there, and is then a link
// read through the cache. Moving it twice, or over a forge repository of its
// name, is refused, and a member may not move one.
func TestARepositoryMovesToTheForge(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		h, api := serveForge(t)
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/probe/push", "acme", map[string]any{
			"branch": "trunk", "files": []map[string]any{{"path": "a.txt", "content": "ours\n"}},
		}); code != http.StatusOK {
			t.Fatalf("push: %d %s", code, b)
		}
		here := refTip(t, app, "acme", "probe", "trunk")

		if code, _ := as(t, app, http.MethodPost, "/v1/git/repos/probe/home", "acme", "u_acme", member, nil); code != http.StatusForbidden {
			t.Fatalf("a member moved a repository: %d", code)
		}
		code, body := as(t, app, http.MethodPost, "/v1/git/repos/probe/home", "acme", "u_acme", orgAdmin, nil)
		if code != http.StatusOK {
			t.Fatalf("home: %d %s", code, body)
		}
		var v repoView
		if err := json.Unmarshal(body, &v); err != nil || v.Link == nil || v.Link.Provider != "forge" || v.Link.Owner != "acme" {
			t.Fatalf("moved %s %v", body, err)
		}
		if got := gitOut(t, "", "--git-dir="+filepath.Join(h.root, "acme", "probe.git"), "rev-parse", "trunk"); got != here {
			t.Fatalf("the forge's trunk is %s, want %s", got, here)
		}
		if head := gitOut(t, "", "--git-dir="+filepath.Join(h.root, "acme", "probe.git"), "symbolic-ref", "HEAD"); head != "refs/heads/trunk" {
			t.Fatalf("the forge's default is %s, want trunk", head)
		}
		api.let("acme/probe", "u_acme")
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/probe/blob?ref=trunk&path=a.txt", "acme", nil)
		if code != http.StatusOK || !strings.Contains(string(body), "ours") {
			t.Fatalf("read after the move: %d %s", code, body)
		}
		if code, _ := as(t, app, http.MethodPost, "/v1/git/repos/probe/home", "acme", "u_acme", orgAdmin, nil); code != http.StatusConflict {
			t.Fatalf("a second move answered %d", code)
		}

		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/taken/push", "acme", map[string]any{
			"files": []map[string]any{{"path": "a.txt", "content": "x\n"}},
		}); code != http.StatusOK {
			t.Fatalf("push: %d %s", code, b)
		}
		h.repo(t, "acme", "taken", "# theirs\n", false)
		if code, _ := as(t, app, http.MethodPost, "/v1/git/repos/taken/home", "acme", "u_acme", orgAdmin, nil); code != http.StatusConflict {
			t.Fatalf("a move over a forge repository of that name answered %d", code)
		}
	})
}

// cloudFor is a context on which the org itself asks, with no person.
func cloudFor(org string) context.Context {
	return zip.WithCaller(context.Background(), zip.Caller{Org: org})
}

// basicOf is a Basic Authorization header's value.
func basicOf(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// AN EXCHANGE THAT IS NOT DAVE'S, OR NONE AT ALL, PUSHES NOTHING: a deployment
// with no IAM client, an IAM that refuses, and an answer for another subject or
// another audience each refuse the push before the forge is sent anything.
func TestAPushGoesUpOnlyUnderAnExchangeForThePusher(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for name, c := range map[string]struct {
			answer func(bearer, resource string) (iam.Session, error)
			client bool
			want   int
		}{
			"no client": {nil, false, http.StatusServiceUnavailable},
			"refused": {func(string, string) (iam.Session, error) {
				return iam.Session{}, errors.New("iam exchange refused: access_denied")
			}, true, http.StatusForbidden},
			"other subject": {func(b, r string) (iam.Session, error) {
				return iam.Session{Token: "fx:" + b, Subject: "eve", Audience: []string{r}, Scope: forgeScope}, nil
			}, true, http.StatusBadGateway},
			"other audience": {func(b, _ string) (iam.Session, error) {
				return iam.Session{Token: "fx:" + b, Subject: "dave", Audience: []string{"https://kms.example"}, Scope: forgeScope}, nil
			}, true, http.StatusBadGateway},
			// IAM drops a scope the exchanging application does not declare.
			"scope dropped": {func(b, r string) (iam.Session, error) {
				return iam.Session{Token: "fx:" + b, Subject: "dave", Audience: []string{r}}, nil
			}, true, http.StatusBadGateway},
			"scope widened": {func(b, r string) (iam.Session, error) {
				return iam.Session{Token: "fx:" + b, Subject: "dave", Audience: []string{r}, Scope: forgeScope + " write:package"}, nil
			}, true, http.StatusBadGateway},
		} {
			t.Run(name, func(t *testing.T) {
				h, _, ex, url := hanzoPush(t, mountAs(t, principal.Person), true)
				ex.answer = c.answer
				if !c.client {
					t.Setenv("IAM_GIT_CLIENT_ID", "")
				}
				h.mu.Lock()
				before := len(h.sent)
				h.mu.Unlock()
				if code, body := advertise(t, url); code != c.want {
					t.Fatalf("push answered %d %q, want %d", code, body, c.want)
				}
				h.mu.Lock()
				defer h.mu.Unlock()
				if len(h.sent) != before {
					t.Fatalf("the forge was sent %v", h.sent[before:])
				}
			})
		}
	})
}
