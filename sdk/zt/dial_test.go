// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import "testing"

func TestServiceName(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"zt://mpc", "mpc", true},
		{"zt://mpc.zt", "mpc", true},
		{"zt://s3", "s3", true},
		{"zt://egress", "egress", true},
		{"zt://user:pass@pubsub", "pubsub", true},
		{"tls://user:pass@pubsub.zt:4222", "pubsub", true},
		{"zap+pq+zt://mpc", "mpc", true},
		{"zap+purepq+zt://s3", "s3", true},
		{"zap+zt://mpc", "mpc", true},
		{"zap+pq://mpc.zt", "mpc", true},
		{"zap+pq://mpc.zt:9801", "mpc", true},
		{"zap+pq://s3.zt:18901", "s3", true},
		{"zap+pq://egress.zt:9653", "egress", true},
		{"https://k3s.acme.zt:6443", "k3s.acme", true},
		{"mpc.zt", "mpc", true},
		{"mpc.zt:9801", "mpc", true},
		{"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801", "", false},
		{"http://mpc:9800", "", false},
		{"mpc", "", false},
		{"", "", false},
		{".zt", "", false},
		{"zt://", "", false},
	}
	for _, tc := range cases {
		got, ok := ServiceName(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ServiceName(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseLogicalService(t *testing.T) {
	valid := []string{"mpc", "enso", "zen", "s3", "sql-ha", "kv", "datastore", "pubsub"}
	for _, v := range valid {
		if got, ok := ParseLogicalService(v); !ok || got != v {
			t.Errorf("ParseLogicalService(%q) = (%q, %v), want (%q, true)", v, got, ok, v)
		}
	}
	invalid := []string{"", "mpc.zt", "mpc:9801", "http://mpc", "-mpc", "mpc-", "mpc.hanzo.svc.cluster.local", "a/b"}
	for _, v := range invalid {
		if got, ok := ParseLogicalService(v); ok {
			t.Errorf("ParseLogicalService(%q) = (%q, true), want false", v, got)
		}
	}
}
