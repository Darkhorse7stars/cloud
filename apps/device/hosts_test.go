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

// A queue and a device meet on the string a worker derives from its own hostname.
func TestHostNameIsTheWorkersQueueName(t *testing.T) {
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

		ask := func(org, host, subject string) []client.HostDevice {
			t.Helper()
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: org, User: "anyone"})
			out, err := hostsRPC(ctx, &client.HostIn{Host: host, Subject: subject})
			if err != nil {
				t.Fatalf("hosts %s/%q/%q: %v", org, host, subject, err)
			}
			return out.Devices
		}

		// The name a worker queues under is the one the device answers to, whatever case
		// or domain either side wrote.
		got := ask("acme", "dgx-alice", "")
		if len(got) != 1 || got[0].ID != aliceID || got[0].Owner != "alice" || got[0].Fleet || got[0].Open {
			t.Fatalf("alice's machine: %+v", got)
		}
		if got := ask("acme", "DGX-ALICE.lan", ""); len(got) != 1 || got[0].ID != aliceID {
			t.Fatalf("the same machine under another spelling: %+v", got)
		}
		if got := ask("acme", "bob-laptop", ""); len(got) != 1 || got[0].ID != bobID || got[0].Owner != "bob" {
			t.Fatalf("bob's machine: %+v", got)
		}
		if got := ask("acme", "dgx", ""); len(got) != 1 || got[0].ID != nodeID || got[0].Owner != grid || !got[0].Fleet || got[0].Open {
			t.Fatalf("the fleet node: %+v", got)
		}

		// A revoked device, a name nobody linked and another org's device are not answers.
		for _, host := range []string{"old-box", "nowhere"} {
			if got := ask("acme", host, ""); len(got) != 0 {
				t.Errorf("%q answered %+v", host, got)
			}
		}
		if got := ask("other", "dgx-alice", ""); len(got) != 1 || got[0].ID != foreign {
			t.Fatalf("the other org's own machine: %+v", got)
		}
		if got := ask("other", "bob-laptop", ""); len(got) != 0 {
			t.Fatalf("another org's machine leaked: %+v", got)
		}

		// By person: every live device they own, and only those.
		var ids []string
		for _, d := range ask("acme", "", "alice") {
			ids = append(ids, d.ID)
		}
		if !slices.Equal(ids, []string{aliceID}) {
			t.Fatalf("alice's devices: %v, want just %s (the revoked one is gone)", ids, aliceID)
		}
		if got := ask("acme", "dgx-alice", "bob"); len(got) != 0 {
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
		if got := ask("acme", "dgx-alice", ""); len(got) != 1 || got[0].Open {
			t.Fatalf("a team share and an offered login opened the machine to jobs: %+v", got)
		}
		jobs := func(user string, on bool) (int, string) {
			return r.as(http.MethodPatch, "/v1/devices/"+aliceID+"/jobs", user, "acme", map[string]bool{"run_jobs": on})
		}
		if code, _ := jobs("bob", true); code != http.StatusNotFound {
			t.Fatalf("a teammate turned on jobs on alice's machine: %d", code)
		}
		if got := ask("acme", "dgx-alice", ""); got[0].Open {
			t.Fatalf("a refused switch opened the machine: %+v", got)
		}
		if code, body := jobs("alice", true); code != http.StatusOK {
			t.Fatalf("alice's own switch: %d %s", code, body)
		}
		if got := ask("acme", "dgx-alice", ""); len(got) != 1 || !got[0].Open {
			t.Fatalf("the owner's switch did not open the machine: %+v", got)
		}
		// Unsharing leaves the switch where the owner put it; turning it off closes it.
		if code, body := jobs("alice", false); code != http.StatusOK {
			t.Fatalf("switch off: %d %s", code, body)
		}
		if got := ask("acme", "dgx-alice", ""); len(got) != 1 || got[0].Open {
			t.Fatalf("a machine whose owner turned jobs off is still open: %+v", got)
		}
		// The fleet is the org's, not an application's to open.
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+nodeID+"/jobs", grid, "acme", map[string]bool{"run_jobs": true}); code != http.StatusForbidden {
			t.Fatalf("an application opened a fleet node: %d", code)
		}
		if got := ask("acme", "dgx", ""); got[0].Open {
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
		if got := status("", client.HostIn{Host: "dgx"}); got != http.StatusUnauthorized {
			t.Errorf("no org: %d, want 401", got)
		}
		if got := status("acme", client.HostIn{}); got != http.StatusBadRequest {
			t.Errorf("no host and no subject: %d, want 400", got)
		}
		mounted = nil
		if got := status("acme", client.HostIn{Host: "dgx"}); got != http.StatusServiceUnavailable {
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

// A name is one person's in an org: a worker queues its work under it, so a second
// person answering to it would be handed, or hand out, the first one's work. Squatting
// a name does not lock its holder out, at link or by renaming.
func TestANameIsOnePersonsInAnOrg(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		link := func(user, org string, d device, name string) int {
			code, _ := r.as(http.MethodPost, "/v1/devices", user, org, d.link(name))
			return code
		}
		aliceKey, bobKey := newDevice(t), newDevice(t)
		if code := link("alice", "acme", aliceKey, "dgx-alice"); code != http.StatusCreated {
			t.Fatalf("alice links: %d", code)
		}
		// The same machine under another spelling is the same name.
		if code := link("bob", "acme", bobKey, "DGX-Alice.local"); code != http.StatusConflict {
			t.Fatalf("bob took alice's name: %d, want 409", code)
		}
		if code := link("bob", "other", bobKey, "dgx-alice"); code != http.StatusCreated {
			t.Fatalf("another org's own name: %d, want 201", code)
		}
		if code := link("bob", "acme", bobKey, "bob-laptop"); code != http.StatusCreated {
			t.Fatalf("bob's own name: %d, want 201", code)
		}
		// Relinking the same install under alice's name is a rename onto it, and refused;
		// the name it had stays.
		if code := link("bob", "acme", bobKey, "dgx-alice"); code != http.StatusConflict {
			t.Fatalf("bob renamed onto alice's name: %d, want 409", code)
		}
		if got := r.list("bob", "?scope=mine").Devices; len(got) != 1 || got[0].Name != "bob-laptop" {
			t.Fatalf("a refused rename changed the name: %+v", got)
		}
		// One person's second install and a plain relink are not conflicts.
		if code := link("alice", "acme", newDevice(t), "dgx-alice"); code != http.StatusCreated {
			t.Fatalf("alice's second install under her own name: %d, want 201", code)
		}
		if code := link("alice", "acme", aliceKey, "dgx-alice"); code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("alice relinks: %d", code)
		}
		// Revoking frees the name.
		for _, d := range r.list("alice", "?scope=mine").Devices {
			if code, body := r.as(http.MethodDelete, "/v1/devices/"+d.ID, "alice", "acme", nil); code != http.StatusOK {
				t.Fatalf("revoke: %d %s", code, body)
			}
		}
		if code := link("bob", "acme", newDevice(t), "dgx-alice"); code != http.StatusCreated {
			t.Fatalf("a freed name: %d, want 201", code)
		}
	})
}
