package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// API is the forge's REST prefix.
//
// It is /v1 and not /api/v1: this deployment's forge serves the API at the apex
// of the host it owns, and /api/v1 answers 404. Stated once so no call site
// re-derives it from upstream docs.
const API = "/v1"

// Name is what Factory answers to among the sibling hosts a deployment owns,
// for brand.Sibling(domain, forge.Name) — the ONE derivation of the Factory host
// from the deployment's own domain (e.g. factory.hanzo.ai). Spelling
// "factory.hanzo.ai" into a config is what makes a white-labelled deployment
// (lux.network, zoo.ngo) talk to another brand's Factory.
const Name = "factory"

// page is the forge's max page size for a paginated list. Fixed by the server;
// asking for more returns this many anyway.
const page = 50

// maxPages bounds every pagination loop. A forge that keeps answering full pages
// — buggy, or hostile after a compromise — must not spin this process forever.
// 50 pages x 50 items is 2,500 repos or issues, past any real org.
const maxPages = 50

// repoPage is the page size for the repository list, and it is SMALL ON PURPOSE.
//
// This is the performance fix, and it is a fix at the QUERY rather than a cache
// over a slow one. The forge's cost on /orgs/{org}/repos is per REPOSITORY
// RETURNED and serialises inside a single request, but separate requests run in
// parallel. Measured against git.hanzo.ai's 64-repo `hanzo` org:
//
//	one page of 50, then the remainder   20.7s   (what this replaced)
//	7 concurrent pages of 10              4.3s
//	13 concurrent pages of 5              2.7s
//
// Per-request cost fits ~1.2s fixed + ~0.27s per repository, so the wall time of
// a concurrent walk is set by the PAGE SIZE, not by the size of the org. Five
// keeps a 64-repo org inside one [fanout] wave while staying large enough that a
// small org is not a burst of near-empty requests.
const repoPage = 5

// maxRepoPages bounds the repository walk. Stated in pages of [repoPage] so that
// shrinking the page size did not quietly shrink the ceiling with it: this is
// the same 2,500 repositories the issue walk allows.
//
// What must never happen is a list cut off at the ceiling and PRESENTED AS
// WHOLE. The visibility audit walks a namespace asking which repositories are
// open that no live project permits; handed the first 2,500 of a longer list it
// reports a clean sweep, everything past the ceiling is invisible to it forever,
// and a tenant that can mint projects can put something there deliberately.
//
// So the walk says whether the list is COMPLETE and each caller decides ([Repos]
// refuses a partial one, [Inventory] hands it back and lets the audit act on
// what it has). Refusing everywhere would be the same mistake wearing the
// opposite sign: a close-only audit that cannot read a full namespace is an
// audit that never runs again, and a partial sweep closes strictly more than no
// sweep at all.
const maxRepoPages = 2500 / repoPage

// fanout bounds the concurrent requests one walk makes. Unbounded, a large org
// would open hundreds of sockets at once and the walk would read as a
// denial-of-service against our own forge.
//
// 16 rather than 8: a wave of 8 pages completes in ~0.8s (measured on
// git.hanzo.ai), and halving the number of waves is most of the wall time on a
// cold read. Still small enough that a walk is a handful of sockets, not a flood.
const fanout = 16

// maxBody bounds a single response read. The forge is a trusted service, but
// "trusted" is a statement about intent and not about compromise, and an
// unbounded io.ReadAll on a remote body is an OOM one bad response away.
const maxBody = 32 << 20 // 32 MiB

// Errors a caller must be able to tell apart. They are distinguished because the
// right answer differs: no actor is a bug in the CALLER (it forgot to scope),
// an unknown actor is a fact about the USER (no forge identity), and neither is
// "the board is empty".
var (
	// ErrNoActor is returned by every call on a client with no Sudo actor. It is
	// a refusal, never a fallback to the machine identity.
	ErrNoActor = errors.New("forge: no actor — a user-facing call must be scoped with As() or Machine()")

	// ErrBadName is a NAME THE CALLER CHOSE that cannot be a URL path segment —
	// an org or a repository carrying a slash, a traversal, a control character
	// or surrounding space. It is refused before any request is built, so it is
	// the caller's error and never the forge's.
	//
	// It is a sentinel so a surface can SAY SO. Without it every one of these
	// was indistinguishable from an upstream failure and reached the wire as
	// "502 forge read failed" — a message that blames a service which was never
	// asked, sends the reader to the wrong system, and counts a client's typo
	// against an availability budget.
	ErrBadName = errors.New("forge: name is not a path segment")

	// ErrCredentialRejected means the forge refused OUR MACHINE TOKEN (401). It is
	// the only read failure that should invalidate the cached client: re-minting
	// the credential is what fixes it.
	ErrCredentialRejected = errors.New("forge: credential rejected")

	// ErrRefused means the forge refused the ACTOR (403) — its own ACL, applied to
	// the human we sudoed as. Our credential is fine and re-minting it fixes
	// nothing, so this must never invalidate anything.
	ErrRefused = errors.New("forge: refused")

	// ErrUnknownActor means the forge does not know the actor we sudoed as.
	ErrUnknownActor = errors.New("forge: unknown actor — no forge identity for this user")

	// ErrNoToken means the machine credential is absent or empty.
	ErrNoToken = errors.New("forge: no service token")

	// ErrNotFound is a 404 on a MACHINE call, where there is no actor for it to
	// be a statement about. On a sudoed call the same status is ErrUnknownActor,
	// because there it genuinely cannot be told apart from "this user may not see
	// that" — and reading it as plain absence is how a permission failure becomes
	// a silently empty answer.
	ErrNotFound = errors.New("forge: not found")

	// ErrExists is a 409, which the create paths treat as success-by-another-name:
	// a repository that is already there is the state the caller wanted. The
	// STRICT creates ([Client.CreateOrg], [Client.Create]) read it the other way:
	// the name is somebody's, and it is never adopted.
	ErrExists = errors.New("forge: already exists")

	// ErrInvalid is a 422: the forge understood the request and refused what it
	// asked for — a name that is taken or reserved, a source it could not clone.
	// The forge's own reason rides the error, because it is the only statement of
	// what to change.
	ErrInvalid = errors.New("forge: refused as invalid")

	// ErrNotNow is a 405: the forge will not do this to the thing as it stands —
	// a pull request that conflicts with its base, or one a rule keeps from being
	// merged. The forge's own reason rides the error.
	ErrNotNow = errors.New("forge: not possible as it stands")

	// ErrUnanswered is a create the forge answered 2xx WITHOUT the thing it made —
	// an empty body, or an issue with no number. Read as success it became a card
	// numbered 0 with no address, for an issue nobody could find (cloud#433). It
	// is a failure, and it is not ErrExists: whether anything was made is unknown.
	ErrUnanswered = errors.New("forge: the create was answered without what it made")
)

// Client talks to one forge as one actor.
//
// The zero Client is unusable; build one with [New]. A Client is safe for
// concurrent use, and [Client.As] derives a per-request actor cheaply (it copies
// a struct and shares the transport) so a request handler never mutates a shared
// one — mutating a shared actor is a cross-user attribution race, and the type
// is shaped so that it cannot be written.
type Client struct {
	base  string // scheme://host/v1
	host  string // bare host (git.hanzo.ai) — the clone/ssh remotes are built from it
	token string // machine credential from KMS — NEVER logged
	actor string // Forgejo Sudo login; empty ⇒ every call refuses
	// known is the forge's SSH host key as a known_hosts line, configured rather
	// than learned. Empty falls back to a handshake — see [Client.Known].
	known string
	// machine drops Sudo and calls as the DEPLOYMENT. It is a separate field
	// rather than a sentinel actor so that "unscoped" and "deliberately the
	// machine" cannot be spelled the same way — the whole refusal in [Client.As]
	// rests on an empty actor meaning a bug, and a magic string would erase that.
	machine bool
	http    *http.Client

	// The two list endpoints that cost seconds rather than milliseconds are
	// answered through a read cache keyed by (actor, org) — see cache.go for
	// why it is not a second source of truth, and why keying it by org alone
	// would be a cross-user read. As() shares them, which is the point: the
	// cache belongs to the FORGE CONNECTION, not to one request's actor.
	repos *cache[[]Repo]

	// live says which runs are executing, for a sweep (see [Client.Live]).
	live func(context.Context) (map[string]bool, error)
}

// New builds a client for the forge at `host` authenticating with `token`.
//
// host is a bare host (git.hanzo.ai) or a full origin; token is the deployment's
// IAM JWT ([Source]). An empty token is not deferred to the first call — a client
// that cannot authenticate is a configuration error and says so at construction.
func New(host, token string) (*Client, error) {
	u, err := origin(host)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, ErrNoToken
	}
	return &Client{
		base:  u.String() + API,
		host:  u.Host,
		token: strings.TrimSpace(token),
		// A backstop, not the budget. A caller with a deadline on its context
		// binds the call tighter than this and is what actually bounds a
		// request; this only stops a call made WITHOUT one (a CLI invoke, a
		// background refresh whose budget is longer) from hanging forever.
		http:  &http.Client{Timeout: 30 * time.Second},
		repos: newCache[[]Repo](),
	}, nil
}

// origin parses host, a bare host or a full origin, into the forge's origin
// (scheme://host). It is https: the credential rides every request, and sending it
// over cleartext to a remote host puts it on the wire for anyone on the path;
// loopback is exempt so tests and a local forge work without a certificate.
func origin(host string) (*url.URL, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("forge: empty host")
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("forge: bad host: %w", err)
	}
	if u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
		return nil, fmt.Errorf("forge: refusing non-https host %q", u.Host)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// Resource is the deployment's forge as an RFC 8707 resource indicator: its
// origin, which IAM writes as the `aud` of a token minted for it. Every token this
// deployment mints for the forge names it, the client's own ([Source]) and a
// build's. "" when the forge's host is not one [New] accepts.
func Resource(domain string) string {
	u, err := origin(Host(domain))
	if err != nil {
		return ""
	}
	return u.String()
}

// Reuse points c at prev's read caches, so REFRESHING THE MACHINE CREDENTIAL
// does not throw away a warm repository list.
//
// The caller re-reads the token periodically to make rotation real, and builds
// a new Client each time it does. Without this, every rotation would drop the
// cache and hand the next board load the full cold-path wait — the credential's
// lifetime would silently become the cache's, which is two unrelated policies
// braided into one number.
//
// Safe because the caches are keyed by ACTOR and the identity of the machine
// credential does not change across a rotation of its secret: the same actor
// sees the same repositories before and after.
func (c *Client) Reuse(prev *Client) {
	if prev == nil || c == nil {
		return
	}
	if prev.repos != nil {
		c.repos = prev.repos
	}
}

// key is the cache coordinate of a per-actor list.
//
// The ACTOR leads and the separator is a byte neither half can contain, so no
// two (actor, org) pairs can spell one key. That is the whole tenancy argument
// for the cache: see cache.go.
func (c *Client) key(org string) string {
	if c.machine {
		// The machine is a distinct reader with a distinct visible set, and it must
		// not share a cache entry with the user whose actor is empty — which is
		// nobody, but would be spelled the same way.
		return "\x00machine\x00" + org
	}
	return c.actor + "\x00" + org
}

// As returns a client that acts as the forge user `login`, dropping privilege to
// that user's own permissions for every call made through it (see the package
// comment for the measurement).
//
// The receiver is not modified: the returned client is a copy sharing the same
// transport, so concurrent requests each hold their own actor and no two can
// interleave. A blank login yields a client that REFUSES rather than one that
// falls back to the machine identity.
func (c *Client) As(login string) *Client {
	cp := *c
	cp.actor, cp.machine = strings.TrimSpace(login), false
	return &cp
}

// Machine returns a client that calls as the DEPLOYMENT itself, with no Sudo.
//
// It is the identity behind the machine token, which Forgejo requires to be a
// site administrator for Sudo to work at all (routers/api/v1/api.go sudo()), so
// it can do anything on this forge. That is why it is a NAMED, deliberate step
// and never something [Client.As] falls back to.
//
// It is for the operations that have no human behind them and cannot borrow
// one: provisioning a run's credential (Forgejo requires repo-ADMIN to add a
// deploy key, which an ordinary engineer with push rights does not have), and
// confirming that a ref a sandbox claims to have pushed really landed. Both are
// acts of the platform, not of a person, and pretending otherwise by sudoing as
// whoever triggered the run would attribute a platform decision to them.
//
// A machine call is not an unchecked one. The caller authorizes the HUMAN
// separately — see [Client.Writable] — so the forge's own ACL still decides
// whether that person may write the repository before the machine acts for them.
func (c *Client) Machine() *Client {
	cp := *c
	cp.actor, cp.machine = "", true
	return &cp
}

// Actor is the forge login this client acts as, empty if unscoped or machine.
// For logs and errors — the actor is an identity, not a credential, and is safe
// to record.
func (c *Client) Actor() string { return c.actor }

// Host is the bare forge host (git.hanzo.ai). It is what the clone and SSH
// remotes are built from, so a caller never spells the host itself.
func (c *Client) Host() string { return c.host }

// do issues one authenticated, sudoed GET and decodes JSON into out.
//
// It is the ONE place the credential is attached and the ONE place Sudo is
// enforced, so neither can be forgotten by a call site: every method below is
// written in terms of this.
func (c *Client) do(ctx context.Context, path string, q url.Values, out any) error {
	_, err := c.get(ctx, path, q, out)
	return err
}

// open issues one authenticated, sudoed GET and hands the LIVE BODY back.
//
// It is the ONE place the credential is attached and the ONE place Sudo is
// enforced. Everything that reads the forge is written in terms of it —
// [Client.get] for the JSON endpoints, tree.go for the archive, which is gzip
// and cannot be decoded as JSON — so no second call site can attach the token
// itself and forget the actor with it.
//
// THE CALLER CLOSES THE BODY, and only on the success path: every refusal here
// closes it before returning, so a caller that checks the error first can never
// leak a connection.
func (c *Client) open(ctx context.Context, path string, q url.Values, accept string) (*http.Response, error) {
	if c.actor == "" && !c.machine {
		return nil, ErrNoActor
	}
	if c.token == "" {
		return nil, ErrNoToken
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("forge: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	// Sudo as a HEADER, never as a ?sudo= query parameter. Both work, but a query
	// parameter lands in access logs and proxy traces, so the actor of every
	// request would be written into logs the forge and every hop keep. The header
	// form keeps attribution out of URL telemetry.
	if !c.machine {
		req.Header.Set("Sudo", c.actor)
	}
	req.Header.Set("Accept", accept)

	resp, err := c.http.Do(req)
	if err != nil {
		// The URL is safe to surface (it names a path, not a secret) but the error
		// from the transport can embed the request URL only — never a header — so
		// the token cannot ride out in an error string.
		return nil, fmt.Errorf("forge: GET %s: %w", path, err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return resp, nil
	case http.StatusNotFound:
		// With Sudo set, the forge answers 404 both for "the actor does not exist"
		// and for "this actor cannot see that". Neither is an error the caller can
		// fix by retrying, and both must read as "no access", never as an empty
		// success — a 404 rendered as an empty list is how a board silently lies.
		// A machine call has no actor for it to be a statement about, so there the
		// same status is plain absence.
		resp.Body.Close()
		if c.machine {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, path)
		}
		return nil, fmt.Errorf("%w: %s", ErrUnknownActor, c.actor)
	case http.StatusUnauthorized:
		// 401 is about OUR TOKEN: the forge does not accept the credential at all.
		// Re-minting it is the fix, so this is the one status that should cost the
		// deployment its cached client.
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrCredentialRejected, path)
	case http.StatusForbidden:
		// 403 on a SUDOED read is the forge enforcing the ACTOR's ACL — which is
		// the whole point of Sudo, and says nothing about our token. Folding it in
		// with 401 made one ordinary refusal (a read-only collaborator, a repo with
		// issues disabled) throw away the process-wide machine credential and the
		// warm repository list with it, so every tenant then paid a KMS read and a
		// cold walk. send() has always kept the two apart on the write path; this
		// is the read path catching up.
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrRefused, path)
	default:
		resp.Body.Close()
		return nil, fmt.Errorf("forge: %s: unexpected status %d", path, resp.StatusCode)
	}
}

// get is [Client.do] with the response headers surfaced.
//
// Only the repository walk needs them, and it needs exactly one: X-Total-Count,
// which is what lets it fetch its pages CONCURRENTLY instead of discovering the
// end of the list one serial page at a time. Everything else calls do and stays
// unaware that a response has headers at all.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) (http.Header, error) {
	resp, err := c.open(ctx, path, q, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("forge: read %s: %w", path, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, fmt.Errorf("forge: decode %s: %w", path, err)
	}
	return resp.Header, nil
}

// ── the wire shapes ──────────────────────────────────────────────────────────
//
// Only the fields the todo renders are declared. A struct that mirrored every
// forge field would be a second schema to maintain against an upstream we do not
// control, and would publish fields our surface never promised.

// Repo is one repository under an org.
type Repo struct {
	Name        string `json:"name"`
	FullName    string `json:"full_name"`
	Description string `json:"description"`
	Private     bool   `json:"private"`
	Archived    bool   `json:"archived"`
	Empty       bool   `json:"empty"`
	Open        int    `json:"open_issues_count"`
	Branch      string `json:"default_branch"`
	Size        int64  `json:"size"` // KiB, as the forge reports it

	// UpdatedAt is when the forge last saw this repository move.
	//
	// A time and not the string the wire carries, because it is COMPARED against
	// a window and FORMATTED as a date and never echoed — parsing it at each call
	// site is the same rule written twice, and the second spelling is the one that
	// gets the layout wrong. The zero value means the forge sent none, which reads
	// as "has not moved" rather than as "moved at the epoch".
	UpdatedAt time.Time `json:"updated_at"`

	// Website is the address the repository says it serves, as its owners set it
	// on the forge — how a request that names a SITE finds the repository behind
	// it (apps/coding repo.go). Empty is most repositories.
	Website string `json:"website"`

	// SSH is the remote a run clones and pushes, taken from the forge rather than
	// built here: it already carries a non-default port and any host rewrite the
	// deployment has, and re-deriving it would be a second spelling of the one
	// address that has to be right.
	SSH string `json:"ssh_url"`

	// Clone is the https remote the forge answers for it.
	Clone string `json:"clone_url"`

	// Mirror and Origin say this repository is a COPY: a pull mirror follows
	// Origin, and nothing pushed here reaches it. The forge strips any credential
	// from Origin before it answers.
	Mirror bool   `json:"mirror"`
	Origin string `json:"original_url"`

	// Actions is whether the forge runs this repository's workflows. A pointer,
	// because a forge that does not report it has said nothing, and "nothing"
	// must not read as "off" to the caller that needs it off ([Client.Create]).
	Actions *bool `json:"has_actions,omitempty"`

	// Perm is what the READING actor may do here, as the forge computed it. It
	// is present on a repository read and absent from a list, and it is how a
	// caller asks "may this person write?" without reimplementing the ACL —
	// see [Client.Writable].
	Perm *Perm `json:"permissions,omitempty"`
}

// Perm is the forge's own verdict on one actor's access to one repository.
type Perm struct {
	Admin bool `json:"admin"`
	Push  bool `json:"push"`
	Pull  bool `json:"pull"`
}

// User is a forge account, as an issue's author or assignee.
type User struct {
	Login  string `json:"login"`
	Name   string `json:"full_name"`
	Avatar string `json:"avatar_url"`
}

// Label is a forge label. It carries the board's column: the todo's status is
// a label set on the forge, not a column in a table here (see [Issues]).
type Label struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

// Milestone is a forge milestone, always repo-scoped. It reaches us only as a
// field on an [Issue], where its due date IS that issue's deadline — which is
// the one thing a milestone is, and the reason there is no second resource for
// it here or upstream.
type Milestone struct {
	ID     int64  `json:"id"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Open   int    `json:"open_issues"`
	Closed int    `json:"closed_issues"`
	Due    string `json:"due_on,omitempty"`
}

// Issue is one work item. The forge's issues-search answers labels, milestone
// and assignees INLINE, so a board renders from one request rather than one
// request per card.
type Issue struct {
	ID        int64      `json:"id"`
	Number    int64      `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	URL       string     `json:"html_url"`
	Labels    []Label    `json:"labels"`
	Milestone *Milestone `json:"milestone,omitempty"`
	User      *User      `json:"user,omitempty"`
	Assignees []User     `json:"assignees"`
	Created   string     `json:"created_at"`
	Updated   string     `json:"updated_at"`

	// PullRequest is non-nil when the row is a PR rather than an issue. The forge
	// returns both from one search; the todo's Kind is read from this.
	PullRequest *struct {
		Merged bool `json:"merged"`
	} `json:"pull_request,omitempty"`

	// Repository names the repo the issue lives in. Present on issues-search
	// (which spans repos) and the only way to address the issue afterwards.
	Repository *struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Owner    string `json:"owner"`
	} `json:"repository,omitempty"`
}

// ── the reads ────────────────────────────────────────────────────────────────

// Repos lists the repositories of `org` that this client's actor can see.
//
// The actor's own visibility is what bounds the answer: a user who is not a
// member of a private org gets that org's public repos and nothing else, decided
// by the forge rather than by a filter here.
// This is the expensive one — the forge computes permissions and statistics per
// repository, so it costs 10-22s for a 64-repo org against ~1s for a 1-repo org
// (measured on git.hanzo.ai). It is therefore READ THROUGH A CACHE keyed by
// (actor, org); cache.go states why that key must carry the actor, and why a
// bounded staleness window on a read is not the mirrored copy this package
// otherwise refuses.
func (c *Client) Repos(ctx context.Context, org string) ([]Repo, error) {
	if err := validSegment(org); err != nil {
		return nil, err
	}
	// Ahead of the cache, so an unscoped client refuses rather than taking a
	// slot in it. Same refusal do() would make, made before anything is stored.
	if c.actor == "" && !c.machine {
		return nil, ErrNoActor
	}
	got, err := c.repos.do(ctx, c.key(org), c.fill(org))
	if err != nil {
		return nil, err
	}
	// A copy: the cached slice is shared by every caller holding this entry, and
	// one that sorted or filtered it in place would rewrite what the next caller
	// reads.
	return append([]Repo(nil), got...), nil
}

// Inventory is [Client.Repos] read from the forge NOW, with no cache.
//
// The two are the same question asked for different purposes. A board being
// rendered can take an answer minutes old — that is what the staleness window in
// cache.go buys, and what makes a board load in three seconds instead of twenty.
// A JUDGEMENT cannot: the visibility audit closes every repository no live
// project permits to be open, and a stale list would have it act on a repository
// that has since changed and, worse, silently skip one that has since been
// opened. So the caller that decides something reads the forge.
//
// It neither reads nor fills the cache, so an audit cannot displace what a board
// is being served from, and cannot be served what a board left behind.
//
// whole is false when the namespace is larger than one walk reads ([maxRepoPages]).
// The list is still returned, because this caller CLOSES what it finds and never
// prunes from what it does not: a partial sweep closes strictly more than the no
// sweep a refusal would leave, and an audit that stops running is exactly the
// state a tenant could arrange by minting projects. It is the caller's business
// to say so out loud — the repositories past the ceiling are NOT audited.
func (c *Client) Inventory(ctx context.Context, org string) (repos []Repo, whole bool, err error) {
	if err := validSegment(org); err != nil {
		return nil, false, err
	}
	if c.actor == "" && !c.machine {
		return nil, false, ErrNoActor
	}
	repos, whole, err = c.listRepos(ctx, org)
	if errors.Is(err, ErrNotFound) {
		// A namespace that does not exist has no repositories, which is a COMPLETE
		// answer for the close-only audit: nothing is open, so nothing is to close.
		// Only a genuine 404 is read this way — an unknown-actor refusal is a real
		// failure and stays one, never a silently-empty pass.
		// The community catalogue is created lazily by the first publish
		// (apps/projects apply → [Client.EnsureOrg]); before then this finds
		// nothing rather than erroring on every sweep forever.
		return nil, true, nil
	}
	return repos, whole, err
}

// listRepos is the uncached walk of the org's repository pages.
//
// It fetches SMALL PAGES CONCURRENTLY, which is the whole reason a board that
// used to take twenty seconds takes three. See [repoPage] for the measurement
// and the cost model behind it.
//
// The shape is: one page to learn the size of the list, then the rest at once.
// X-Total-Count is what makes that possible — without it the only way to find
// the end of a list is to keep asking until a page comes back short, and that is
// inherently serial.
//
// whole says the list ENDED — every repository the org has is in it. It is a
// return value rather than an error because the two callers want different
// things from a namespace past the ceiling, and neither wants a short list that
// cannot be told from a complete one ([maxRepoPages]).
func (c *Client) listRepos(ctx context.Context, org string) (repos []Repo, whole bool, err error) {
	path := "/orgs/" + url.PathEscape(org) + "/repos"
	fetch := func(ctx context.Context, p int) ([]Repo, http.Header, error) {
		var batch []Repo
		q := url.Values{"limit": {strconv.Itoa(repoPage)}, "page": {strconv.Itoa(p)}}
		h, err := c.get(ctx, path, q, &batch)
		return batch, h, err
	}

	first, hdr, err := fetch(ctx, 1)
	if err != nil {
		return nil, false, err
	}
	total, err := strconv.Atoi(strings.TrimSpace(hdr.Get("X-Total-Count")))
	if err != nil || total <= len(first) {
		// Either the whole list arrived, or this forge does not count its lists.
		// Nothing more to fetch in the first case; in the second, fall through to
		// the serial walk, which is SLOWER BUT CORRECT — a degradation, not a
		// second design.
		if err == nil {
			return first, true, nil
		}
		return c.walkRepos(ctx, path, first)
	}

	pages := (total + repoPage - 1) / repoPage
	if pages > maxRepoPages {
		// Read what can be read and say it is not everything. The forge has already
		// said how many there are, so this is the one place that can tell the
		// difference between a complete list and the first 2,500 of one.
		pages, whole = maxRepoPages, false
	} else {
		whole = true
	}
	// Page 1 is already in hand; the rest go out together.
	out := make([][]Repo, pages)
	out[0] = first
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		bad  error
		sem  = make(chan struct{}, fanout)
		once sync.Once
	)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for p := 2; p <= pages; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			batch, _, err := fetch(ctx, p)
			if err != nil {
				// One page's failure fails the walk. A repository list silently
				// missing the pages that errored is a wrong answer presented as a
				// complete one, and downstream it reads as "those boards do not
				// exist".
				once.Do(func() {
					mu.Lock()
					bad = err
					mu.Unlock()
					cancel()
				})
				return
			}
			mu.Lock()
			out[p-1] = batch
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	if bad != nil {
		return nil, false, bad
	}
	// Concatenated in PAGE ORDER, not completion order, so the list a caller
	// sees does not reshuffle between two identical reads.
	all := make([]Repo, 0, total)
	for _, b := range out {
		all = append(all, b...)
	}
	return all, whole, nil
}

// walkRepos finishes the list one page at a time, for a forge that does not send
// X-Total-Count. Correct and slow: it is what the concurrent walk above replaced,
// kept only for the case that makes the fast path impossible.
//
// A SHORT PAGE is the end of the list, and it is the only thing that is. Running
// out of pages first means the list goes on past the ceiling, and what comes
// back then is what was read AND the fact that it is not everything — never a
// short list wearing the shape of a complete one. See [maxRepoPages].
func (c *Client) walkRepos(ctx context.Context, path string, first []Repo) (repos []Repo, whole bool, err error) {
	all := first
	for p := 2; p <= maxRepoPages; p++ {
		var batch []Repo
		q := url.Values{"limit": {strconv.Itoa(repoPage)}, "page": {strconv.Itoa(p)}}
		if err := c.do(ctx, path, q, &batch); err != nil {
			return nil, false, err
		}
		all = append(all, batch...)
		if len(batch) < repoPage {
			return all, true, nil
		}
	}
	return all, false, nil
}

// Repo reads ONE repository by name.
//
// The board-detail page needs a single repository, and finding it by listing the
// org's inventory is what made that page cost twenty seconds: the list endpoint
// charges per repository RETURNED (see [repoPage]), so 249 of the 250 it returns
// are waste. A direct read is ~1s no matter how large the org is.
//
// A repository the actor cannot see is 404 and surfaces as [ErrUnknownActor],
// the same as one that does not exist — which is the right answer for a named
// board, and does not tell a caller whether a private repo is there.
func (c *Client) Repo(ctx context.Context, org, name string) (Repo, error) {
	if err := validSegment(org); err != nil {
		return Repo{}, err
	}
	if err := validSegment(name); err != nil {
		return Repo{}, fmt.Errorf("forge: repo: %w", err)
	}
	var r Repo
	err := c.do(ctx, "/repos/"+url.PathEscape(org)+"/"+url.PathEscape(name), nil, &r)
	return r, err
}

// Issue reads ONE work item by its repository and per-repo number.
//
// The org-wide [Client.Issues] search can find it, and that is what reading a
// single row used to cost: a fan-out over every repository the actor can see, to
// keep one of the rows it returns. This charges for the one.
//
// An issue the actor cannot see is 404 and surfaces as [ErrUnknownActor], the
// same as one that does not exist — which is the right answer for a named row
// and does not tell a caller whether a private one is there.
func (c *Client) Issue(ctx context.Context, org, repo string, number int64) (Issue, error) {
	if err := validSegment(org); err != nil {
		return Issue{}, err
	}
	if err := validSegment(repo); err != nil {
		return Issue{}, fmt.Errorf("forge: issue: %w", err)
	}
	if number <= 0 {
		return Issue{}, fmt.Errorf("forge: issue: bad number %d", number)
	}
	var i Issue
	err := c.do(ctx, "/repos/"+url.PathEscape(org)+"/"+url.PathEscape(repo)+
		"/issues/"+strconv.FormatInt(number, 10), nil, &i)
	// The single-issue endpoint answers the row without the repository stamp the
	// search puts on it, so fill it in here: every caller reads Repo to know which
	// board the row is on, and one that arrives blank is a row on no board.
	if err == nil && i.Repository == nil {
		i.Repository = &struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
			Owner    string `json:"owner"`
		}{Name: repo, FullName: org + "/" + repo, Owner: org}
	}
	return i, err
}

// ReposWarm returns the repository inventory ONLY if it is already held, and
// starts filling it behind the caller when it is not.
//
// It exists so a caller that can do without the inventory never waits for it.
// The board list is assembled from issues-search (~1.5s for this forge's largest
// org, where the inventory is ~100s); the inventory, when warm, only adds the
// boards that have no work on them yet. Blocking on it would trade a complete
// answer for one nobody stays to see.
func (c *Client) ReposWarm(ctx context.Context, org string) ([]Repo, bool) {
	if validSegment(org) != nil || c.actor == "" {
		return nil, false
	}
	got, ok := c.repos.warm(ctx, c.key(org), c.fill(org))
	if !ok {
		return nil, false
	}
	return append([]Repo(nil), got...), true
}

// fill is what the CACHED readers put in the entry, and the one place a partial
// list is refused.
//
// Everything served from that entry renders or PRUNES from it — a board, a
// milestone rollup, a fleet's desired set — and each of them reads a short list
// as "those do not exist". So a namespace the walk could not read to the end
// caches nothing and answers an error naming the ceiling. [Client.Inventory] is
// the one caller that can act on a partial answer, and it does not come through
// here.
func (c *Client) fill(org string) func(context.Context) ([]Repo, error) {
	return func(ctx context.Context) ([]Repo, error) {
		all, whole, err := c.listRepos(ctx, org)
		switch {
		case err != nil:
			return nil, err
		case !whole:
			return nil, fmt.Errorf("forge: org %s has more repositories than the %d this walk reads",
				org, maxRepoPages*repoPage)
		}
		return all, nil
	}
}

// IssueFilter narrows an issue search. Every field is OPTIONAL and none of them
// carries tenancy: the org is a separate, non-optional argument to [Client.Issues]
// precisely so it can never arrive as part of a caller-supplied filter.
type IssueFilter struct {
	// State is "open", "closed" or "all". Empty means the forge's default (open).
	State string
	// Labels selects issues carrying ALL of these labels.
	Labels []string
	// Milestone selects issues in a milestone, by title.
	Milestone string
	// Type is "issues" or "pulls"; empty returns both.
	Type string
	// Limit caps the rows returned. Zero means every page up to [maxPages].
	Limit int
}

// Issues searches every repo of `org` the actor can see, in one call per page.
//
// The forge's /repos/issues/search answers labels, milestone, assignees and the
// owning repository inline, which is what lets the board render columns without
// an N+1 walk: a column is a label, a card is one of these rows, and moving a
// card is a relabel of the same row.
func (c *Client) Issues(ctx context.Context, org string, f IssueFilter) ([]Issue, error) {
	if err := validSegment(org); err != nil {
		return nil, err
	}
	var all []Issue
	for p := 1; p <= maxPages; p++ {
		lim := page
		if f.Limit > 0 && f.Limit-len(all) < lim {
			lim = f.Limit - len(all)
		}
		if lim <= 0 {
			break
		}
		q := url.Values{
			// owner is the TENANCY of this call. It is set from the org argument,
			// which every caller resolves from a validated principal — never from a
			// filter field, and never from a request body.
			"owner": {org},
			"limit": {strconv.Itoa(lim)},
			"page":  {strconv.Itoa(p)},
		}
		if f.State != "" {
			q.Set("state", f.State)
		}
		if len(f.Labels) > 0 {
			q.Set("labels", strings.Join(f.Labels, ","))
		}
		if f.Milestone != "" {
			q.Set("milestones", f.Milestone)
		}
		if f.Type != "" {
			q.Set("type", f.Type)
		}
		var batch []Issue
		if err := c.do(ctx, "/repos/issues/search", q, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < lim {
			break
		}
		if f.Limit > 0 && len(all) >= f.Limit {
			break
		}
	}
	return all, nil
}

// ── the writes ───────────────────────────────────────────────────────────────
//
// Every write is made under the caller's Sudo actor, so the forge records the
// HUMAN as the author of the issue and of each label change — not a shared bot.
// That is the audit property a machine identity would destroy, and it is the
// reason the write path is worth building on Sudo rather than on a second
// per-user credential.

// send issues one authenticated, sudoed request carrying a JSON body.
type sendOpts struct {
	method string
	path   string
	body   any
	out    any
}

func (c *Client) send(ctx context.Context, o sendOpts) error {
	if c.actor == "" && !c.machine {
		return ErrNoActor
	}
	if c.token == "" {
		return ErrNoToken
	}
	var rdr io.Reader
	if o.body != nil {
		b, err := json.Marshal(o.body)
		if err != nil {
			return fmt.Errorf("forge: encode body: %w", err)
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, o.method, c.base+o.path, rdr)
	if err != nil {
		return fmt.Errorf("forge: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if !c.machine {
		req.Header.Set("Sudo", c.actor)
	}
	req.Header.Set("Accept", "application/json")
	if o.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("forge: %s %s: %w", o.method, o.path, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		if c.machine {
			return fmt.Errorf("%w: %s", ErrNotFound, o.path)
		}
		return fmt.Errorf("%w: %s", ErrUnknownActor, c.actor)
	case resp.StatusCode == http.StatusConflict:
		// Named rather than lumped into the generic failure below, because the
		// create paths treat it as the state they wanted: a repository that is
		// already there does not have to be made again.
		return fmt.Errorf("%w: %s", ErrExists, o.path)
	case resp.StatusCode == http.StatusUnprocessableEntity, resp.StatusCode == http.StatusMethodNotAllowed:
		var why struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&why)
		msg := strings.TrimSpace(why.Message)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		sentinel := ErrInvalid
		if resp.StatusCode == http.StatusMethodNotAllowed {
			sentinel = ErrNotNow
		}
		return fmt.Errorf("%w: %s %s: %s", sentinel, o.method, o.path, msg)
	case resp.StatusCode == http.StatusUnauthorized:
		// 401 is about OUR TOKEN, on a write as on a read: the forge does not
		// accept the credential, and re-minting it is the fix.
		return fmt.Errorf("%w: %s %s: refused (%d)", ErrCredentialRejected, o.method, o.path, resp.StatusCode)
	case resp.StatusCode == http.StatusForbidden:
		// A sudoed write the ACTOR may not make lands here. It is the forge
		// enforcing its own ACL on the human, which is the point of Sudo.
		return fmt.Errorf("forge: %s %s: refused (%d)", o.method, o.path, resp.StatusCode)
	case resp.StatusCode >= 300:
		return fmt.Errorf("forge: %s %s: unexpected status %d", o.method, o.path, resp.StatusCode)
	}
	if o.out == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("forge: read %s: %w", o.path, err)
	}
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, o.out); err != nil {
		return fmt.Errorf("forge: decode %s: %w", o.path, err)
	}
	return nil
}

// NewIssue is the issue to open. Labels carry the board column, so a card
// created into a column is one call.
type NewIssue struct {
	Title     string   `json:"title"`
	Body      string   `json:"body,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	Assignees []string `json:"assignees,omitempty"`
}

// CreateIssue opens an issue on org/repo as the actor.
func (c *Client) CreateIssue(ctx context.Context, org, repo string, n NewIssue) (Issue, error) {
	if err := validSegment(org); err != nil {
		return Issue{}, err
	}
	if err := validSegment(repo); err != nil {
		return Issue{}, fmt.Errorf("forge: repo: %w", err)
	}
	if strings.TrimSpace(n.Title) == "" {
		return Issue{}, errors.New("forge: empty title")
	}
	var out Issue
	err := c.send(ctx, sendOpts{
		method: http.MethodPost,
		path:   "/repos/" + url.PathEscape(org) + "/" + url.PathEscape(repo) + "/issues",
		body:   n, out: &out,
	})
	if err == nil && out.Number <= 0 {
		return Issue{}, fmt.Errorf("%w: POST %s/%s issues answered no issue number", ErrUnanswered, org, repo)
	}
	return out, err
}

// IssuePatch changes an issue. A nil field is left alone — the forge treats an
// absent key as "unchanged", so this must not marshal zero values.
// Labels are NOT here: they move through [Client.SetLabels], which REPLACES the
// set, because the board's column is a label and "move this card" must be one
// unambiguous operation rather than a field on a general-purpose patch.
type IssuePatch struct {
	Title *string `json:"title,omitempty"`
	Body  *string `json:"body,omitempty"`
	State *string `json:"state,omitempty"`
	// Assignees is who holds the issue, REPLACING the set — an empty slice
	// clears it, which is why the field is a pointer: absent leaves the holder
	// alone, and present-and-empty takes the work off everybody.
	//
	// The forge keeps a SET and this surface offers one holder, because two
	// workers on one item is the state `claim` exists to refuse. Sending a set
	// of one keeps the wire honest to the forge's own shape.
	Assignees *[]string `json:"assignees,omitempty"`
}

// PatchIssue edits an issue's fields as the actor.
func (c *Client) PatchIssue(ctx context.Context, org, repo string, number int64, p IssuePatch) error {
	if err := validSegment(org); err != nil {
		return err
	}
	if err := validSegment(repo); err != nil {
		return fmt.Errorf("forge: repo: %w", err)
	}
	return c.send(ctx, sendOpts{
		method: http.MethodPatch,
		path:   fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(org), url.PathEscape(repo), number),
		body:   p,
	})
}

// RepoIssues lists non-PR issues on one repository, paginated up to [maxPages].
// state is "open", "closed", or "all" (empty defaults to "open").
func (c *Client) RepoIssues(ctx context.Context, org, repo, state string) ([]Issue, error) {
	if err := validSegment(org); err != nil {
		return nil, err
	}
	if err := validSegment(repo); err != nil {
		return nil, fmt.Errorf("forge: repo: %w", err)
	}
	path := "/repos/" + url.PathEscape(org) + "/" + url.PathEscape(repo) + "/issues"
	var all []Issue
	for p := 1; p <= maxPages; p++ {
		q := url.Values{
			"type":  {"issues"},
			"limit": {strconv.Itoa(page)},
			"page":  {strconv.Itoa(p)},
		}
		if state != "" {
			q.Set("state", state)
		}
		var batch []Issue
		if err := c.do(ctx, path, q, &batch); err != nil {
			return nil, err
		}
		for _, is := range batch {
			if is.PullRequest == nil {
				all = append(all, is)
			}
		}
		if len(batch) < page {
			break
		}
	}
	return all, nil
}

// Comment posts one comment on an issue as the actor.
func (c *Client) Comment(ctx context.Context, org, repo string, number int64, body string) error {
	_, err := c.CreateComment(ctx, org, repo, number, body)
	return err
}

// CreateComment posts one comment on an issue or pull request as the actor and
// returns the created comment (including its forge ID).
func (c *Client) CreateComment(ctx context.Context, org, repo string, number int64, body string) (Note, error) {
	if err := validSegment(org); err != nil {
		return Note{}, err
	}
	if err := validSegment(repo); err != nil {
		return Note{}, fmt.Errorf("forge: repo: %w", err)
	}
	if number <= 0 {
		return Note{}, fmt.Errorf("forge: comment: bad number %d", number)
	}
	if strings.TrimSpace(body) == "" {
		return Note{}, errors.New("forge: empty comment")
	}
	var out Note
	err := c.send(ctx, sendOpts{
		method: http.MethodPost,
		path:   fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(org), url.PathEscape(repo), number),
		body:   map[string]string{"body": body},
		out:    &out,
	})
	return out, err
}

// SetLabels REPLACES an issue's label set, which is how a card moves between
// columns: the column is a label, so moving it is a relabel and not an update to
// a status column that a forge-side change could contradict.
func (c *Client) SetLabels(ctx context.Context, org, repo string, number int64, labels []string) error {
	if err := validSegment(org); err != nil {
		return err
	}
	if err := validSegment(repo); err != nil {
		return fmt.Errorf("forge: repo: %w", err)
	}
	if labels == nil {
		labels = []string{}
	}
	return c.send(ctx, sendOpts{
		method: http.MethodPut,
		path:   fmt.Sprintf("/repos/%s/%s/issues/%d/labels", url.PathEscape(org), url.PathEscape(repo), number),
		body:   map[string]any{"labels": labels},
	})
}

// isMissing reports whether err is the forge saying "there is no such thing",
// in either of the two spellings a 404 can arrive in — as plain absence on a
// machine call, or as an unreadable/unknown actor on a sudoed one.
//
// It exists so that the callers for which absence IS the wanted state (a
// withdrawal, a create-if-absent) can say so once instead of each remembering
// that the same status has two names.
func isMissing(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnknownActor)
}

// validSegment refuses a name that is empty or not a forge path segment. Owners
// and repositories share it: both are one segment of the same URL.
//
// The name reaches this package from a validated principal, so a bad value is a
// bug rather than an attack — but it is interpolated into a URL PATH, and a
// value bearing "/" or "..", or a lone ".", would address a different endpoint
// than the one the call site wrote. Refusing here means no call site can be the
// place that forgot.
//
// It refuses rather than folds, unlike kms.OrgPath, and the difference is which
// namespace owns the name: a KMS path is ours to derive, while a forge owner is a
// name the forge already gave a repository, so folding it would address something
// that is not there.
func validSegment(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: empty", ErrBadName)
	}
	if name != strings.TrimSpace(name) {
		return fmt.Errorf("%w: %q has surrounding space", ErrBadName, name)
	}
	if name == "." || strings.ContainsAny(name, "/\\?#%") || strings.Contains(name, "..") {
		return fmt.Errorf("%w: %q is not a path segment", ErrBadName, name)
	}
	return nil
}

// Segment is the rule every call of this package holds an owner or repository
// name to ([ErrBadName]), for a caller that addresses the forge's API itself
// (apps/sync collab) and so must refuse what this package would.
func Segment(name string) error { return validSegment(name) }

// Basic is the deployment's own credential for git over HTTPS to this forge, as
// a basic-auth pair (the forge takes a token as the password). It reaches a git
// subprocess env-only, never argv or a log, and only to read a repository the
// forge has already said, as the person asking, that they may (apps/git link.go).
func (c *Client) Basic() (user, password string) { return "hanzo", c.token }

// Authorization is the Authorization header value this client calls the forge's
// REST API with: the deployment's own credential, as [Client.do] attaches it.
// It is for a caller that speaks the forge's API itself (apps/sync collab), which
// confines what it reaches to its org's namespaces. Empty when the client holds no
// credential.
func (c *Client) Authorization() string {
	if c.token == "" {
		return ""
	}
	return "Bearer " + c.token
}
