// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package s3

import "testing"

func TestAdminClientHTTPDotZT(t *testing.T) {
	t.Setenv("S3_ADMIN_ENDPOINT", "http://s3-http.zt:9005")
	t.Setenv("S3_ZAP_ENDPOINT", "")
	t.Setenv("S3_ADMIN_ACCESS_KEY", "ak")
	t.Setenv("S3_ADMIN_SECRET_KEY", "sk")
	t.Setenv("S3_SECURE", "false")
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "false")

	adm := New()
	if adm.ZAPConfigured() {
		t.Fatal("http://s3-http.zt:9005 should select HTTP over ZT, not ZAP")
	}
	cl, err := adm.Client()
	if err != nil {
		t.Fatalf("Admin.Client() for http://s3-http.zt:9005: %v", err)
	}
	if cl == nil {
		t.Fatal("Admin.Client() returned nil")
	}
}
