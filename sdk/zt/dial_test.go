// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"net/http"
	"testing"
)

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
		{"zt://datastore?username=hanzo", "datastore", true},
		{"tls://user:pass@pubsub.zt:4222", "pubsub", true},
		{"postgres://user:pass@sql.zt:5435/cloud?sslmode=require", "sql", true},
		{"zt+postgres://user:pass@sql/cloud?sslmode=require", "sql", true},
		{"postgres+zt://user:pass@sql/cloud", "sql", true},
		{"kv://user:pass@kv.zt:6381", "kv", true},
		{"kv+zt://user:pass@kv", "kv", true},
		{"kvs+zt://user:pass@kv", "kv", true},
		{"tcp://datastore.zt:9010?username=hanzo", "datastore", true},
		{"sql://sql-zap.zt:9655", "sql-zap", true},
		{"http://visor.zt:19000", "visor", true},
		{"http://kai.zt:8087", "kai", true},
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
		{"s3-http.zt:9005", "s3-http", true},
		{"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801", "", false},
		{"postgres://user:pass@sql-ha.hanzo.svc.cluster.local:5435/cloud", "", false},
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

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		raw        string
		defScheme  string
		defPort    string
		wantNorm   string
		wantSvc    string
		wantIsZT   bool
	}{
		{
			raw:       "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantSvc:   "sql",
			wantIsZT:  true,
		},
		{
			raw:       "zt+postgres://u:p@sql/cloud?sslmode=require",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantSvc:   "sql",
			wantIsZT:  true,
		},
		{
			raw:       "zt://u:p@sql/cloud?sslmode=require",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantSvc:   "sql",
			wantIsZT:  true,
		},
		{
			raw:       "zt://u:p@kv",
			defScheme: "kv",
			defPort:   "6381",
			wantNorm:  "kv://u:p@kv.zt:6381",
			wantSvc:   "kv",
			wantIsZT:  true,
		},
		{
			raw:       "kvs+zt://u:p@kv",
			defScheme: "kv",
			defPort:   "6381",
			wantNorm:  "kvs://u:p@kv.zt:6381",
			wantSvc:   "kv",
			wantIsZT:  true,
		},
		{
			raw:       "kv://u:p@kv.zt:6381",
			defScheme: "kv",
			defPort:   "6381",
			wantNorm:  "kv://u:p@kv.zt:6381",
			wantSvc:   "kv",
			wantIsZT:  true,
		},
		{
			raw:       "zt://datastore?username=hanzo",
			defScheme: "tcp",
			defPort:   "9010",
			wantNorm:  "tcp://datastore.zt:9010?username=hanzo",
			wantSvc:   "datastore",
			wantIsZT:  true,
		},
		{
			raw:       "zt://datastore",
			defScheme: "",
			defPort:   "9010",
			wantNorm:  "datastore.zt:9010",
			wantSvc:   "datastore",
			wantIsZT:  true,
		},
		{
			raw:       "datastore.zt",
			defScheme: "",
			defPort:   "9010",
			wantNorm:  "datastore.zt:9010",
			wantSvc:   "datastore",
			wantIsZT:  true,
		},
		{
			raw:       "s3-http.zt:9005",
			defScheme: "",
			defPort:   "9005",
			wantNorm:  "s3-http.zt:9005",
			wantSvc:   "s3-http",
			wantIsZT:  true,
		},
		{
			raw:       "postgres://u:p@127.0.0.1:5432/cloud?sslmode=disable",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@127.0.0.1:5432/cloud?sslmode=disable",
			wantSvc:   "",
			wantIsZT:  false,
		},
	}
	for _, tc := range cases {
		norm, svc, isZT := NormalizeURL(tc.raw, tc.defScheme, tc.defPort)
		if isZT != tc.wantIsZT || svc != tc.wantSvc || norm != tc.wantNorm {
			t.Errorf("NormalizeURL(%q, %q, %q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, tc.defScheme, tc.defPort, norm, svc, isZT, tc.wantNorm, tc.wantSvc, tc.wantIsZT)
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

type wrapRoundTripper struct{ base http.RoundTripper }

func (w wrapRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return w.base.RoundTrip(r)
}

func TestHTTPTransportHandlesWrappedDefaultTransport(t *testing.T) {
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })

	http.DefaultTransport = wrapRoundTripper{base: prev}
	if tr := HTTPTransport(nil); tr == nil || tr.DialContext == nil {
		t.Fatalf("HTTPTransport(nil) returned invalid transport with wrapped http.DefaultTransport: %#v", tr)
	}

	http.DefaultTransport = (*http.Transport)(nil)
	if tr := HTTPTransport(nil); tr == nil || tr.DialContext == nil {
		t.Fatalf("HTTPTransport(nil) returned invalid transport with typed-nil http.DefaultTransport: %#v", tr)
	}
}
