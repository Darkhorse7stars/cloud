// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package meet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// answers is a space authority that ANSWERS — the thing production has and no
// test did. Every IAM-lane test before this one stopped at an unanswerable ask, so
// the rules PAST the ask (a machine credential holds no seat; a guest holds no
// seat) were never reached and could be deleted without failing anything.
//
// It records what it was asked, which is the other half of the proof: a rule that
// refuses BEFORE the ask must leave this untouched. "Refused" and "refused for the
// right reason" are different results, and only the second one survives a mutation.
// It answers per SPACE, because the rows do: a member of A is not a member of
// B, and that difference IS the tenant boundary meet enforces. An authority that
// said yes to any space would make the boundary untestable at the endpoint.
type answers struct {
	// mu guards the counters below. The real authority is another PROCESS, so it is
	// asked concurrently the moment two requests are in flight — which is exactly
	// what the two-replica race in record_test.go models, and what made this the
	// first fixture in the package to need a lock.
	mu      sync.Mutex
	row     func(space, subject string) client.Member // what the rows say about one space
	list    client.Spaces                             // what they say about all of them
	err     error                                     // or why they cannot be read
	asked   int                                       // how many times the authority was consulted
	subject string                                    // the subject it was consulted about
	saw     string                                    // the space it was consulted about
}

func (a *answers) member(_ context.Context, space, subject string) (*client.Member, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked++
	a.subject, a.saw = subject, space
	if a.err != nil {
		return nil, a.err
	}
	if a.row == nil {
		return &client.Member{}, nil
	}
	m := a.row(space, subject)
	return &m, nil
}

func (a *answers) spaces(_ context.Context, subject string) (*client.Spaces, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked++
	a.subject = subject
	if a.err != nil {
		return nil, a.err
	}
	s := a.list
	return &s, nil
}

// holds is the authority for a person who holds exactly these roles, keyed by
// space. BOTH answers come off the one map, so the lobby's offer and the
// mint's grant cannot be handed different rows and drift apart.
func holds(roles map[string]string) *answers {
	a := &answers{list: client.Spaces{Account: account}}
	a.row = func(space, _ string) client.Member {
		role, ok := roles[space]
		return client.Member{Member: ok, Role: role, Account: account}
	}
	for ws, role := range roles {
		a.list.Items = append(a.list.Items, client.Space{UUID: ws, Role: role})
	}
	return a
}

// anyone says yes to every question. It is what proves a refusal came from a RULE
// rather than from an unanswerable ask: with it in place, whatever is still
// refused was refused before the authority was ever reached.
func anyone() *answers {
	return &answers{
		row: func(string, string) client.Member {
			return client.Member{Member: true, Role: roleOwner, Account: account}
		},
		list: client.Spaces{Account: account, Items: []client.Space{{UUID: spaceA, Role: roleOwner}}},
	}
}

// human is the attestation the boundary mints for a real person's token: an org,
// and a verified `sub` that is also their User.
var human = principal.Principal{Org: org, User: ada, Subject: ada, Stable: true, Kind: principal.Person}

// onLane runs fn inside a request carrying an attested principal — the ONE way to
// model what the boundary produces, since principal.Mint is the boundary's own call.
func onLane(t *testing.T, p principal.Principal, fn func(*zip.Ctx)) {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodGet, "/probe", func(c *zip.Ctx) error {
		principal.Mint(c, p)
		fn(c)
		return c.String(http.StatusOK, "ok")
	})
	if _, err := app.Test(httptest.NewRequest(http.MethodGet, "/probe", nil), zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("probe: %v", err)
	}
}

// TestIAMLaneSeatsAHumanAndRefusesAMachine is the test the machine-credential rule
// never had, and the one that makes deleting it fail.
//
// The boundary stamps an org AND a user for an sk- API key, so a lane selected on
// "has an org and a user" would put a machine on the lane whose whole question is
// which human is in this room — and LiveKit seats whatever identity it is handed,
// evicting the live participant on a duplicate. A key and an application both
// carry a subject, so the lane asks the boundary's Kind.
//
// Both halves are asserted, and the second is what pins the RULE rather than the
// outcome: the authority must never even be CONSULTED about a machine. Neuter the
// Kind check in person and the key reaches admitsMember, which asks an authority
// that says "member, owner" — so it is seated, and both assertions fail.
func TestIAMLaneSeatsAHumanAndRefusesAMachine(t *testing.T) {
	const seat = "550e8400-e29b-41d4-a716-446655440000"

	t.Run("a human is seated", func(t *testing.T) {
		a := anyone()
		st := state{apiKey: apiKey, apiSecret: apiSecret, authority: a}
		var j joiner
		var ok bool
		onLane(t, human, func(c *zip.Ctx) { j, ok = st.admits(c, roomIn(spaceA)) })
		if !ok {
			t.Fatal("the IAM lane refused a privileged member with an authority that admits them")
		}
		if j.account != seat {
			t.Errorf("account = %q, want the AUTHORITY's %q — meet must never derive its own", j.account, seat)
		}
		if a.asked != 1 || a.subject != human.Subject {
			t.Errorf("authority asked %d times about %q, want 1 about %q", a.asked, a.subject, human.Subject)
		}
	})

	t.Run("a machine is refused before anything is asked", func(t *testing.T) {
		for _, p := range machinePrincipals {
			a := anyone()
			st := state{apiKey: apiKey, apiSecret: apiSecret, authority: a}
			var ok bool
			onLane(t, p, func(c *zip.Ctx) { _, ok = st.admits(c, roomIn(spaceA)) })
			if ok {
				t.Fatalf("SECURITY: %+v was seated by an authority that answers", p)
			}
			if a.asked != 0 {
				t.Errorf("SECURITY: the authority was consulted about %+v — the exclusion is not what refused it", p)
			}
		}
	})
}

// TestLobbyOffersToAHumanAndRefusesAMachine is the same proof on the READ, which
// is where a gate quietly gets relaxed. Same shape, same mutation: neuter the
// subject requirement and a machine reads a tenant's space list — which is the
// one string needed to name a room in it.
func TestLobbyOffersToAHumanAndRefusesAMachine(t *testing.T) {
	const seat = "550e8400-e29b-41d4-a716-446655440000"
	rows := client.Spaces{
		Account: seat,
		Name:    "Ada",
		Items:   []client.Space{{UUID: spaceA, Name: "Acme", Role: roleOwner}},
	}

	t.Run("a human is offered their spaces", func(t *testing.T) {
		a := &answers{list: rows}
		st := state{authority: a}
		var sp client.Spaces
		var ok bool
		onLane(t, human, func(c *zip.Ctx) { sp, ok = st.spaces(c) })
		if !ok {
			t.Fatal("the IAM lane refused a human with an authority that answers")
		}
		if sp.Account != seat || len(sp.Items) != 1 || sp.Items[0].UUID != spaceA {
			t.Fatalf("spaces = %+v, want the authority's answer verbatim", sp)
		}
		if a.asked != 1 || a.subject != human.Subject {
			t.Errorf("authority asked %d times about %q, want 1 about %q", a.asked, a.subject, human.Subject)
		}
	})

	t.Run("a machine is refused before anything is asked", func(t *testing.T) {
		for _, p := range machinePrincipals {
			a := &answers{list: rows}
			st := state{authority: a}
			var ok bool
			onLane(t, p, func(c *zip.Ctx) { _, ok = st.spaces(c) })
			if ok {
				t.Fatalf("SECURITY: %+v read a tenant's space list", p)
			}
			if a.asked != 0 {
				t.Errorf("SECURITY: the authority was consulted about %+v — the exclusion is not what refused it", p)
			}
		}
	})
}

// TestTheAuthoritysRoleDecides pins the rules that live PAST the ask, which is the
// whole class the missing peer was hiding. The role comes from the rows, not from
// anything the caller signed, and an unprivileged one holds no seat and is not
// offered a room.
func TestTheAuthoritysRoleDecides(t *testing.T) {
	for _, tc := range []struct {
		role    string
		admits  bool
		offered bool
	}{
		{roleOwner, true, true},
		{roleAdmin, true, true},
		{roleMember, true, true},
		{roleGuest, false, false},
		{"", false, false},
		{"auditor", false, false}, // a role invented tomorrow starts without a seat
	} {
		a := holds(map[string]string{spaceA: tc.role})
		st := state{apiKey: apiKey, apiSecret: apiSecret, authority: a}

		var admitted, read bool
		var sp client.Spaces
		onLane(t, human, func(c *zip.Ctx) {
			_, admitted = st.admits(c, roomIn(spaceA))
			sp, read = st.spaces(c)
		})
		if admitted != tc.admits {
			t.Errorf("role %q: admits = %v, want %v", tc.role, admitted, tc.admits)
		}
		// The read admits every member and lets session() narrow, so what is pinned
		// here is the OFFER after narrowing — the same predicate the mint uses.
		if !read {
			t.Fatalf("role %q: the lobby read was refused outright", tc.role)
		}
		offered := 0
		for _, w := range sp.Items {
			if privileged(w.Role) {
				offered++
			}
		}
		if (offered == 1) != tc.offered {
			t.Errorf("role %q: offered %d space(s), want offered=%v", tc.role, offered, tc.offered)
		}
		if admitted != tc.offered {
			t.Errorf("role %q: OFFER=%v but ADMIT=%v — the lobby and the mint disagree on the IAM lane",
				tc.role, tc.offered, admitted)
		}
	}
}

// TestNotAMemberIsRefusedOnBothEndpoints: an authority that answers "no row" is a
// refusal, and it is one the AUTHORITY made — distinct from an authority that
// could not be reached, which is the next test.
func TestNotAMemberIsRefusedOnBothEndpoints(t *testing.T) {
	a := &answers{}
	st := state{apiKey: apiKey, apiSecret: apiSecret, authority: a}
	onLane(t, human, func(c *zip.Ctx) {
		if _, ok := st.admits(c, roomIn(spaceA)); ok {
			t.Error("a caller with no member row was seated")
		}
		sp, ok := st.spaces(c)
		if !ok {
			t.Error("a caller with no rows should read an EMPTY lobby, not be refused one")
		}
		if len(sp.Items) != 0 {
			t.Errorf("spaces = %+v, want empty", sp.Items)
		}
	})
}

// TestAnUnreachableAuthorityIsARefusal. An authority that cannot answer is never
// an assumption — on the mint because a seat would be granted on nothing, and on
// the lobby because "you have no spaces" is a LIE when the truth is "team is
// down", and it sends someone to ask for an invite they already have.
func TestAnUnreachableAuthorityIsARefusal(t *testing.T) {
	a := &answers{err: context.DeadlineExceeded}
	st := state{apiKey: apiKey, apiSecret: apiSecret, authority: a}
	onLane(t, human, func(c *zip.Ctx) {
		if _, ok := st.admits(c, roomIn(spaceA)); ok {
			t.Error("SECURITY: an unreachable authority admitted a caller")
		}
		if _, ok := st.spaces(c); ok {
			t.Error("an unreachable authority produced a lobby answer; it must refuse")
		}
	})
}

// TestTheIAMLaneNeverWidensTheRoom. The authority is asked about the room's OWN
// space and nothing else, so a room naming another tenant cannot be answered
// with this caller's membership somewhere else. The QUESTION is what is pinned:
// an authority that answers "yes" to everything must still not seat this caller,
// because the space it was asked about is the room's.
//
// It also pins what a malformed room name actually does, which an authority that
// could never answer had made unobservable — and which the suite described WRONGLY
// until this test could see it. strings.Cut returns the WHOLE string when there is
// no separator, so:
//
//   - "_standup"      -> space "" -> refused by the guard, nothing is asked;
//   - "no-separator"  -> space "no-separator" -> ASKED, and refused because no
//     tenant has a space by that name.
//
// Both are refusals and both are fail-closed, but only the first is a refusal
// meet makes on its own. Saying so is the difference between a test that documents
// the program and one that flatters it.
func TestTheIAMLaneNeverWidensTheRoom(t *testing.T) {
	// A room in ANOTHER space asks about THAT space, never the caller's.
	a := anyone()
	st := state{apiKey: apiKey, apiSecret: apiSecret, authority: a}
	onLane(t, human, func(c *zip.Ctx) { _, _ = st.admits(c, roomIn(spaceB)) })
	if a.saw != spaceB {
		t.Errorf("the authority was asked about %q for a room in %q", a.saw, spaceB)
	}

	// An EMPTY leading segment is refused by meet itself.
	a = anyone()
	st.authority = a
	var ok bool
	onLane(t, human, func(c *zip.Ctx) { _, ok = st.admits(c, "_standup") })
	if ok {
		t.Error("SECURITY: a room with an empty space segment was admitted")
	}
	if a.asked != 0 {
		t.Errorf("the authority was consulted about a room with no space segment (asked about %q)", a.saw)
	}

	// A name with no separator at all IS asked about — as itself — and no tenant
	// holds a space by that name, so the rows refuse it.
	a = holds(nil) // the honest answer for a space nobody has
	st.authority = a
	onLane(t, human, func(c *zip.Ctx) { _, ok = st.admits(c, "no-separator") })
	if ok {
		t.Error("a room naming a space nobody has was admitted")
	}
	if a.saw != "no-separator" {
		t.Errorf("the authority was asked about %q, want the room name itself", a.saw)
	}
}

// TestAStateWithNoAuthorityAsksTheRealPeer proves rows() is nil-safe by
// construction: every load() failure path returns a state carrying only a reason,
// and a lobby read on such a deploy must answer like production (a refusal,
// because there is no peer) rather than panic.
func TestAStateWithNoAuthorityAsksTheRealPeer(t *testing.T) {
	var zero state
	if _, isPeer := zero.rows().(peer); !isPeer {
		t.Fatal("a state with no authority must ask the real peer")
	}
	st := state{reason: "unconfigured"}
	onLane(t, human, func(c *zip.Ctx) {
		if _, ok := st.spaces(c); ok {
			t.Error("an unconfigured deploy with no plane peer answered a lobby read")
		}
	})
}
