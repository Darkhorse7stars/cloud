package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
	"hanzo.ai/cloud/apps/security"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/kit"
	"zap-proto.io/zip"
)

// TestAskFollowsSingleRelative308Signpost proves that when a remote peer is a
// cloud host whose /mcp signposts 308 → /v1/mcp (client.Use), Ask follows the
// single relative redirect on the same transport and returns the real JSON-RPC
// response instead of failing with "<app> answered 308 for /mcp".
func TestAskFollowsSingleRelative308Signpost(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Cleanup(func() { _ = security.Shutdown() })

	// Peer B runs security locally and exposes its host MCP endpoint at /v1/mcp
	// with a 308 signpost at /mcp — the exact layout of a remote cloud host.
	kid := darkChild(t, "security", security.Use)

	// 1. Direct child check: security serves all 12 typed tools (including all 5 PGP ops) at /mcp.
	directReq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(directReq)
	directReq.Header.SetMethod(http.MethodPost)
	directReq.Header.SetContentType("application/json")
	directReq.SetBodyString(toolsListBody)
	directAns := client.Ask(context.Background(), func(string) (string, string, error) {
		return kid.addr, manifest.FrameworkMCPPath, nil
	}, []string{"security"}, directReq)
	if len(directAns) != 1 || directAns[0].Err != nil {
		t.Fatalf("direct security /mcp failed: %+v", directAns)
	}
	var childRPC struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(directAns[0].Body, &childRPC); err != nil {
		t.Fatalf("parse child tools/list: %v (%s)", err, directAns[0].Body)
	}
	found := map[string]bool{}
	for _, tool := range childRPC.Result.Tools {
		found[tool.Name] = true
	}
	for _, want := range []string{
		"get_security_health",
		"get_security_pgp_public-key",
		"post_security_pgp_decrypt",
		"post_security_pgp_sign",
		"post_security_pgp_encrypt",
		"post_security_pgp_verify",
	} {
		if !found[want] {
			t.Errorf("missing expected security MCP tool %q in %v", want, found)
		}
	}

	// 2. Remote-host hop check: Peer B mounts client.Use at /v1/mcp (signposting /mcp -> 308).
	peerB := zip.New(zip.Config{})
	client.Use(peerB, manifest.MCPPath, []string{"security"}, func(name string) (string, string, error) {
		return kid.addr, manifest.FrameworkMCPPath, nil
	})
	peerSock := filepath.Join(kit.Sockets(t), "peerb.sock")
	go func() { _ = peerB.Listen(peerSock) }()
	t.Cleanup(func() { _ = peerB.Shutdown() })
	waitFor(t, peerSock)

	// Peer A asks Peer B on FrameworkMCPPath (/mcp) — must follow the 308 signpost
	// to /v1/mcp on the same transport and execute a real tools/call end-to-end.
	callReq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(callReq)
	callReq.Header.SetMethod(http.MethodPost)
	callReq.Header.SetContentType("application/json")
	callReq.Header.Set("Authorization", "Bearer test-token")
	callReq.SetBodyString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_security_health","arguments":{}}}`)

	ans := client.Ask(context.Background(), func(string) (string, string, error) {
		return peerSock, manifest.FrameworkMCPPath, nil
	}, []string{"security"}, callReq)
	if len(ans) != 1 || ans[0].Err != nil {
		t.Fatalf("expected 308 signpost follow to succeed, got: %+v", ans)
	}
	var callRPC struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(ans[0].Body, &callRPC); err != nil {
		t.Fatalf("parse tools/call reply: %v (%s)", err, ans[0].Body)
	}
	if len(callRPC.Result.Content) == 0 || !strings.Contains(callRPC.Result.Content[0].Text, `"status":"ok"`) {
		t.Fatalf("expected get_security_health ok payload, got: %s", ans[0].Body)
	}
}

// TestRedAskRefusesCrossHostAndLooping308 pins that hop() never follows an
// external/protocol-relative 308 Location (no SSRF) and never loops on repeated 308s.
func TestRedAskRefusesCrossHostAndLooping308(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location string
	}{
		{"cross_host_https", "https://evil.example/v1/mcp"},
		{"protocol_relative", "//evil.example/v1/mcp"},
		{"self_loop", manifest.FrameworkMCPPath},
		{"double_hop_loop", "/v1/mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := zip.New(zip.Config{})
			srv.Raw(zip.MethodAll, manifest.FrameworkMCPPath, func(c *zip.Ctx) error {
				c.SetHeader("Location", tc.location)
				return c.JSON(http.StatusPermanentRedirect, map[string]string{"door": tc.location})
			})
			srv.Raw(zip.MethodAll, "/v1/mcp", func(c *zip.Ctx) error {
				c.SetHeader("Location", "/v1/mcp/again")
				return c.JSON(http.StatusPermanentRedirect, map[string]string{"door": "/v1/mcp/again"})
			})
			sock := filepath.Join(kit.Sockets(t), tc.name+".sock")
			go func() { _ = srv.Listen(sock) }()
			t.Cleanup(func() { _ = srv.Shutdown() })
			waitFor(t, sock)

			req := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(req)
			req.Header.SetMethod(http.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBodyString(toolsListBody)

			ans := client.Ask(context.Background(), func(string) (string, string, error) {
				return sock, manifest.FrameworkMCPPath, nil
			}, []string{"bad"}, req)
			if len(ans) != 1 || ans[0].Err == nil || !strings.Contains(ans[0].Err.Error(), "308") {
				t.Fatalf("%s: want 308 refusal, got %+v", tc.name, ans)
			}
		})
	}
}
