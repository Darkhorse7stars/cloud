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

// A person offers a machine to teammates for running work only by sharing it with the
// team and offering a provider of it themselves; an engine alone, a private device and
// the org's fleet never are.
func TestExecSharedNeedsTheOwnersExplicitOffer(t *testing.T) {
	login := prov{Provider: "claude", Kind: "login", Shared: true}
	engine := prov{Provider: "ollama", Kind: "local_ai"}
	kept := prov{Provider: "mlx", Kind: "local_ai", Shared: true, ShareScope: "private"}
	for name, c := range map[string]struct {
		r    row
		want bool
	}{
		"team and an offered login":      {row{Subject: "alice", ShareScope: "team", Providers: []prov{login}}, true},
		"org and an offered login":       {row{Subject: "alice", ShareScope: "org", Providers: []prov{login}}, true},
		"scope in another case":          {row{Subject: "alice", ShareScope: " Team ", Providers: []prov{login}}, true},
		"team and only an engine":        {row{Subject: "alice", ShareScope: "team", Providers: []prov{engine}}, false},
		"team and no provider":           {row{Subject: "alice", ShareScope: "team"}, false},
		"private device":                 {row{Subject: "alice", ShareScope: "private", Providers: []prov{login}}, false},
		"devices scope":                  {row{Subject: "alice", ShareScope: "devices", Providers: []prov{login}}, false},
		"no scope is private":            {row{Subject: "alice", Providers: []prov{login}}, false},
		"an offer the owner kept back":   {row{Subject: "alice", ShareScope: "team", Providers: []prov{kept}}, false},
		"the fleet is never a person's":  {row{Subject: grid, ShareScope: "team", Providers: []prov{login}}, false},
		"a kept offer beside a real one": {row{Subject: "alice", ShareScope: "team", Providers: []prov{kept, login}}, true},
	} {
		if got := execShared(c.r); got != c.want {
			t.Errorf("%s: execShared = %v, want %v", name, got, c.want)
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
		if len(got) != 1 || got[0].ID != aliceID || got[0].Owner != "alice" || got[0].Fleet || got[0].Shared {
			t.Fatalf("alice's machine: %+v", got)
		}
		if got := ask("acme", "DGX-ALICE.lan", ""); len(got) != 1 || got[0].ID != aliceID {
			t.Fatalf("the same machine under another spelling: %+v", got)
		}
		if got := ask("acme", "bob-laptop", ""); len(got) != 1 || got[0].ID != bobID || got[0].Owner != "bob" {
			t.Fatalf("bob's machine: %+v", got)
		}
		if got := ask("acme", "dgx", ""); len(got) != 1 || got[0].ID != nodeID || got[0].Owner != grid || !got[0].Fleet || got[0].Shared {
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

		// The owner's offer: sharing with the team is nothing until a provider is offered.
		if code, body := r.as(http.MethodPatch, "/v1/devices/"+aliceID+"/share", "alice", "acme", map[string]string{"share_scope": "team"}); code != http.StatusOK {
			t.Fatalf("share: %d %s", code, body)
		}
		beat := func(ps ...SourceProvider) {
			t.Helper()
			r.now = r.now.Add(time.Minute)
			if code, body := r.as(http.MethodPost, "/v1/devices/"+aliceID+"/heartbeat", "alice", "acme", mine.beat(aliceID, r.now, ps)); code != http.StatusOK {
				t.Fatalf("heartbeat: %d %s", code, body)
			}
		}
		beat(SourceProvider{Provider: "ollama", Instance: "ollama-local", Kind: "local_ai", State: "ready", Models: []string{"m"}})
		if got := ask("acme", "dgx-alice", ""); len(got) != 1 || got[0].Shared {
			t.Fatalf("an engine offered to the team made the machine runnable by it: %+v", got)
		}
		beat(SourceProvider{Provider: "claude", Instance: "claude-work", Kind: "login", State: "ready", Plan: "max", Shared: true})
		if got := ask("acme", "dgx-alice", ""); len(got) != 1 || !got[0].Shared {
			t.Fatalf("an offered login on a team-shared device is the owner's opt in: %+v", got)
		}
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+aliceID+"/share", "alice", "acme", map[string]string{"share_scope": "private"}); code != http.StatusOK {
			t.Fatalf("unshare: %d", code)
		}
		if got := ask("acme", "dgx-alice", ""); len(got) != 1 || got[0].Shared {
			t.Fatalf("a private device is still offered: %+v", got)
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
