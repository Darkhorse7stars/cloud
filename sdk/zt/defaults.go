// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import "hanzo.ai/fabric"

const (
	DefaultS3Endpoint     = fabric.DefaultS3Endpoint
	DefaultMPCEndpoint    = fabric.DefaultMPCEndpoint
	DefaultMPCAPIEndpoint = fabric.DefaultMPCAPIEndpoint
	DefaultEgressEndpoint = fabric.DefaultEgressEndpoint
)

// InClusterMode reports whether this process is running inside a Kubernetes
// cluster or with an explicit Hanzo Zero Trust controller configured.
func InClusterMode() bool { return fabric.InClusterMode() }

// ResolveServiceEndpoint returns explicit when non-empty; otherwise returns
// "zt://<service>" when InClusterMode is true, or "" outside cluster/ZT mode.
func ResolveServiceEndpoint(explicit, service string) string {
	return fabric.ResolveServiceEndpoint(explicit, service)
}

// DefaultEgressURL resolves the effective hanzo-egress endpoint.
func DefaultEgressURL() string { return fabric.DefaultEgressURL() }
