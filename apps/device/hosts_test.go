// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/audit"
	"zap-proto.io/zip"
)

// A device's name is spelled for display as its first DNS label, lowercased.
func TestHostNameIsTheDisplaySpelling(t *testing.T) {
	for in, want := range map[string]string{
		"dgx":               "dgx",
		"DGX":               "dgx",
		"dgx.local":         "dgx",
		"Alice-DGX.Lan":     "alice-dgx",
		"my_mac book":       "my-macbook",
		"Zach's MacBook":    "zachsmacbook",
		"--x__y--":          "x-y",
		"":                  "machine",
		"   ":               "machine",
		".local":            "machine",
		"gpu 01":            "gpu01",
		"ünïcode-host":      "ncode-host",
		"queue:dgx.p3":      "queuedgx",
		"a/b":               "ab",
		"a-b_c--d":          "a-b-c-d",
		"HOST-1.example.io": "host-1",
	} {
		if got := hostName(in); got != want {
			t.Errorf("hostName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A machine is open to teammates' jobs only by its owner's own switch: a team share,
// an offered login or an engine move nothing, and the org's fleet is never a person's
// to open.
func TestOpenIsTheOwnersOwnSwitch(t *testing.T) {
	login := prov{Provider: "claude", Kind: "login", Shared: true}
	for name, c := range map[string]struct {
		r    row
		want bool
	}{
		"the switch on":                   {row{Subject: "alice", RunJobs: true}, true},
		"the switch off":                  {row{Subject: "alice"}, false},
		"team share and an offered login": {row{Subject: "alice", ShareScope: "team", Providers: []prov{login}}, false},
		"org share and an offered login":  {row{Subject: "alice", ShareScope: "org", Providers: []prov{login}}, false},
		"the switch beside a private one": {row{Subject: "alice", ShareScope: "private", RunJobs: true}, true},
		"the fleet is never a person's":   {row{Subject: grid, RunJobs: true}, false},
	} {
		if got := opened(c.r); got != c.want {
			t.Errorf("%s: opened = %v, want %v", name, got, c.want)
		}
	}
}

// The registry answers, for the caller's org, who owns the machine a queue names:
// whoever it belongs to, whether it is the org's fleet, whether the owner offered it.
// Another org's device, a revoked one and a machine under another name are not in it.
func TestHostsAnswersWhoOwnsTheMachine(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })

		mine := newDevice(t)
		aliceID := r.as1(t, "alice", "acme", mine.link("DGX-Alice.local"))
		bobID := r.as1(t, "bob", "acme", newDevice(t).link("bob-laptop"))
		nodeID := r.linkNode(grid, newDevice(t), "dgx")
		goneID := r.as1(t, "alice", "acme", newDevice(t).link("old-box"))
		foreign := r.as1(t, "alice", "other", newDevice(t).link("dgx-alice"))
		if code, body := r.as(http.MethodDelete, "/v1/devices/"+goneID, "alice", "acme", nil); code != http.StatusOK {
			t.Fatalf("revoke: %d %s", code, body)
		}

		ask := func(org, id, subject string) []client.HostDevice {
			t.Helper()
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: org, User: "anyone"})
			out, err := hostsRPC(ctx, &client.HostIn{ID: id, Subject: subject})
			if err != nil {
				t.Fatalf("hosts %s/%q/%q: %v", org, id, subject, err)
			}
			return out.Devices
		}

		// A queue names a device by the id the registry issued it, and the answer says who
		// the machine belongs to and what it is called.
		got := ask("acme", aliceID, "")
		if len(got) != 1 || got[0].ID != aliceID || got[0].Owner != "alice" || got[0].Fleet || got[0].Open || got[0].Name != "dgx-alice" {
			t.Fatalf("alice's machine: %+v", got)
		}
		if got := ask("acme", bobID, ""); len(got) != 1 || got[0].ID != bobID || got[0].Owner != "bob" || got[0].Name != "bob-laptop" {
			t.Fatalf("bob's machine: %+v", got)
		}
		if got := ask("acme", nodeID, ""); len(got) != 1 || got[0].ID != nodeID || got[0].Owner != grid || !got[0].Fleet || got[0].Open {
			t.Fatalf("the fleet node: %+v", got)
		}

		// A revoked device, an id nobody was issued and another org's device are not answers.
		for _, id := range []string{goneID, "dev_00000000000000000000000000000000"} {
			if got := ask("acme", id, ""); len(got) != 0 {
				t.Errorf("%q answered %+v", id, got)
			}
		}
		if got := ask("other", foreign, ""); len(got) != 1 || got[0].ID != foreign {
			t.Fatalf("the other org's own machine: %+v", got)
		}
		if got := ask("acme", foreign, ""); len(got) != 0 {
			t.Fatalf("another org's machine leaked: %+v", got)
		}
		if got := ask("other", bobID, ""); len(got) != 0 {
			t.Fatalf("another org's machine leaked by id: %+v", got)
		}

		// By person: every live device they own, and only those.
		var ids []string
		for _, d := range ask("acme", "", "alice") {
			ids = append(ids, d.ID)
		}
		if !slices.Equal(ids, []string{aliceID}) {
			t.Fatalf("alice's devices: %v, want just %s (the revoked one is gone)", ids, aliceID)
		}
		if got := ask("acme", aliceID, "bob"); len(got) != 0 {
			t.Fatalf("host and subject narrow together: %+v", got)
		}

		// The owner's switch: sharing with the team, an offered login and an engine are
		// nothing; only the switch of its own opens the machine, and only its owner turns it.
		if code, body := r.as(http.MethodPatch, "/v1/devices/"+aliceID+"/share", "alice", "acme", map[string]string{"share_scope": "team"}); code != http.StatusOK {
			t.Fatalf("share: %d %s", code, body)
		}
		r.now = r.now.Add(time.Minute)
		login := SourceProvider{Provider: "claude", Instance: "claude-work", Kind: "login", State: "ready", Plan: "max", Shared: true}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+aliceID+"/heartbeat", "alice", "acme", mine.beat(aliceID, r.now, []SourceProvider{login})); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, body)
		}
		if got := ask("acme", aliceID, ""); len(got) != 1 || got[0].Open {
			t.Fatalf("a team share and an offered login opened the machine to jobs: %+v", got)
		}
		jobs := func(user string, on bool) (int, string) {
			return r.as(http.MethodPatch, "/v1/devices/"+aliceID+"/jobs", user, "acme", map[string]bool{"run_jobs": on})
		}
		if code, _ := jobs("bob", true); code != http.StatusNotFound {
			t.Fatalf("a teammate turned on jobs on alice's machine: %d", code)
		}
		if got := ask("acme", aliceID, ""); got[0].Open {
			t.Fatalf("a refused switch opened the machine: %+v", got)
		}
		if code, body := jobs("alice", true); code != http.StatusOK {
			t.Fatalf("alice's own switch: %d %s", code, body)
		}
		if got := ask("acme", aliceID, ""); len(got) != 1 || !got[0].Open {
			t.Fatalf("the owner's switch did not open the machine: %+v", got)
		}
		// Unsharing leaves the switch where the owner put it; turning it off closes it.
		if code, body := jobs("alice", false); code != http.StatusOK {
			t.Fatalf("switch off: %d %s", code, body)
		}
		if got := ask("acme", aliceID, ""); len(got) != 1 || got[0].Open {
			t.Fatalf("a machine whose owner turned jobs off is still open: %+v", got)
		}
		// The fleet is the org's, not an application's to open.
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+nodeID+"/jobs", grid, "acme", map[string]bool{"run_jobs": true}); code != http.StatusForbidden {
			t.Fatalf("an application opened a fleet node: %d", code)
		}
		if got := ask("acme", nodeID, ""); got[0].Open {
			t.Fatalf("a fleet node is open: %+v", got)
		}
		// Both changes are on the owner's audit trail.
		recs, _, _ := r.audit.Query(context.Background(), audit.Filter{Limit: 5000})
		var trail []string
		for _, rec := range recs {
			if rec.Action == "device.jobs" {
				trail = append(trail, rec.Actor.Sub+string(rec.After))
			}
		}
		if len(trail) != 2 {
			t.Fatalf("device.jobs audit rows = %v, want the two switches", trail)
		}
	})
}

// A question with no org, no name or no registry is a refusal, never an empty answer a
// caller could read as "no such machine".
func TestHostsRefusesWhatItCannotAnswer(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })
		r.link("alice", "acme", newDevice(t))

		status := func(org string, in client.HostIn) int {
			t.Helper()
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: org, User: "alice"})
			_, err := hostsRPC(ctx, &in)
			var he *zip.HTTPError
			if errors.As(err, &he) {
				return he.Status
			}
			if err != nil {
				t.Fatalf("hosts: %v", err)
			}
			return http.StatusOK
		}
		if got := status("", client.HostIn{ID: "dev_00000000000000000000000000000000"}); got != http.StatusUnauthorized {
			t.Errorf("no org: %d, want 401", got)
		}
		if got := status("acme", client.HostIn{}); got != http.StatusBadRequest {
			t.Errorf("no id and no subject: %d, want 400", got)
		}
		if got := status("acme", client.HostIn{ID: "dgx"}); got != http.StatusBadRequest {
			t.Errorf("a name where an id goes: %d, want 400", got)
		}
		mounted = nil
		if got := status("acme", client.HostIn{ID: "dev_00000000000000000000000000000000"}); got != http.StatusServiceUnavailable {
			t.Errorf("an unmounted registry: %d, want 503", got)
		}
	})
}

// as1 links d for user in org and returns its id.
func (r *rig) as1(t *testing.T, user, org string, body map[string]any) string {
	t.Helper()
	code, out := r.as(http.MethodPost, "/v1/devices", user, org, body)
	if code != http.StatusCreated {
		t.Fatalf("link %s/%s: %d %s", org, user, code, out)
	}
	var linked DeviceLinked
	if err := json.Unmarshal([]byte(out), &linked); err != nil {
		t.Fatalf("link %s/%s: %v", org, user, err)
	}
	return linked.ID
}

// A name is display only. Another person may take the name a machine goes by, in the org or
// by renaming onto it, and neither the holder nor the taker is refused or heard for the
// other: each machine is its own id, and a lookup by that id answers for that machine.
func TestANameIsDisplayOnly(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })
		aliceKey, bobKey := newDevice(t), newDevice(t)
		aliceID := r.as1(t, "alice", "acme", aliceKey.link("dgx-alice"))
		// The same machine under another spelling is another machine with the same name.
		bobID := r.as1(t, "bob", "acme", bobKey.link("DGX-Alice.local"))
		if aliceID == bobID {
			t.Fatal("two people's machines of one name were issued one id")
		}
		// A rename onto the holder's name is allowed and changes nothing for the holder.
		relink := func(user string, d device, name string) {
			t.Helper()
			if code, body := r.as(http.MethodPost, "/v1/devices", user, "acme", d.link(name)); code != http.StatusCreated && code != http.StatusOK {
				t.Fatalf("%s links %q: %d %s", user, name, code, body)
			}
		}
		relink("bob", bobKey, "dgx-alice")
		ask := func(id string) []client.HostDevice {
			t.Helper()
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "anyone"})
			out, err := hostsRPC(ctx, &client.HostIn{ID: id})
			if err != nil {
				t.Fatal(err)
			}
			return out.Devices
		}
		if got := ask(aliceID); len(got) != 1 || got[0].Owner != "alice" || got[0].Name != "dgx-alice" {
			t.Fatalf("alice's machine, with bob answering to her name: %+v", got)
		}
		if got := ask(bobID); len(got) != 1 || got[0].Owner != "bob" {
			t.Fatalf("bob's machine: %+v", got)
		}
		// Alice may still link another install under her own name, and relink hers.
		relink("alice", newDevice(t), "dgx-alice")
		relink("alice", aliceKey, "dgx-alice")
		// Revoking a machine frees nothing and breaks nothing: its id answers nobody.
		if code, body := r.as(http.MethodDelete, "/v1/devices/"+bobID, "bob", "acme", nil); code != http.StatusOK {
			t.Fatalf("revoke: %d %s", code, body)
		}
		if got := ask(bobID); len(got) != 0 {
			t.Fatalf("a revoked machine answered: %+v", got)
		}
		if got := ask(aliceID); len(got) != 1 {
			t.Fatalf("alice's machine after bob's revoke: %+v", got)
		}
	})
}
