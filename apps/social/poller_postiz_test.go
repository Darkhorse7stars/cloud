package social

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestPostizToPostNeverScheduled(t *testing.T) {
	po := &postizPost{
		ID: "p1", Content: "hi", Channel: "x", IntegrationID: "cmw8ytjjf0003luan9en61245",
	}
	p := postizToPost(po)
	if p.Status != statusMirrored || p.Origin != "postiz" || p.ScheduleAt != 0 {
		t.Fatalf("want mirrored/postiz/schedule_at=0, got status=%q origin=%q scheduleAt=%d", p.Status, p.Origin, p.ScheduleAt)
	}
	if p.Channel != "x" || p.ExternalIDPostiz != "p1" {
		t.Fatalf("channel/external = %q %q", p.Channel, p.ExternalIDPostiz)
	}
}

func TestPollerUpsertDedupesAndStaysMirrored(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("CLOUD_SOCIAL_POSTIZ_POLL_INTERVAL", "off")
		kc := newSocialKMS(t)
		_ = mountSocialWith(t, kc)
		ctx := context.Background()

		first, inserted, err := mounted.State.store.UpsertMirrored(ctx, postizToPost(&postizPost{
			ID: "pp1", Content: "c", Channel: "x", IntegrationID: "cmw8ytjjf0003luan9en61245",
		}))
		if err != nil || !inserted {
			t.Fatalf("first upsert: inserted=%v err=%v", inserted, err)
		}
		if first.Status != statusMirrored || first.Origin != "postiz" || first.ScheduleAt != 0 {
			t.Fatalf("first = %+v", first)
		}
		_, inserted, err = mounted.State.store.UpsertMirrored(ctx, postizToPost(&postizPost{
			ID: "pp1", Content: "c2", Channel: "x", IntegrationID: "cmw8ytjjf0003luan9en61245",
		}))
		if err != nil || inserted {
			t.Fatalf("second upsert should update: inserted=%v err=%v", inserted, err)
		}
		posts, err := mounted.State.store.ListPosts(ctx, "hanzo", statusMirrored, 10)
		if err != nil || len(posts) != 1 || posts[0].Content != "c2" {
			t.Fatalf("after dedupe: %#v err=%v", posts, err)
		}
	})
}

func TestPollPublicAPI(t *testing.T) {
	response := "[]"
	next := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "test-key" {
			t.Error("missing relay credential")
		}
		switch r.URL.Path {
		case "/api/public/v1/posts", "/api/public/v1/integrations", "/api/public/v1/notifications":
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if next != "" {
			w.Header().Set("Link", "<"+next+">; rel=\"next\"")
		}
		fmt.Fprint(w, response)
	}))
	defer srv.Close()
	old := postizBase
	postizBase = srv.URL
	t.Cleanup(func() { postizBase = old })
	p := &postizPoller{cl: srv.Client(), key: "test-key"}
	ctx := context.Background()
	for _, poll := range []func(context.Context) error{p.pollPosts, p.pollIntegrations, p.pollNotifications} {
		if err := poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	response = "<html>web app</html>"
	if err := p.pollNotifications(ctx); err == nil || !strings.Contains(err.Error(), "expected JSON") {
		t.Fatalf("HTML response: %v", err)
	}
	response = "[]"
	next = "?cursor=2"
	_, page, err := p.getPage(ctx, postizURL("/posts", nil))
	if err != nil || page != srv.URL+"/api/public/v1/posts?cursor=2" {
		t.Fatalf("next page = %q, %v", page, err)
	}
	next = "https://elsewhere.invalid/api/public/v1/posts"
	if _, _, err := p.getPage(ctx, postizURL("/posts", nil)); err == nil {
		t.Fatal("accepted a next page outside the relay")
	}
}
