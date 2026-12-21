// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type stubCloudDriver struct {
	mu       sync.Mutex
	regions  []CatalogRegion
	sizes    []CatalogSize
	machines map[string][]visorMachine
	clusters map[string][]visorKubernetesCluster
	nodes    map[string][]visorMachine
	deletedM []string
	deletedC []string
}

func (d *stubCloudDriver) Configured() bool { return true }

func (d *stubCloudDriver) ListOrgMachines(_ context.Context, org string) ([]visorMachine, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]visorMachine(nil), d.machines[org]...), nil
}

func (d *stubCloudDriver) LaunchMachine(_ context.Context, org string, req launchReq) (visorMachine, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := visorMachine{
		Owner:       org,
		Name:        req.Name,
		Id:          "do-" + req.Name,
		Provider:    "digitalocean",
		DisplayName: req.Name,
		Region:      req.Region,
		Size:        req.Size,
		Type:        req.Size,
		State:       "active",
		PublicIp:    "203.0.113.10",
		CpuSize:     "4",
		MemSize:     "8192",
	}
	if req.Kind != "" {
		m.Tag = "hanzo-org:" + org + ",hanzo-kind:" + req.Kind
	}
	d.machines[org] = append(d.machines[org], m)
	return m, nil
}

func (d *stubCloudDriver) DeleteOrgMachine(_ context.Context, org, nameOrID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deletedM = append(d.deletedM, org+"/"+nameOrID)
	list := d.machines[org]
	out := list[:0]
	for _, m := range list {
		if m.Name != nameOrID && m.Id != nameOrID {
			out = append(out, m)
		}
	}
	d.machines[org] = out
	return nil
}

func (d *stubCloudDriver) ListRegions(_ context.Context) ([]CatalogRegion, error) {
	return d.regions, nil
}

func (d *stubCloudDriver) ListSizes(_ context.Context) ([]CatalogSize, error) {
	return d.sizes, nil
}

func (d *stubCloudDriver) ListClusters(_ context.Context, org string) ([]visorKubernetesCluster, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]visorKubernetesCluster(nil), d.clusters[org]...), nil
}

func (d *stubCloudDriver) GetClusterDetail(_ context.Context, org, id string) (visorKubernetesClusterDetail, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, kc := range d.clusters[org] {
		if kc.ID == id || kc.Name == id {
			return visorKubernetesClusterDetail{
				visorKubernetesCluster: kc,
				NodePools:              []visorK8sNodePool{{ID: "pool-1", Name: "workers", Size: "s-4vcpu-8gb", Count: 2}},
				Nodes:                  append([]visorMachine(nil), d.nodes[org]...),
			}, true, nil
		}
	}
	return visorKubernetesClusterDetail{}, false, nil
}

func (d *stubCloudDriver) CreateCluster(_ context.Context, org string, req createClusterReq) (visorKubernetesCluster, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	kc := visorKubernetesCluster{
		ID:         "doks-" + req.Name,
		Name:       req.Name,
		RegionSlug: req.Region,
		Status:     "provisioning",
		Tags:       []string{"hanzo-org:" + org},
	}
	d.clusters[org] = append(d.clusters[org], kc)
	return kc, nil
}

func (d *stubCloudDriver) DeleteCluster(_ context.Context, org, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deletedC = append(d.deletedC, org+"/"+id)
	return nil
}

func (d *stubCloudDriver) ListClusterNodes(_ context.Context, org string) ([]visorMachine, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]visorMachine(nil), d.nodes[org]...), nil
}

func (d *stubCloudDriver) CreateNodePool(_ context.Context, _, clusterID string, in *poolCreate) (visorNodePool, error) {
	return visorNodePool{
		Name:      in.Name,
		ClusterID: clusterID,
		PoolID:    "dp-" + in.Name,
		Size:      in.Size,
		Count:     in.Count,
		MinNodes:  in.MinNodes,
		MaxNodes:  in.MaxNodes,
		AutoScale: in.AutoScale,
		State:     "running",
	}, nil
}

func (d *stubCloudDriver) ScaleNodePool(_ context.Context, _, clusterID, poolID string, count int) (visorNodePool, error) {
	return visorNodePool{
		Name:      poolID,
		ClusterID: clusterID,
		PoolID:    poolID,
		Count:     count,
		State:     "running",
	}, nil
}

func (d *stubCloudDriver) DeleteNodePool(_ context.Context, _, _, _ string) error { return nil }

func mountNative(t *testing.T, drv cloudDriver) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_BACKEND", "native")
	// Set a bogus VISOR_URL to prove COMPUTE_BACKEND=native ignores it completely.
	t.Setenv("VISOR_URL", "http://127.0.0.1:1")
	t.Setenv("COMPUTE_URL", "")
	t.Setenv("DIGITALOCEAN_TOKEN", "")
	t.Setenv("DO_API_TOKEN", "")

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      &nativeBackend{stores: stores, driver: drv},
			store:        stores,
			reservations: cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore),
		},
	}
	o := ops{s}
	g := app.Group("/v1/compute")
	g.Get("/machines", o.listMachines)
	g.Raw(http.MethodPost, "/machines", cloud.Handle(s, launchMachine))
	g.Get("/machines/:id", o.getMachine)
	g.Delete("/machines/:id", o.deleteMachine)
	g.Get("/regions", o.regions)
	g.Get("/sizes", o.sizes)
	g.Get("/providers", o.listProviders)
	g.Post("/providers", o.upsertProvider)
	g.Delete("/providers/:name", o.deleteProvider)
	g.Get("/clusters", o.listClusters)
	g.Post("/clusters/:clusterId/pools", o.createPool)
	g.Post("/clusters/:clusterId/pools/:poolId/scale", o.scalePool)
	g.Delete("/clusters/:clusterId/pools/:poolId", o.deletePool)
	g.Get("/k8s/clusters", o.listK8sClusters)
	g.Post("/k8s/clusters", o.createK8sCluster)
	g.Get("/k8s/clusters/:id", o.getK8sCluster)
	g.Delete("/k8s/clusters/:id", o.deleteK8sCluster)
	g.Get("/k8s/nodes", o.listK8sNodes)
	g.Get("/machines/agents", o.listAgents)
	g.Put("/machines/:id/agent", o.bindAgent)
	g.Get("/machines/:id/agent", o.getAgent)
	g.Delete("/machines/:id/agent", o.unbindAgent)
	g.Raw(http.MethodPost, "/machines/:id/:action", cloud.Handle(s, botAction))
	return app
}

func nativeReq(t *testing.T, app *zip.App, method, path, org string, admin bool, payload any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u-"+org)
		if admin {
			req.Header.Set("X-User-IsOrgAdmin", "true")
			req.Header.Set("X-User-Owner", org)
		}
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestResolveBackendModeDefaultsToNative(t *testing.T) {
	t.Setenv("COMPUTE_BACKEND", "")
	t.Setenv("COMPUTE_URL", "")
	t.Setenv("VISOR_URL", "")
	if mode, _ := resolveBackendMode(); mode != "native" {
		t.Fatalf("default mode = %q, want native", mode)
	}

	t.Setenv("VISOR_URL", "http://visor.zt:19000")
	if mode, url := resolveBackendMode(); mode != "visor" || url != "http://visor.zt:19000" {
		t.Fatalf("legacy env mode = (%q, %q), want (visor, http://visor.zt:19000)", mode, url)
	}

	t.Setenv("COMPUTE_BACKEND", "native")
	if mode, _ := resolveBackendMode(); mode != "native" {
		t.Fatalf("explicit COMPUTE_BACKEND=native mode = %q, want native", mode)
	}
}

func TestNativeComputeLifecycleAndTenantIsolation(t *testing.T) {
	drv := &stubCloudDriver{
		regions: []CatalogRegion{{Slug: "nyc3", Name: "New York 3", Available: true}},
		sizes: []CatalogSize{{
			Slug: "s-4vcpu-8gb", Vcpus: 4, MemoryMB: 8192, DiskGB: 160, Available: true,
			Currency: "USD", PriceHourly: hanzoResalePrice(0.06), PriceMonthly: hanzoResalePrice(40),
		}},
		machines: map[string][]visorMachine{},
		clusters: map[string][]visorKubernetesCluster{},
		nodes: map[string][]visorMachine{
			"acme": {{Owner: "acme", Name: "k8s-node-1", Id: "n-1", Provider: "digitalocean", Size: "s-4vcpu-8gb", Region: "nyc3", State: "running"}},
		},
	}
	app := mountNative(t, drv)

	// 1. Catalog reads (regions + sizes)
	if code, body := nativeReq(t, app, http.MethodGet, "/v1/compute/regions", "acme", false, nil); code != http.StatusOK || !bytes.Contains(body, []byte("nyc3")) {
		t.Fatalf("GET /regions = %d %s", code, body)
	}
	if code, body := nativeReq(t, app, http.MethodGet, "/v1/compute/sizes", "acme", false, nil); code != http.StatusOK || !bytes.Contains(body, []byte("s-4vcpu-8gb")) {
		t.Fatalf("GET /sizes = %d %s", code, body)
	}

	// 2. DryRun quote returns exact 4/3 resale price without provisioning.
	code, body := nativeReq(t, app, http.MethodPost, "/v1/compute/machines", "acme", false, map[string]any{
		"name": "web-1", "size": "s-4vcpu-8gb", "region": "nyc3", "dryRun": true,
	})
	if code != http.StatusOK {
		t.Fatalf("dryRun launch = %d %s, want 200", code, body)
	}
	var quote PriceQuote
	if err := json.Unmarshal(body, &quote); err != nil || quote.PriceHourly != 0.08 {
		t.Fatalf("dryRun quote = %+v (err=%v), want priceHourly=0.08", quote, err)
	}

	// 3. Real launch persists to native Postgres store + returns 201 machineView.
	code, body = nativeReq(t, app, http.MethodPost, "/v1/compute/machines", "acme", false, map[string]any{
		"name": "web-1", "size": "s-4vcpu-8gb", "region": "nyc3",
	})
	if code != http.StatusCreated {
		t.Fatalf("real launch = %d %s, want 201", code, body)
	}

	// 4. Bind agent -> GET /machines/web-1 surfaces binding; beta org sees 404 (strict isolation).
	if code, body = nativeReq(t, app, http.MethodPut, "/v1/compute/machines/web-1/agent", "acme", false, map[string]any{
		"agentName": "ops-bot", "botVersion": "1.2.0",
	}); code != http.StatusOK {
		t.Fatalf("bind agent = %d %s", code, body)
	}
	if code, body = nativeReq(t, app, http.MethodGet, "/v1/compute/machines/web-1", "acme", false, nil); code != http.StatusOK || !bytes.Contains(body, []byte("ops-bot")) {
		t.Fatalf("get machine with binding = %d %s", code, body)
	}
	if code, _ = nativeReq(t, app, http.MethodGet, "/v1/compute/machines/web-1", "beta", false, nil); code != http.StatusNotFound {
		t.Fatalf("cross-tenant get machine = %d, want 404", code)
	}

	// 5. List machines unions Postgres machine + DOKS node; beta sees 0.
	if code, body = nativeReq(t, app, http.MethodGet, "/v1/compute/machines", "acme", false, nil); code != http.StatusOK {
		t.Fatalf("list machines = %d %s", code, body)
	}
	var ml machineList
	_ = json.Unmarshal(body, &ml)
	if len(ml.Machines) != 2 {
		t.Fatalf("acme machines = %d (%+v), want 2 (web-1 + k8s-node-1)", len(ml.Machines), ml.Machines)
	}
	if code, body = nativeReq(t, app, http.MethodGet, "/v1/compute/machines", "beta", false, nil); code != http.StatusOK {
		t.Fatalf("beta list machines = %d %s", code, body)
	}
	var betaML machineList
	_ = json.Unmarshal(body, &betaML)
	if len(betaML.Machines) != 0 {
		t.Fatalf("beta machines = %d, want 0 (tenant isolation)", len(betaML.Machines))
	}

	// 6. Native providers CRUD (admin-gated, KMS ref only).
	if code, _ = nativeReq(t, app, http.MethodPost, "/v1/compute/providers", "acme", false, map[string]any{
		"name": "do-byoc", "type": "DigitalOcean",
	}); code != http.StatusForbidden {
		t.Fatalf("non-admin provider create = %d, want 403", code)
	}
	if code, body = nativeReq(t, app, http.MethodPost, "/v1/compute/providers", "acme", true, map[string]any{
		"name": "do-byoc", "type": "DigitalOcean", "region": "nyc3", "credentialsRef": "kms://acme/compute/do-byoc",
	}); code != http.StatusCreated {
		t.Fatalf("admin provider create = %d %s, want 201", code, body)
	}
	if code, body = nativeReq(t, app, http.MethodGet, "/v1/compute/providers", "acme", false, nil); code != http.StatusOK || !bytes.Contains(body, []byte("kms://acme/compute/do-byoc")) {
		t.Fatalf("list providers = %d %s", code, body)
	}
	if code, _ = nativeReq(t, app, http.MethodDelete, "/v1/compute/providers/do-byoc", "acme", true, nil); code != http.StatusNoContent {
		t.Fatalf("delete provider = %d, want 204", code)
	}

	// 7. Native K8s clusters + node pools + scale + delete.
	if code, body = nativeReq(t, app, http.MethodPost, "/v1/compute/k8s/clusters", "acme", true, map[string]any{
		"name": "prod", "region": "nyc3", "nodePool": map[string]any{"name": "workers", "size": "s-4vcpu-8gb", "count": 2},
	}); code != http.StatusCreated {
		t.Fatalf("create k8s cluster = %d %s", code, body)
	}
	if code, body = nativeReq(t, app, http.MethodPost, "/v1/compute/clusters/doks-prod/pools", "acme", true, map[string]any{
		"provider": "digitalocean", "name": "gpu", "size": "gpu-h100x1-80gb", "count": 1,
	}); code != http.StatusCreated {
		t.Fatalf("create pool = %d %s", code, body)
	}
	if code, body = nativeReq(t, app, http.MethodPost, "/v1/compute/clusters/doks-prod/pools/gpu/scale", "acme", true, map[string]any{
		"provider": "digitalocean", "count": 3,
	}); code != http.StatusOK || !bytes.Contains(body, []byte(`"count":3`)) {
		t.Fatalf("scale pool = %d %s", code, body)
	}
	if code, _ = nativeReq(t, app, http.MethodDelete, "/v1/compute/clusters/doks-prod/pools/gpu", "acme", true, nil); code != http.StatusNoContent {
		t.Fatalf("delete pool = %d, want 204", code)
	}

	// 8. Delete machine unbinds agent and removes machine.
	if code, _ = nativeReq(t, app, http.MethodDelete, "/v1/compute/machines/web-1", "acme", false, nil); code != http.StatusNoContent {
		t.Fatalf("delete machine = %d, want 204", code)
	}
	if code, _ = nativeReq(t, app, http.MethodGet, "/v1/compute/machines/web-1/agent", "acme", false, nil); code != http.StatusNotFound {
		t.Fatalf("agent after machine delete = %d, want 404", code)
	}
}

func TestNativeModeWithoutCloudTokenFailsHonest(t *testing.T) {
	app := mountNative(t, newDODriver())
	if code, body := nativeReq(t, app, http.MethodGet, "/v1/compute/machines", "acme", false, nil); code != http.StatusOK {
		t.Fatalf("GET /machines without cloud token = %d %s, want 200", code, body)
	}
	if code, body := nativeReq(t, app, http.MethodPost, "/v1/compute/machines", "acme", false, map[string]any{
		"name": "m1", "size": "s-2vcpu-4gb", "region": "nyc3",
	}); code != http.StatusServiceUnavailable {
		t.Fatalf("POST /machines without cloud token = %d %s, want 503", code, body)
	}
}
