package leaderboard

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
)

func TestConfirmedIsAVerifiedPersonTheOrgOwns(t *testing.T) {
	dir := &client.Directory{Users: []client.DirectoryUser{
		{Owner: "proven", Name: "a", Verified: true, Type: "normal-user"},
		{Owner: "legacy", Name: "a", Verified: true},
		{Owner: "unproven", Name: "a", Type: "normal-user"},
		{Owner: "barred", Name: "a", Verified: true, Type: "normal-user", Forbidden: true},
		{Owner: "robot", Name: "a", Verified: true, Type: "service-account"},
		{Owner: "", Name: "a", Verified: true, Type: "normal-user"},
	}}
	got := confirmed(dir)
	for org, want := range map[string]bool{"proven": true, "legacy": true, "unproven": false, "barred": false, "robot": false, "": false} {
		if got[org] != want {
			t.Errorf("confirmed[%q] = %v, want %v", org, got[org], want)
		}
	}
}

func TestAnUnconfirmedOrgIsOnNoBoard(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		unproven["spam-one"], unproven["spam-two"] = true, true
		world(t,
			[]iamOrg{{"real-one", "2026-01-01T00:00:00Z"}, {"spam-one", "2026-01-02T00:00:00Z"}, {"real-two", "2026-01-03T00:00:00Z"}, {"spam-two", "2026-01-04T00:00:00Z"}},
			map[string]uint64{"real-one": 10_000_000, "spam-one": 90_000_000_000}, nil, nil)
		app := mountApp(t)
		v, body := standing(t, app, nil)
		if v.Total != 2 || len(v.Rows) != 2 {
			t.Fatalf("two confirmed orgs are ranked, got total=%d rows=%d: %s", v.Total, len(v.Rows), body)
		}
		for _, r := range v.Rows {
			if strings.HasPrefix(r.Handle, "sp") {
				t.Fatalf("an unconfirmed org is on the board: %+v", r)
			}
		}
		if v.Rows[0].Points != 100 {
			t.Fatalf("the unconfirmed org's tokens must not rank above the confirmed: %+v", v.Rows)
		}
	})
}

func TestTheSkyHoldsNoStarForAnUnconfirmedOrg(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		unproven["capella"] = true
		v, body := galaxyOf(t, galaxyWorld(t), nil)
		if !v.Available || len(v.Stars.ID) != 7 {
			t.Fatalf("eight orgs, one unconfirmed, are seven stars: %s", body)
		}
	})
}

func TestThePublicBoardsNameOnlyTheListedAndConfirmed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		unproven["ghost"] = true
		world(t,
			[]iamOrg{{"alice-co", "2026-01-01T00:00:00Z"}, {"quiet-co", "2026-01-02T00:00:00Z"}, {"ghost", "2026-01-03T00:00:00Z"}, {"hanzo", "2025-01-01T00:00:00Z"}},
			map[string]uint64{"alice-co": 50_000_000, "quiet-co": 70_000_000, "ghost": 90_000_000, "hanzo": 900_000_000}, nil, nil)
		app := mountApp(t)
		root := withHeader(principalHeaders("hanzo", "admin"), "X-User-IsAdmin", "true")
		award := func(org, handle, kind, target string, points int, cents int64) {
			t.Helper()
			code, body := doJSON(t, app, http.MethodPost, "/v1/admin/leaderboard/bounty", root, BountyAwardIn{
				Org: org, User: org, Handle: handle, Kind: kind, Target: target, Summary: "work on " + target, Points: points, CreditsCents: cents,
			})
			if code != http.StatusOK {
				t.Fatalf("award %s: %d %s", org, code, body)
			}
		}
		award("alice-co", "Alice A", "bug_report", "hanzo-inc/cloud#1", 50, 2000)
		award("alice-co", "Alice A", "bounty", "hanzo-inc/cloud#2", 200, 0)
		award("ghost", "Ghost G", "bug_report", "hanzo-inc/cloud#3", 50, 0)
		award("hanzo", "Staff S", "bounty", "hanzo-inc/cloud#4", 500, 0)
		// quiet-co never listed and was never awarded; it must stay unnamed everywhere.
		seedOrgOptin(t, "quiet-co", "Quiet Co", false)

		code, body := doGet(t, app, "/v1/leaderboard/bounty", nil)
		if code != http.StatusOK {
			t.Fatalf("bounty with no principal: %d %s", code, body)
		}
		var b BountyBoard
		if err := json.Unmarshal(body, &b); err != nil {
			t.Fatal(err)
		}
		if !b.Available || len(b.Hunters) != 1 || len(b.RecentAwards) != 2 || b.Self != nil {
			t.Fatalf("one confirmed, listed hunter and her two awards, nobody else: %s", body)
		}
		h := b.Hunters[0]
		if h.Rank != 1 || h.Handle != "Alice A" || h.Org != "alice-co" || h.BugsReported != 1 || h.BountiesMerged != 1 || h.BountyPoints != 250 || h.CreditsEarnedCents != 2000 {
			t.Fatalf("hunter: %+v", h)
		}
		if h.TotalScore != 250+500 || h.TokensUsed != 50_000_000 || h.GlobalTokenRank != 2 {
			t.Fatalf("a hunter's score and token rank are the standing's: %+v", h)
		}
		for _, leaked := range []string{"ghost", "Ghost", "Staff S", `"hanzo"`, "quiet"} {
			if strings.Contains(string(body), leaked) {
				t.Fatalf("%q is on the public bounty board: %s", leaked, body)
			}
		}
		// The caller sees their own row, whole, beside the same board.
		_, mine := doGet(t, app, "/v1/leaderboard/bounty", principalHeaders("alice-co", "alice"))
		var own BountyBoard
		_ = json.Unmarshal(mine, &own)
		if own.Self == nil || own.Self.Org != "alice-co" || len(own.Hunters) != 1 {
			t.Fatalf("self: %s", mine)
		}

		// The global board of tokens: listed, confirmed orgs only, read by anyone.
		seedOrgOptin(t, "alice-co", "Alice Co", true)
		seedOrgOptin(t, "ghost", "Ghost Co", true)
		seedOrgOptin(t, "hanzo", "Hanzo", true)
		installFakeDS(t, func(sql string, args []any) []map[string]any {
			if sql == standingUsageSQL {
				return usageRows(map[string]uint64{"alice-co": 50_000_000, "quiet-co": 70_000_000, "ghost": 90_000_000, "hanzo": 900_000_000})(sql, nil)
			}
			// The warehouse answers only for the orgs the query binds.
			var rows []map[string]any
			for _, r := range []map[string]any{
				{"organization": "ghost", "requests": uint64(3), "total_tokens": uint64(90), "cost_cents": uint64(1)},
				{"organization": "hanzo", "requests": uint64(2), "total_tokens": uint64(80), "cost_cents": uint64(1)},
				{"organization": "alice-co", "requests": uint64(1), "total_tokens": uint64(50), "cost_cents": uint64(1)},
			} {
				if slices.Contains(args, any(r["organization"])) {
					rows = append(rows, r)
				}
			}
			return rows
		})
		code, body = doGet(t, app, "/v1/leaderboard?scope=global&metric=tokens&period=all", nil)
		if code != http.StatusOK {
			t.Fatalf("global with no principal: %d %s", code, body)
		}
		for _, leaked := range []string{"ghost", "Ghost", `"handle":"hanzo"`, "Hanzo", "quiet", "Quiet"} {
			if strings.Contains(string(body), leaked) {
				t.Fatalf("%q is on the public global board: %s", leaked, body)
			}
		}
		if !strings.Contains(string(body), "Alice Co") || strings.Contains(string(body), `"cost`) && strings.Contains(string(body), `"costCents":1`) {
			t.Fatalf("the listed, confirmed org is the board, and no spend with it: %s", body)
		}
		if code, _ := doGet(t, app, "/v1/leaderboard?scope=global&metric=cost", nil); code != http.StatusUnauthorized {
			t.Fatalf("the global cost board is not public: %d", code)
		}
	})
}
