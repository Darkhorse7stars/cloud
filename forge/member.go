package forge

// member.go — a person's account on the forge, and their seat in the namespace
// the platform made for their org ([Workspace]).
//
// The account is the person's forge identity, bound to their IAM identity: its
// login name is the IAM subject behind [seat], which is how [Client.Account]
// finds it. The forge keeps no login source ([throwaway] says why), so the login
// name is the whole binding, as it is for the forge itself. Nothing reads a name
// or an address to decide who an account is.
//
// It is made restricted and PROHIBITED FROM SIGNING IN, and its binding is one
// neither of the forge's own ways in resolves: its sign-in through IAM matches
// the bare subject, and an IAM bearer resolves only through a link that sign-in
// writes. A person reaches their org's code through Hanzo, which acts for them
// (Sudo) only inside the namespace recorded for the org their token validates;
// an account that could also be reached directly would keep its seat after IAM
// removed the person from the org. An account found under a seat binding that
// can sign in is closed before it is seated, and one that will not close is
// refused ([ErrSignsIn]).
//
// The seat is a place in the namespace's members team ([team]): read the code,
// write the issues, on every repository, creating none. That is what the
// forge's ACL reads when cloud acts as the person — the board's second control,
// beside the validated org.
//
// Membership of an estate org seats nobody on the forge. Every self sign-up lands
// in the estate's IAM org (account.SignupOrg), so that membership names nobody in
// particular: read and write on an estate repository come only from a team its
// owners placed the person in.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// throwaway is the password an account is made with, which nobody ever holds.
//
// The forge keeps NO login source: migration 346 deleted them, and Hanzo IAM is
// configured in its env instead (universe charts/app/values/hanzo/hanzo-git.yaml).
// An IAM subject names the account a sign-in linked, else the one account whose
// login_name it is (the forge's services/auth/iam.go), so an account is bound by
// its login name alone. It used to be bound by the pair (login source 1, login
// name), and once the source was gone the forge refused every account made with it
// — "login source does not exist [id: 1]" — so no seat was made and no board read.
//
// An account with no source is a local one, and the forge makes a local one only
// with a password that passes its length, complexity and breach checks. Nobody
// signs in with it: a seat is prohibited from signing in, and a provisioned account
// signs in through IAM. So it is random, and thrown away.
func throwaway() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("forge: make an account's password: %w", err)
	}
	// One of each class the forge's complexity check may ask for.
	return base64.RawURLEncoding.EncodeToString(b[:]) + "aA1!", nil
}

// team is the members team of a made namespace.
const team = "members"

// seat prefixes the subject in a seat's login name, and the derived login in its
// username: the first keeps the forge's own sign-in from ever resolving to it, and
// the second keeps a seat from taking a name a person's own sign-in derives.
const (
	seat      = "seat:"
	seatLogin = "seat-"
)

// teamUnits is what a seat may do in every repository of the namespace.
var teamUnits = map[string]string{
	"repo.code":     "read",
	"repo.issues":   "write",
	"repo.pulls":    "read",
	"repo.releases": "read",
	"repo.wiki":     "read",
	"repo.projects": "read",
}

// Person is who an account is made for, as IAM holds them.
type Person struct {
	// Subject is the IAM subject (principal.SubjectFrom), and the binding.
	Subject string
	// Address is the address IAM holds for them, which the caller has confirmed
	// is verified.
	Address string
	// Name is their display name, shown beside what they file.
	Name string
}

// Enrolled is a person's place on the forge after [Client.Enroll].
type Enrolled struct {
	Login string
	// Made says this call created the account.
	Made bool
	// Seated says this call took the seat.
	Seated bool
}

// ErrAddressHeld is an address the forge already holds for an account bound to
// another sign-in. That account is never adopted. A seat is made with its own
// address ([Client.seatAddress]), so a seat meets this only when an account that
// is not that seat holds its address, which only an administrator's hand makes.
var ErrAddressHeld = errors.New("forge: this address belongs to a forge account tied to another sign-in")

// seatAddress is the address a seat's account is made with: its own, under the
// forge's no-reply domain (noreply.<host>, the forge's own NO_REPLY_ADDRESS
// default), and never the person's.
//
// A seat used to take the person's address, and the forge holds an address on one
// account only. A person with a forge account of their own — the one a sign-in on
// the forge makes, or Provision — held it there, so their seat could not be made
// ("your email address belongs to another sign-in on the code forge") and nobody
// with an account of their own could read a board. A seat is never signed into,
// is made with send_notify off and pushes nothing, so the address is only what the
// forge asks every account to have; a person's own account keeps theirs.
//
// It is a hash of the subject, so it is the same on every try and in every
// process — a racing enrol of the same person still meets its own seat — and it
// names nobody's address.
func (c *Client) seatAddress(subject string) string {
	host, _, _ := strings.Cut(c.host, ":")
	sum := sha256.Sum256([]byte(strings.TrimSpace(subject)))
	return seatLogin + fmt.Sprintf("%x", sum[:12]) + "@noreply." + host
}

// ErrSignsIn is an account under a seat binding that can sign in or is not
// restricted, which no seat may be.
var ErrSignsIn = errors.New("forge: the account bound to this seat can sign in")

// account is a forge user as the admin API answers it.
type account struct {
	ID         int64  `json:"id"`
	Login      string `json:"login"`
	Email      string `json:"email"`
	LoginName  string `json:"login_name"`
	Restricted bool   `json:"restricted"`
	Prohibited bool   `json:"prohibit_login"`
	Admin      bool   `json:"is_admin"`
}

// accountByLoginName finds the forge account with loginName; its Login is ""
// when there is none.
func (c *Client) accountByLoginName(ctx context.Context, loginName string) (account, error) {
	if !c.machine {
		return account{}, fmt.Errorf("forge: an account is looked up by the machine identity, not %q", c.actor)
	}
	loginName = strings.TrimSpace(loginName)
	if loginName == "" {
		return account{}, errors.New("forge: no login name to look up")
	}
	// By login name alone: the forge keeps no login source to filter by (throwaway).
	q := url.Values{
		"login_name": {loginName},
		"limit":      {"50"},
	}
	var rows []account
	if err := c.do(ctx, "/admin/users", q, &rows); err != nil {
		return account{}, fmt.Errorf("forge: find the account of %s: %w", loginName, err)
	}
	var found account
	for _, u := range rows {
		if u.LoginName != loginName || u.Login == "" {
			continue
		}
		if found.Login != "" {
			return account{}, fmt.Errorf("forge: two accounts are bound to %s", loginName)
		}
		found = u
	}
	return found, nil
}

// Account is the login of the forge account seated for an IAM subject, "" when
// there is none. The search filters by the binding and every row it answers is
// checked against it, so a search that ignored its filters names nobody.
func (c *Client) Account(ctx context.Context, subject string) (string, error) {
	a, err := c.accountByLoginName(ctx, seat+strings.TrimSpace(subject))
	return a.Login, err
}

// Provision gives p an account bound to their IAM subject that can sign in
// (login_name: p.Subject, restricted: true, and no prohibit_login), linked to the
// subject at the forge ([Client.link]) so the forge's IAM sign-in resolves the
// subject to it. An account this call made is confined ([Client.confine]) and
// linked, and deleted when either is refused. A found account is confined and
// linked only when it already has that shape (restricted, no site
// administrator); any other is the person's own or an administrator's and is
// left as it is.
// If an account already exists for p.Subject, it is returned with made=false.
// An address the forge holds for an account bound to anything else is
// [ErrAddressHeld]: that account is never answered as p's.
func (c *Client) Provision(ctx context.Context, p Person) (string, bool, error) {
	if !c.machine {
		return "", false, fmt.Errorf("forge: a person is provisioned by the machine identity, not %q", c.actor)
	}
	p.Subject, p.Address, p.Name = strings.TrimSpace(p.Subject), strings.TrimSpace(p.Address), strings.TrimSpace(p.Name)
	if p.Subject == "" || p.Address == "" {
		return "", false, errors.New("forge: a person is provisioned with a subject and a verified address")
	}
	mu := personLock(p.Subject)
	mu.Lock()
	defer mu.Unlock()

	found, err := c.accountByLoginName(ctx, p.Subject)
	if err != nil {
		return "", false, err
	}
	login, made := found.Login, false
	if login == "" {
		if login, made, err = c.create(ctx, p); err != nil {
			return "", false, err
		}
	}
	if !made && (found.Login == "" || !found.Restricted || found.Admin) {
		// A racing provision made it and confines it; or it is not Provision's.
		if found.Login != "" {
			slog.Info("forge: a found account is not Provision's and is left as it is",
				"login", login, "restricted", found.Restricted, "admin", found.Admin)
		}
		return login, false, nil
	}
	err = c.confine(ctx, login, p.Subject)
	if err == nil {
		err = c.link(ctx, login, p.Subject)
	}
	if err != nil {
		if made {
			_ = c.send(context.WithoutCancel(ctx), sendOpts{method: http.MethodDelete, path: "/admin/users/" + url.PathEscape(login)})
		}
		return "", false, err
	}
	return login, made, nil
}

// link records at the forge that IAM subject's tokens name the account login
// (PUT /admin/users/{login}/iam): a forge that resolves a subject by its external
// link alone finds a provisioned account only through it. The forge refuses to
// move a link (409) and to link a site administrator (422). A 404 from a forge
// that names its audience is the account gone, and an error; only an older forge
// ([Client.old]) lacks the route, and resolves the subject by the login name
// confine set.
func (c *Client) link(ctx context.Context, login, subject string) error {
	err := c.send(ctx, sendOpts{
		method: http.MethodPut,
		path:   "/admin/users/" + url.PathEscape(login) + "/iam",
		body:   map[string]string{"subject": subject},
	})
	switch {
	case errors.Is(err, ErrNotFound) && c.old:
		slog.Warn("forge: no IAM link route; the account resolves by its login name", "login", login)
		return nil
	case err != nil:
		return fmt.Errorf("forge: link the account %s to its IAM subject: %w", login, err)
	}
	return nil
}

// create makes p's account under the first free login the address derives, and
// says whether this call made it: false is a racing provision of the same person
// that made it first.
func (c *Client) create(ctx context.Context, p Person) (string, bool, error) {
	derived := Login(p.Address)
	if derived == "" {
		return "", false, fmt.Errorf("forge: no login can be derived from %q", p.Address)
	}
	pw, err := throwaway()
	if err != nil {
		return "", false, err
	}
	for n := 1; n <= makeTries; n++ {
		name := numbered(derived, n)
		if name == "" || Reserved(name) || validSegment(name) != nil {
			continue
		}
		err := c.send(ctx, sendOpts{
			method: http.MethodPost,
			path:   "/admin/users",
			body: map[string]any{
				"username":             name,
				"email":                p.Address,
				"full_name":            p.Name,
				"password":             pw,
				"login_name":           p.Subject,
				"must_change_password": false,
				"send_notify":          false,
				"restricted":           true,
				"visibility":           "private",
			},
		})
		switch {
		case err == nil:
			return name, true, nil
		case errors.Is(err, ErrInvalid) && strings.Contains(err.Error(), "e-mail already in use"):
			// A racing provision of the same person made their account first. An
			// account holding the address that is not bound to p.Subject is someone
			// else's binding, and is never answered as p's.
			if ex, aerr := c.accountByLoginName(ctx, p.Subject); aerr == nil && ex.Login != "" {
				return ex.Login, false, nil
			}
			return "", false, fmt.Errorf("%w: %s", ErrAddressHeld, p.Address)
		case errors.Is(err, ErrExists), errors.Is(err, ErrInvalid) && taken(err):
			continue
		default:
			return "", false, fmt.Errorf("forge: provision the account of %s: %w", p.Subject, err)
		}
	}
	return "", false, fmt.Errorf("forge: no free login for %q in %d tries", p.Address, makeTries)
}

// confine holds a provisioned account to what its teams grant: restricted, no
// repository of its own (max_repo_creation 0) and no organization it makes. The
// forge's admin edit takes the login name with every change, so the binding is
// restated with it.
func (c *Client) confine(ctx context.Context, login, subject string) error {
	err := c.send(ctx, sendOpts{
		method: http.MethodPatch,
		path:   "/admin/users/" + url.PathEscape(login),
		body: map[string]any{
			"login_name":                subject,
			"restricted":                true,
			"max_repo_creation":         0,
			"allow_create_organization": false,
		},
	})
	if err != nil {
		return fmt.Errorf("forge: confine the account %s: %w", login, err)
	}
	return nil
}

// Enroll gives p an account bound to their subject, made when they have none,
// and a seat in owner's members team. Both halves are idempotent.
//
// owner is a namespace the platform made for the person's validated org; the
// caller resolves it from the org's record, never from anything the person sent.
func (c *Client) Enroll(ctx context.Context, owner string, p Person) (Enrolled, error) {
	if !c.machine {
		return Enrolled{}, fmt.Errorf("forge: a person is enrolled by the machine identity, not %q", c.actor)
	}
	if err := validSegment(owner); err != nil {
		return Enrolled{}, err
	}
	p.Subject, p.Address, p.Name = strings.TrimSpace(p.Subject), strings.TrimSpace(p.Address), strings.TrimSpace(p.Name)
	if p.Subject == "" || p.Address == "" {
		return Enrolled{}, errors.New("forge: a person is enrolled with a subject and a verified address")
	}
	mu := personLock(p.Subject)
	mu.Lock()
	defer mu.Unlock()
	login, err := c.Account(ctx, p.Subject)
	if err != nil {
		return Enrolled{}, err
	}
	out := Enrolled{Login: login}
	if login != "" {
		err := c.sealed(ctx, login, p)
		if errors.Is(err, ErrSignsIn) {
			// Only the platform writes a seat binding, so an open one is a seat
			// whose closing was cut short: it is closed now.
			err = c.shut(ctx, login, p)
		}
		if err != nil {
			return Enrolled{}, err
		}
		// Pre-#725 seats were created with the person's real email address, which
		// blocks them from signing into the forge interactively (hanzo-inc/cloud#965).
		// Move any such seat onto its synthetic noreply address now.
		if err := c.freeSeatEmail(ctx, login, p); err != nil {
			return Enrolled{}, err
		}
	} else {
		if out.Login, err = c.register(ctx, p); err != nil {
			return Enrolled{}, err
		}
		if out.Login == "" {
			return Enrolled{}, fmt.Errorf("forge: no account was made for %s", p.Subject)
		}
		out.Made = true
	}
	id, err := c.members(ctx, owner)
	if err != nil {
		return Enrolled{}, err
	}
	if out.Seated, err = c.seat(ctx, id, owner, out.Login); err != nil {
		return Enrolled{}, err
	}
	return out, nil
}

// register makes p's account under the first free login — [seatLogin] and the
// login the forge's own sign-in derives from the address, then `-2`, `-3`, … —
// skipping every name the estate keeps. Its address is the seat's own
// ([Client.seatAddress]), never p's.
func (c *Client) register(ctx context.Context, p Person) (string, error) {
	derived := Login(p.Address)
	if derived == "" {
		return "", fmt.Errorf("forge: no login can be derived from %q", p.Address)
	}
	base := seatLogin + derived
	address := c.seatAddress(p.Subject)
	pw, err := throwaway()
	if err != nil {
		return "", err
	}
	for n := 1; n <= makeTries; n++ {
		name := numbered(base, n)
		if name == "" || Reserved(name) || validSegment(name) != nil {
			continue
		}
		err := c.send(ctx, sendOpts{
			method: http.MethodPost,
			path:   "/admin/users",
			body: map[string]any{
				"username":             name,
				"email":                address,
				"full_name":            p.Name,
				"password":             pw,
				"login_name":           seat + p.Subject,
				"must_change_password": false,
				"send_notify":          false,
				"restricted":           true,
				"visibility":           "private",
			},
		})
		switch {
		case err == nil:
			return name, c.close(ctx, name, p)
		case errors.Is(err, ErrInvalid) && strings.Contains(err.Error(), "e-mail already in use"):
			// The seat's address is held. A racing enrol of the same person in another
			// process holds it under their own seat; anyone else's is refused.
			if login, aerr := c.Account(ctx, p.Subject); aerr == nil && login != "" {
				return login, c.sealed(ctx, login, p)
			}
			return "", fmt.Errorf("%w: %s", ErrAddressHeld, address)
		case errors.Is(err, ErrExists), errors.Is(err, ErrInvalid) && taken(err):
			continue // the name is somebody's, or one the forge does not allow
		default:
			return "", fmt.Errorf("forge: make the account of %s: %w", p.Subject, err)
		}
	}
	return "", fmt.Errorf("forge: no free login for %q in %d tries", p.Address, makeTries)
}

// taken reports whether a refused create named a login the forge will not give:
// held, reserved, or outside its alphabet. Any other refusal — a login source
// the forge does not hold, an address it will not take — is the answer.
func taken(err error) bool {
	m := err.Error()
	return strings.Contains(m, "user already exists") || strings.Contains(m, "name is reserved") ||
		strings.Contains(m, "name pattern") || strings.Contains(m, "name is invalid")
}

// sealed confirms the account under p's seat is bound to it, restricted and
// prohibited from signing in. The login name is the binding (throwaway); a seat made
// while the forge still kept a login source is the same seat.
func (c *Client) sealed(ctx context.Context, login string, p Person) error {
	var got account
	if err := c.do(ctx, "/users/"+url.PathEscape(login), nil, &got); err != nil {
		return fmt.Errorf("forge: read the account %s: %w", login, err)
	}
	switch {
	case got.LoginName != seat+p.Subject:
		return fmt.Errorf("forge: %s is bound as %q", login, got.LoginName)
	case !got.Prohibited || !got.Restricted:
		return fmt.Errorf("%w: %s", ErrSignsIn, login)
	}
	return nil
}

// freeSeatEmail moves a pre-#725 seat that still holds the person's real email
// onto its synthetic noreply address so interactive IAM sign-in can claim the
// real address (#965). Seats already on their synthetic address are untouched.
func (c *Client) freeSeatEmail(ctx context.Context, login string, p Person) error {
	want := c.seatAddress(p.Subject)
	var got account
	if err := c.do(ctx, "/users/"+url.PathEscape(login), nil, &got); err != nil {
		return fmt.Errorf("forge: read the account %s: %w", login, err)
	}
	if strings.EqualFold(got.Email, want) {
		return nil
	}
	if err := c.send(ctx, sendOpts{
		method: http.MethodPatch,
		path:   "/admin/users/" + url.PathEscape(login),
		body: map[string]any{
			"login_name":     seat + p.Subject,
			"email":          want,
			"prohibit_login": true,
			"restricted":     true,
		},
	}); err != nil {
		return fmt.Errorf("forge: move seat %s off %q: %w", login, got.Email, err)
	}
	return nil
}

// shut prohibits sign-in on login's account and reads the binding back.
func (c *Client) shut(ctx context.Context, login string, p Person) error {
	err := c.send(ctx, sendOpts{
		method: http.MethodPatch,
		path:   "/admin/users/" + url.PathEscape(login),
		body: map[string]any{
			"login_name":     seat + p.Subject,
			"prohibit_login": true,
			"restricted":     true,
		},
	})
	if err != nil {
		return fmt.Errorf("forge: close the account %s: %w", login, err)
	}
	return c.sealed(ctx, login, p)
}

// close shuts the account register just made. One that does not shut is deleted.
func (c *Client) close(ctx context.Context, login string, p Person) error {
	err := c.shut(ctx, login, p)
	if err != nil {
		_ = c.send(context.WithoutCancel(ctx), sendOpts{method: http.MethodDelete, path: "/admin/users/" + url.PathEscape(login)})
		return fmt.Errorf("forge: close the account %s: %w", login, err)
	}
	return nil
}

// members is the id of owner's members team, made when owner has none.
func (c *Client) members(ctx context.Context, owner string) (int64, error) {
	path := "/orgs/" + url.PathEscape(owner) + "/teams"
	// find reads every page: a team past the first is still found, and so is
	// never made a second time.
	// It reads one page past the bound, so exactly maxPages full pages is not an
	// error.
	find := func() (int64, error) {
		for p := 1; ; p++ {
			var teams []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			}
			q := url.Values{"limit": {strconv.Itoa(page)}, "page": {strconv.Itoa(p)}}
			if err := c.do(ctx, path, q, &teams); err != nil {
				return 0, fmt.Errorf("forge: read the teams of %s: %w", owner, err)
			}
			if p > maxPages && len(teams) > 0 {
				return 0, fmt.Errorf("forge: %s has more than %d teams", owner, maxPages*page)
			}
			for _, t := range teams {
				if strings.EqualFold(t.Name, team) {
					return t.ID, nil
				}
			}
			if len(teams) < page {
				return 0, nil
			}
		}
	}
	if id, err := find(); err != nil || id != 0 {
		return id, err
	}
	var made struct {
		ID int64 `json:"id"`
	}
	err := c.send(ctx, sendOpts{
		method: http.MethodPost,
		path:   path,
		body: map[string]any{
			"name":                      team,
			"description":               "The " + team + " team of " + owner,
			"permission":                "read",
			"includes_all_repositories": true,
			"can_create_org_repo":       false,
			"units_map":                 teamUnits,
		},
		out: &made,
	})
	switch {
	case err == nil && made.ID != 0:
		return made.ID, nil
	case err != nil && !errors.Is(err, ErrInvalid): // ErrInvalid: a racing call made it first
		return 0, fmt.Errorf("forge: make team %q in %s: %w", team, owner, err)
	}
	id, err := find()
	if err == nil && id == 0 {
		err = fmt.Errorf("%w: team %q in %s is not listed", ErrUnanswered, team, owner)
	}
	return id, err
}

// Signer is a forge account an IAM subject signs in to: one Provision made or the
// forge's own sign-in made, never a seat (seats do not sign in).
type Signer struct {
	Login string
	// Subject is the IAM subject the account is bound to: the subject linked to
	// it ([Client.links]), else its login_name.
	Subject string
}

// lapsed marks the login_name of an account [Client.Bar] barred: "lapsed:<subject>".
// A marked account resolves from no subject by login name, and only a bar this
// package placed carries it, so [Client.Reinstate] never lifts an administrator's.
const lapsed = "lapsed:"

// Signers lists every account that may sign in, is no site administrator, and
// is bound to an IAM subject: the subject linked to it, else a login_name that
// is a UUID, as IAM's subjects are. Each row is checked against those filters,
// so a search that ignored them lists nobody it should not. It reads one page
// past the bound and refuses a forge with more.
func (c *Client) Signers(ctx context.Context) ([]Signer, error) {
	if !c.machine {
		return nil, fmt.Errorf("forge: accounts are listed by the machine identity, not %q", c.actor)
	}
	linked, err := c.links(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := c.accounts(ctx, false)
	if err != nil {
		return nil, err
	}
	var out []Signer
	for _, u := range rows {
		if u.Login == "" || u.Prohibited || u.Admin {
			continue
		}
		sub, ok := linked[strings.ToLower(u.Login)]
		if !ok {
			sub = u.LoginName
		}
		if subject(sub) {
			out = append(out, Signer{Login: u.Login, Subject: sub})
		}
	}
	return out, nil
}

// Lapsed lists the accounts [Client.Bar] barred: barred from sign-in, no site
// administrator, and marked lapsed with the subject they were barred for.
func (c *Client) Lapsed(ctx context.Context) ([]Signer, error) {
	if !c.machine {
		return nil, fmt.Errorf("forge: accounts are listed by the machine identity, not %q", c.actor)
	}
	rows, err := c.accounts(ctx, true)
	if err != nil {
		return nil, err
	}
	var out []Signer
	for _, u := range rows {
		sub, ok := strings.CutPrefix(u.LoginName, lapsed)
		if u.Login == "" || !u.Prohibited || u.Admin || !ok || !subject(sub) {
			continue
		}
		out = append(out, Signer{Login: u.Login, Subject: sub})
	}
	return out, nil
}

// accounts lists the accounts that are no site administrator and are, or are
// not, barred from sign-in. It reads one page past the bound and refuses a forge
// with more.
func (c *Client) accounts(ctx context.Context, barred bool) ([]account, error) {
	var out []account
	for p := 1; ; p++ {
		q := url.Values{
			"is_prohibit_login": {strconv.FormatBool(barred)},
			"is_admin":          {"false"},
			"sort":              {"id"},
			"limit":             {strconv.Itoa(page)},
			"page":              {strconv.Itoa(p)},
		}
		var rows []account
		if err := c.do(ctx, "/admin/users", q, &rows); err != nil {
			return nil, fmt.Errorf("forge: list the accounts: %w", err)
		}
		if p > maxPages && len(rows) > 0 {
			return nil, fmt.Errorf("forge: more than %d accounts", maxPages*page)
		}
		out = append(out, rows...)
		if len(rows) < page {
			return out, nil
		}
	}
}

// links is every individual account's linked IAM subject, by lowercased login
// (GET /admin/iam). A forge without the route (404) links nothing: it binds by
// login_name. An account linked to two subjects resolves from neither, so it is
// left out.
func (c *Client) links(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	two := map[string]bool{}
	for p := 1; ; p++ {
		var rows []struct {
			Login   string `json:"login"`
			Subject string `json:"subject"`
		}
		q := url.Values{"limit": {strconv.Itoa(page)}, "page": {strconv.Itoa(p)}}
		err := c.do(ctx, "/admin/iam", q, &rows)
		if errors.Is(err, ErrNotFound) && p == 1 {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("forge: list the IAM links: %w", err)
		}
		if p > maxPages && len(rows) > 0 {
			return nil, fmt.Errorf("forge: more than %d IAM links", maxPages*page)
		}
		for _, r := range rows {
			login := strings.ToLower(r.Login)
			if prev, ok := out[login]; ok && prev != r.Subject {
				two[login] = true
			}
			out[login] = r.Subject
		}
		if len(rows) < page {
			for login := range two {
				delete(out, login)
			}
			return out, nil
		}
	}
}

// subject reports whether s is shaped as an IAM subject: a UUID in its canonical
// 36-character form.
func subject(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil && len(s) == 36
}

// Bar stops s's account signing in (prohibit_login) and marks its login_name
// lapsed with s.Subject. The forge refuses an IAM token for an account that may
// not sign in.
func (c *Client) Bar(ctx context.Context, s Signer) error {
	return c.prohibit(ctx, s, true)
}

// Reinstate lifts a bar [Client.Bar] placed: sign-in back, and login_name the
// subject again.
func (c *Client) Reinstate(ctx context.Context, s Signer) error {
	return c.prohibit(ctx, s, false)
}

// prohibit bars s's account (login_name lapsed:<subject>) or lifts the bar
// (login_name <subject>).
func (c *Client) prohibit(ctx context.Context, s Signer, bar bool) error {
	if !c.machine {
		return fmt.Errorf("forge: an account is barred by the machine identity, not %q", c.actor)
	}
	if err := validSegment(s.Login); err != nil {
		return err
	}
	if !subject(s.Subject) {
		return fmt.Errorf("forge: %q is not an IAM subject", s.Subject)
	}
	name := s.Subject
	if bar {
		name = lapsed + s.Subject
	}
	return c.send(ctx, sendOpts{
		method: http.MethodPatch,
		path:   "/admin/users/" + url.PathEscape(s.Login),
		body:   map[string]any{"login_name": name, "prohibit_login": bar},
	})
}

// seat puts login in team id, and says whether this call did.
func (c *Client) seat(ctx context.Context, id int64, owner, login string) (bool, error) {
	path := "/teams/" + strconv.FormatInt(id, 10) + "/members/" + url.PathEscape(login)
	var u account
	err := c.do(ctx, path, nil, &u)
	if err == nil {
		return false, nil
	}
	if !isMissing(err) {
		return false, fmt.Errorf("forge: read %s's seat in %s: %w", login, owner, err)
	}
	if err := c.send(ctx, sendOpts{method: http.MethodPut, path: path}); err != nil {
		return false, fmt.Errorf("forge: seat %s in %s: %w", login, owner, err)
	}
	return true, nil
}

// numbered is the n-th login for base: base itself, then `-n`, cut to the
// forge's bound.
func numbered(base string, n int) string {
	suffix := ""
	if n > 1 {
		suffix = "-" + strconv.Itoa(n)
	}
	if len(base)+len(suffix) > nameMax {
		base = strings.TrimRight(base[:nameMax-len(suffix)], "-.")
	}
	if base == "" {
		return ""
	}
	return base + suffix
}

// Imported is the name a repository an org brings from another host takes in
// its workspace: the upstream account and name, folded, joined by '_'
// (apps/sync). An empty account is a name of its own, `_name`.
func Imported(account, name string) string {
	return strings.ToLower(strings.TrimSpace(account)) + "_" + strings.ToLower(strings.TrimSpace(name))
}

// people serializes [Client.Enroll] per subject within the process.
var people sync.Map // subject → *sync.Mutex

func personLock(subject string) *sync.Mutex {
	mu, _ := people.LoadOrStore(subject, &sync.Mutex{})
	return mu.(*sync.Mutex)
}
