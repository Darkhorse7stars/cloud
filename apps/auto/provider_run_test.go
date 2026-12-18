package auto

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/script"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// mountScript wires the runtime as auto's Mount does: the provider registry is the
// predicate that tells a known connector from no connector.
func mountScript(t *testing.T) {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := script.Use(app, cloud.Deps{}, provider.Registered); err != nil {
		t.Fatalf("script.Use: %v", err)
	}
}

// The plane run answers a connector the provider app knows but this runtime has no
// program for with 422 and the truth, and a nonsense id with the 404 it always had.
func TestPlaneProviderRun_KnownConnectorWithNoProgramIsNotUnknown(t *testing.T) {
	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "acme/worker"})
	mountScript(t)

	// Shopify now runs here through its native api_key action runner, so use a
	// connector the provider registry knows but neither a vendored program nor
	// a native runner serves.
	_, err := planeProviderRun(ctx, &client.ProviderRunIn{Provider: "github", Action: "x"})
	if err == nil || !strings.Contains(err.Error(), "github is a known connector but has no action that runs here yet") || strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("known connector: want the known-connector refusal, got %v", err)
	}
	var he *zip.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusUnprocessableEntity {
		t.Fatalf("known connector: want 422, got %v", err)
	}
	_, err = planeProviderRun(ctx, &client.ProviderRunIn{Provider: "nope", Action: "x"})
	if err == nil || !strings.Contains(err.Error(), `unknown provider "nope"`) {
		t.Fatalf("nonsense id: want unknown provider, got %v", err)
	}
}

// A connector that has a program still runs: the guard refuses neither it nor its
// failing action (an answer with ok false, never a transport error).
func TestPlaneProviderRun_RunnableConnectorStillRuns(t *testing.T) {
	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "acme/worker"})
	mountScript(t)

	out, err := planeProviderRun(ctx, &client.ProviderRunIn{Provider: "notion", Action: "no_such_action"})
	if err != nil {
		t.Fatalf("runnable connector: want an answer, got error %v", err)
	}
	if out == nil || out.Ok || !strings.Contains(out.Error, "no_such_action") {
		t.Fatalf("runnable connector: want ok:false naming the action, got %+v", out)
	}
}

// The plane tool run takes its org from the caller and nowhere else: a call with
// no org is refused before anything runs, args that are not an object are a
// 400, and a process where auto has not mounted says so rather than running.
func TestPlaneToolRun_RefusesBeforeRunning(t *testing.T) {
	status := func(err error) int {
		var he *zip.HTTPError
		if errors.As(err, &he) {
			return he.Status
		}
		return 0
	}
	if _, err := planeToolRun(context.Background(), &client.ToolRunIn{Name: "shopify_find_order"}); status(err) != http.StatusForbidden {
		t.Fatalf("no org on the call: want 403, got %v", err)
	}
	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "acme/worker"})
	if _, err := planeToolRun(ctx, &client.ToolRunIn{Name: "shopify_find_order", Args: []byte(`[1]`)}); status(err) != http.StatusBadRequest {
		t.Fatalf("args not an object: want 400, got %v", err)
	}
	if mounted != nil {
		t.Skip("auto is mounted in this process")
	}
	if _, err := planeToolRun(ctx, &client.ToolRunIn{Name: "shopify_find_order", Args: []byte(`{"number":"1001"}`)}); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("auto not mounted: want 503, got %v", err)
	}
}
