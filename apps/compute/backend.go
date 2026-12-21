// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// backend.go defines the single computeBackend boundary used by every handler
// in apps/compute (compute.go, bots.go, k8s.go, computer.go, board.go).
//
// By default (COMPUTE_BACKEND=native, or whenever COMPUTE_URL/VISOR_URL are
// unset), apps/compute runs 100% natively in-process backed by Cloud's per-org
// Postgres store (store.go) and native DigitalOcean/DOKS driver (driver_do.go).
//
// During zero-downtime cutover off deploy/visor, setting COMPUTE_BACKEND=visor
// (or keeping an explicit COMPUTE_URL/VISOR_URL without COMPUTE_BACKEND=native)
// selects legacyVisorBackend (legacy_visor.go) as an explicit rollback switch.
package compute

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// upstream carries status, content type, and raw bytes for passthrough actions
// (computer.go).
type upstream struct {
	status      int
	contentType string
	body        []byte
}

// launchOutcome is the result of launching or quoting (dryRun) a machine.
type launchOutcome struct {
	Quote   any
	Machine visorMachine
}

// computeBackend is the ONE compute execution surface every handler calls.
type computeBackend interface {
	Mode() string
	Target() string

	ListMachines(ctx context.Context, c *zip.Ctx, org string) ([]visorMachine, error)
	GetMachine(ctx context.Context, c *zip.Ctx, org, name string) (visorMachine, bool, error)
	LaunchMachine(ctx context.Context, c *zip.Ctx, org string, req launchReq) (launchOutcome, error)
	DeleteMachine(ctx context.Context, c *zip.Ctx, org, name string) error

	ListRegions(ctx context.Context, c *zip.Ctx) (catalogList, error)
	ListSizes(ctx context.Context, c *zip.Ctx) (catalogList, error)

	ListNodePools(ctx context.Context, c *zip.Ctx, org string) ([]visorNodePool, error)
	CreateNodePool(ctx context.Context, c *zip.Ctx, org string, in *poolCreate) (visorNodePool, error)
	ScaleNodePool(ctx context.Context, c *zip.Ctx, org string, in *poolScale) (visorNodePool, error)
	DeleteNodePool(ctx context.Context, c *zip.Ctx, org string, in *poolRef) error

	ListK8sClusters(ctx context.Context, c *zip.Ctx, org string) ([]visorKubernetesCluster, error)
	GetK8sCluster(ctx context.Context, c *zip.Ctx, org, id string) (visorKubernetesClusterDetail, bool, error)
	CreateK8sCluster(ctx context.Context, c *zip.Ctx, org string, req createClusterReq) (visorKubernetesCluster, error)
	DeleteK8sCluster(ctx context.Context, c *zip.Ctx, org, id string) error
	ListK8sNodes(ctx context.Context, c *zip.Ctx, org string) ([]visorMachine, bool, error)

	ListAgents(ctx context.Context, c *zip.Ctx, org string) ([]agentBinding, error)
	BindAgent(ctx context.Context, c *zip.Ctx, org, machineID, agentName, botVersion string) (agentBinding, error)
	GetAgent(ctx context.Context, c *zip.Ctx, org, machineID string) (agentBinding, bool, error)
	UnbindAgent(ctx context.Context, c *zip.Ctx, org, machineID string) error

	ComputerAction(ctx context.Context, c *zip.Ctx, org, machineID string, payload any, extra map[string]string) (*upstream, error)
}

// resolveBackendMode selects "native" (default) or "visor" (explicit cutover
// fallback). COMPUTE_BACKEND=native forces native mode even if legacy
// COMPUTE_URL/VISOR_URL env vars still exist during cutover.
func resolveBackendMode() (mode, legacyURL string) {
	explicit := strings.ToLower(strings.TrimSpace(env.Or("COMPUTE_BACKEND", "")))
	legacyURL = strings.TrimRight(cmp.Or(env.Or("COMPUTE_URL", ""), env.Or("VISOR_URL", "")), "/")
	switch explicit {
	case "native":
		return "native", ""
	case "visor":
		return "visor", cmp.Or(legacyURL, defaultLegacyVisorBase)
	}
	if legacyURL != "" {
		return "visor", legacyURL
	}
	return "native", ""
}

func newComputeBackend(stores *cloud.OrgStore[*computeStore], drv cloudDriver) computeBackend {
	mode, legacyURL := resolveBackendMode()
	if mode == "visor" {
		return newLegacyVisorBackend(legacyURL)
	}
	if drv == nil {
		drv = newDODriver()
	}
	return &nativeBackend{stores: stores, driver: drv}
}

// nativeBackend runs compute directly in Cloud Postgres + native provider driver.
type nativeBackend struct {
	stores *cloud.OrgStore[*computeStore]
	driver cloudDriver
}

func (n *nativeBackend) Mode() string   { return "native" }
func (n *nativeBackend) Target() string { return "cloud-postgres" }

func (n *nativeBackend) storeFor(org string) (*computeStore, error) {
	if n.stores == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "compute store unavailable")
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return n.stores.For(ns)
}

func (n *nativeBackend) ListMachines(ctx context.Context, _ *zip.Ctx, org string) ([]visorMachine, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	registry, err := st.listMachines(ctx, org)
	if err != nil {
		return nil, err
	}
	if n.driver == nil || !n.driver.Configured() {
		return registry, nil
	}
	live, err := n.driver.ListOrgMachines(ctx, org)
	if err != nil {
		return registry, nil
	}
	out := make([]visorMachine, 0, len(registry)+len(live))
	seen := make(map[string]struct{}, 2*(len(registry)+len(live)))
	for _, m := range registry {
		out = append(out, m)
		if m.Id != "" {
			seen["id:"+m.Id] = struct{}{}
		}
		if m.Name != "" {
			seen["name:"+m.Name] = struct{}{}
		}
	}
	for _, m := range live {
		if m.Id != "" {
			if _, ok := seen["id:"+m.Id]; ok {
				continue
			}
		}
		if m.Name != "" {
			if _, ok := seen["name:"+m.Name]; ok {
				continue
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (n *nativeBackend) GetMachine(ctx context.Context, _ *zip.Ctx, org, name string) (visorMachine, bool, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return visorMachine{}, false, err
	}
	m, ok, err := st.getMachine(ctx, org, name)
	if err != nil {
		return visorMachine{}, false, err
	}
	if ok {
		return m, true, nil
	}
	if n.driver != nil && n.driver.Configured() {
		live, err := n.driver.ListOrgMachines(ctx, org)
		if err == nil {
			for _, lm := range live {
				if lm.Name == name || lm.Id == name {
					return lm, true, nil
				}
			}
		}
	}
	return visorMachine{}, false, nil
}

func (n *nativeBackend) LaunchMachine(ctx context.Context, _ *zip.Ctx, org string, req launchReq) (launchOutcome, error) {
	size := cmp.Or(strings.TrimSpace(req.Size), strings.TrimSpace(req.InstanceType))
	region := cmp.Or(strings.TrimSpace(req.Region), "nyc3")

	if req.DryRun {
		quote, err := n.quoteSize(ctx, size, region)
		if err != nil {
			return launchOutcome{}, err
		}
		return launchOutcome{Quote: quote}, nil
	}

	if n.driver == nil || !n.driver.Configured() {
		return launchOutcome{}, zip.Errorf(http.StatusServiceUnavailable,
			"compute: no cloud provider configured (set DIGITALOCEAN_TOKEN or register a BYOC provider)")
	}
	m, err := n.driver.LaunchMachine(ctx, org, req)
	if err != nil {
		return launchOutcome{}, zip.Errorf(http.StatusBadGateway, "compute: launch failed: %v", err)
	}
	st, err := n.storeFor(org)
	if err != nil {
		return launchOutcome{}, err
	}
	if err := st.upsertMachine(ctx, m); err != nil {
		return launchOutcome{}, err
	}
	return launchOutcome{Machine: m}, nil
}

func (n *nativeBackend) quoteSize(ctx context.Context, size, region string) (PriceQuote, error) {
	if n.driver == nil || !n.driver.Configured() {
		return PriceQuote{}, zip.Errorf(http.StatusServiceUnavailable,
			"compute: pricing catalog unavailable (no cloud provider configured)")
	}
	sizes, err := n.driver.ListSizes(ctx)
	if err != nil {
		return PriceQuote{}, zip.Errorf(http.StatusBadGateway, "compute: list sizes: %v", err)
	}
	for _, s := range sizes {
		if strings.EqualFold(s.Slug, size) {
			return PriceQuote{
				Size:         s.Slug,
				Region:       region,
				PriceHourly:  s.PriceHourly,
				PriceMonthly: s.PriceMonthly,
				Currency:     cmp.Or(s.Currency, "USD"),
			}, nil
		}
	}
	return PriceQuote{}, zip.ErrBadRequest(fmt.Sprintf("unknown compute size %q", size))
}

func (n *nativeBackend) DeleteMachine(ctx context.Context, _ *zip.Ctx, org, name string) error {
	if n.driver != nil && n.driver.Configured() {
		if err := n.driver.DeleteOrgMachine(ctx, org, name); err != nil {
			return zip.Errorf(http.StatusBadGateway, "compute: delete droplet: %v", err)
		}
	}
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	_, err = st.deleteMachine(ctx, org, name)
	return err
}

func (n *nativeBackend) ListRegions(ctx context.Context, _ *zip.Ctx) (catalogList, error) {
	if n.driver == nil || !n.driver.Configured() {
		return catalogList("[]"), nil
	}
	regions, err := n.driver.ListRegions(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "compute: list regions: %v", err)
	}
	if regions == nil {
		regions = []CatalogRegion{}
	}
	b, err := json.Marshal(regions)
	if err != nil {
		return nil, err
	}
	return catalogList(b), nil
}

func (n *nativeBackend) ListSizes(ctx context.Context, _ *zip.Ctx) (catalogList, error) {
	if n.driver == nil || !n.driver.Configured() {
		return catalogList("[]"), nil
	}
	sizes, err := n.driver.ListSizes(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "compute: list sizes: %v", err)
	}
	if sizes == nil {
		sizes = []CatalogSize{}
	}
	b, err := json.Marshal(sizes)
	if err != nil {
		return nil, err
	}
	return catalogList(b), nil
}

func (n *nativeBackend) ListNodePools(ctx context.Context, _ *zip.Ctx, org string) ([]visorNodePool, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	rows, err := st.listNodePools(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]visorNodePool, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.visorNodePool)
	}
	return out, nil
}

func (n *nativeBackend) CreateNodePool(ctx context.Context, _ *zip.Ctx, org string, in *poolCreate) (visorNodePool, error) {
	clusterID := strings.TrimSpace(in.ClusterID)
	provider := strings.TrimSpace(in.Provider)
	var created visorNodePool
	if n.driver != nil && n.driver.Configured() && strings.EqualFold(provider, "digitalocean") {
		var err error
		created, err = n.driver.CreateNodePool(ctx, org, clusterID, in)
		if err != nil {
			return visorNodePool{}, zip.Errorf(http.StatusBadGateway, "compute: create node pool: %v", err)
		}
	} else {
		name := cmp.Or(strings.TrimSpace(in.Name), "pool")
		created = visorNodePool{
			Name:        name,
			CreatedTime: nowRFC3339(),
			ClusterID:   clusterID,
			PoolID:      name,
			Size:        strings.TrimSpace(in.Size),
			Count:       in.Count,
			MinNodes:    in.MinNodes,
			MaxNodes:    in.MaxNodes,
			AutoScale:   in.AutoScale,
			State:       "running",
		}
	}
	st, err := n.storeFor(org)
	if err != nil {
		return visorNodePool{}, err
	}
	if err := st.upsertNodePool(ctx, storedNodePool{Owner: org, Provider: provider, visorNodePool: created}); err != nil {
		return visorNodePool{}, err
	}
	return created, nil
}

func (n *nativeBackend) ScaleNodePool(ctx context.Context, _ *zip.Ctx, org string, in *poolScale) (visorNodePool, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return visorNodePool{}, err
	}
	poolKey := strings.TrimSpace(in.PoolID)
	row, ok, err := st.getNodePool(ctx, org, poolKey)
	if err != nil {
		return visorNodePool{}, err
	}
	if !ok {
		return visorNodePool{}, zip.ErrNotFound("node pool not found")
	}
	clusterID := cmp.Or(row.ClusterID, strings.TrimSpace(in.ClusterID))
	provider := cmp.Or(row.Provider, strings.TrimSpace(in.Provider))
	if n.driver != nil && n.driver.Configured() && strings.EqualFold(provider, "digitalocean") && clusterID != "" {
		scaled, err := n.driver.ScaleNodePool(ctx, org, clusterID, cmp.Or(row.PoolID, row.Name), in.Count)
		if err != nil {
			return visorNodePool{}, zip.Errorf(http.StatusBadGateway, "compute: scale node pool: %v", err)
		}
		row.Count = scaled.Count
		row.State = cmp.Or(scaled.State, row.State)
	} else {
		row.Count = in.Count
	}
	if err := st.upsertNodePool(ctx, row); err != nil {
		return visorNodePool{}, err
	}
	return row.visorNodePool, nil
}

func (n *nativeBackend) DeleteNodePool(ctx context.Context, _ *zip.Ctx, org string, in *poolRef) error {
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	poolKey := strings.TrimSpace(in.PoolID)
	row, ok, err := st.getNodePool(ctx, org, poolKey)
	if err != nil {
		return err
	}
	if ok && n.driver != nil && n.driver.Configured() && strings.EqualFold(cmp.Or(row.Provider, in.Provider), "digitalocean") {
		if err := n.driver.DeleteNodePool(ctx, org, cmp.Or(row.ClusterID, in.ClusterID), cmp.Or(row.PoolID, row.Name)); err != nil {
			return zip.Errorf(http.StatusBadGateway, "compute: delete node pool: %v", err)
		}
	}
	_, err = st.deleteNodePool(ctx, org, poolKey)
	return err
}

func (n *nativeBackend) ListK8sClusters(ctx context.Context, _ *zip.Ctx, org string) ([]visorKubernetesCluster, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	stored, err := st.listClusters(ctx, org)
	if err != nil {
		return nil, err
	}
	if n.driver == nil || !n.driver.Configured() {
		return stored, nil
	}
	live, err := n.driver.ListClusters(ctx, org)
	if err != nil {
		return stored, err
	}
	out := make([]visorKubernetesCluster, 0, len(stored)+len(live))
	seen := make(map[string]struct{}, len(stored)+len(live))
	for _, c := range live {
		out = append(out, c)
		seen[c.ID] = struct{}{}
	}
	for _, c := range stored {
		if _, ok := seen[c.ID]; ok {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (n *nativeBackend) GetK8sCluster(ctx context.Context, _ *zip.Ctx, org, id string) (visorKubernetesClusterDetail, bool, error) {
	if n.driver != nil && n.driver.Configured() {
		d, ok, err := n.driver.GetClusterDetail(ctx, org, id)
		if err != nil {
			return visorKubernetesClusterDetail{}, false, zip.Errorf(http.StatusBadGateway, "compute: get cluster: %v", err)
		}
		if ok {
			return d, true, nil
		}
	}
	st, err := n.storeFor(org)
	if err != nil {
		return visorKubernetesClusterDetail{}, false, err
	}
	kc, ok, err := st.getCluster(ctx, org, id)
	if err != nil || !ok {
		return visorKubernetesClusterDetail{}, ok, err
	}
	pools, _ := st.listNodePools(ctx, org)
	detail := visorKubernetesClusterDetail{visorKubernetesCluster: kc}
	for _, p := range pools {
		if p.ClusterID == kc.ID || p.ClusterID == kc.Name {
			detail.NodePools = append(detail.NodePools, visorK8sNodePool{
				ID:        cmp.Or(p.PoolID, p.Name),
				Name:      p.Name,
				Size:      p.Size,
				Count:     p.Count,
				MinNodes:  p.MinNodes,
				MaxNodes:  p.MaxNodes,
				AutoScale: p.AutoScale,
			})
		}
	}
	return detail, true, nil
}

func (n *nativeBackend) CreateK8sCluster(ctx context.Context, _ *zip.Ctx, org string, req createClusterReq) (visorKubernetesCluster, error) {
	if n.driver == nil || !n.driver.Configured() {
		return visorKubernetesCluster{}, zip.Errorf(http.StatusServiceUnavailable,
			"compute: no cloud provider configured for managed Kubernetes provisioning")
	}
	kc, err := n.driver.CreateCluster(ctx, org, req)
	if err != nil {
		return visorKubernetesCluster{}, zip.Errorf(http.StatusBadGateway, "compute: create cluster: %v", err)
	}
	st, err := n.storeFor(org)
	if err != nil {
		return visorKubernetesCluster{}, err
	}
	if err := st.upsertCluster(ctx, org, "digitalocean", req.Version, kc); err != nil {
		return visorKubernetesCluster{}, err
	}
	return kc, nil
}

func (n *nativeBackend) DeleteK8sCluster(ctx context.Context, _ *zip.Ctx, org, id string) error {
	if n.driver != nil && n.driver.Configured() {
		if err := n.driver.DeleteCluster(ctx, org, id); err != nil {
			return zip.Errorf(http.StatusBadGateway, "compute: delete cluster: %v", err)
		}
	}
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	_, err = st.deleteCluster(ctx, org, id)
	return err
}

func (n *nativeBackend) ListK8sNodes(ctx context.Context, _ *zip.Ctx, org string) ([]visorMachine, bool, error) {
	if n.driver == nil || !n.driver.Configured() {
		return []visorMachine{}, true, nil
	}
	nodes, err := n.driver.ListClusterNodes(ctx, org)
	if err != nil {
		return nil, false, zip.Errorf(http.StatusBadGateway, "compute: list k8s nodes: %v", err)
	}
	if nodes == nil {
		nodes = []visorMachine{}
	}
	return nodes, true, nil
}

func (n *nativeBackend) ListAgents(ctx context.Context, _ *zip.Ctx, org string) ([]agentBinding, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	list, err := st.listAgentBindings(ctx, org)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []agentBinding{}
	}
	return list, nil
}

func (n *nativeBackend) BindAgent(ctx context.Context, c *zip.Ctx, org, machineID, agentName, botVersion string) (agentBinding, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return agentBinding{}, err
	}
	provider := ""
	publicIP := ""
	if m, ok, err := n.GetMachine(ctx, c, org, machineID); err == nil && ok {
		provider = m.Provider
		publicIP = m.PublicIp
	}
	return st.upsertAgentBinding(ctx, agentBinding{
		Owner:      org,
		Name:       machineID,
		MachineId:  org + "/" + machineID,
		Org:        org,
		AgentName:  strings.TrimSpace(agentName),
		Provider:   provider,
		PublicIp:   publicIP,
		BotVersion: strings.TrimSpace(botVersion),
		Status:     "Pending",
		Message:    "agent bound in cloud compute store",
	})
}

func (n *nativeBackend) GetAgent(ctx context.Context, _ *zip.Ctx, org, machineID string) (agentBinding, bool, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return agentBinding{}, false, err
	}
	return st.getAgentBinding(ctx, org, machineID)
}

func (n *nativeBackend) UnbindAgent(ctx context.Context, _ *zip.Ctx, org, machineID string) error {
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	return st.deleteAgentBinding(ctx, org, machineID)
}

func (n *nativeBackend) ComputerAction(_ context.Context, _ *zip.Ctx, _, _ string, _ any, _ map[string]string) (*upstream, error) {
	return nil, zip.Errorf(http.StatusServiceUnavailable,
		"compute: machine computer relay requires a connected hanzod fabric tunnel; not yet attached for this machine")
}
