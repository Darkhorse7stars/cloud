// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"context"
	"net"

	kvc "github.com/hanzokv/go/v9"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// ztDialFunc can be overridden in unit tests; production always uses cloudzt.DialContext.
var ztDialFunc = cloudzt.DialContext

// parseKVURL parses rawURL into *kvc.Options and wires the canonical hanzozt
// fabric dialer whenever rawURL targets a *.zt host or zt:// / kv+zt:// /
// kvs+zt:// scheme.
func parseKVURL(rawURL string) (*kvc.Options, error) {
	norm, svc, isZT := cloudzt.NormalizeURL(rawURL, "kv", "6381")
	opt, err := kvc.ParseURL(norm)
	if err != nil {
		return nil, err
	}
	if isZT {
		dialFn := ztDialFunc
		opt.Dialer = func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			if cloudzt.IsHost(host) {
				return dialFn(ctx, host)
			}
			return dialFn(ctx, svc)
		}
	}
	return opt, nil
}
