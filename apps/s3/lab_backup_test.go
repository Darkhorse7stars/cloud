// Copyright (c) 2026 Hanzo AI Inc.

package s3_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zap-proto.io/zip"
)

func doLabReq(t *testing.T, app *zip.App, method, path, org string, admin bool, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "user-"+org)
	}
	if admin {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	resp, err := app.Fiber().Test(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func TestLabBackupNodesLifecycleProbeAndTenantIsolation(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := newApp(t, false) // works even without central S3 admin credentials

	// Mock a live hanzod /v1/storage endpoint representing a lab machine ("isis").
	mockHanzod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/storage" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":               true,
			"binary_installed": true,
			"placement": map[string]any{
				"write_endpoints": []string{"10.0.0.31:8333"},
			},
			"storage_pressure": map[string]any{
				"free_bytes":  int64(1604113539072),
				"total_bytes": int64(3996329328640),
				"tier":        "normal",
			},
		})
	}))
	defer mockHanzod.Close()

	// 1. Non-admin member cannot register a lab node.
	resp, _ := doLabReq(t, app, http.MethodPost, "/v1/s3/lab-nodes", "hanzo", false, map[string]any{
		"name":       "isis",
		"s3Endpoint": "http://10.0.0.31:8333",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin POST /v1/s3/lab-nodes: got %d, want 403", resp.StatusCode)
	}

	// 2. Org admin registers "isis" as a lab backup node.
	resp, raw := doLabReq(t, app, http.MethodPost, "/v1/s3/lab-nodes", "hanzo", true, map[string]any{
		"name":         "isis",
		"machineId":    "isis-hanzod",
		"hanzodUrl":    mockHanzod.URL,
		"s3Endpoint":   "http://10.0.0.31:8333",
		"bucketPrefix": "hanzo-lab",
		"accessKey":    "hanzo-lab-isis",
		"secretKeyRef": "kms://hanzo/lab/isis-s3-secret",
		"minFreeGiB":   150,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("admin POST /v1/s3/lab-nodes: got %d (%s), want 201", resp.StatusCode, string(raw))
	}
	var created struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Role         string `json:"role"`
		SetupCommand string `json:"setupCommand"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode created node: %v", err)
	}
	if created.ID == "" || created.Role != "lab-backup" || created.SetupCommand == "" {
		t.Fatalf("unexpected created node: %+v", created)
	}

	// 3. Probe updates live capacity and online status from hanzod.
	resp, raw = doLabReq(t, app, http.MethodPost, "/v1/s3/lab-nodes/"+created.ID+"/probe", "hanzo", true, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST probe: got %d (%s), want 200", resp.StatusCode, string(raw))
	}
	var probed struct {
		Status       string `json:"status"`
		PressureTier string `json:"pressureTier"`
		FreeBytes    int64  `json:"freeBytes"`
		TotalBytes   int64  `json:"totalBytes"`
	}
	if err := json.Unmarshal(raw, &probed); err != nil {
		t.Fatalf("decode probed: %v", err)
	}
	if probed.Status != "online" || probed.PressureTier != "normal" || probed.FreeBytes <= 0 {
		t.Fatalf("unexpected probed telemetry: %+v", probed)
	}

	// 4. Create a verified backup receipt targeting "isis".
	resp, raw = doLabReq(t, app, http.MethodPost, "/v1/s3/lab-backups", "hanzo", true, map[string]any{
		"nodeId":         created.ID,
		"sourceKind":     "models",
		"sourceRef":      "/data/models/zen7-35b-a3b-nvfp4-v2e",
		"targetBucket":   "hanzo-models-archive",
		"targetPrefix":   "zen7-35b-a3b-nvfp4-v2e/",
		"status":         "verified",
		"objectsCount":   14,
		"bytesTotal":     47244640256,
		"manifestSha256": "deadbeef12345678",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/s3/lab-backups: got %d (%s), want 201", resp.StatusCode, string(raw))
	}

	// 5. Tenant isolation: another org ("other-org") sees 0 lab nodes and 0 backups, and gets 404 deleting hanzo's node.
	resp, raw = doLabReq(t, app, http.MethodGet, "/v1/s3/lab-nodes", "other-org", true, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("other-org GET /v1/s3/lab-nodes: got %d", resp.StatusCode)
	}
	var otherNodes struct {
		Nodes []any `json:"nodes"`
	}
	_ = json.Unmarshal(raw, &otherNodes)
	if len(otherNodes.Nodes) != 0 {
		t.Fatalf("tenant leak: other-org saw %d lab nodes", len(otherNodes.Nodes))
	}

	resp, _ = doLabReq(t, app, http.MethodDelete, "/v1/s3/lab-nodes/"+created.ID, "other-org", true, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other-org DELETE hanzo lab node: got %d, want 404", resp.StatusCode)
	}

	// 6. Owner org lists backups and deletes the node cleanly.
	resp, raw = doLabReq(t, app, http.MethodGet, "/v1/s3/lab-backups?nodeId="+created.ID, "hanzo", false, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/s3/lab-backups: got %d (%s)", resp.StatusCode, string(raw))
	}
	var runs struct {
		Backups []struct {
			Verified bool   `json:"verified"`
			Status   string `json:"status"`
		} `json:"backups"`
	}
	_ = json.Unmarshal(raw, &runs)
	if len(runs.Backups) != 1 || !runs.Backups[0].Verified {
		t.Fatalf("expected 1 verified backup run, got %+v", runs.Backups)
	}

	resp, _ = doLabReq(t, app, http.MethodDelete, "/v1/s3/lab-nodes/"+created.ID, "hanzo", true, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /v1/s3/lab-nodes: got %d, want 200", resp.StatusCode)
	}
}
