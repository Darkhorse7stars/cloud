// Copyright 2025 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// zt.go — how the fleet reaches an apiserver that lives on the Hanzo Zero
// Trust fabric instead of on the public internet.
//
// A BYO cluster on a laptop has no routable endpoint. Its owner publishes the
// apiserver as a fabric service (POST /v1/network/services) and registers a
// kubeconfig whose server names that service's DNS — a host ending in ".zt".
// Such a host is not DNS: nothing resolves it and nothing needs to, so guardHost
// accepts it without a lookup and SafeRESTConfig gives the connection this
// dialer instead of TCP. The service name is the host with the ".zt" suffix
// stripped — "k3s.acme.zt" dials the fabric service "k3s.acme" — which is
// exactly the name the network surface wrote when it published the service.
//
// All fabric session management lives in hanzo.ai/cloud/sdk/zt so fleet,
// wallet/MPC, and every other internal service share one IAM-authenticated
// zt.Context per process.

package fleet

import (
	"context"
	"crypto/x509"
	"net"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"golang.org/x/oauth2"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// ztSuffix marks a host as a fabric service name rather than a DNS name.
const ztSuffix = cloudzt.Suffix

// fabricHost reports whether host addresses the fabric's namespace.
func fabricHost(host string) bool {
	return cloudzt.IsHost(host)
}

// open delegates to the shared sdk/zt controller opener (retained as a package
// helper for fleet/zt_test.go).
func open(base string, src oauth2.TokenSource, roots *x509.CertPool) (sdkzt.Context, error) {
	return cloudzt.Open(base, src, roots)
}

// fabricDial dials a ".zt" apiserver over the shared Hanzo Zero Trust fabric.
func fabricDial(ctx context.Context, network string, addr string) (net.Conn, error) {
	return cloudzt.DialAddr(ctx, network, addr)
}
