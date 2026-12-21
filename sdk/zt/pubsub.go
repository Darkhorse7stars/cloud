// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"context"
	"crypto/tls"
	"net"

	"hanzo.ai/fabric"
)

// CustomDialer matches the Dial(network, address) interface accepted by NATS
// and pubsub-go clients.
type CustomDialer = fabric.CustomDialer

// SetPubSubDialerForTest overrides the hanzozt dialer used by PreparePubSubURL
// and returns a restore function.
func SetPubSubDialerForTest(fn func(context.Context, string) (net.Conn, error)) func() {
	return fabric.SetPubSubDialerForTest(fn)
}

// PreparePubSubURL normalizes any zt://<svc> or *.zt pubsub/NATS URLs.
func PreparePubSubURL(rawURL string, tlsCfg *tls.Config) (string, CustomDialer) {
	return fabric.PreparePubSubURL(rawURL, tlsCfg)
}
