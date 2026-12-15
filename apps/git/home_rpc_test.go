package git

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

func TestPlaneHomeMovesNativeRepoForMadeWorkspace(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		h, _ := serveForge(t)

		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/sheroes/push", "sheroes", map[string]any{
			"branch": "main",
			"files":  []map[string]any{{"path": "index.html", "content": "<h1>SHEROES</h1>\n"}},
		}); code != http.StatusOK {
			t.Fatalf("push: %d %s", code, b)
		}
		here := refTip(t, app, "sheroes", "sheroes", "main")

		// Anonymous call refused.
		if _, err := planeHome(context.Background(), &client.HomeIn{Repo: "sheroes"}); err == nil {
			t.Fatal("anonymous planeHome succeeded")
		}
		// Estate org refused on planeHome (requires admin REST endpoint).
		if _, err := planeHome(plane.For(context.Background(), "hanzo"), &client.HomeIn{Repo: "sheroes"}); err == nil {
			t.Fatal("estate planeHome succeeded")
		}

		// Made workspace org moves cleanly to the forge.
		out, err := planeHome(plane.For(context.Background(), "sheroes"), &client.HomeIn{Repo: "sheroes"})
		if err != nil {
			t.Fatalf("planeHome: %v", err)
		}
		if out.Repo != "sheroes" || out.Branch != "main" || !strings.HasSuffix(out.CloneURL, "/sheroes/sheroes.git") {
			t.Fatalf("unexpected HomeOut: %+v", out)
		}
		if got := gitOut(t, "", "--git-dir="+filepath.Join(h.root, "sheroes", "sheroes.git"), "rev-parse", "main"); got != here {
			t.Fatalf("forge main = %s, want %s", got, here)
		}

		// Second call is idempotent when already linked to this org's own forge workspace.
		out2, err := planeHome(plane.For(context.Background(), "sheroes"), &client.HomeIn{Repo: "sheroes"})
		if err != nil {
			t.Fatalf("idempotent planeHome: %v", err)
		}
		if out2.Repo != "sheroes" || out2.CloneURL != out.CloneURL {
			t.Fatalf("idempotent HomeOut mismatch: %+v vs %+v", out2, out)
		}

		// Missing repo returns 404.
		_, err = planeHome(plane.For(context.Background(), "sheroes"), &client.HomeIn{Repo: "missing"})
		var he *zip.HTTPError
		if err == nil || !errors.As(err, &he) || he.Status != http.StatusNotFound {
			t.Fatalf("missing repo err = %v, want 404", err)
		}
	})
}
