// Copyright © 2026 Hanzo AI. MIT License.

package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
)

// lapseForge is a forge of accounts, each with a login_name and a sign-in bar,
// and, when links is set, the IAM subjects linked to them (GET /admin/iam).
type lapseForge struct {
	mu     sync.Mutex
	names  map[string]string // login -> login_name
	barred map[string]bool   // login -> prohibit_login
	links  map[string]string // login -> linked subject; nil is a forge without the route
	edits  int
}

func (f *lapseForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, forge.API)
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	pg, _ := strconv.Atoi(r.URL.Query().Get("page"))
	paged := func(total int) (int, int) {
		lo := min(max(pg-1, 0)*n, total)
		return lo, min(lo+n, total)
	}
	logins := slices.Sorted(func(yield func(string) bool) {
		for l := range f.names {
			if !yield(l) {
				return
			}
		}
	})
	switch {
	case path == "/admin/users" && r.Method == http.MethodGet:
		type row struct {
			Login      string `json:"login"`
			LoginName  string `json:"login_name"`
			Prohibited bool   `json:"prohibit_login"`
		}
		want := r.URL.Query().Get("is_prohibit_login") == "true"
		var rows []row
		for _, l := range logins {
			if f.barred[l] == want {
				rows = append(rows, row{l, f.names[l], f.barred[l]})
			}
		}
		lo, hi := paged(len(rows))
		_ = json.NewEncoder(w).Encode(rows[lo:hi])
	case path == "/admin/iam" && r.Method == http.MethodGet && f.links != nil:
		type link struct {
			Login   string `json:"login"`
			Subject string `json:"subject"`
		}
		var rows []link
		for _, l := range logins {
			if s, ok := f.links[l]; ok {
				rows = append(rows, link{l, s})
			}
		}
		lo, hi := paged(len(rows))
		_ = json.NewEncoder(w).Encode(rows[lo:hi])
	case strings.HasPrefix(path, "/admin/users/") && r.Method == http.MethodPatch:
		var in struct {
			LoginName  string `json:"login_name"`
			Prohibited bool   `json:"prohibit_login"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		login := strings.TrimPrefix(path, "/admin/users/")
		if _, ok := f.names[login]; !ok || in.LoginName == "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.names[login], f.barred[login] = in.LoginName, in.Prohibited
		f.edits++
		_ = json.NewEncoder(w).Encode(map[string]any{"login": login})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// state is login's login_name and whether it is barred.
func (f *lapseForge) state(login string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.names[login], f.barred[login]
}

// sub is the i'th IAM subject of a test.
func sub(i int) string { return fmt.Sprintf("0b9f5e2c-6a1d-4c3e-9f7a-%012d", i) }

// iamAt answers IAM's one-subject read: gone holds the subjects IAM holds no
// record of, forbidden the ones it forbids, and broken the ones it cannot
// answer for.
type iamAt struct {
	mu        sync.Mutex
	gone      map[string]bool
	forbidden map[string]bool
	broken    map[string]bool
	asked     []string
}

func (i *iamAt) subject(_ context.Context, in *client.SubjectIn) (*client.Lapse, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.asked = append(i.asked, in.Subject)
	if i.broken[in.Subject] {
		return nil, errors.New("iam unreachable")
	}
	return &client.Lapse{Held: !i.gone[in.Subject], Forbidden: i.forbidden[in.Subject]}, nil
}

// lapseWith points lapse at a forge holding n signing-in accounts (p00..,
// login_name sub(0)..), a directory read answering dir and err, and IAM's
// one-subject read answering at.
func lapseWith(t *testing.T, n int, dir *client.Directory, err error, at *iamAt) *lapseForge {
	t.Helper()
	f := &lapseForge{names: map[string]string{}, barred: map[string]bool{}}
	for i := range n {
		f.names[fmt.Sprintf("p%02d", i)] = sub(i)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	wasSrc, wasDir, wasSub, wasPage := madeSource, directoryFn, subjectFn, pageFn
	t.Cleanup(func() { madeSource, directoryFn, subjectFn, pageFn = wasSrc, wasDir, wasSub, wasPage })
	madeSource = func(context.Context) (*forge.Client, error) { return forge.New(srv.URL, "machine") }
	directoryFn = func(context.Context) (*client.Directory, error) { return dir, err }
	subjectFn = at.subject
	pageFn = func(context.Context, *client.Page) (*client.Paged, error) {
		t.Fatal("lapse paged; only runLapse pages")
		return nil, nil
	}
	return f
}

// holding is a directory of subjects from..to-1, the ones in forbidden forbidden.
func holding(from, to int, forbidden ...int) *client.Directory {
	d := &client.Directory{}
	for i := from; i < to; i++ {
		d.Users = append(d.Users, client.DirectoryUser{ID: sub(i), Forbidden: slices.Contains(forbidden, i)})
	}
	return d
}

func logins(ss []forge.Signer) []string {
	var out []string
	for _, s := range ss {
		out = append(out, s.Login)
	}
	slices.Sort(out)
	return out
}

// A SUBJECT IAM DELETED OR FORBIDS LOSES SIGN-IN: the directory names the
// candidates, IAM confirms each one subject at a time, and each confirmed
// account is barred and marked lapsed; a live one keeps sign-in.
func TestALapsedSubjectsAccountIsBarred(t *testing.T) {
	dir := holding(0, 6, 1)
	dir.Users = slices.Delete(dir.Users, 2, 3) // sub(2) deleted
	at := &iamAt{gone: map[string]bool{sub(2): true}, forbidden: map[string]bool{sub(1): true}}
	f := lapseWith(t, 6, dir, nil, at)
	p, err := lapse(context.Background())
	if err != nil || p.Refused != "" {
		t.Fatal(err, p.Refused)
	}
	if got := logins(p.Barred); !slices.Equal(got, []string{"p01", "p02"}) {
		t.Fatalf("barred %v, want p01 (forbidden) and p02 (deleted)", got)
	}
	if name, barred := f.state("p02"); !barred || name != "lapsed:"+sub(2) {
		t.Fatalf("p02 is %q barred=%v", name, barred)
	}
	if _, barred := f.state("p00"); barred {
		t.Fatal("a live subject's account was barred")
	}
	if !slices.Equal(at.asked, []string{sub(1), sub(2)}) {
		t.Fatalf("IAM was asked for %v, want the two candidates only", at.asked)
	}
}

// A DIRECTORY THAT LEAVES PEOPLE OUT BARS ONLY WHOM IAM CONFIRMS: of the eight a
// partial directory leaves out, the two IAM says are gone are barred, the six it
// still holds are not, and an unanswered subject is not barred.
func TestOnlyWhomIAMConfirmsIsBarred(t *testing.T) {
	at := &iamAt{gone: map[string]bool{sub(62): true, sub(69): true, sub(65): true}, broken: map[string]bool{sub(65): true}}
	f := lapseWith(t, 70, holding(0, 62), nil, at)
	p, err := lapse(context.Background())
	if err == nil || !strings.Contains(err.Error(), "iam unreachable") {
		t.Fatalf("lapse err = %v, want the unanswered subject named", err)
	}
	if got := logins(p.Barred); !slices.Equal(got, []string{"p62", "p69"}) || p.Refused != "" {
		t.Fatalf("barred %v refused %q, want p62 and p69 and no refusal", got, p.Refused)
	}
	if _, barred := f.state("p65"); barred {
		t.Fatal("a subject IAM did not answer for was barred")
	}
}

// A DIRECTORY THAT FAILED BARS NOBODY AND REFUSES: one that cannot be read and
// one that names nobody.
func TestAFailedDirectoryBarsNobody(t *testing.T) {
	for name, c := range map[string]struct {
		dir  *client.Directory
		err  error
		want string
	}{
		"unread": {nil, errors.New("iam down"), "iam down"},
		"empty":  {&client.Directory{}, nil, "names nobody"},
	} {
		t.Run(name, func(t *testing.T) {
			f := lapseWith(t, 70, c.dir, c.err, &iamAt{})
			p, err := lapse(context.Background())
			if err == nil || !strings.Contains(p.Refused, c.want) || len(p.Barred) != 0 || f.edits != 0 {
				t.Fatalf("lapse = %+v, %v (want %q); forge edits %d", p, err, c.want, f.edits)
			}
		})
	}
}

// MORE ABSENT SUBJECTS THAN A PASS BELIEVES BAR NONE OF THEM, EVER, WHILE IT
// LASTS: a store that holds none of sixty signers (the wrong store, a restore, a
// re-keyed migration) bars nobody over twelve passes and refuses each one, while
// subjects IAM forbids are barred whatever the count.
func TestAWrongStoreBarsNobody(t *testing.T) {
	at := &iamAt{gone: map[string]bool{}, forbidden: map[string]bool{}}
	for i := range 60 {
		at.gone[sub(i)] = true
	}
	for i := 60; i < 70; i++ {
		at.forbidden[sub(i)] = true
	}
	// The directory is someone else's: none of the signers, forbidden or not, is
	// live in it.
	f := lapseWith(t, 70, holding(100, 160), nil, at)
	for pass := range 12 {
		p, err := lapse(context.Background())
		if err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if !strings.Contains(p.Refused, "record of 60 of") {
			t.Fatalf("pass %d refused %q; want the 60 absent subjects held", pass, p.Refused)
		}
		if pass == 0 && len(p.Barred) != 10 {
			t.Fatalf("pass 0 barred %v; want the ten forbidden subjects", logins(p.Barred))
		}
	}
	for i := range 60 {
		if _, barred := f.state(fmt.Sprintf("p%02d", i)); barred {
			t.Fatalf("p%02d was barred on absence past the cap", i)
		}
	}
}

// ABSENT SUBJECTS WITHIN A PASS'S CAP ARE BARRED, AND THE CAP IS ON ABSENCE
// ALONE: seven absent of seventy are barred with nine forbidden beside them.
func TestAbsenceWithinTheCapIsBarred(t *testing.T) {
	at := &iamAt{gone: map[string]bool{}, forbidden: map[string]bool{}}
	for i := 50; i < 57; i++ {
		at.gone[sub(i)] = true
	}
	for i := 57; i < 66; i++ {
		at.forbidden[sub(i)] = true
	}
	lapseWith(t, 70, holding(0, 50), nil, at)
	p, err := lapse(context.Background())
	if err != nil || p.Refused != "" || len(p.Barred) != 16 {
		t.Fatalf("pass = %d barred, %q, %v; want 16 barred and no refusal", len(p.Barred), p.Refused, err)
	}
}

// FORBIDDING PAST THE CAP IS BARRED AND PAGES: twenty forbidden of a hundred
// (cap ten) are all barred and the pass alarms, and its page says how many; ten
// forbidden, the cap itself, are barred without one.
func TestForbiddingPastTheCapPages(t *testing.T) {
	for _, c := range []struct {
		forbidden, pages int
		alarm            bool
	}{{20, 1, true}, {10, 0, false}} {
		at := &iamAt{forbidden: map[string]bool{}}
		var marked []int
		for i := range c.forbidden {
			at.forbidden[sub(i)] = true
			marked = append(marked, i)
		}
		lapseWith(t, 100, holding(0, 100, marked...), nil, at)
		p, err := lapse(context.Background())
		if err != nil || p.Refused != "" || len(p.Barred) != c.forbidden || (p.Alarmed != "") != c.alarm {
			t.Fatalf("%d forbidden: %d barred, refused %q, alarmed %q, %v", c.forbidden, len(p.Barred), p.Refused, p.Alarmed, err)
		}
		var sent []string
		pageFn = func(_ context.Context, in *client.Page) (*client.Paged, error) {
			sent = append(sent, in.Text)
			return &client.Paged{Via: "webhook"}, nil
		}
		if paged, err := page(context.Background(), p, false); err != nil || paged != c.alarm || len(sent) != c.pages {
			t.Fatalf("%d forbidden: paged %v, %v, sent %q", c.forbidden, paged, err, sent)
		}
		if c.alarm && !strings.Contains(sent[0], "forbids 20 of 100") {
			t.Fatalf("the page does not say how many: %q", sent[0])
		}
	}
}

// A BAR IAM LIFTS IS LIFTED, AND ONLY A LAPSE BAR: an account lapse barred whose
// subject IAM holds again signs in under its subject once more; one whose subject
// is still gone stays barred; an account an administrator barred is never
// touched, whatever IAM holds.
func TestAReinstatedSubjectsBarIsLifted(t *testing.T) {
	at := &iamAt{gone: map[string]bool{sub(2): true}}
	f := lapseWith(t, 3, holding(0, 3), nil, at)
	f.names["p01"], f.barred["p01"] = "lapsed:"+sub(1), true
	f.names["p02"], f.barred["p02"] = "lapsed:"+sub(2), true
	f.names["held"], f.barred["held"] = sub(9), true
	p, err := lapse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := logins(p.Reinstated); !slices.Equal(got, []string{"p01"}) {
		t.Fatalf("reinstated %v, want p01", got)
	}
	if name, barred := f.state("p01"); barred || name != sub(1) {
		t.Fatalf("p01 is %q barred=%v", name, barred)
	}
	if name, barred := f.state("p02"); !barred || name != "lapsed:"+sub(2) {
		t.Fatalf("p02 is %q barred=%v", name, barred)
	}
	if name, barred := f.state("held"); !barred || name != sub(9) {
		t.Fatalf("an administrator's bar moved: %q barred=%v", name, barred)
	}
}

// THE SUBJECT A FORGE LINKS IS THE ONE SWEPT: an account whose login_name is not
// its binding is barred for the subject linked to it.
func TestTheLinkedSubjectIsSwept(t *testing.T) {
	at := &iamAt{gone: map[string]bool{sub(7): true}}
	f := lapseWith(t, 6, holding(0, 6), nil, at)
	f.names["dana"] = "dana"
	f.links = map[string]string{"dana": sub(7), "p00": sub(0)}
	p, err := lapse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := logins(p.Barred); !slices.Equal(got, []string{"dana"}) {
		t.Fatalf("barred %v, want dana", got)
	}
	if name, barred := f.state("dana"); !barred || name != "lapsed:"+sub(7) {
		t.Fatalf("dana is %q barred=%v", name, barred)
	}
}

// A REFUSING PASS PAGES ONCE: the first refusal pages, the next refusal does
// not, a pass that refuses nothing clears it so the next refusal pages again,
// and a page that did not land is tried on the next refusing pass.
func TestARefusingPassPagesOnce(t *testing.T) {
	var sent []string
	fail := false
	was := pageFn
	t.Cleanup(func() { pageFn = was })
	pageFn = func(_ context.Context, in *client.Page) (*client.Paged, error) {
		if fail {
			return nil, errors.New("undelivered")
		}
		sent = append(sent, in.Text)
		return &client.Paged{Via: "webhook"}, nil
	}
	ctx := context.Background()
	refused, clean := pass{Refused: "cap"}, pass{}
	paged := false
	for i, step := range []struct {
		p     pass
		fail  bool
		pages int
		err   bool
	}{
		{refused, false, 1, false},
		{refused, false, 1, false},
		{clean, false, 1, false},
		{refused, true, 1, true},
		{refused, false, 2, false},
	} {
		fail = step.fail
		var err error
		paged, err = page(ctx, step.p, paged)
		if len(sent) != step.pages || (err != nil) != step.err {
			t.Fatalf("step %d: %d pages, err %v; want %d pages, err %v", i, len(sent), err, step.pages, step.err)
		}
	}
	if !strings.Contains(sent[0], "cap") {
		t.Fatalf("the page does not say why: %q", sent[0])
	}
}
