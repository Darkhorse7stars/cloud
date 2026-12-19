// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"net/http"
	"strings"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// Ownership and dispatch ops for linked devices, published on the internal plane.
//
// The Hanzo Link relay and /v1/dev session router (apps/dev) run in the sandbox
// binary, and the registry lives in this app's per-org store, so both questions
// cross a process boundary — which is what the plane is.

// exposeOwns publishes the internal plane ops for apps/dev. Use calls it.
func exposeOwns() {
	cloud.Plane().Post("/devices/owns",
		owns,
		zip.WithOperationID(client.DevicesOwns),
		zip.WithSummary("Whether a person owns a linked device"))
	cloud.Plane().Post("/devices/hosts",
		hostsRPC,
		zip.WithOperationID(client.DevicesHosts),
		zip.WithSummary("Which live devices of the org answer to a host name or belong to a person"))
	cloud.Plane().Post("/devices/dispatch",
		dispatchRPC,
		zip.WithOperationID(client.DevicesDispatch),
		zip.WithSummary("Resolve and lease a linked desktop login for a /v1/dev session"))
	cloud.Plane().Post("/devices/release",
		releaseRPC,
		zip.WithOperationID(client.DevicesRelease),
		zip.WithSummary("Release a lease taken by DevicesDispatch"))
}

// owns answers for the caller's org: the subject owns id and it is not revoked.
// When owned, PublicKey carries the device's registered Ed25519 public key.
// A fault reaching the registry is an error (503), never a "not owned".
func owns(ctx context.Context, in *client.SourceOwnsIn) (*client.SourceOwned, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrUnauthorized("owns: no org on the call")
	}
	id, subject := strings.TrimSpace(in.ID), strings.TrimSpace(in.Subject)
	if id == "" || subject == "" {
		return nil, zip.ErrBadRequest("owns: id and subject are required")
	}
	pub, err := OwnedKey(ctx, org, subject, id)
	if err != nil && !notOwned(err) {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "owns: %v", err)
	}
	if err != nil {
		return &client.SourceOwned{Owned: false}, nil
	}
	return &client.SourceOwned{Owned: true, PublicKey: pub}, nil
}

// hostsRPC answers, for the caller's org, which active devices answer to a host
// name (the string a worker queues its work under) or belong to a subject; either
// narrows, and neither is a refusal. Each carries its owner, whether it is the
// org's fleet, and whether its owner opted in to teammates running work on it. It is
// the registry's half of one decision: whoever puts work on a machine's queue, or
// serves one, asks here who the machine belongs to, and decides there. A device of
// another org is never in the answer, and a fault reaching the registry is an error
// (503), never an empty list a caller could read as "no such host".
func hostsRPC(ctx context.Context, in *client.HostIn) (*client.HostDevices, error) {
	org := strings.TrimSpace(cloud.Who(ctx).Org)
	if org == "" {
		return nil, zip.ErrUnauthorized("hosts: no org on the call")
	}
	host, subject := strings.TrimSpace(in.Host), strings.TrimSpace(in.Subject)
	if host == "" && subject == "" {
		return nil, zip.ErrBadRequest("hosts: a host or a subject is required")
	}
	if mounted == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "source: not mounted")
	}
	if host != "" {
		host = hostName(host)
	}
	sto, err := ops{s: mounted}.open(org)
	if err != nil {
		return nil, err
	}
	rows, err := sto.Hosts(ctx, host, subject)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "hosts: %v", err)
	}
	out := &client.HostDevices{Devices: make([]client.HostDevice, 0, len(rows))}
	for _, r := range rows {
		out.Devices = append(out.Devices, client.HostDevice{ID: r.ID, Owner: r.Subject, Fleet: fleet(r.Subject), Shared: execShared(r)})
	}
	return out, nil
}

// dispatchRPC runs the same dispatch policy, leasing and audit as POST /v1/devices/:id/dispatch.
func dispatchRPC(ctx context.Context, in *client.SourceDispatchIn) (*client.SourceRouteOut, error) {
	org := strings.TrimSpace(cloud.Who(ctx).Org)
	if org == "" {
		return nil, zip.ErrUnauthorized("dispatch: no org on the call")
	}
	id, subject := strings.TrimSpace(in.ID), strings.TrimSpace(in.Subject)
	if id == "" || subject == "" {
		return nil, zip.ErrBadRequest("dispatch: id and subject are required")
	}
	if fleet(subject) {
		return nil, personOnly()
	}
	if mounted == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "source: not mounted")
	}
	o := ops{s: mounted}
	sto, err := o.open(org)
	if err != nil {
		return nil, err
	}
	route, err := o.dispatchFor(ctx, sto, subject, &SourceDispatch{
		ID:       id,
		Provider: strings.TrimSpace(in.Provider),
		Instance: strings.TrimSpace(in.Instance),
	})
	if err != nil {
		return nil, err
	}
	return &client.SourceRouteOut{
		Zap:      route.Zap,
		Provider: route.Provider,
		Instance: route.Instance,
		Lease:    route.Lease,
		Expires:  route.Expires,
	}, nil
}

// releaseRPC drops a lease held by subject on id.
func releaseRPC(ctx context.Context, in *client.SourceLeaseIn) (*client.SourceReleasedOut, error) {
	org := strings.TrimSpace(cloud.Who(ctx).Org)
	if org == "" {
		return nil, zip.ErrUnauthorized("release: no org on the call")
	}
	id, subject, lease := strings.TrimSpace(in.ID), strings.TrimSpace(in.Subject), strings.TrimSpace(in.Lease)
	if id == "" || subject == "" || lease == "" {
		return nil, zip.ErrBadRequest("release: id, subject and lease are required")
	}
	if fleet(subject) {
		return nil, personOnly()
	}
	if mounted == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "source: not mounted")
	}
	o := ops{s: mounted}
	sto, err := o.open(org)
	if err != nil {
		return nil, err
	}
	out, err := o.releaseFor(ctx, sto, subject, &SourceLease{ID: id, Lease: lease})
	if err != nil {
		return nil, err
	}
	return &client.SourceReleasedOut{Lease: out.Lease, Released: out.Released}, nil
}
