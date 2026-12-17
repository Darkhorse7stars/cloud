// Copyright © 2026 Hanzo AI. MIT License.

package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	iampeer "hanzo.ai/cloud/client/iam"
	o11ypeer "hanzo.ai/cloud/client/o11y"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
)

// A forge account that signs in is bound to an IAM subject (the subject linked
// to it, else its login_name). When IAM deletes that subject or forbids it, the
// account stays able to sign in until something bars it; when IAM reinstates
// it, the bar stays until something lifts it. lapse does both, every lapseEvery,
// on the one process holding the loop's lease.
//
// IAM's directory names the candidates. Each is confirmed by asking IAM for that
// one subject (iampeer.IAMSubject), so a directory that leaves people out bars
// nobody it left out. The two answers are different evidence. A FORBIDDEN
// subject is an administrator's act, and its account is barred whatever the
// count. An ABSENT subject (no record: IAM deletes outright) is also what a wrong
// store, a partial restore or a migration that re-keys users reads as, for
// everyone at once; so absent subjects are barred only while a pass finds at
// most lapseCap of them, and past it none is barred until a pass is back under.
// A pass that holds absent subjects, cannot read the directory, or bars more
// forbidden subjects than lapseCap (a broken IAM marking live users forbidden
// reads this way) pages the on-call (o11ypeer.O11yPage) once, then again only
// after a pass that paged for nothing.

// lapseEvery is how often the forge's accounts are checked against IAM.
const lapseEvery = 15 * time.Minute

// lapseFloor is how many absent subjects one pass always believes; past it, a
// tenth of the accounts that sign in.
const lapseFloor = 5

// lapseCap is how many absent subjects among n signing-in accounts one pass
// believes, and how many forbidden ones it bars without paging.
func lapseCap(n int) int { return max(lapseFloor, n/10) }

// IAM's directory, one subject as IAM holds it, and the on-call: variables so a
// test can answer them.
var (
	directoryFn = iampeer.IAMDirectory
	subjectFn   = iampeer.IAMSubject
	pageFn      = o11ypeer.O11yPage
)

// pass is what one lapse did.
type pass struct {
	Barred     []forge.Signer
	Reinstated []forge.Signer
	// Refused says why the pass left accounts IAM no longer holds able to sign
	// in: the directory could not be read, or more subjects were absent than one
	// pass believes.
	Refused string
	// Alarmed says why a pass that barred what IAM forbids wants a person to
	// look: it barred more forbidden subjects than lapseCap.
	Alarmed string
}

// runLapse runs lapse every lapseEvery until ctx ends.
func runLapse(s *cloud.Service[state], ctx context.Context) {
	lead := s.Coord.Lead("git:lapse")
	t := time.NewTicker(lapseEvery)
	defer t.Stop()
	paged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = lead.Do(ctx, func(ctx context.Context) {
				p, err := lapse(ctx)
				for _, b := range p.Barred {
					s.Log.Warn("git: forge account barred: IAM deleted or forbids its subject", "login", b.Login, "subject", b.Subject)
				}
				for _, b := range p.Reinstated {
					s.Log.Warn("git: forge account reinstated: IAM holds its subject again", "login", b.Login, "subject", b.Subject)
				}
				if err != nil {
					s.Log.Warn("git: checking the forge's accounts against IAM", "err", err)
				}
				if paged, err = page(ctx, p, paged); err != nil {
					s.Log.Warn("git: paging the on-call", "err", err)
				}
			})
		}
	}
}

// page tells the on-call when p refused or alarmed and no page stands, and
// answers whether one now does. A page that did not land is tried again on the
// next such pass.
func page(ctx context.Context, p pass, paged bool) (bool, error) {
	var says []string
	if p.Refused != "" {
		says = append(says, "forge accounts whose IAM subject is deleted or forbidden stay able to sign in: "+p.Refused)
	}
	if p.Alarmed != "" {
		says = append(says, "forge accounts were barred in bulk: "+p.Alarmed)
	}
	switch {
	case len(says) == 0:
		return false, nil
	case paged:
		return true, nil
	}
	text := "git: " + strings.Join(says, "; ")
	if _, err := pageFn(cloud.For(ctx, authz.AdminOrg), &client.Page{Text: text}); err != nil {
		return false, err
	}
	return true, nil
}

// lapse lifts the bars of the accounts whose subject IAM holds again, then bars
// the accounts whose subject IAM forbids, and those whose subject IAM holds no
// record of while they are at most lapseCap.
func lapse(ctx context.Context) (pass, error) {
	var p pass
	fc, err := madeSource(ctx)
	if err != nil {
		return p, fmt.Errorf("the forge is unreachable: %w", err)
	}
	m := fc.Machine()
	platform := cloud.For(ctx, authz.AdminOrg)
	var errs []error

	barred, err := m.Lapsed(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, b := range barred {
		if l, err := standing(platform, b.Subject); err != nil {
			errs = append(errs, err)
		} else if l.Held && !l.Forbidden {
			if err := m.Reinstate(ctx, b); err != nil {
				errs = append(errs, fmt.Errorf("reinstate %s: %w", b.Login, err))
			} else {
				p.Reinstated = append(p.Reinstated, b)
			}
		}
	}

	signers, err := m.Signers(ctx)
	if err != nil || len(signers) == 0 {
		return p, errors.Join(append(errs, err)...)
	}
	dir, err := directoryFn(platform)
	switch {
	case err != nil:
		p.Refused = fmt.Sprintf("IAM's directory could not be read: %v", err)
	case dir == nil || len(dir.Users) == 0:
		p.Refused = "IAM's directory names nobody"
	}
	if p.Refused != "" {
		return p, errors.Join(append(errs, errors.New(p.Refused))...)
	}

	var gone, absent []forge.Signer
	for _, c := range candidates(signers, dir.Users) {
		l, err := standing(platform, c.Subject)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !l.Held:
			absent = append(absent, c)
		case l.Forbidden:
			gone = append(gone, c)
		}
	}
	limit := lapseCap(len(signers))
	if len(gone) > limit {
		p.Alarmed = fmt.Sprintf("IAM forbids %d of %d accounts' subjects, more than the %d one pass expects (a broken IAM marking live users forbidden reads this way): all of them barred",
			len(gone), len(signers), limit)
	}
	if len(absent) > limit {
		p.Refused = fmt.Sprintf("IAM holds no record of %d of %d accounts' subjects, more than the %d one pass believes (a wrong or re-keyed IAM store reads this way): none of them barred",
			len(absent), len(signers), limit)
	} else {
		gone = append(gone, absent...)
	}
	for _, g := range gone {
		if err := m.Bar(ctx, g); err != nil {
			errs = append(errs, fmt.Errorf("bar %s: %w", g.Login, err))
			continue
		}
		p.Barred = append(p.Barred, g)
	}
	return p, errors.Join(errs...)
}

// standing is sub as IAM holds it: whether it holds a record, and whether it
// forbids sign-in.
func standing(ctx context.Context, sub string) (client.Lapse, error) {
	l, err := subjectFn(ctx, &client.SubjectIn{Subject: sub})
	if err != nil {
		return client.Lapse{}, fmt.Errorf("ask IAM for %s: %w", sub, err)
	}
	if l == nil {
		return client.Lapse{}, fmt.Errorf("ask IAM for %s: no answer", sub)
	}
	return *l, nil
}

// candidates is the signers whose subject users does not hold, or holds
// forbidden.
func candidates(signers []forge.Signer, users []client.DirectoryUser) []forge.Signer {
	live := make(map[string]bool, len(users))
	for _, u := range users {
		if !u.Forbidden {
			live[u.ID] = true
		}
	}
	var out []forge.Signer
	for _, s := range signers {
		if !live[s.Subject] {
			out = append(out, s)
		}
	}
	return out
}
