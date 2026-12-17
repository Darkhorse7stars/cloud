package iam

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// declared is hanzo-cloud's scope list once universe#505 lands. hanzo.ai/iam
// machineScope answers a grant that asks NO scope with the whole declared list
// (RFC 6749 §3.3 default), so a scope-less client_credentials token of this
// client is signed with write:admin.
const declared = "openid profile email offline_access write:admin write:repository write:organization write:issue read:user"

// RED (cloud#315 + universe#505). Machine() is the deployment's own hanzo-cloud
// token, handed to servers that are not the forge (the zero-trust controller,
// share, network, the ai plugin). It asks no scope, so after #505 IAM signs it
// with write:admin; a forge that honours the azp-shaped audience (git#45 rework
// addressedHere) then reads it as site administrator. Every mint of this client
// that is not FOR the forge must ask a scope that excludes the forge's.
func TestRedMachineTokenNeverCarriesForgeAdmin(t *testing.T) {
	var asked atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		scope := r.Form.Get("scope")
		asked.Store(scope)
		if strings.TrimSpace(scope) == "" {
			scope = declared
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "eyA.e30.m", "token_type": "Bearer", "expires_in": 3600, "scope": scope})
	}))
	defer srv.Close()
	t.Setenv("IAM_URL", srv.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "s")

	src := Machine()
	if src == nil {
		t.Fatal("no machine identity")
	}
	tok, err := src.Token()
	if err != nil {
		t.Fatal(err)
	}
	granted, _ := tok.Extra("scope").(string)
	if strings.Contains(" "+granted+" ", " write:admin ") {
		t.Fatalf("Machine() asked scope %q and was granted %q: every hanzo-cloud machine token is a forge site-admin bearer", asked.Load(), granted)
	}
}
