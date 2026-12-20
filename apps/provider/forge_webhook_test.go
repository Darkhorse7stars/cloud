package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// oneSecretKMS answers one ref with one value and nothing else.
type oneSecretKMS struct {
	ref, value string
}

func (k oneSecretKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	if ref == k.ref {
		return []byte(k.value), nil
	}
	return nil, secret.ErrNone
}
func (k oneSecretKMS) PutSecret(context.Context, string, []byte) error { return nil }
func (k oneSecretKMS) DeleteSecret(context.Context, string) error      { return nil }
func (k oneSecretKMS) Sign(context.Context, string, []byte) ([]byte, error) {
	return nil, secret.ErrNone
}

func forgeApp(t *testing.T, secret string) *zip.App {
	t.Helper()
	s := &cloud.Service[state]{Log: luxlog.New("test"), State: state{kms: oneSecretKMS{ref: forge.WebhookRef, value: secret}, flight: &flight{m: map[string]*hold{}}}}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodPost, forgeWebhookPath, cloud.Terminal(cloud.Handle(s, forgeWebhook)))
	return app
}

func forgePost(t *testing.T, app *zip.App, secret string, body []byte) *http.Response {
	t.Helper()
	rq := httptest.NewRequest(http.MethodPost, forgeWebhookPath, bytes.NewReader(body))
	rq.Header.Set("Content-Type", "application/json")
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		rq.Header.Set("X-Git-Signature", hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("forge webhook: %v", err)
	}
	return resp
}

func jobBody(t *testing.T, action, owner string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"action":       action,
		"workflow_job": map[string]any{"id": 7, "run_id": 3, "name": "build", "labels": []string{"hanzo-build-linux-amd64"}},
		"repository":   map[string]any{"name": "gui", "owner": map[string]any{"login": owner}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An unsigned delivery, or one signed with another secret, is refused before
// the body is decoded.
func TestForgeWebhookRefusesABadSignature(t *testing.T) {
	app := forgeApp(t, "s3cret")
	for _, sig := range []string{"", "other"} {
		resp := forgePost(t, app, sig, jobBody(t, "queued", "hanzoai"))
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("signature %q: got %d, want 401", sig, resp.StatusCode)
		}
	}
}

// Only a queued job becomes a runner; every other action is acknowledged and
// ignored so the forge does not mark the delivery failed.
func TestForgeWebhookIgnoresWhatIsNotQueued(t *testing.T) {
	launched := 0
	cloud.RegisterRunner(func(context.Context, cloud.JobEvent) (string, error) { launched++; return "x", nil })
	t.Cleanup(func() { cloud.RegisterRunner(nil) })
	app := forgeApp(t, "s3cret")
	for _, action := range []string{"in_progress", "completed", "waiting"} {
		resp := forgePost(t, app, "s3cret", jobBody(t, action, "hanzoai"))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: got %d, want 200", action, resp.StatusCode)
		}
	}
	resp := forgePost(t, app, "s3cret", []byte(`{"ref":"refs/heads/main","repository":{"name":"gui"}}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push: got %d, want 200", resp.StatusCode)
	}
	if launched != 0 {
		t.Fatalf("launched %d runners for deliveries that queued nothing", launched)
	}
}

// A namespace the forge table does not map answers 200 and launches nothing:
// whose compute a job spends is decided by the closed table, never by a name.
func TestForgeWebhookIgnoresAnUnmappedNamespace(t *testing.T) {
	launched := 0
	cloud.RegisterRunner(func(context.Context, cloud.JobEvent) (string, error) { launched++; return "x", nil })
	t.Cleanup(func() { cloud.RegisterRunner(nil) })
	resp := forgePost(t, forgeApp(t, "s3cret"), "s3cret", jobBody(t, "queued", "nobody-here"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || launched != 0 {
		t.Fatalf("got %d with %d launches, want 200 and none", resp.StatusCode, launched)
	}
}

// A queued job targeting a physical host daemon (macOS/metal, Windows, or GPU
// backends cuda/rocm) is answered 200 and ignored without launching a Linux
// pod or minting a runner registration token.
func TestForgeWebhookIgnoresPodlessHostLabels(t *testing.T) {
	launched := 0
	cloud.RegisterRunner(func(context.Context, cloud.JobEvent) (string, error) { launched++; return "x", nil })
	t.Cleanup(func() { cloud.RegisterRunner(nil) })
	app := forgeApp(t, "s3cret")
	for _, labels := range [][]string{
		{"metal"},
		{"cuda"},
		{"rocm"},
		{"macos-14"},
		{"windows-2022"},
	} {
		b, err := json.Marshal(map[string]any{
			"action":       "queued",
			"workflow_job": map[string]any{"id": 9, "run_id": 4, "name": "host-job", "labels": labels},
			"repository":   map[string]any{"name": "engine", "owner": map[string]any{"login": "hanzoai"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp := forgePost(t, app, "s3cret", b)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("labels %v: got %d, want 200", labels, resp.StatusCode)
		}
	}
	if launched != 0 {
		t.Fatalf("launched %d Linux pods for podless host labels", launched)
	}
}

// A push to an estate account reaches git for the org that account maps to, as a
// push to a forge-table namespace does, and reaches the sync engine, so the sync
// mirroring it out runs at once.
func TestAForgePushInAnEstateAccountTellsGit(t *testing.T) {
	dir, err := os.MkdirTemp("", "fgit") // a unix socket path is capped near 104 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	plane.Unbind()
	cloud.ResetPlane()
	t.Cleanup(func() {
		cloud.ResetPlane()
		plane.Unbind()
		_ = os.RemoveAll(dir)
	})
	type told struct {
		org string
		in  client.LandedIn
	}
	var mu sync.Mutex
	var got []told
	cloud.Plane().Post("/git/landed", func(ctx context.Context, in *client.LandedIn) (*client.Landed, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, told{cloud.Who(ctx).Org, *in})
		return &client.Landed{}, nil
	}, zip.WithOperationID(client.GitLanded))
	stop, err := cloud.ServePlane("git", nil)
	if err != nil {
		t.Fatalf("serve git plane: %v", err)
	}
	t.Cleanup(func() { _ = stop() })

	engine := useSyncEngine(t)
	const owner = "hanzo-ml"
	if _, err := forge.Org(owner); err == nil {
		t.Fatalf("%s is in the forge table: pick an estate-only account", owner)
	}
	want, err := forge.AccountOrg(owner)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"ref":"refs/heads/main","before":"0000","after":"1111","repository":{"name":"x","clone_url":"https://factory.hanzo.ai/hanzo-ml/x.git","owner":{"login":"` + owner + `"}}}`)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	rq := httptest.NewRequest(http.MethodPost, forgeWebhookPath, bytes.NewReader(body))
	rq.Header.Set("Content-Type", "application/json")
	rq.Header.Set("X-Gitea-Event", "push")
	rq.Header.Set("X-Git-Signature", hex.EncodeToString(mac.Sum(nil)))
	resp, err := forgeApp(t, "s3cret").Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push: got %d, want 200", resp.StatusCode)
	}
	syncWG.Wait()
	if len(engine.events) != 1 || engine.events[0].Org != want || engine.events[0].Ref != "refs/heads/main" {
		t.Fatalf("the sync engine was sent %+v, want one push for %s", engine.events, want)
	}
	mu.Lock()
	defer mu.Unlock()
	w := client.LandedIn{CloneURL: "https://factory.hanzo.ai/hanzo-ml/x.git", Ref: "refs/heads/main", Before: "0000", After: "1111"}
	if len(got) != 1 || got[0].org != want || got[0].in != w {
		t.Fatalf("git was told %+v, want %+v for %s once", got, w, want)
	}
}
