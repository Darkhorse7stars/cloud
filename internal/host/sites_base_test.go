package host

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

func TestPlaneBaseHostProxiesSiteBaseAndOverwritesSpoofedOrgHeader(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hb-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("ZIP_RUNTIME_DIR", dir)

	sock := zip.SocketPath("base")
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var gotOrg, gotPath string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotOrg = r.Header.Get(principal.HeaderSiteOrg)
			gotPath = r.URL.RequestURI()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"org":"` + gotOrg + `"}`))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, DisableStartupMessage: true})
	h := planeBaseHost()
	app.Raw(zip.MethodAll, "/*", func(c *zip.Ctx) error {
		return h("sheroes", c)
	})

	for _, path := range []string{"/v1/base/api/collections?page=1", "/_/", "/v1/realtime"} {
		req := httptest.NewRequest(http.MethodGet, "https://sheroes.hanzo.app"+path, nil)
		req.Header.Set(principal.HeaderSiteOrg, "victim")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", path, resp.StatusCode, body)
		}
		if gotOrg != "sheroes" {
			t.Fatalf("%s: HeaderSiteOrg=%q, want sheroes (spoofed header must be overwritten)", path, gotOrg)
		}
		if gotPath != path {
			t.Fatalf("%s: forwarded path=%q", path, gotPath)
		}
	}
}

func TestSanitizeIdentityStripsSpoofedSiteOrgHeader(t *testing.T) {
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, DisableStartupMessage: true})
	app.Use(cloud.SanitizeIdentity(nil))
	var seen string
	app.Raw(http.MethodGet, "/v1/base/api/collections", func(c *zip.Ctx) error {
		seen = c.Header(principal.HeaderSiteOrg)
		return c.JSON(200, map[string]string{"seen": seen})
	})

	req := httptest.NewRequest(http.MethodGet, "https://api.hanzo.ai/v1/base/api/collections", nil)
	req.Header.Set(principal.HeaderSiteOrg, "sheroes")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if seen != "" {
		t.Fatalf("SanitizeIdentity leaked HeaderSiteOrg=%q", seen)
	}
}
