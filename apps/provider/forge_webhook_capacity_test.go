package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/forgetest"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// refKMS answers each ref it holds and nothing else.
type refKMS map[string]string

func (k refKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	if v, ok := k[ref]; ok {
		return []byte(v), nil
	}
	return nil, secret.ErrNone
}
func (refKMS) PutSecret(context.Context, string, []byte) error { return nil }
func (refKMS) DeleteSecret(context.Context, string) error      { return nil }
func (refKMS) Sign(context.Context, string, []byte) ([]byte, error) {
	return nil, secret.ErrNone
}

// deliverQueued sends one signed, queued job for a mapped namespace to a receiver
// whose launcher answers launch. The Factory holds no registration token: a runner
// authenticates to it with its owner's IAM credential.
func deliverQueued(t *testing.T, launch func(context.Context, cloud.JobEvent) (string, error)) (int, map[string]any) {
	t.Helper()
	return deliverTo(t, http.NotFoundHandler(), launch)
}

// deliverTo is deliverQueued with the Factory answering as h.
func deliverTo(t *testing.T, h http.Handler, launch func(context.Context, cloud.JobEvent) (string, error)) (int, map[string]any) {
	t.Helper()
	srv := forgetest.Serve(t, h)
	t.Cleanup(srv.Close)
	t.Setenv("CLOUD_FACTORY_HOST", srv.URL)
	forge.Invalidate()
	t.Cleanup(forge.Invalidate)
	cloud.RegisterRunner(launch)
	t.Cleanup(func() { cloud.RegisterRunner(nil) })

	s := &cloud.Service[state]{Log: luxlog.New("test"), State: state{kms: refKMS{forge.WebhookRef: "s3cret"}}}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodPost, forgeWebhookPath, cloud.Terminal(cloud.Handle(s, forgeWebhook)))
	resp := forgePost(t, app, "s3cret", jobBody(t, "queued", "hanzoai"))
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

// A full cluster defers the job: 202 {queued, reason}. The forge never
// redelivers, and nothing needs it to — the job stays queued there and the
// platform's queue loop starts it when a slot frees. A 500 only put a failed
// delivery on the forge's page and "redeliver" in front of an operator.
func TestForgeWebhookDefersAJobWhenNoRunnerSlotIsFree(t *testing.T) {
	code, body := deliverQueued(t, func(context.Context, cloud.JobEvent) (string, error) {
		return "", fmt.Errorf("platform job: %w", cloud.ErrRunnerCapacity)
	})
	if code != http.StatusAccepted {
		t.Fatalf("capacity refusal = %d, want 202", code)
	}
	if body["queued"] != true || body["reason"] == "" || body["reason"] == nil {
		t.Fatalf("body %v, want queued:true and a reason", body)
	}
}

// A job the Factory pairs no runner for is answered 200 and ignored: nothing starts it later, and an
// answer of 500 would have the Factory sent it again for ever.
func TestForgeWebhookIgnoresAJobNoRunnerIsPairedFor(t *testing.T) {
	code, body := deliverQueued(t, func(context.Context, cloud.JobEvent) (string, error) {
		return "", fmt.Errorf("platform job: %w", cloud.ErrRunnerRefused)
	})
	if code != http.StatusOK || body["ignored"] == nil || body["runner"] != nil {
		t.Fatalf("a refused pair = %d %v, want 200 ignored with no runner", code, body)
	}
}

// Any other launch failure is still a server error.
func TestForgeWebhookReportsARealLaunchFailure(t *testing.T) {
	code, _ := deliverQueued(t, func(context.Context, cloud.JobEvent) (string, error) {
		return "", errors.New("apiserver unreachable")
	})
	if code != http.StatusInternalServerError {
		t.Fatalf("launch failure = %d, want 500", code)
	}
}

// The delivery the Factory keeps says why no runner started, so an operator reads the cause
// on its page and not in a log: an org with no runner credential is named as one.
func TestForgeWebhookSaysWhyNoRunnerStarted(t *testing.T) {
	code, body := deliverQueued(t, func(context.Context, cloud.JobEvent) (string, error) {
		return "", errors.New("runner: the org has no runner credential:\n\"hanzo\" has none at orgs/hanzo/forge/runner/credential")
	})
	if code != http.StatusInternalServerError {
		t.Fatalf("launch failure = %d, want 500", code)
	}
	said, _ := json.Marshal(body)
	if want := "the org has no runner credential: \\\"hanzo\\\" has none at orgs/hanzo/forge/runner/credential"; !strings.Contains(string(said), want) {
		t.Fatalf("the delivery says %s, want it to name %q", said, want)
	}
}

// A launched runner is still answered 200 with its name.
func TestForgeWebhookNamesTheRunnerItLaunched(t *testing.T) {
	code, body := deliverQueued(t, func(context.Context, cloud.JobEvent) (string, error) {
		return "runner-forge-gui-7", nil
	})
	if code != http.StatusOK || body["runner"] != "runner-forge-gui-7" {
		t.Fatalf("launched = %d %v, want 200 naming the runner", code, body)
	}
}

// A queued job is a read of the Factory and a launch, and nothing more: no registration token is
// asked for, nobody is seated in a namespace's Owners team, and the job's runner is told the Factory's
// address and no credential. This holds whether the pair is one the Factory holds or not, and however
// many times the delivery is sent, so a delivery grants and revokes nothing on the Factory.
func TestAQueuedJobOnlyReadsTheForgeAndHandsTheLauncherNoCredential(t *testing.T) {
	for _, c := range []struct {
		name   string
		launch func(context.Context, cloud.JobEvent) (string, error)
	}{
		{"launched", func(context.Context, cloud.JobEvent) (string, error) { return "runner", nil }},
		{"unpaired", func(context.Context, cloud.JobEvent) (string, error) {
			return "", fmt.Errorf("platform job: %w", cloud.ErrRunnerRefused)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					mu.Lock()
					writes = append(writes, r.Method+" "+r.URL.Path)
					mu.Unlock()
				}
				http.NotFound(w, r)
			})
			var got []cloud.JobEvent
			for range 2 {
				deliverTo(t, h, func(ctx context.Context, ev cloud.JobEvent) (string, error) {
					got = append(got, ev)
					return c.launch(ctx, ev)
				})
			}
			mu.Lock()
			defer mu.Unlock()
			if len(writes) != 0 {
				t.Fatalf("a delivery wrote to the Factory: %v", writes)
			}
			if len(got) != 2 {
				t.Fatalf("launches = %d, want 2", len(got))
			}
			for _, ev := range got {
				if ev.Token != "" || ev.URL == "" {
					t.Fatalf("the launcher is handed %+v: the Factory's address and no credential", ev)
				}
			}
		})
	}
}
