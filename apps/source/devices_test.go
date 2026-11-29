// Copyright © 2026 Hanzo AI. MIT License.

package source

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/client"
)

func TestDevicesLifecycleAndFiltering(t *testing.T) {
	r := mount(t)

	// Stub cloud compute to prove GET /v1/devices strictly returns personal devices (never cloud VMs).
	r.svc.State.compute = func(_ context.Context, _ string, _ string) ([]client.ComputeMachine, error) {
		return []client.ComputeMachine{
			{ID: "gpu-h100-1", Name: "H100 Node", Provider: "digitalocean", Status: "running", GPU: "8× H100"},
		}, nil
	}

	mac := newDevice(t)
	iphone := newDevice(t)
	cli := newDevice(t)

	// 1. Link desktop, mobile (iPhone Z), and cli on POST /v1/devices.
	code, body := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
		"kind": "desktop", "name": "MacBook Pro", "os": "darwin", "arch": "arm64", "version": "1.1.88",
		"key": mac.pub, "zap": "https://mac.zap.hanzo.ai",
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/devices desktop: status=%d body=%s", code, body)
	}
	var macLinked DeviceLinked
	if err := json.Unmarshal([]byte(body), &macLinked); err != nil {
		t.Fatalf("decode macLinked: %v", err)
	}
	if !strings.HasPrefix(macLinked.ID, "dev_") {
		t.Fatalf("expected dev_ prefix, got %q", macLinked.ID)
	}

	code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
		"kind": "mobile", "name": "iPhone Z", "os": "ios", "arch": "arm64", "version": "1.2.0",
		"key": iphone.pub,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/devices mobile: status=%d body=%s", code, body)
	}
	var phoneLinked DeviceLinked
	if err := json.Unmarshal([]byte(body), &phoneLinked); err != nil {
		t.Fatalf("decode phoneLinked: %v", err)
	}

	code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
		"kind": "cli", "name": "dgx-cli", "os": "linux", "arch": "arm64", "version": "0.9.0",
		"key": cli.pub,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/devices cli: status=%d body=%s", code, body)
	}

	// Relinking same key returns same id (200 OK).
	code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
		"kind": "mobile", "name": "iPhone Z Pro", "os": "ios", "arch": "arm64", "version": "1.2.1",
		"key": iphone.pub,
	})
	if code != http.StatusOK {
		t.Fatalf("relink POST /v1/devices: status=%d body=%s", code, body)
	}
	var relinked DeviceLinked
	_ = json.Unmarshal([]byte(body), &relinked)
	if relinked.ID != phoneLinked.ID {
		t.Fatalf("relink changed id: %q != %q", relinked.ID, phoneLinked.ID)
	}

	// Changing kind on same device key returns 409 Conflict.
	code, _ = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
		"kind": "tablet", "name": "iPhone Z", "os": "ios", "arch": "arm64", "version": "1.2.1",
		"key": iphone.pub,
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 on kind change, got %d", code)
	}

	// 2. Heartbeat Mac so it transitions to online + routable.
	beatPayload := mac.beat(macLinked.ID, r.now, nil)
	code, body = r.as(http.MethodPost, "/v1/devices/"+macLinked.ID+"/heartbeat", "alice", "acme", beatPayload)
	if code != http.StatusOK {
		t.Fatalf("POST /v1/devices/{id}/heartbeat: status=%d body=%s", code, body)
	}

	// 3. GET /v1/devices lists all 3 linked devices (and NOT cloud gpu-h100-1).
	code, body = r.as(http.MethodGet, "/v1/devices", "alice", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/devices: status=%d body=%s", code, body)
	}
	var list DeviceList
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode DeviceList: %v", err)
	}
	if list.Total != 3 || len(list.Devices) != 3 || list.Online != 1 {
		t.Fatalf("expected total=3 online=1, got %+v", list)
	}
	if list.Devices[0].ID != macLinked.ID || !list.Devices[0].Routable {
		t.Fatalf("expected online routable Mac first, got %+v", list.Devices[0])
	}

	// Filter by ?kind=mobile and ?state=online.
	code, body = r.as(http.MethodGet, "/v1/devices?kind=mobile", "alice", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/devices?kind=mobile: status=%d body=%s", code, body)
	}
	var mobiles DeviceList
	_ = json.Unmarshal([]byte(body), &mobiles)
	if mobiles.Total != 1 || mobiles.Devices[0].Name != "iPhone Z Pro" || mobiles.Devices[0].Kind != "mobile" {
		t.Fatalf("unexpected mobile filter result: %+v", mobiles)
	}

	code, body = r.as(http.MethodGet, "/v1/devices?state=online", "alice", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/devices?state=online: status=%d body=%s", code, body)
	}
	var onlineList DeviceList
	_ = json.Unmarshal([]byte(body), &onlineList)
	if onlineList.Total != 1 || onlineList.Devices[0].ID != macLinked.ID {
		t.Fatalf("unexpected online filter result: %+v", onlineList)
	}

	// 4. Owner isolation: Bob cannot read or revoke Alice's device.
	code, _ = r.as(http.MethodGet, "/v1/devices/"+macLinked.ID, "bob", "acme", nil)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 for Bob reading Alice's device, got %d", code)
	}

	// 5. Alice revokes her phone; GET /v1/devices/{id} shows state=revoked and GET /v1/devices drops it.
	code, body = r.as(http.MethodDelete, "/v1/devices/"+phoneLinked.ID, "alice", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE /v1/devices/{id}: status=%d body=%s", code, body)
	}
	code, body = r.as(http.MethodGet, "/v1/devices/"+phoneLinked.ID, "alice", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET revoked device: status=%d body=%s", code, body)
	}
	var got Device
	_ = json.Unmarshal([]byte(body), &got)
	if got.State != "revoked" {
		t.Fatalf("expected state=revoked, got %+v", got)
	}
	code, body = r.as(http.MethodGet, "/v1/devices", "alice", "acme", nil)
	_ = json.Unmarshal([]byte(body), &list)
	if list.Total != 2 {
		t.Fatalf("expected 2 active devices after revoke, got %d", list.Total)
	}

	// 6. Cross-surface parity: GET /v1/machines still sees the linked devices + cloud GPU.
	code, body = r.as(http.MethodGet, "/v1/machines", "alice", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/machines: status=%d body=%s", code, body)
	}
	var mlist MachineList
	_ = json.Unmarshal([]byte(body), &mlist)
	if len(mlist.Machines) != 3 { // 2 active devices + 1 cloud GPU
		t.Fatalf("expected 3 unified machines (2 linked devices + 1 GPU), got %d", len(mlist.Machines))
	}
}
