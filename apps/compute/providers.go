// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// providers.go exposes native BYOC compute provider management directly on
// Cloud's per-org Postgres store (/v1/compute/providers), absorbing Visor's
// provider registry without ever persisting or returning plaintext cloud
// secrets (credentials ride KMS references only).
package compute

import (
	"cmp"
	"context"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// providerView is one org-scoped BYOC cloud provider record with secrets omitted.
type providerView struct {
	// Name is the org-unique provider identifier used to reference this account on pool and cluster calls.
	Name string `json:"name"`
	// DisplayName is the human-readable label for this provider account.
	DisplayName string `json:"displayName,omitempty"`
	// Category classifies the provider role (for example "Public Cloud" or "Private Cloud").
	Category string `json:"category,omitempty"`
	// Type names the cloud driver (for example "DigitalOcean", "AWS", "Azure", or "GCP").
	Type string `json:"type"`
	// Region is the default placement region configured on this provider account.
	Region string `json:"region,omitempty"`
	// State reports the provider's operational status ("active" or "disabled").
	State string `json:"state"`
	// ClusterID links this provider to an existing managed Kubernetes cluster when set.
	ClusterID string `json:"clusterId,omitempty"`
	// CostReadScope carries the cloud billing scope identifier used for BYOC spend attribution.
	CostReadScope string `json:"costReadScope,omitempty"`
	// CredentialsRef is the KMS secret path that holds this provider's credentials; secret values are never returned.
	CredentialsRef string `json:"credentialsRef,omitempty"`
	// CreatedTime is the RFC 3339 timestamp when this provider was registered.
	CreatedTime string `json:"createdTime,omitempty"`
}

// providerList is the org's registered BYOC compute providers.
type providerList struct {
	// Providers is every BYOC cloud provider registered under the caller's org.
	Providers []providerView `json:"providers"`
}

// providerUpsertReq registers or updates one BYOC cloud provider for the caller's org.
type providerUpsertReq struct {
	// Name is the org-unique identifier for this provider account. Required.
	Name string `json:"name"`
	// DisplayName is an optional human-readable label for this provider account.
	DisplayName string `json:"displayName,omitempty"`
	// Category classifies the provider role (defaults to "Public Cloud").
	Category string `json:"category,omitempty"`
	// Type names the cloud driver ("DigitalOcean", "AWS", "Azure", "GCP"). Required.
	Type string `json:"type"`
	// Region is the default placement region for resources launched under this provider.
	Region string `json:"region,omitempty"`
	// State sets the provider's operational state (defaults to "active").
	State string `json:"state,omitempty"`
	// ClusterID optionally binds this provider to a managed Kubernetes cluster UUID.
	ClusterID string `json:"clusterId,omitempty"`
	// CostReadScope optionally supplies the cloud billing scope for BYOC spend collection.
	CostReadScope string `json:"costReadScope,omitempty"`
	// CredentialsRef is the KMS secret path holding the provider's credentials (never a raw API token).
	CredentialsRef string `json:"credentialsRef,omitempty"`
}

// providerRef addresses one org-scoped BYOC compute provider by name.
type providerRef struct {
	// Name is the org-unique provider identifier from the URL path.
	Name string `json:"name"`
}

func toProviderView(r providerRecord) providerView {
	return providerView{
		Name:           r.Name,
		DisplayName:    cmp.Or(r.DisplayName, r.Name),
		Category:       r.Category,
		Type:           r.Type,
		Region:         r.Region,
		State:          cmp.Or(r.State, "active"),
		ClusterID:      r.ClusterID,
		CostReadScope:  r.CostReadScope,
		CredentialsRef: r.CredentialsRef,
		CreatedTime:    r.CreatedTime,
	}
}

func (o ops) computeStoreFor(org string) (*computeStore, error) {
	if o.State.store == nil {
		return nil, zip.Errorf(503, "compute store not mounted")
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return o.State.store.For(ns)
}

// listProviders returns every BYOC cloud provider registered under the caller's
// org in Cloud's native Postgres compute store. Secret material is never returned.
func (o ops) listProviders(ctx context.Context, _ *cloud.Unit) (*providerList, error) {
	_, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.computeStoreFor(org)
	if err != nil {
		return nil, err
	}
	rows, err := st.listProviders(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]providerView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toProviderView(r))
	}
	return &providerList{Providers: out}, nil
}

// upsertProvider registers or updates a BYOC cloud provider for the caller's org
// in Cloud's native Postgres compute store. Admin-gated because provider rows
// authorize infrastructure provisioning.
func (o ops) upsertProvider(ctx context.Context, in *providerUpsertReq) (*providerView, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireClusterAdmin(c); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	typ := strings.TrimSpace(in.Type)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	if typ == "" {
		return nil, zip.ErrBadRequest("type is required")
	}
	st, err := o.computeStoreFor(org)
	if err != nil {
		return nil, err
	}
	rec := providerRecord{
		Owner:          org,
		Name:           name,
		Project:        project(c),
		DisplayName:    cmp.Or(strings.TrimSpace(in.DisplayName), name),
		Category:       cmp.Or(strings.TrimSpace(in.Category), "Public Cloud"),
		Type:           typ,
		Region:         strings.TrimSpace(in.Region),
		State:          cmp.Or(strings.TrimSpace(in.State), "active"),
		ClusterID:      strings.TrimSpace(in.ClusterID),
		CostReadScope:  strings.TrimSpace(in.CostReadScope),
		CredentialsRef: strings.TrimSpace(in.CredentialsRef),
		CreatedTime:    nowRFC3339(),
	}
	if err := st.upsertProvider(ctx, rec); err != nil {
		return nil, err
	}
	cloud.Created(ctx)
	v := toProviderView(rec)
	return &v, nil
}

// deleteProvider removes a BYOC cloud provider from the caller's org in Cloud's
// native Postgres compute store. Admin-gated. Answers 204.
func (o ops) deleteProvider(ctx context.Context, in *providerRef) (*cloud.Unit, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireClusterAdmin(c); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("provider name required")
	}
	st, err := o.computeStoreFor(org)
	if err != nil {
		return nil, err
	}
	if _, err := st.deleteProvider(ctx, org, name); err != nil {
		return nil, err
	}
	return nil, nil
}
