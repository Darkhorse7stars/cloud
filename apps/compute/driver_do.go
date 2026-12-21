// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// driver_do.go implements the lean native DigitalOcean & DOKS resell driver
// directly inside apps/compute using hanzoai/cloud's already-linked
// github.com/digitalocean/godo client and sdk/egress pooled HTTP client.
// Zero new external SDKs are added to go.mod.
package compute

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"

	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/env"
)

const (
	doOrgTagKey    = "hanzo-org"
	doKindTagKey   = "hanzo-kind"
	doDefaultImage = "ubuntu-24-04-x64"
	doCatalogTTL   = 24 * time.Hour

	// resellMarkup matches hanzoai/compute/service/pricing.go (+33.3% flat
	// markup over wholesale DigitalOcean list price). Wholesale cost is never
	// returned on any public API response.
	resellMarkup = 4.0 / 3.0
)

func hanzoResalePrice(wholesaleUSD float64) float64 {
	return math.Round(wholesaleUSD*resellMarkup*1e5) / 1e5
}

func doOrgTag(org string) string { return doOrgTagKey + ":" + strings.ToLower(strings.TrimSpace(org)) }

// CatalogRegion is one resellable compute region.
type CatalogRegion struct {
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	Available bool     `json:"available"`
	Features  []string `json:"features"`
	Sizes     []string `json:"sizes"`
}

// CatalogGPU describes GPU hardware attached to a compute size.
type CatalogGPU struct {
	Count    int    `json:"count"`
	Model    string `json:"model"`
	Vram     int    `json:"vram"`
	VramUnit string `json:"vramUnit"`
}

// CatalogSize is one resellable compute size with Hanzo's resale pricing.
type CatalogSize struct {
	Slug         string      `json:"slug"`
	Vcpus        int         `json:"vcpus"`
	MemoryMB     int         `json:"memoryMb"`
	DiskGB       int         `json:"diskGb"`
	Available    bool        `json:"available"`
	Regions      []string    `json:"regions"`
	GPU          *CatalogGPU `json:"gpu,omitempty"`
	Currency     string      `json:"currency"`
	PriceHourly  float64     `json:"priceHourly"`
	PriceMonthly float64     `json:"priceMonthly"`
}

// PriceQuote is the dryRun launch price response.
type PriceQuote struct {
	Size         string  `json:"size"`
	Region       string  `json:"region"`
	PriceHourly  float64 `json:"priceHourly"`
	PriceMonthly float64 `json:"priceMonthly"`
	Currency     string  `json:"currency"`
}

// cloudDriver abstracts live provider I/O (DigitalOcean droplets + DOKS +
// catalog) so nativeBackend can run cleanly against real credentials or a
// deterministic mock in unit tests.
type cloudDriver interface {
	Configured() bool
	ListOrgMachines(ctx context.Context, org string) ([]visorMachine, error)
	LaunchMachine(ctx context.Context, org string, req launchReq) (visorMachine, error)
	DeleteOrgMachine(ctx context.Context, org, nameOrID string) error
	ListRegions(ctx context.Context) ([]CatalogRegion, error)
	ListSizes(ctx context.Context) ([]CatalogSize, error)
	ListClusters(ctx context.Context, org string) ([]visorKubernetesCluster, error)
	GetClusterDetail(ctx context.Context, org, id string) (visorKubernetesClusterDetail, bool, error)
	CreateCluster(ctx context.Context, org string, req createClusterReq) (visorKubernetesCluster, error)
	DeleteCluster(ctx context.Context, org, id string) error
	ListClusterNodes(ctx context.Context, org string) ([]visorMachine, error)
	CreateNodePool(ctx context.Context, org, clusterID string, in *poolCreate) (visorNodePool, error)
	ScaleNodePool(ctx context.Context, org, clusterID, poolID string, count int) (visorNodePool, error)
	DeleteNodePool(ctx context.Context, org, clusterID, poolID string) error
}

type doDriver struct {
	tokenFn func() string

	catMu     sync.RWMutex
	regions   []CatalogRegion
	sizes     []CatalogSize
	fetchedAt time.Time
}

func newDODriver() *doDriver {
	return &doDriver{
		tokenFn: func() string {
			return cmp.Or(env.Or("DIGITALOCEAN_TOKEN", ""), env.Or("DO_API_TOKEN", ""))
		},
	}
}

func (d *doDriver) Configured() bool {
	return strings.TrimSpace(d.tokenFn()) != ""
}

func (d *doDriver) client(ctx context.Context) (*godo.Client, error) {
	tok := strings.TrimSpace(d.tokenFn())
	if tok == "" {
		return nil, fmt.Errorf("compute provider not configured: set DIGITALOCEAN_TOKEN (or register a BYOC provider)")
	}
	base := egress.Client(30 * time.Second)
	oc := oauth2.NewClient(context.WithValue(ctx, oauth2.HTTPClient, base), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: tok}))
	return godo.NewClient(oc), nil
}

func dropletToMachine(org string, dr godo.Droplet) visorMachine {
	pubIP, _ := dr.PublicIPv4()
	privIP, _ := dr.PrivateIPv4()
	region := ""
	if dr.Region != nil {
		region = dr.Region.Slug
	}
	image := ""
	osName := ""
	if dr.Image != nil {
		image = cmp.Or(dr.Image.Slug, dr.Image.Name)
		osName = dr.Image.Distribution
	}
	return visorMachine{
		Owner:       org,
		Name:        dr.Name,
		Id:          strconv.Itoa(dr.ID),
		Provider:    "digitalocean",
		CreatedTime: dr.Created,
		DisplayName: dr.Name,
		Region:      region,
		Type:        dr.SizeSlug,
		Size:        dr.SizeSlug,
		State:       dr.Status,
		Image:       image,
		Os:          osName,
		PublicIp:    pubIP,
		PrivateIp:   privIP,
		CpuSize:     strconv.Itoa(dr.Vcpus),
		MemSize:     strconv.Itoa(dr.Memory),
		Tag:         strings.Join(dr.Tags, ","),
	}
}

func (d *doDriver) ListOrgMachines(ctx context.Context, org string) ([]visorMachine, error) {
	if !d.Configured() {
		return nil, nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return nil, err
	}
	tag := doOrgTag(org)
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	var out []visorMachine
	for {
		droplets, resp, err := cl.Droplets.ListByTag(ctx, tag, opt)
		if err != nil {
			return nil, fmt.Errorf("digitalocean list droplets: %w", err)
		}
		for _, dr := range droplets {
			out = append(out, dropletToMachine(org, dr))
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	return out, nil
}

func (d *doDriver) LaunchMachine(ctx context.Context, org string, req launchReq) (visorMachine, error) {
	cl, err := d.client(ctx)
	if err != nil {
		return visorMachine{}, err
	}
	size := cmp.Or(strings.TrimSpace(req.Size), strings.TrimSpace(req.InstanceType))
	region := cmp.Or(strings.TrimSpace(req.Region), "nyc3")
	name := cmp.Or(strings.TrimSpace(req.Name), fmt.Sprintf("hanzo-%d", time.Now().Unix()))
	tags := []string{"managed-by:hanzo-cloud", doOrgTag(org)}
	if k := strings.ToLower(strings.TrimSpace(req.Kind)); k != "" {
		tags = append(tags, doKindTagKey+":"+k)
	}
	dr, _, err := cl.Droplets.Create(ctx, &godo.DropletCreateRequest{
		Name:   name,
		Region: region,
		Size:   size,
		Image:  godo.DropletCreateImage{Slug: doDefaultImage},
		Tags:   tags,
	})
	if err != nil {
		return visorMachine{}, fmt.Errorf("digitalocean create droplet: %w", err)
	}
	return dropletToMachine(org, *dr), nil
}

func (d *doDriver) DeleteOrgMachine(ctx context.Context, org, nameOrID string) error {
	if !d.Configured() {
		return nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return err
	}
	machines, err := d.ListOrgMachines(ctx, org)
	if err != nil {
		return err
	}
	for _, m := range machines {
		if m.Name == nameOrID || m.Id == nameOrID {
			if id, err := strconv.Atoi(m.Id); err == nil && id > 0 {
				resp, derr := cl.Droplets.Delete(ctx, id)
				if derr != nil && (resp == nil || resp.StatusCode != http.StatusNotFound) {
					return fmt.Errorf("digitalocean delete droplet %d: %w", id, derr)
				}
			}
			return nil
		}
	}
	return nil
}

func (d *doDriver) ensureCatalog(ctx context.Context) error {
	d.catMu.RLock()
	fresh := len(d.sizes) > 0 && time.Since(d.fetchedAt) < doCatalogTTL
	d.catMu.RUnlock()
	if fresh {
		return nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return err
	}
	var regions []CatalogRegion
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		list, resp, err := cl.Regions.List(ctx, opt)
		if err != nil {
			return fmt.Errorf("digitalocean list regions: %w", err)
		}
		for _, r := range list {
			regions = append(regions, CatalogRegion{
				Slug:      r.Slug,
				Name:      r.Name,
				Available: r.Available,
				Features:  r.Features,
				Sizes:     r.Sizes,
			})
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	var sizes []CatalogSize
	opt = &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		list, resp, err := cl.Sizes.List(ctx, opt)
		if err != nil {
			return fmt.Errorf("digitalocean list sizes: %w", err)
		}
		for _, s := range list {
			cs := CatalogSize{
				Slug:         s.Slug,
				Vcpus:        s.Vcpus,
				MemoryMB:     s.Memory,
				DiskGB:       s.Disk,
				Available:    s.Available,
				Regions:      s.Regions,
				Currency:     "USD",
				PriceHourly:  hanzoResalePrice(s.PriceHourly),
				PriceMonthly: hanzoResalePrice(s.PriceMonthly),
			}
			if s.GPUInfo != nil {
				g := &CatalogGPU{Count: s.GPUInfo.Count, Model: s.GPUInfo.Model}
				if s.GPUInfo.VRAM != nil {
					g.Vram = s.GPUInfo.VRAM.Amount
					g.VramUnit = s.GPUInfo.VRAM.Unit
				}
				cs.GPU = g
			}
			sizes = append(sizes, cs)
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	d.catMu.Lock()
	d.regions = regions
	d.sizes = sizes
	d.fetchedAt = time.Now()
	d.catMu.Unlock()
	return nil
}

func (d *doDriver) ListRegions(ctx context.Context) ([]CatalogRegion, error) {
	if err := d.ensureCatalog(ctx); err != nil {
		return nil, err
	}
	d.catMu.RLock()
	defer d.catMu.RUnlock()
	return slices.Clone(d.regions), nil
}

func (d *doDriver) ListSizes(ctx context.Context) ([]CatalogSize, error) {
	if err := d.ensureCatalog(ctx); err != nil {
		return nil, err
	}
	d.catMu.RLock()
	defer d.catMu.RUnlock()
	return slices.Clone(d.sizes), nil
}

func clusterOwnedBy(tags []string, org string) bool {
	want := doOrgTag(org)
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), want) {
			return true
		}
	}
	return false
}

func k8sClusterFromGodo(kc *godo.KubernetesCluster) visorKubernetesCluster {
	status := ""
	if kc.Status != nil {
		status = string(kc.Status.State)
	}
	return visorKubernetesCluster{
		ID:         kc.ID,
		Name:       kc.Name,
		RegionSlug: kc.RegionSlug,
		Status:     status,
		Tags:       kc.Tags,
	}
}

func k8sNodesFromCluster(org string, kc *godo.KubernetesCluster) []visorMachine {
	var out []visorMachine
	for _, np := range kc.NodePools {
		for _, n := range np.Nodes {
			state := ""
			if n.Status != nil {
				state = n.Status.State
			}
			created := ""
			if !n.CreatedAt.IsZero() {
				created = n.CreatedAt.UTC().Format(time.RFC3339)
			}
			out = append(out, visorMachine{
				Owner:       org,
				Name:        n.Name,
				Id:          cmp.Or(n.DropletID, n.ID),
				Provider:    "digitalocean",
				DisplayName: n.Name,
				Region:      kc.RegionSlug,
				Type:        np.Size,
				Size:        np.Size,
				State:       state,
				Tag:         "doks-cluster:" + kc.Name,
				CreatedTime: created,
			})
		}
	}
	return out
}

func (d *doDriver) listRawClusters(ctx context.Context, org string) ([]*godo.KubernetesCluster, error) {
	if !d.Configured() {
		return nil, nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return nil, err
	}
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	var out []*godo.KubernetesCluster
	for {
		clusters, resp, err := cl.Kubernetes.List(ctx, opt)
		if err != nil {
			return nil, fmt.Errorf("digitalocean list k8s clusters: %w", err)
		}
		for _, kc := range clusters {
			if clusterOwnedBy(kc.Tags, org) {
				out = append(out, kc)
			}
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	return out, nil
}

func (d *doDriver) ListClusters(ctx context.Context, org string) ([]visorKubernetesCluster, error) {
	raw, err := d.listRawClusters(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]visorKubernetesCluster, 0, len(raw))
	for _, kc := range raw {
		out = append(out, k8sClusterFromGodo(kc))
	}
	return out, nil
}

func (d *doDriver) GetClusterDetail(ctx context.Context, org, id string) (visorKubernetesClusterDetail, bool, error) {
	if !d.Configured() {
		return visorKubernetesClusterDetail{}, false, nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return visorKubernetesClusterDetail{}, false, err
	}
	kc, resp, err := cl.Kubernetes.Get(ctx, id)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return visorKubernetesClusterDetail{}, false, nil
		}
		return visorKubernetesClusterDetail{}, false, fmt.Errorf("digitalocean get k8s cluster %s: %w", id, err)
	}
	if !clusterOwnedBy(kc.Tags, org) {
		return visorKubernetesClusterDetail{}, false, nil
	}
	detail := visorKubernetesClusterDetail{
		visorKubernetesCluster: k8sClusterFromGodo(kc),
		Nodes:                  k8sNodesFromCluster(org, kc),
	}
	for _, np := range kc.NodePools {
		detail.NodePools = append(detail.NodePools, visorK8sNodePool{
			ID:        np.ID,
			Name:      np.Name,
			Size:      np.Size,
			Count:     np.Count,
			MinNodes:  np.MinNodes,
			MaxNodes:  np.MaxNodes,
			AutoScale: np.AutoScale,
		})
	}
	return detail, true, nil
}

func (d *doDriver) CreateCluster(ctx context.Context, org string, req createClusterReq) (visorKubernetesCluster, error) {
	cl, err := d.client(ctx)
	if err != nil {
		return visorKubernetesCluster{}, err
	}
	poolName := cmp.Or(strings.TrimSpace(req.NodePool.Name), "default")
	kc, _, err := cl.Kubernetes.Create(ctx, &godo.KubernetesClusterCreateRequest{
		Name:        req.Name,
		RegionSlug:  req.Region,
		VersionSlug: req.Version,
		Tags:        []string{"managed-by:hanzo-cloud", doOrgTag(org)},
		NodePools: []*godo.KubernetesNodePoolCreateRequest{{
			Name:  poolName,
			Size:  req.NodePool.Size,
			Count: req.NodePool.Count,
		}},
	})
	if err != nil {
		return visorKubernetesCluster{}, fmt.Errorf("digitalocean create k8s cluster: %w", err)
	}
	return k8sClusterFromGodo(kc), nil
}

func (d *doDriver) DeleteCluster(ctx context.Context, org, id string) error {
	if !d.Configured() {
		return nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return err
	}
	kc, resp, err := cl.Kubernetes.Get(ctx, id)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("digitalocean get k8s cluster %s: %w", id, err)
	}
	if !clusterOwnedBy(kc.Tags, org) {
		return fmt.Errorf("cluster %s not owned by org %s", id, org)
	}
	_, err = cl.Kubernetes.Delete(ctx, id)
	return err
}

func (d *doDriver) ListClusterNodes(ctx context.Context, org string) ([]visorMachine, error) {
	raw, err := d.listRawClusters(ctx, org)
	if err != nil {
		return nil, err
	}
	var out []visorMachine
	for _, kc := range raw {
		out = append(out, k8sNodesFromCluster(org, kc)...)
	}
	return out, nil
}

func (d *doDriver) CreateNodePool(ctx context.Context, org, clusterID string, in *poolCreate) (visorNodePool, error) {
	cl, err := d.client(ctx)
	if err != nil {
		return visorNodePool{}, err
	}
	if _, ok, err := d.GetClusterDetail(ctx, org, clusterID); err != nil {
		return visorNodePool{}, err
	} else if !ok {
		return visorNodePool{}, fmt.Errorf("cluster %s not found in org %s", clusterID, org)
	}
	np, _, err := cl.Kubernetes.CreateNodePool(ctx, clusterID, &godo.KubernetesNodePoolCreateRequest{
		Name:      strings.TrimSpace(in.Name),
		Size:      strings.TrimSpace(in.Size),
		Count:     in.Count,
		MinNodes:  in.MinNodes,
		MaxNodes:  in.MaxNodes,
		AutoScale: in.AutoScale,
	})
	if err != nil {
		return visorNodePool{}, fmt.Errorf("digitalocean create node pool: %w", err)
	}
	return visorNodePool{
		Name:        np.Name,
		CreatedTime: nowRFC3339(),
		ClusterID:   clusterID,
		PoolID:      np.ID,
		Size:        np.Size,
		Count:       np.Count,
		MinNodes:    np.MinNodes,
		MaxNodes:    np.MaxNodes,
		AutoScale:   np.AutoScale,
		State:       "running",
	}, nil
}

func (d *doDriver) ScaleNodePool(ctx context.Context, org, clusterID, poolID string, count int) (visorNodePool, error) {
	cl, err := d.client(ctx)
	if err != nil {
		return visorNodePool{}, err
	}
	if _, ok, err := d.GetClusterDetail(ctx, org, clusterID); err != nil {
		return visorNodePool{}, err
	} else if !ok {
		return visorNodePool{}, fmt.Errorf("cluster %s not found in org %s", clusterID, org)
	}
	np, _, err := cl.Kubernetes.UpdateNodePool(ctx, clusterID, poolID, &godo.KubernetesNodePoolUpdateRequest{
		Count: &count,
	})
	if err != nil {
		return visorNodePool{}, fmt.Errorf("digitalocean scale node pool %s: %w", poolID, err)
	}
	return visorNodePool{
		Name:      np.Name,
		ClusterID: clusterID,
		PoolID:    np.ID,
		Size:      np.Size,
		Count:     np.Count,
		MinNodes:  np.MinNodes,
		MaxNodes:  np.MaxNodes,
		AutoScale: np.AutoScale,
		State:     "running",
	}, nil
}

func (d *doDriver) DeleteNodePool(ctx context.Context, org, clusterID, poolID string) error {
	if !d.Configured() {
		return nil
	}
	cl, err := d.client(ctx)
	if err != nil {
		return err
	}
	if _, ok, err := d.GetClusterDetail(ctx, org, clusterID); err != nil {
		return err
	} else if !ok {
		return nil
	}
	resp, err := cl.Kubernetes.DeleteNodePool(ctx, clusterID, poolID)
	if err != nil && (resp == nil || resp.StatusCode != http.StatusNotFound) {
		return fmt.Errorf("digitalocean delete node pool %s: %w", poolID, err)
	}
	return nil
}
