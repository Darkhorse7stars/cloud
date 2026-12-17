// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/audit"
)

func TestLocalAIProviderClasses(t *testing.T) {
	engines := []string{"hanzod", "hanzo-engine", "ollama", "zen", "zen-local", "vllm", "lmstudio", "llama-cpp", "mlx"}
	for _, eng := range engines {
		for _, kind := range []string{"local_ai", "login"} {
			for _, srcKind := range []string{"desktop", "cli"} {
				got := strings.Join(classes(eng, kind, srcKind), ",")
				if got != "local,desktop,local_ai" {
					t.Errorf("classes(%q,%q,%q) = %q, want local,desktop,local_ai", eng, kind, srcKind, got)
				}
			}
			// Browser is view-only: fail closed to local.
			if got := strings.Join(classes(eng, kind, "browser"), ","); got != "local" {
				t.Errorf("classes(%q,%q,browser) = %q, want local", eng, kind, got)
			}
		}
	}
	// Unknown local_ai provider fails closed to local.
	if got := strings.Join(classes("mystery-engine", "local_ai", "desktop"), ","); got != "local" {
		t.Errorf("unknown local_ai provider = %q, want local", got)
	}
}

func TestTeamSharingDevicesMachinesAndDispatch(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)

		aliceMac := newDevice(t)
		aliceCLI := newDevice(t)
		bobLaptop := newDevice(t)

		// 1. Alice links a desktop and a CLI device. Default share_scope is "private" (fail-closed).
		code, body := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind": "desktop", "name": "Alice Studio", "os": "darwin", "arch": "arm64", "version": "2.0.0",
			"key": aliceMac.pub, "zap": "https://alice-studio.zap.hanzo.ai",
		})
		if code != http.StatusCreated {
			t.Fatalf("link alice desktop: %d %s", code, body)
		}
		var macLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &macLinked)

		code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind": "cli", "name": "Alice DGX", "os": "linux", "arch": "arm64", "version": "2.0.0",
			"key": aliceCLI.pub, "zap": "https://alice-dgx.zap.hanzo.ai",
		})
		if code != http.StatusCreated {
			t.Fatalf("link alice cli: %d %s", code, body)
		}
		var cliLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &cliLinked)

		code, body = r.as(http.MethodPost, "/v1/devices", "bob", "acme", map[string]any{
			"kind": "desktop", "name": "Bob Laptop", "os": "darwin", "arch": "arm64", "version": "2.0.0",
			"key": bobLaptop.pub, "zap": "https://bob.zap.hanzo.ai",
		})
		if code != http.StatusCreated {
			t.Fatalf("link bob desktop: %d %s", code, body)
		}

		// Default share_scope must be "private" and owned=true for Alice.
		code, body = r.as(http.MethodGet, "/v1/devices/"+macLinked.ID, "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get alice desktop: %d %s", code, body)
		}
		var dev Device
		_ = json.Unmarshal([]byte(body), &dev)
		if dev.ShareScope != "private" || !dev.Owned {
			t.Fatalf("default device must be private+owned, got %+v", dev)
		}

		// Heartbeat Alice's desktop with:
		//   - local_ai ollama (models: zen-coder-32b, llama3.3:70b) -> inherits team share when device is shared
		//   - shared claude login -> visible when device is shared
		//   - unshared codex login -> MUST NEVER leak to teammates
		//   - local_ai mlx explicitly marked share_scope="private" -> MUST NEVER leak or dispatch to teammates
		aliceProviders := []SourceProvider{
			{Provider: "ollama", Instance: "ollama-local", Kind: "local_ai", State: "ready", Shared: false, Models: []string{"zen-coder-32b", "llama3.3:70b"}},
			{Provider: "claude", Instance: "claude-work", Kind: "login", State: "ready", Plan: "max", Shared: true},
			{Provider: "codex", Instance: "codex-personal", Kind: "login", State: "ready", Plan: "pro", Shared: false},
			{Provider: "mlx", Instance: "mlx-private", Kind: "local_ai", State: "ready", Models: []string{"private-weights"}, ShareScope: "private"},
		}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/heartbeat", "alice", "acme", aliceMac.beat(macLinked.ID, r.now, aliceProviders)); code != http.StatusOK {
			t.Fatalf("alice desktop heartbeat: %d %s", code, body)
		}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+cliLinked.ID+"/heartbeat", "alice", "acme", aliceCLI.beat(cliLinked.ID, r.now, []SourceProvider{
			{Provider: "vllm", Instance: "vllm-gb10", Kind: "local_ai", State: "ready", Models: []string{"zen-max-235b"}},
		})); code != http.StatusOK {
			t.Fatalf("alice cli heartbeat: %d %s", code, body)
		}

		// 2. While private, Bob (same org) CANNOT see or dispatch to Alice's device, and cannot toggle share_scope.
		code, body = r.as(http.MethodGet, "/v1/devices?scope=team", "bob", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("bob list team: %d %s", code, body)
		}
		var bobTeam DeviceList
		_ = json.Unmarshal([]byte(body), &bobTeam)
		if bobTeam.Total != 1 || bobTeam.Devices[0].Name != "Bob Laptop" {
			t.Fatalf("bob must not see Alice's private devices, got %+v", bobTeam)
		}
		if code, _ := r.as(http.MethodGet, "/v1/devices/"+macLinked.ID, "bob", "acme", nil); code != http.StatusNotFound {
			t.Fatalf("bob GET private device: want 404, got %d", code)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "bob", "acme", map[string]string{"provider": "ollama", "instance": "ollama-local"}); code != http.StatusNotFound {
			t.Fatalf("bob dispatch private device: want 404, got %d", code)
		}
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+macLinked.ID+"/share", "bob", "acme", map[string]string{"share_scope": "team"}); code != http.StatusNotFound {
			t.Fatalf("bob PATCH share on Alice's device: want 404, got %d", code)
		}

		// Invalid share_scope rejected with 400.
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+macLinked.ID+"/share", "alice", "acme", map[string]string{"share_scope": "public"}); code != http.StatusBadRequest {
			t.Fatalf("invalid share_scope: want 400, got %d", code)
		}

		// 3. Alice sets share_scope="devices": still private from teammates (fail-closed).
		code, body = r.as(http.MethodPatch, "/v1/devices/"+macLinked.ID+"/share", "alice", "acme", map[string]string{"share_scope": "devices"})
		if code != http.StatusOK {
			t.Fatalf("alice share=devices: %d %s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &dev)
		if dev.ShareScope != "devices" || !dev.Owned {
			t.Fatalf("expected share_scope=devices, got %+v", dev)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "bob", "acme", map[string]string{"provider": "ollama", "instance": "ollama-local"}); code != http.StatusNotFound {
			t.Fatalf("bob dispatch devices-only device: want 404, got %d", code)
		}
		code, body = r.as(http.MethodGet, "/v1/devices?scope=team", "bob", "acme", nil)
		_ = json.Unmarshal([]byte(body), &bobTeam)
		if bobTeam.Total != 1 {
			t.Fatalf("bob must not see devices-scoped device, got %+v", bobTeam)
		}

		// 4. Alice opts into share_scope="team" on desktop and "org" on CLI (via /v1/devices).
		code, body = r.as(http.MethodPatch, "/v1/devices/"+macLinked.ID+"/share", "alice", "acme", map[string]string{"share_scope": "team"})
		if code != http.StatusOK {
			t.Fatalf("alice share=team: %d %s", code, body)
		}
		code, body = r.as(http.MethodPatch, "/v1/devices/"+cliLinked.ID+"/share", "alice", "acme", map[string]string{"share_scope": "org"})
		if code != http.StatusOK {
			t.Fatalf("alice cli share=org: %d %s", code, body)
		}

		// Bob's default GET /v1/devices (mine) stays backward compatible: only his own device.
		code, body = r.as(http.MethodGet, "/v1/devices", "bob", "acme", nil)
		var bobMine DeviceList
		_ = json.Unmarshal([]byte(body), &bobMine)
		if code != http.StatusOK || bobMine.Total != 1 || !bobMine.Devices[0].Owned {
			t.Fatalf("bob default GET /v1/devices must return only own device, got %+v", bobMine)
		}

		// Bob's GET /v1/devices?scope=team sees his laptop + Alice's 2 shared devices.
		code, body = r.as(http.MethodGet, "/v1/devices?scope=team", "bob", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("bob GET /v1/devices?scope=team: %d %s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &bobTeam)
		if bobTeam.Total != 3 {
			t.Fatalf("bob team devices: want 3, got %d (%+v)", bobTeam.Total, bobTeam.Devices)
		}
		byID := map[string]Device{}
		for _, d := range bobTeam.Devices {
			byID[d.ID] = d
		}
		sharedMac := byID[macLinked.ID]
		if sharedMac.Owned || sharedMac.ShareScope != "team" || sharedMac.OwnerLabel != "alice" {
			t.Fatalf("shared mac metadata wrong: %+v", sharedMac)
		}
		// Only ollama-local and claude-work must be visible to Bob — NEVER codex-personal or mlx-private!
		if len(sharedMac.Providers) != 2 {
			t.Fatalf("expected exactly 2 shared providers on Alice's mac for Bob, got %+v", sharedMac.Providers)
		}
		provMap := map[string]SourceProvider{}
		for _, p := range sharedMac.Providers {
			provMap[p.Instance] = p
		}
		if _, ok := provMap["codex-personal"]; ok {
			t.Fatal("unshared codex login leaked to teammate")
		}
		if _, ok := provMap["mlx-private"]; ok {
			t.Fatal("private local_ai mlx leaked to teammate")
		}
		if ol, ok := provMap["ollama-local"]; !ok || len(ol.Models) != 2 || ol.Models[0] != "zen-coder-32b" {
			t.Fatalf("ollama local_ai models missing: %+v", ol)
		}

		// 5. Bob can dispatch to Alice's team-shared ollama local_ai engine AND org-shared CLI vllm engine!
		code, body = r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "bob", "acme", map[string]string{
			"provider": "ollama", "instance": "ollama-local",
		})
		if code != http.StatusOK {
			t.Fatalf("bob dispatch to Alice's ollama: %d %s", code, body)
		}
		var route SourceRoute
		_ = json.Unmarshal([]byte(body), &route)
		if route.Zap != "https://mac.example/zap" || route.Provider != "ollama" || route.Instance != "ollama-local" || !strings.HasPrefix(route.Lease, "lse_") {
			t.Fatalf("unexpected route: %+v", route)
		}

		// Exclusive lease enforcement: Alice cannot lease while Bob holds it (409 busy).
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "alice", "acme", map[string]string{
			"provider": "ollama", "instance": "ollama-local",
		}); code != http.StatusConflict || codeOf(body) != "busy" {
			t.Fatalf("alice dispatch while bob holds lease: want 409 busy, got %d %s", code, body)
		}
		// Alice cannot release Bob's lease (404); Bob releases his own lease (200); then Alice can dispatch!
		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+macLinked.ID+"/dispatch/"+route.Lease, "alice", "acme", nil); code != http.StatusNotFound {
			t.Fatalf("alice release bob's lease: want 404, got %d", code)
		}
		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+macLinked.ID+"/dispatch/"+route.Lease, "bob", "acme", nil); code != http.StatusOK {
			t.Fatalf("bob release own lease: want 200, got %d", code)
		}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "alice", "acme", map[string]string{
			"provider": "ollama", "instance": "ollama-local",
		}); code != http.StatusOK {
			t.Fatalf("alice dispatch after bob release: want 200, got %d %s", code, body)
		}

		// Bob can dispatch to Alice's org-shared CLI vllm engine!
		if code, body := r.as(http.MethodPost, "/v1/devices/"+cliLinked.ID+"/dispatch", "bob", "acme", map[string]string{
			"provider": "vllm", "instance": "vllm-gb10",
		}); code != http.StatusOK {
			t.Fatalf("bob dispatch to Alice's CLI vllm: want 200, got %d %s", code, body)
		}

		// Bob CANNOT dispatch to Alice's unshared codex login or explicitly private mlx provider (403 not_shared).
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "bob", "acme", map[string]string{
			"provider": "codex", "instance": "codex-personal",
		}); code != http.StatusForbidden || codeOf(body) != "not_shared" {
			t.Fatalf("bob dispatch unshared codex: want 403 not_shared, got %d %s", code, body)
		}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "bob", "acme", map[string]string{
			"provider": "mlx", "instance": "mlx-private",
		}); code != http.StatusForbidden || codeOf(body) != "not_shared" {
			t.Fatalf("bob dispatch private mlx: want 403 not_shared, got %d %s", code, body)
		}

		// 6. Cross-org caller CANNOT see or dispatch to ANY device even when share_scope=="org"!
		code, body = r.as(http.MethodGet, "/v1/devices?scope=team", "mallory", "other", nil)
		var otherList DeviceList
		_ = json.Unmarshal([]byte(body), &otherList)
		if code != http.StatusOK || otherList.Total != 0 {
			t.Fatalf("cross-org list team must be empty, got %d %+v", code, otherList)
		}
		if code, _ := r.as(http.MethodGet, "/v1/devices/"+cliLinked.ID, "mallory", "other", nil); code != http.StatusNotFound {
			t.Fatalf("cross-org GET org-shared device: want 404, got %d", code)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+cliLinked.ID+"/dispatch", "mallory", "other", map[string]string{
			"provider": "vllm", "instance": "vllm-gb10",
		}); code != http.StatusNotFound {
			t.Fatalf("cross-org dispatch org-shared device: want 404, got %d", code)
		}
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+cliLinked.ID+"/share", "mallory", "other", map[string]string{"share_scope": "private"}); code != http.StatusNotFound {
			t.Fatalf("cross-org PATCH share: want 404, got %d", code)
		}

		// 7. Alice toggles back to "private": Bob immediately loses visibility and dispatch access.
		if code, body := r.as(http.MethodPatch, "/v1/devices/"+macLinked.ID+"/share", "alice", "acme", map[string]string{"share_scope": "private"}); code != http.StatusOK {
			t.Fatalf("alice revert to private: %d %s", code, body)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/dispatch", "bob", "acme", map[string]string{
			"provider": "claude", "instance": "claude-work",
		}); code != http.StatusNotFound {
			t.Fatalf("bob dispatch after alice reverted to private: want 404, got %d", code)
		}

		// 8. Audit trail records device.share and source.dispatch with caller + owner.
		recs, _, err := r.audit.Query(context.Background(), audit.Filter{Limit: 100})
		if err != nil {
			t.Fatalf("audit query: %v", err)
		}
		var sawShare, sawTeamDispatch bool
		for _, a := range recs {
			if a.Action == "device.share" && a.Resource.ID == macLinked.ID {
				sawShare = true
			}
			if a.Action == "source.dispatch" && a.Resource.ID == macLinked.ID && a.Actor.Sub == "bob" && a.Outcome.Result == "success" {
				if strings.Contains(string(a.After), `"owner":"alice"`) && strings.Contains(string(a.After), `"caller":"bob"`) {
					sawTeamDispatch = true
				}
			}
		}
		if !sawShare {
			t.Error("expected device.share audit record")
		}
		if !sawTeamDispatch {
			t.Error("expected source.dispatch audit record with caller=bob and owner=alice")
		}
	})
}

func TestTeamSharingAccounts(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)

		// Alice creates two KMS-sealed API keys: default private.
		code, body := r.as(http.MethodPost, "/v1/devices/accounts", "alice", "acme", newKey("anthropic", "alice-team-key"))
		if code != http.StatusCreated {
			t.Fatalf("create key 1: %d %s", code, body)
		}
		var key1 Account
		_ = json.Unmarshal([]byte(body), &key1)
		if key1.ShareScope != "private" || !key1.Owned {
			t.Fatalf("new key must default to private+owned, got %+v", key1)
		}

		code, body = r.as(http.MethodPost, "/v1/devices/accounts", "alice", "acme", newKey("openai", "alice-private-key"))
		if code != http.StatusCreated {
			t.Fatalf("create key 2: %d %s", code, body)
		}
		var key2 Account
		_ = json.Unmarshal([]byte(body), &key2)

		// Non-owner and cross-org cannot change share_scope (404).
		if code, _ := r.as(http.MethodPatch, "/v1/devices/accounts/"+key1.ID+"/share", "bob", "acme", map[string]string{"share_scope": "team"}); code != http.StatusNotFound {
			t.Fatalf("bob share alice's key: want 404, got %d", code)
		}
		if code, _ := r.as(http.MethodPatch, "/v1/devices/accounts/"+key1.ID+"/share", "alice", "other", map[string]string{"share_scope": "team"}); code != http.StatusNotFound {
			t.Fatalf("cross-org share alice's key: want 404, got %d", code)
		}

		// Alice shares key1 with team.
		code, body = r.as(http.MethodPatch, "/v1/devices/accounts/"+key1.ID+"/share", "alice", "acme", map[string]string{"share_scope": "team"})
		if code != http.StatusOK {
			t.Fatalf("alice share key1=team: %d %s", code, body)
		}
		var updated Account
		_ = json.Unmarshal([]byte(body), &updated)
		if updated.ShareScope != "team" || !updated.Owned {
			t.Fatalf("unexpected updated key: %+v", updated)
		}

		// Bob (same org): default GET returns 0; ?scope=team returns ONLY key1 (owned=false, owner_label=alice, NO secret!).
		code, body = r.as(http.MethodGet, "/v1/devices/accounts", "bob", "acme", nil)
		if code != http.StatusOK || body != `{"accounts":[]}` {
			t.Fatalf("bob default accounts want empty, got %d %s", code, body)
		}
		code, body = r.as(http.MethodGet, "/v1/devices/accounts?scope=team", "bob", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("bob team accounts: %d %s", code, body)
		}
		if strings.Contains(body, keyValue) || strings.Contains(body, "THIS-IS-A-SECRET") {
			t.Fatal("secret value leaked in team accounts response")
		}
		var bobTeam AccountList
		_ = json.Unmarshal([]byte(body), &bobTeam)
		if len(bobTeam.Accounts) != 1 || bobTeam.Accounts[0].ID != key1.ID || bobTeam.Accounts[0].Owned || bobTeam.Accounts[0].OwnerLabel != "alice" || bobTeam.Accounts[0].ShareScope != "team" {
			t.Fatalf("unexpected bob team accounts: %+v", bobTeam.Accounts)
		}

		// Cross-org caller sees ZERO accounts even when Alice shares key1 with "org".
		if code, _ := r.as(http.MethodPatch, "/v1/devices/accounts/"+key1.ID+"/share", "alice", "acme", map[string]string{"share_scope": "org"}); code != http.StatusOK {
			t.Fatalf("alice share key1=org: want 200, got %d", code)
		}
		code, body = r.as(http.MethodGet, "/v1/devices/accounts?scope=team", "mallory", "other", nil)
		if code != http.StatusOK || body != `{"accounts":[]}` {
			t.Fatalf("cross-org team accounts must be empty, got %d %s", code, body)
		}
	})
}

func TestStoreMigrationAddsShareScopeAndModels(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		s := testStore(t)
		for _, stmt := range []string{
			`ALTER TABLE sources DROP COLUMN share_scope`,
			`ALTER TABLE source_providers DROP COLUMN models_json`,
			`ALTER TABLE source_providers DROP COLUMN share_scope`,
			`ALTER TABLE provider_accounts DROP COLUMN share_scope`,
		} {
			if _, err := s.db.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		s, err := openStore(s.db)
		if err != nil {
			t.Fatalf("reopen after drop: %v", err)
		}
		r, _, err := link(t, s, "alice", 1, t0)
		if err != nil {
			t.Fatalf("link after migration: %v", err)
		}
		if err := s.Beat(context.Background(), "alice", r.ID, beat{
			At: 100, Version: "2.0.0",
			Providers: []prov{{Provider: "ollama", Instance: "o1", Kind: "local_ai", State: "ready", Models: []string{"zen-4b"}, ShareScope: "team"}},
		}, t0.Add(time.Minute)); err != nil {
			t.Fatalf("beat after migration: %v", err)
		}
		got, err := s.Get(context.Background(), "alice", r.ID)
		if err != nil || got.ShareScope != "private" || len(got.Providers) != 1 || len(got.Providers[0].Models) != 1 || got.Providers[0].Models[0] != "zen-4b" {
			t.Fatalf("unexpected row after migration: %+v err=%v", got, err)
		}
	})
}
