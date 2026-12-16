// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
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

func TestDeviceCapabilitiesFilteringAndLegacyCompatibility(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)

		dgx := newDevice(t)
		isis := newDevice(t)
		legacy := newDevice(t)

		// 1. Register DGX Spark with execution_classes (mixed case + duplicate), accelerator, and memory_gb.
		code, body := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind":              "cli",
			"name":              "DGX Spark",
			"os":                "linux",
			"arch":              "arm64",
			"version":           "2.1.0",
			"key":               dgx.pub,
			"zap":               "https://dgx.zap.hanzo.ai",
			"execution_classes": []string{" CUDA ", "Inference", "cuda", "TRAIN"},
			"accelerator":       "  NVIDIA GB10  ",
			"memory_gb":         128,
		})
		if code != http.StatusCreated {
			t.Fatalf("link DGX: status=%d body=%s", code, body)
		}
		var dgxLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &dgxLinked)

		// 2. Register ISIS MacBook with Metal capabilities.
		code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind":              "desktop",
			"name":              "ISIS",
			"os":                "darwin",
			"arch":              "arm64",
			"version":           "2.1.0",
			"key":               isis.pub,
			"zap":               "https://isis.zap.hanzo.ai",
			"execution_classes": []string{"metal", "cpu", "inference"},
			"accelerator":       "Apple M3 Ultra",
			"memory_gb":         192,
		})
		if code != http.StatusCreated {
			t.Fatalf("link ISIS: status=%d body=%s", code, body)
		}
		var isisLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &isisLinked)

		// 3. Register a legacy device without any capability fields.
		code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind":    "desktop",
			"name":    "Legacy Box",
			"os":      "linux",
			"arch":    "amd64",
			"version": "1.0.0",
			"key":     legacy.pub,
			"zap":     "https://legacy.zap.hanzo.ai",
		})
		if code != http.StatusCreated {
			t.Fatalf("link legacy: status=%d body=%s", code, body)
		}
		var legacyLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &legacyLinked)

		// Verify normalized capabilities on GET /v1/devices/{id}.
		code, body = r.as(http.MethodGet, "/v1/devices/"+dgxLinked.ID, "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get DGX: status=%d body=%s", code, body)
		}
		var gotDGX Device
		if err := json.Unmarshal([]byte(body), &gotDGX); err != nil {
			t.Fatalf("decode DGX: %v", err)
		}
		if strings.Join(gotDGX.ExecutionClasses, ",") != "cuda,inference,train" || gotDGX.Accelerator != "NVIDIA GB10" || gotDGX.MemoryGB != 128 {
			t.Fatalf("unexpected DGX capabilities: %+v", gotDGX)
		}

		// Legacy device omits capability fields cleanly.
		code, body = r.as(http.MethodGet, "/v1/devices/"+legacyLinked.ID, "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get legacy: status=%d body=%s", code, body)
		}
		if strings.Contains(body, "execution_classes") || strings.Contains(body, "accelerator") || strings.Contains(body, "memory_gb") {
			t.Fatalf("expected legacy device JSON to omit empty capability fields, got %s", body)
		}

		// Before heartbeat: ?execution_class=cuda&state=online returns 0 devices.
		code, body = r.as(http.MethodGet, "/v1/devices?execution_class=cuda&state=online", "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("filter offline cuda: status=%d body=%s", code, body)
		}
		var list DeviceList
		_ = json.Unmarshal([]byte(body), &list)
		if list.Total != 0 {
			t.Fatalf("expected 0 online cuda devices before heartbeat, got %d", list.Total)
		}

		// Heartbeat ISIS and Legacy (online), plus DGX with updated memory_gb and legacy-compatible beat.
		if code, body := r.as(http.MethodPost, "/v1/devices/"+isisLinked.ID+"/heartbeat", "alice", "acme", isis.beat(isisLinked.ID, r.now, nil)); code != http.StatusOK {
			t.Fatalf("heartbeat ISIS: status=%d body=%s", code, body)
		}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+legacyLinked.ID+"/heartbeat", "alice", "acme", legacy.beat(legacyLinked.ID, r.now, nil)); code != http.StatusOK {
			t.Fatalf("heartbeat legacy: status=%d body=%s", code, body)
		}
		dgxBeat := dgx.beat(dgxLinked.ID, r.now, nil)
		// Legacy heartbeat omitting capability fields preserves DGX capabilities.
		if code, body := r.as(http.MethodPost, "/v1/devices/"+dgxLinked.ID+"/heartbeat", "alice", "acme", dgxBeat); code != http.StatusOK {
			t.Fatalf("heartbeat DGX: status=%d body=%s", code, body)
		}

		// Filter ?execution_class=cuda&state=online returns only DGX Spark.
		code, body = r.as(http.MethodGet, "/v1/devices?execution_class=cuda&state=online", "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("filter online cuda: status=%d body=%s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &list)
		if list.Total != 1 || list.Devices[0].ID != dgxLinked.ID || list.Devices[0].Accelerator != "NVIDIA GB10" {
			t.Fatalf("expected only DGX Spark for execution_class=cuda&state=online, got %+v", list)
		}

		// Filter ?execution_class=inference returns both DGX and ISIS (not Legacy).
		code, body = r.as(http.MethodGet, "/v1/devices?execution_class=inference", "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("filter inference: status=%d body=%s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &list)
		if list.Total != 2 {
			t.Fatalf("expected 2 inference devices, got %d", list.Total)
		}

		// Validation rejections on DeviceLink and DeviceHeartbeat.
		badDev := newDevice(t)
		if c, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind": "cli", "name": "Bad Token", "os": "linux", "arch": "amd64", "version": "1.0.0", "key": badDev.pub,
			"execution_classes": []string{"tpu"},
		}); c != http.StatusBadRequest {
			t.Fatalf("invalid execution_classes want 400, got %d (%s)", c, b)
		}
		if c, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind": "cli", "name": "Long Accel", "os": "linux", "arch": "amd64", "version": "1.0.0", "key": badDev.pub,
			"accelerator": strings.Repeat("x", 129),
		}); c != http.StatusBadRequest {
			t.Fatalf("oversized accelerator want 400, got %d (%s)", c, b)
		}
		if c, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind": "cli", "name": "Neg Mem", "os": "linux", "arch": "amd64", "version": "1.0.0", "key": badDev.pub,
			"memory_gb": -1,
		}); c != http.StatusBadRequest {
			t.Fatalf("negative memory_gb want 400, got %d (%s)", c, b)
		}

		// Heartbeat can update capability fields on an existing device.
		hbUpdate := legacy.beat(legacyLinked.ID, r.now.Add(15*time.Second), nil)
		hbUpdate.ExecutionClasses = []string{"ROCm", "inference"}
		hbUpdate.Accelerator = "AMD Strix Halo"
		hbUpdate.MemoryGB = 128
		r.now = r.now.Add(15 * time.Second)
		if c, b := r.as(http.MethodPost, "/v1/devices/"+legacyLinked.ID+"/heartbeat", "alice", "acme", hbUpdate); c != http.StatusOK {
			t.Fatalf("heartbeat capability update: status=%d body=%s", c, b)
		}
		code, body = r.as(http.MethodGet, "/v1/devices?execution_class=rocm", "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("filter rocm: status=%d body=%s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &list)
		if list.Total != 1 || list.Devices[0].ID != legacyLinked.ID || list.Devices[0].Accelerator != "AMD Strix Halo" || list.Devices[0].MemoryGB != 128 {
			t.Fatalf("expected updated legacy device with AMD Strix Halo, got %+v", list)
		}

		// Store migration: legacy table missing capability columns migrates cleanly on reopen.
		sto, err := r.sto.For(namespaceOf("acme"))
		if err != nil {
			t.Fatalf("store For: %v", err)
		}
		for _, col := range []string{"execution_classes_json", "accelerator", "memory_gb"} {
			if _, err := sto.db.Exec(`ALTER TABLE sources DROP COLUMN ` + col); err != nil {
				t.Fatalf("drop column %s: %v", col, err)
			}
		}
		if _, err := openStore(sto.db); err != nil {
			t.Fatalf("reopen store after dropping capability columns: %v", err)
		}
		if _, err := sto.Get(context.Background(), "alice", legacyLinked.ID); err != nil {
			t.Fatalf("read row after migration: %v", err)
		}
	})
}
