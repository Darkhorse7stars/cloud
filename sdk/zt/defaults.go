// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"os"
	"strings"
)

const (
	// Canonical zero-config Hanzo Zero Trust mesh endpoints used when running
	// inside a Kubernetes cluster or with a ZT fabric configured and no
	// explicit environment override is supplied.
	DefaultS3Endpoint     = "zt://s3"
	DefaultMPCEndpoint    = "zt://mpc"
	DefaultMPCAPIEndpoint = "zt://mpc-api"
	DefaultEgressEndpoint = "zt://egress"
)

// InClusterMode reports whether this process is running inside a Kubernetes
// cluster (KUBERNETES_SERVICE_HOST) or with an explicit Hanzo Zero Trust
// controller configured (ZT_CONTROLLER_URL). Developer workstations and
// hermetic unit tests without those markers return false so external services
// remain unconfigured unless explicitly opted in.
func InClusterMode() bool {
	return strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != "" ||
		strings.TrimSpace(os.Getenv("ZT_CONTROLLER_URL")) != ""
}

// ResolveServiceEndpoint returns explicit when non-empty; otherwise returns
// "zt://<service>" when InClusterMode is true, or "" outside cluster/ZT mode.
func ResolveServiceEndpoint(explicit, service string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	svc := strings.TrimSpace(service)
	if svc == "" || !InClusterMode() {
		return ""
	}
	if strings.Contains(svc, "://") {
		return svc
	}
	return "zt://" + strings.TrimSuffix(strings.ToLower(svc), Suffix)
}

// DefaultEgressURL resolves the effective hanzo-egress endpoint from explicit
// HANZO_EGRESS_URL / EGRESS_URL overrides, falling back to zt://egress in
// cluster/ZT mode.
func DefaultEgressURL() string {
	for _, k := range []string{"HANZO_EGRESS_URL", "EGRESS_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ResolveServiceEndpoint("", "egress")
}
