// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"context"
	"crypto/tls"
	"net"
	neturl "net/url"
	"strings"
	"sync"
	"time"
)

// CustomDialer matches the Dial(network, address) interface accepted by both
// github.com/nats-io/nats.go and github.com/hanzoai/pubsub-go without pulling
// either client library into sdk/zt.
type CustomDialer interface {
	Dial(network, address string) (net.Conn, error)
}

var (
	pubsubDialMu   sync.RWMutex
	pubsubDialFunc = DialContext
)

func currentPubSubDial() func(context.Context, string) (net.Conn, error) {
	pubsubDialMu.RLock()
	fn := pubsubDialFunc
	pubsubDialMu.RUnlock()
	return fn
}

// SetPubSubDialerForTest overrides the hanzozt dialer used by PreparePubSubURL
// and returns a restore function. Production always uses DialContext.
func SetPubSubDialerForTest(fn func(context.Context, string) (net.Conn, error)) func() {
	pubsubDialMu.Lock()
	prev := pubsubDialFunc
	if fn != nil {
		pubsubDialFunc = fn
	} else {
		pubsubDialFunc = DialContext
	}
	pubsubDialMu.Unlock()
	return func() {
		pubsubDialMu.Lock()
		pubsubDialFunc = prev
		pubsubDialMu.Unlock()
	}
}

type pubsubCustomDialer struct {
	dial func(context.Context, string) (net.Conn, error)
}

func (d pubsubCustomDialer) Dial(network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if IsHost(host) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return d.dial(ctx, host)
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).Dial(network, address)
}

// PreparePubSubURL normalizes any zt://<svc> or *.zt pubsub/NATS URLs so NATS
// clients accept them, sets tlsCfg.ServerName via MeshServerName when needed,
// and returns a CustomDialer backed by DialContext so *.zt hosts dial the
// hanzozt fabric directly with zero DNS lookup.
func PreparePubSubURL(rawURL string, tlsCfg *tls.Config) (string, CustomDialer) {
	parts := strings.Split(rawURL, ",")
	out := make([]string, 0, len(parts))
	usesZT := false
	firstSvc := ""
	for _, raw := range parts {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		svc, ok := ServiceName(p)
		if !ok {
			out = append(out, p)
			continue
		}
		usesZT = true
		if firstSvc == "" {
			firstSvc = svc
		}
		u, err := neturl.Parse(p)
		if err != nil {
			out = append(out, p)
			continue
		}
		if strings.EqualFold(u.Scheme, "zt") {
			u.Scheme = "tls"
		}
		port := u.Port()
		if port == "" {
			port = "4222"
		}
		u.Host = net.JoinHostPort(svc+Suffix, port)
		out = append(out, u.String())
	}
	if !usesZT {
		return rawURL, nil
	}
	if tlsCfg != nil && tlsCfg.ServerName == "" && firstSvc != "" {
		var cert tls.Certificate
		if len(tlsCfg.Certificates) > 0 {
			cert = tlsCfg.Certificates[0]
		}
		tlsCfg.ServerName = MeshServerName(firstSvc, cert)
	}
	return strings.Join(out, ","), pubsubCustomDialer{dial: currentPubSubDial()}
}
