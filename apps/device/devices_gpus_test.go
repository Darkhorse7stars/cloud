package device

import (
	"context"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

func TestDeviceMultiGPULinkHeartbeatAndHostsAll(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })

		d := newDevice(t)
		linkBody := d.link("hgx-node")
		linkBody["kind"] = "node"
		linkBody["zap"] = ""
		linkBody["execution_classes"] = []string{"cuda", "train"}
		linkBody["gpus"] = []map[string]any{
			{"index": 0, "name": "NVIDIA H100 80GB", "backend": "cuda", "memory_gb": 80},
			{"index": 1, "name": "NVIDIA H100 80GB", "backend": "cuda", "memory_gb": 80},
			{"index": 2, "name": "NVIDIA H100 80GB", "backend": "cuda", "memory_gb": 80},
			{"index": 3, "name": "NVIDIA H100 80GB", "backend": "cuda", "memory_gb": 80},
		}
		id := r.as1(t, grid, "acme", linkBody)

		// Heartbeat updates per-GPU utilization telemetry.
		r.now = r.now.Add(time.Minute)
		u0, u1, u2, u3 := 12.5, 88.0, 0.0, 0.0
		doc := &beatDoc{
			At:        r.now.UTC().Format(time.RFC3339),
			Version:   "0.7.0",
			Zap:       "",
			Providers: []SourceProvider{},
			Busy:      1,
			GPUs: []DeviceGPU{
				{Index: 0, Name: "NVIDIA H100 80GB", Backend: "cuda", MemoryGB: 80, UtilizationPct: &u0},
				{Index: 1, Name: "NVIDIA H100 80GB", Backend: "cuda", MemoryGB: 80, UtilizationPct: &u1},
				{Index: 2, Name: "NVIDIA H100 80GB", Backend: "cuda", MemoryGB: 80, UtilizationPct: &u2},
				{Index: 3, Name: "NVIDIA H100 80GB", Backend: "cuda", MemoryGB: 80, UtilizationPct: &u3},
			},
		}
		if code, body := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", grid, "acme", d.signBeat(id, doc)); code != http.StatusOK {
			t.Fatalf("heartbeat with gpus: %d %s", code, body)
		}

		// hostsRPC with All=true returns the org's fleet node with all 4 GPUs + online state + telemetry.
		ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
		out, err := hostsRPC(ctx, &client.HostIn{All: true})
		if err != nil {
			t.Fatalf("hostsRPC All=true: %v", err)
		}
		if len(out.Devices) != 1 || out.Devices[0].ID != id || out.Devices[0].State != "online" || len(out.Devices[0].GPUs) != 4 {
			t.Fatalf("unexpected hostsRPC All output: %+v", out.Devices)
		}
		if out.Devices[0].GPUs[1].UtilizationPct == nil || *out.Devices[0].GPUs[1].UtilizationPct != 88.0 {
			t.Fatalf("gpu[1] util = %+v, want 88.0", out.Devices[0].GPUs[1])
		}

		// Cross-org caller sees zero devices.
		otherCtx := zip.WithCaller(context.Background(), zip.Caller{Org: "other", User: "eve"})
		otherOut, err := hostsRPC(otherCtx, &client.HostIn{All: true})
		if err != nil || len(otherOut.Devices) != 0 {
			t.Fatalf("cross-org hostsRPC All=true leaked: %+v (%v)", otherOut, err)
		}
	})
}
