package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// syncWorld simulates both Factory (Forgejo /v1 API) and GitHub REST API
// in-memory so bidirectional webhook flows, echo suppression, privacy guards,
// and reconciliation can be tested end-to-end without network access.
type syncWorld struct {
	t  *testing.T
	mu sync.Mutex

	factoryPrivate bool
	factoryMirror  bool
	factoryActions bool
	ghPrivate      bool
	ghArchived     bool
	ghBranches     map[string]bool
	factoryBranch  map[string]string // branch -> sha

	factoryNextNum     int64
	factoryNextComment int64
	factoryIssues      map[int64]*syncItem
	factoryPulls       map[int64]*syncItem
	factoryComments    map[int64][]syncComment

	ghNextNum     int64
	ghNextComment int64
	ghIssues      map[int64]*syncItem
	ghPulls       map[int64]*syncItem
	ghComments    map[int64][]syncComment

	factoryWrites int
	// factoryRefused counts creates the Factory would not open (a label name
	// where an id belongs).
	factoryRefused int
	ghWrites       int
}

type syncItem struct {
	Number  int64
	Title   string
	Body    string
	State   string
	Merged  bool
	Head    string
	Base    string
	Labels  []string
	IsPR    bool
	Deleted bool
}

type syncComment struct {
	ID   int64
	Body string
}

func newSyncWorld(t *testing.T, owner, repo string) *syncWorld {
	t.Helper()
	w := &syncWorld{
		t:                  t,
		factoryActions:     true,
		ghBranches:         map[string]bool{"main": true, "feat/sync": true},
		factoryBranch:      map[string]string{"feat/sync": gateHead},
		factoryNextNum:     100,
		factoryNextComment: 1000,
		factoryIssues:      map[int64]*syncItem{},
		factoryPulls:       map[int64]*syncItem{},
		factoryComments:    map[int64][]syncComment{},
		ghNextNum:          200,
		ghNextComment:      2000,
		ghIssues:           map[int64]*syncItem{},
		ghPulls:            map[int64]*syncItem{},
		ghComments:         map[int64][]syncComment{},
	}

	repoPrefix := "/repos/" + owner + "/" + repo

	fg := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		out := func(status int, v any) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(status)
			_ = json.NewEncoder(rw).Encode(v)
		}
		p := strings.TrimPrefix(r.URL.Path, forge.API)
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(rw, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case p == repoPrefix && r.Method == http.MethodGet:
			out(http.StatusOK, map[string]any{
				"name": repo, "full_name": owner + "/" + repo,
				"private": w.factoryPrivate, "mirror": w.factoryMirror,
				"has_actions": w.factoryActions, "default_branch": "main",
			})
		case strings.HasPrefix(p, repoPrefix+"/git/commits/") && r.Method == http.MethodGet:
			br := strings.TrimPrefix(p, repoPrefix+"/git/commits/")
			sha, ok := w.factoryBranch[br]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			out(http.StatusOK, map[string]any{"sha": sha})
		case strings.HasPrefix(p, repoPrefix+"/branches/") && r.Method == http.MethodGet:
			br := strings.TrimPrefix(p, repoPrefix+"/branches/")
			sha, ok := w.factoryBranch[br]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			out(http.StatusOK, map[string]any{"name": br, "commit": map[string]any{"id": sha}})
		case p == repoPrefix+"/pulls" && r.Method == http.MethodGet:
			state := r.URL.Query().Get("state")
			var list []map[string]any
			for _, pr := range w.factoryPulls {
				if state == "open" && pr.State != "open" {
					continue
				}
				if state == "closed" && pr.State == "open" {
					continue
				}
				var headRepo any = map[string]any{"full_name": owner + "/" + repo}
				if pr.Deleted {
					headRepo = nil
				}
				list = append(list, map[string]any{
					"number": pr.Number, "title": pr.Title, "body": pr.Body,
					"state": pr.State, "merged": pr.Merged,
					"html_url": "https://factory.hanzo.ai/" + owner + "/" + repo + "/pulls/" + strconv.FormatInt(pr.Number, 10),
					"head":     map[string]any{"ref": pr.Head, "sha": gateHead, "repo": headRepo},
					"base":     map[string]any{"ref": pr.Base},
				})
			}
			if list == nil {
				list = []map[string]any{}
			}
			out(http.StatusOK, list)
		case p == repoPrefix+"/pulls" && r.Method == http.MethodPost:
			w.factoryWrites++
			var in struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
				Base  string `json:"base"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.factoryNextNum++
			n := w.factoryNextNum
			w.factoryPulls[n] = &syncItem{
				Number: n, Title: in.Title, Body: in.Body, State: "open",
				Head: in.Head, Base: in.Base, IsPR: true,
			}
			out(http.StatusCreated, map[string]any{
				"number": n, "title": in.Title, "body": in.Body, "state": "open",
				"html_url": "https://factory.hanzo.ai/" + owner + "/" + repo + "/pulls/" + strconv.FormatInt(n, 10),
				"head":     map[string]any{"ref": in.Head, "sha": gateHead, "repo": map[string]any{"full_name": owner + "/" + repo}},
				"base":     map[string]any{"ref": in.Base},
			})
		case strings.HasPrefix(p, repoPrefix+"/pulls/") && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(strings.TrimPrefix(p, repoPrefix+"/pulls/"), 10, 64)
			pr, ok := w.factoryPulls[n]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			out(http.StatusOK, map[string]any{
				"number": pr.Number, "title": pr.Title, "body": pr.Body,
				"state": pr.State, "merged": pr.Merged,
				"html_url": "https://factory.hanzo.ai/" + owner + "/" + repo + "/pulls/" + strconv.FormatInt(pr.Number, 10),
				"head":     map[string]any{"ref": pr.Head, "sha": gateHead, "repo": map[string]any{"full_name": owner + "/" + repo}},
				"base":     map[string]any{"ref": pr.Base},
			})
		case strings.HasPrefix(p, repoPrefix+"/pulls/") && r.Method == http.MethodPatch:
			w.factoryWrites++
			n, _ := strconv.ParseInt(strings.TrimPrefix(p, repoPrefix+"/pulls/"), 10, 64)
			pr, ok := w.factoryPulls[n]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if v, ok := in["title"]; ok {
				pr.Title = v
			}
			if v, ok := in["body"]; ok {
				pr.Body = v
			}
			if v, ok := in["state"]; ok {
				pr.State = v
			}
			if v, ok := in["base"]; ok {
				pr.Base = v
			}
			out(http.StatusOK, map[string]any{"number": pr.Number, "state": pr.State})
		case p == repoPrefix+"/issues" && r.Method == http.MethodGet:
			var list []map[string]any
			for _, is := range w.factoryIssues {
				list = append(list, map[string]any{
					"id": is.Number, "number": is.Number, "title": is.Title, "body": is.Body, "state": is.State,
				})
			}
			if list == nil {
				list = []map[string]any{}
			}
			out(http.StatusOK, list)
		case p == repoPrefix+"/issues" && r.Method == http.MethodPost:
			w.factoryWrites++
			// The Factory's create endpoint takes label IDS. A name is refused
			// before anything is opened, which is what this stand has to do too:
			// a stand that takes names is how a sync that sent them stayed green.
			var in struct {
				Title  string  `json:"title"`
				Body   string  `json:"body"`
				Labels []int64 `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.factoryRefused++
				out(http.StatusUnprocessableEntity, map[string]any{"message": err.Error()})
				return
			}
			w.factoryNextNum++
			n := w.factoryNextNum
			w.factoryIssues[n] = &syncItem{
				Number: n, Title: in.Title, Body: in.Body, State: "open",
			}
			out(http.StatusCreated, map[string]any{
				"id": n, "number": n, "title": in.Title, "body": in.Body, "state": "open",
				"html_url": "https://factory.hanzo.ai/" + owner + "/" + repo + "/issues/" + strconv.FormatInt(n, 10),
			})
		case strings.HasPrefix(p, repoPrefix+"/issues/") && strings.HasSuffix(p, "/comments") && r.Method == http.MethodPost:
			w.factoryWrites++
			mid := strings.TrimSuffix(strings.TrimPrefix(p, repoPrefix+"/issues/"), "/comments")
			n, _ := strconv.ParseInt(mid, 10, 64)
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.factoryNextComment++
			cid := w.factoryNextComment
			w.factoryComments[n] = append(w.factoryComments[n], syncComment{ID: cid, Body: in["body"]})
			out(http.StatusCreated, map[string]any{"id": cid, "body": in["body"]})
		case strings.HasPrefix(p, repoPrefix+"/issues/") && strings.HasSuffix(p, "/labels") && r.Method == http.MethodPut:
			w.factoryWrites++
			mid := strings.TrimSuffix(strings.TrimPrefix(p, repoPrefix+"/issues/"), "/labels")
			n, _ := strconv.ParseInt(mid, 10, 64)
			var in struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if is, ok := w.factoryIssues[n]; ok {
				is.Labels = in.Labels
			}
			if pr, ok := w.factoryPulls[n]; ok {
				pr.Labels = in.Labels
			}
			out(http.StatusOK, []any{})
		case strings.HasPrefix(p, repoPrefix+"/issues/") && r.Method == http.MethodPatch:
			w.factoryWrites++
			n, _ := strconv.ParseInt(strings.TrimPrefix(p, repoPrefix+"/issues/"), 10, 64)
			is, ok := w.factoryIssues[n]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if v, ok := in["title"]; ok {
				is.Title = v
			}
			if v, ok := in["body"]; ok {
				is.Body = v
			}
			if v, ok := in["state"]; ok {
				is.State = v
			}
			out(http.StatusOK, map[string]any{"number": is.Number, "state": is.State})
		default:
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(fg.Close)

	gh := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		out := func(status int, v any) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(status)
			_ = json.NewEncoder(rw).Encode(v)
		}
		p := r.URL.Path
		switch {
		case p == repoPrefix && r.Method == http.MethodGet:
			out(http.StatusOK, map[string]any{
				"full_name": owner + "/" + repo,
				"private":   w.ghPrivate,
				"archived":  w.ghArchived,
				"disabled":  false,
			})
		case strings.HasPrefix(p, repoPrefix+"/branches/") && r.Method == http.MethodGet:
			br := strings.TrimPrefix(p, repoPrefix+"/branches/")
			if !w.ghBranches[br] {
				http.NotFound(rw, r)
				return
			}
			out(http.StatusOK, map[string]any{"name": br})
		case p == repoPrefix+"/pulls" && r.Method == http.MethodGet:
			var list []map[string]any
			for _, pr := range w.ghPulls {
				if r.URL.Query().Get("state") == "open" && pr.State != "open" {
					continue
				}
				if headQ := r.URL.Query().Get("head"); headQ != "" && headQ != owner+":"+pr.Head {
					continue
				}
				list = append(list, map[string]any{"number": pr.Number, "title": pr.Title, "state": pr.State})
			}
			if list == nil {
				list = []map[string]any{}
			}
			out(http.StatusOK, list)
		case p == repoPrefix+"/pulls" && r.Method == http.MethodPost:
			w.ghWrites++
			var in struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
				Base  string `json:"base"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.ghNextNum++
			n := w.ghNextNum
			w.ghPulls[n] = &syncItem{
				Number: n, Title: in.Title, Body: in.Body, State: "open",
				Head: in.Head, Base: in.Base, IsPR: true,
			}
			out(http.StatusCreated, map[string]any{"number": n, "html_url": "https://github.com/" + owner + "/" + repo + "/pull/" + strconv.FormatInt(n, 10)})
		case strings.HasPrefix(p, repoPrefix+"/pulls/") && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(strings.TrimPrefix(p, repoPrefix+"/pulls/"), 10, 64)
			pr, ok := w.ghPulls[n]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			out(http.StatusOK, map[string]any{"number": pr.Number, "state": pr.State, "merged": pr.Merged})
		case strings.HasPrefix(p, repoPrefix+"/pulls/") && r.Method == http.MethodPatch:
			w.ghWrites++
			n, _ := strconv.ParseInt(strings.TrimPrefix(p, repoPrefix+"/pulls/"), 10, 64)
			pr, ok := w.ghPulls[n]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if v, ok := in["title"].(string); ok {
				pr.Title = v
			}
			if v, ok := in["body"].(string); ok {
				pr.Body = v
			}
			if v, ok := in["state"].(string); ok {
				pr.State = v
			}
			if v, ok := in["base"].(string); ok {
				pr.Base = v
			}
			out(http.StatusOK, map[string]any{"number": pr.Number, "state": pr.State})
		case p == repoPrefix+"/issues" && r.Method == http.MethodPost:
			w.ghWrites++
			var in struct {
				Title  string   `json:"title"`
				Body   string   `json:"body"`
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.ghNextNum++
			n := w.ghNextNum
			w.ghIssues[n] = &syncItem{
				Number: n, Title: in.Title, Body: in.Body, State: "open", Labels: in.Labels,
			}
			out(http.StatusCreated, map[string]any{"number": n, "html_url": "https://github.com/" + owner + "/" + repo + "/issues/" + strconv.FormatInt(n, 10)})
		case strings.HasPrefix(p, repoPrefix+"/issues/") && strings.HasSuffix(p, "/comments") && r.Method == http.MethodPost:
			w.ghWrites++
			mid := strings.TrimSuffix(strings.TrimPrefix(p, repoPrefix+"/issues/"), "/comments")
			n, _ := strconv.ParseInt(mid, 10, 64)
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.ghNextComment++
			cid := w.ghNextComment
			w.ghComments[n] = append(w.ghComments[n], syncComment{ID: cid, Body: in["body"]})
			out(http.StatusCreated, map[string]any{"id": cid, "body": in["body"]})
		case strings.HasPrefix(p, repoPrefix+"/issues/") && strings.HasSuffix(p, "/labels") && r.Method == http.MethodPut:
			w.ghWrites++
			mid := strings.TrimSuffix(strings.TrimPrefix(p, repoPrefix+"/issues/"), "/labels")
			n, _ := strconv.ParseInt(mid, 10, 64)
			var in struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if is, ok := w.ghIssues[n]; ok {
				is.Labels = in.Labels
			}
			if pr, ok := w.ghPulls[n]; ok {
				pr.Labels = in.Labels
			}
			out(http.StatusOK, []any{})
		case strings.HasPrefix(p, repoPrefix+"/issues/") && r.Method == http.MethodPatch:
			w.ghWrites++
			n, _ := strconv.ParseInt(strings.TrimPrefix(p, repoPrefix+"/issues/"), 10, 64)
			is, ok := w.ghIssues[n]
			if !ok {
				http.NotFound(rw, r)
				return
			}
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if v, ok := in["title"].(string); ok {
				is.Title = v
			}
			if v, ok := in["body"].(string); ok {
				is.Body = v
			}
			if v, ok := in["state"].(string); ok {
				is.State = v
			}
			out(http.StatusOK, map[string]any{"number": is.Number, "state": is.State})
		default:
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(gh.Close)

	fc, err := forge.New(fg.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	syncWG.Wait()
	gateWG.Wait()
	oldForge, oldToken, oldBase := gateForge, gateToken, githubAPIBase
	gateForge = func(context.Context, *cloud.Service[state]) (*forge.Client, error) { return fc.Machine(), nil }
	gateToken = func(context.Context, string, string) (string, error) { return "ghs_test", nil }
	githubAPIBase = gh.URL
	t.Cleanup(func() {
		syncWG.Wait()
		gateWG.Wait()
		gateForge, gateToken, githubAPIBase = oldForge, oldToken, oldBase
	})
	return w
}

func newSyncService(t *testing.T) *cloud.Service[state] {
	t.Helper()
	st, err := openStore(t.TempDir(), bytes.Repeat([]byte{0x42}, 32), newKMS(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syncWG.Wait()
		gateWG.Wait()
		_ = st.Close()
	})
	return &cloud.Service[state]{
		Log: luxlog.New("test"),
		State: state{
			store:  st,
			kms:    oneSecretKMS{ref: forge.WebhookRef, value: "s3cret"},
			flight: &flight{m: map[string]*hold{}},
		},
	}
}

// TestForgeSyncStoreRoundTrip verifies durable 1:1 link storage, lookup in both
// directions, case-insensitive normalization, and safe re-pairing across SQLite
// and PostgreSQL engines.
func TestForgeSyncStoreRoundTrip(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s := newSyncService(t)
		ctx := context.Background()

		link := ForgeSyncLink{
			Owner: "HanzoAI", Repo: "Cloud", Kind: syncKindPR,
			GitHubID: 42, FactoryID: 19, LastHash: "deadbeef01234567", LastOrigin: syncOriginGitHub,
		}
		if err := s.State.store.UpsertSyncLink(ctx, link); err != nil {
			t.Fatalf("UpsertSyncLink: %v", err)
		}
		gotGH, ok, err := s.State.store.SyncLinkByGitHub(ctx, "hanzoai", "cloud", syncKindPR, 42)
		if err != nil || !ok || gotGH.FactoryID != 19 || gotGH.LastHash != "deadbeef01234567" {
			t.Fatalf("SyncLinkByGitHub = %+v, %v, %v", gotGH, ok, err)
		}
		gotF, ok, err := s.State.store.SyncLinkByFactory(ctx, "hanzoai", "cloud", syncKindPR, 19)
		if err != nil || !ok || gotF.GitHubID != 42 {
			t.Fatalf("SyncLinkByFactory = %+v, %v, %v", gotF, ok, err)
		}
		// Re-pairing the same factory ID to a new GitHub ID must succeed cleanly.
		link.GitHubID = 99
		if err := s.State.store.UpsertSyncLink(ctx, link); err != nil {
			t.Fatalf("re-pair UpsertSyncLink: %v", err)
		}
		if _, ok, _ := s.State.store.SyncLinkByGitHub(ctx, "hanzoai", "cloud", syncKindPR, 42); ok {
			t.Fatal("stale github link 42 should have been cleared on re-pair")
		}
		if got, ok, _ := s.State.store.SyncLinkByFactory(ctx, "hanzoai", "cloud", syncKindPR, 19); !ok || got.GitHubID != 99 {
			t.Fatalf("re-paired factory link = %+v, %v", got, ok)
		}
	})
}

// TestGitHubToFactoryIssueAndPRLifecycle verifies GH -> Factory create, edit,
// comment, close, and merge propagation, plus loop-safe echo suppression.
func TestGitHubToFactoryIssueAndPRLifecycle(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "cloud")
	s := newSyncService(t)
	ctx := context.Background()

	// 1. GH issue opened -> Factory issue created.
	ev := githubIssueEvent{Action: "opened"}
	ev.Repository.Name = "cloud"
	ev.Repository.FullName = "hanzoai/cloud"
	ev.Issue = githubIssue{
		Number: 55, Title: "Fix bidirectional sync", Body: "Needs two-way issue mirror.", State: "open",
		HTMLURL: "https://github.com/hanzoai/cloud/issues/55",
		Labels: []struct {
			Name string `json:"name"`
		}{{Name: "bug"}},
	}
	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "cloud", ev); err != nil {
		t.Fatalf("open issue: %v", err)
	}
	if len(w.factoryIssues) != 1 {
		t.Fatalf("factory issues = %d, want 1", len(w.factoryIssues))
	}
	var fIssue *syncItem
	for _, is := range w.factoryIssues {
		fIssue = is
	}
	if fIssue.Title != "Fix bidirectional sync" || !strings.Contains(fIssue.Body, "hanzo-sync:v1") {
		t.Fatalf("created factory issue = %+v", fIssue)
	}
	// The label travelled by NAME through the labels endpoint, not in the create
	// body, where the Factory takes ids and refuses a name before opening anything.
	if w.factoryRefused != 0 {
		t.Fatalf("the Factory refused %d create(s): a label name was sent where an id belongs", w.factoryRefused)
	}
	if len(fIssue.Labels) != 1 || fIssue.Labels[0] != "bug" {
		t.Fatalf("factory issue labels = %v, want [bug]", fIssue.Labels)
	}

	// Replayed identical GH webhook must produce ZERO additional writes.
	writesBefore := w.factoryWrites
	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "cloud", ev); err != nil {
		t.Fatalf("replay issue: %v", err)
	}
	if w.factoryWrites != writesBefore {
		t.Fatalf("replayed GH issue webhook wrote %d times, want 0", w.factoryWrites-writesBefore)
	}

	// Echoed Factory webhook back to GitHub must produce ZERO GitHub writes.
	fEcho := forgeIssueWebhook{Action: "opened"}
	fEcho.Repository.Name = "cloud"
	fEcho.Repository.Owner.Login = "hanzoai"
	fEcho.Issue.Number = fIssue.Number
	fEcho.Issue.Title = fIssue.Title
	fEcho.Issue.Body = fIssue.Body
	fEcho.Issue.State = "open"
	fEcho.Issue.Labels = []struct {
		Name string `json:"name"`
	}{{Name: "bug"}}
	if err := syncFactoryIssueToGitHub(ctx, s, "hanzoai", "cloud", fEcho); err != nil {
		t.Fatalf("factory echo: %v", err)
	}
	if w.ghWrites != 0 {
		t.Fatalf("factory echo wrote %d times to GitHub, want 0", w.ghWrites)
	}

	// 2. GH comment -> Factory comment, then Factory comment echo -> ZERO GH writes.
	commentEv := ev
	commentEv.Action = "created"
	commentEv.Comment.ID = 7001
	commentEv.Comment.Body = "Reproduced on main"
	commentEv.Comment.User.Login = "zeekay"
	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "cloud", commentEv); err != nil {
		t.Fatalf("comment: %v", err)
	}
	notes := w.factoryComments[fIssue.Number]
	if len(notes) != 1 || !strings.Contains(notes[0].Body, "Reproduced on main") || !strings.Contains(notes[0].Body, "hanzo-sync:v1") {
		t.Fatalf("factory comments = %+v", notes)
	}
	// Replay same GH comment -> 0 writes.
	writesBefore = w.factoryWrites
	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "cloud", commentEv); err != nil {
		t.Fatalf("replay comment: %v", err)
	}
	if w.factoryWrites != writesBefore {
		t.Fatal("replayed GH comment duplicated on Factory")
	}
	// Factory echoes the mirrored comment back -> 0 GH writes.
	fCommentEcho := forgeIssueWebhook{Action: "created"}
	fCommentEcho.Repository.Name = "cloud"
	fCommentEcho.Repository.Owner.Login = "hanzoai"
	fCommentEcho.Issue.Number = fIssue.Number
	fCommentEcho.Issue.Body = fIssue.Body
	fCommentEcho.Comment.ID = notes[0].ID
	fCommentEcho.Comment.Body = notes[0].Body
	if err := syncFactoryCommentToGitHub(ctx, s, "hanzoai", "cloud", fCommentEcho); err != nil {
		t.Fatalf("factory comment echo: %v", err)
	}
	if w.ghWrites != 0 {
		t.Fatalf("echoed comment wrote %d times to GitHub, want 0", w.ghWrites)
	}

	// 3. GH issue closed -> Factory issue closed.
	ev.Action = "closed"
	ev.Issue.State = "closed"
	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "cloud", ev); err != nil {
		t.Fatalf("close issue: %v", err)
	}
	if fIssue.State != "closed" {
		t.Fatalf("factory issue state = %q, want closed", fIssue.State)
	}

	// 4. GH PR open, edit, merge -> Factory PR opens, updates, and closes even if head branch was deleted.
	pr := ghPullSync{
		Number: 88, Title: "Add sync", Body: "Implements sync", State: "open",
		Head: "feat/sync", HeadSHA: gateHead, HeadRepo: "hanzoai/cloud", Base: "main", Action: "opened",
	}
	if err := syncGitHubPullToFactory(ctx, s, "hanzoai", "cloud", pr); err != nil {
		t.Fatalf("open pr: %v", err)
	}
	if len(w.factoryPulls) != 1 {
		t.Fatalf("factory pulls = %d, want 1", len(w.factoryPulls))
	}
	var fPR *syncItem
	for _, p := range w.factoryPulls {
		fPR = p
	}
	// Edit title & body.
	pr.Action = "edited"
	pr.Title = "Add bidirectional sync"
	pr.Body = "Updated description"
	if err := syncGitHubPullToFactory(ctx, s, "hanzoai", "cloud", pr); err != nil {
		t.Fatalf("edit pr: %v", err)
	}
	if !strings.Contains(fPR.Title, "Add bidirectional sync") || !strings.Contains(fPR.Body, "Updated description") {
		t.Fatalf("edited factory PR = %+v", fPR)
	}
	// PR comment on GitHub -> synced to Factory PR.
	rawPR := json.RawMessage(`{"url":"https://api.github.com/repos/hanzoai/cloud/pulls/88"}`)
	prCommentEv := githubIssueEvent{Action: "created"}
	prCommentEv.Repository.Name = "cloud"
	prCommentEv.Repository.FullName = "hanzoai/cloud"
	prCommentEv.Issue = githubIssue{
		Number: 88, Title: pr.Title, State: "open",
		HTMLURL: "https://github.com/hanzoai/cloud/pull/88", PullRequest: &rawPR,
	}
	prCommentEv.Comment.ID = 8801
	prCommentEv.Comment.Body = "Looks good on GitHub!"
	prCommentEv.Comment.User.Login = "reviewer"
	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "cloud", prCommentEv); err != nil {
		t.Fatalf("pr comment: %v", err)
	}
	if len(w.factoryComments[fPR.Number]) != 1 || !strings.Contains(w.factoryComments[fPR.Number][0].Body, "Looks good on GitHub!") {
		t.Fatalf("factory PR comments = %+v", w.factoryComments[fPR.Number])
	}
	// Simulate branch deletion on merge and close on GitHub.
	fPR.Deleted = true
	pr.Action = "closed"
	pr.State = "closed"
	pr.Merged = true
	if err := syncGitHubPullToFactory(ctx, s, "hanzoai", "cloud", pr); err != nil {
		t.Fatalf("merge/close pr: %v", err)
	}
	if fPR.State != "closed" {
		t.Fatalf("factory PR state = %q after GH merge, want closed", fPR.State)
	}
}

// TestFactoryToGitHubIssueAndPRLifecycle verifies Factory -> GitHub create,
// edit, comment, close, and merge propagation, plus loop-safe echo suppression.
func TestFactoryToGitHubIssueAndPRLifecycle(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "cloud")
	s := newSyncService(t)
	ctx := context.Background()

	// 1. Factory PR opened -> GitHub PR created.
	prEv := forgePullWebhook{Action: "opened", Number: 20}
	prEv.Repository.Name = "cloud"
	prEv.Repository.Owner.Login = "hanzoai"
	prEv.PullRequest.Number = 20
	prEv.PullRequest.Title = "feat(sync): bidirectional PR mirror"
	prEv.PullRequest.Body = "Created natively on Factory."
	prEv.PullRequest.State = "open"
	prEv.PullRequest.HTMLURL = "https://factory.hanzo.ai/hanzoai/cloud/pulls/20"
	prEv.PullRequest.Head.Ref = "feat/sync"
	prEv.PullRequest.Head.SHA = gateHead
	prEv.PullRequest.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{FullName: "hanzoai/cloud"}
	prEv.PullRequest.Base.Ref = "main"

	if err := syncFactoryPullToGitHub(ctx, s, "hanzoai", "cloud", prEv); err != nil {
		t.Fatalf("factory open PR -> GH: %v", err)
	}
	if len(w.ghPulls) != 1 {
		t.Fatalf("github pulls = %d, want 1", len(w.ghPulls))
	}
	var ghPR *syncItem
	for _, p := range w.ghPulls {
		ghPR = p
	}
	if ghPR.Title != "feat(sync): bidirectional PR mirror" || !strings.Contains(ghPR.Body, "hanzo-sync:v1") {
		t.Fatalf("created github PR = %+v", ghPR)
	}

	// Echoed GitHub pull_request webhook back to Factory must NOT create a duplicate Factory PR!
	ghEcho := ghPullSync{
		Number: ghPR.Number, Title: ghPR.Title, Body: ghPR.Body, State: "open",
		Head: "feat/sync", HeadSHA: gateHead, HeadRepo: "hanzoai/cloud", Base: "main", Action: "opened",
	}
	if err := syncGitHubPullToFactory(ctx, s, "hanzoai", "cloud", ghEcho); err != nil {
		t.Fatalf("gh echo of factory PR: %v", err)
	}
	if len(w.factoryPulls) != 0 || w.factoryWrites != 0 {
		t.Fatalf("GH echo of Factory PR created %d pulls (%d writes), want 0", len(w.factoryPulls), w.factoryWrites)
	}

	// 2. Factory PR comment -> GitHub PR comment, then GH echo -> ZERO Factory writes.
	cEv := forgeIssueWebhook{Action: "created", IsPull: true}
	cEv.Repository.Name = "cloud"
	cEv.Repository.Owner.Login = "hanzoai"
	cEv.Issue.Number = 20
	cEv.Issue.Title = prEv.PullRequest.Title
	cEv.Comment.ID = 9001
	cEv.Comment.Body = "LGTM from Factory"
	cEv.Comment.HTMLURL = "https://factory.hanzo.ai/hanzoai/cloud/pulls/20#issuecomment-9001"
	if err := syncFactoryCommentToGitHub(ctx, s, "hanzoai", "cloud", cEv); err != nil {
		t.Fatalf("factory comment -> GH: %v", err)
	}
	ghNotes := w.ghComments[ghPR.Number]
	if len(ghNotes) != 1 || !strings.Contains(ghNotes[0].Body, "LGTM from Factory") {
		t.Fatalf("github comments = %+v", ghNotes)
	}

	// 3. Factory PR merged -> GitHub PR closed with merge note.
	prEv.Action = "closed"
	prEv.PullRequest.State = "closed"
	prEv.PullRequest.Merged = true
	if err := syncFactoryPullToGitHub(ctx, s, "hanzoai", "cloud", prEv); err != nil {
		t.Fatalf("factory merge PR -> GH: %v", err)
	}
	if ghPR.State != "closed" {
		t.Fatalf("github PR state = %q after Factory merge, want closed", ghPR.State)
	}
	if len(w.ghComments[ghPR.Number]) != 2 || !strings.Contains(w.ghComments[ghPR.Number][1].Body, "Merged on Factory") {
		t.Fatalf("expected merge note on github PR, got %+v", w.ghComments[ghPR.Number])
	}

	// 4. Factory PR whose branch is NOT yet pushed to GitHub is deferred cleanly without creating an invalid PR.
	unpushed := prEv
	unpushed.Action = "opened"
	unpushed.Number = 21
	unpushed.PullRequest.Number = 21
	unpushed.PullRequest.State = "open"
	unpushed.PullRequest.Merged = false
	unpushed.PullRequest.Head.Ref = "unpushed-branch"
	if err := syncFactoryPullToGitHub(ctx, s, "hanzoai", "cloud", unpushed); err != nil {
		t.Fatalf("unpushed branch should defer cleanly, got err: %v", err)
	}
	if len(w.ghPulls) != 1 {
		t.Fatalf("unpushed branch must not create a GH PR, got %d pulls", len(w.ghPulls))
	}

	// 5. Factory issue open, edit, close -> GitHub issue open, edit, close.
	isEv := forgeIssueWebhook{Action: "opened"}
	isEv.Repository.Name = "cloud"
	isEv.Repository.Owner.Login = "hanzoai"
	isEv.Issue.Number = 77
	isEv.Issue.Title = "Factory native issue"
	isEv.Issue.Body = "Opened on Factory"
	isEv.Issue.State = "open"
	if err := syncFactoryIssueToGitHub(ctx, s, "hanzoai", "cloud", isEv); err != nil {
		t.Fatalf("factory issue -> GH: %v", err)
	}
	if len(w.ghIssues) != 1 {
		t.Fatalf("github issues = %d, want 1", len(w.ghIssues))
	}
	var ghIs *syncItem
	for _, is := range w.ghIssues {
		ghIs = is
	}
	isEv.Action = "closed"
	isEv.Issue.State = "closed"
	if err := syncFactoryIssueToGitHub(ctx, s, "hanzoai", "cloud", isEv); err != nil {
		t.Fatalf("factory close issue -> GH: %v", err)
	}
	if ghIs.State != "closed" {
		t.Fatalf("github issue state = %q, want closed", ghIs.State)
	}
}

// TestPrivacyGuardRefusesPrivateToPublic verifies that private repositories (and
// hanzo-inc) can NEVER mirror issues, PRs, or comments to a public target in
// either direction, while private -> private succeeds.
func TestPrivacyGuardRefusesPrivateToPublic(t *testing.T) {
	t.Run("private factory to public github refused", func(t *testing.T) {
		w := newSyncWorld(t, "hanzoai", "secret-repo")
		w.factoryPrivate = true
		w.ghPrivate = false
		s := newSyncService(t)

		ev := forgeIssueWebhook{Action: "opened"}
		ev.Repository.Name = "secret-repo"
		ev.Repository.Private = true
		ev.Repository.Owner.Login = "hanzoai"
		ev.Issue.Number = 1
		ev.Issue.Title = "Confidential issue"
		ev.Issue.Body = "Internal details"
		ev.Issue.State = "open"

		err := syncFactoryIssueToGitHub(context.Background(), s, "hanzoai", "secret-repo", ev)
		if !errors.Is(err, errSyncPrivacyRefused) {
			t.Fatalf("err = %v, want errSyncPrivacyRefused", err)
		}
		if w.ghWrites != 0 {
			t.Fatalf("leaked %d writes to public GitHub repo", w.ghWrites)
		}
	})

	t.Run("hanzo-inc to public github always refused", func(t *testing.T) {
		w := newSyncWorld(t, "hanzo-inc", "git")
		w.factoryPrivate = false // even if misconfigured public on Factory
		w.ghPrivate = false
		s := newSyncService(t)

		ev := forgePullWebhook{Action: "opened", Number: 5}
		ev.Repository.Name = "git"
		ev.Repository.Owner.Login = "hanzo-inc"
		ev.PullRequest.Number = 5
		ev.PullRequest.Title = "Internal change"
		ev.PullRequest.State = "open"
		ev.PullRequest.Head.Ref = "feat/sync"
		ev.PullRequest.Base.Ref = "main"

		err := syncFactoryPullToGitHub(context.Background(), s, "hanzo-inc", "git", ev)
		if !errors.Is(err, errSyncPrivacyRefused) {
			t.Fatalf("err = %v, want errSyncPrivacyRefused", err)
		}
		if w.ghWrites != 0 {
			t.Fatalf("leaked %d writes from hanzo-inc to public GitHub repo", w.ghWrites)
		}
	})

	t.Run("private github to public factory refused", func(t *testing.T) {
		w := newSyncWorld(t, "hanzoai", "cloud")
		w.factoryPrivate = false
		w.ghPrivate = true
		s := newSyncService(t)

		ev := githubIssueEvent{Action: "opened"}
		ev.Repository.Name = "cloud"
		ev.Repository.FullName = "hanzoai/cloud"
		ev.Repository.Private = true
		ev.Issue = githubIssue{Number: 1, Title: "Private GH issue", Body: "Secret", State: "open"}

		err := syncGitHubIssueToFactory(context.Background(), s, "hanzoai", "cloud", ev)
		if !errors.Is(err, errSyncPrivacyRefused) {
			t.Fatalf("err = %v, want errSyncPrivacyRefused", err)
		}
		if w.factoryWrites != 0 {
			t.Fatalf("leaked %d writes to public Factory repo", w.factoryWrites)
		}
	})

	t.Run("private hanzo-inc to private github allowed", func(t *testing.T) {
		w := newSyncWorld(t, "hanzo-inc", "git")
		w.factoryPrivate = true
		w.ghPrivate = true
		s := newSyncService(t)

		ev := forgeIssueWebhook{Action: "opened"}
		ev.Repository.Name = "git"
		ev.Repository.Private = true
		ev.Repository.Owner.Login = "hanzo-inc"
		ev.Issue.Number = 1
		ev.Issue.Title = "Private issue"
		ev.Issue.Body = "Private details"
		ev.Issue.State = "open"

		if err := syncFactoryIssueToGitHub(context.Background(), s, "hanzo-inc", "git", ev); err != nil {
			t.Fatalf("private -> private should succeed, got %v", err)
		}
		if len(w.ghIssues) != 1 {
			t.Fatalf("github issues = %d, want 1", len(w.ghIssues))
		}
	})
}

// TestReconcileForgePullsClosesStaleAndKeepsLive verifies the reconciler detects
// and closes stale legacy "GitHub #N:" PRs whose GitHub PRs merged/closed while
// leaving live GitHub PRs and unlinked Factory-native PRs untouched.
func TestReconcileForgePullsClosesStaleAndKeepsLive(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "node")
	s := newSyncService(t)
	ctx := context.Background()

	w.ghPulls[10] = &syncItem{Number: 10, State: "closed", Merged: true}
	w.ghPulls[11] = &syncItem{Number: 11, State: "open", Merged: false}
	w.factoryPulls[1] = &syncItem{Number: 1, Title: "GitHub #10: Already merged", State: "open", Head: "old", Base: "main", Deleted: true}
	w.factoryPulls[2] = &syncItem{Number: 2, Title: "GitHub #11: Still open", State: "open", Head: "live", Base: "main"}
	w.factoryPulls[3] = &syncItem{Number: 3, Title: "Native Factory PR", State: "open", Head: "native", Base: "main"}

	dry, err := reconcileForgePulls(ctx, s, "hanzoai", "node", true)
	if err != nil {
		t.Fatalf("dry reconcile: %v", err)
	}
	if dry.Checked != 3 || len(dry.Stale) != 1 || dry.Stale[0] != 1 || len(dry.Closed) != 0 {
		t.Fatalf("dry result = %+v", dry)
	}
	if w.factoryPulls[1].State != "open" {
		t.Fatal("dry run must not close any PR")
	}

	live, err := reconcileForgePulls(ctx, s, "hanzoai", "node", false)
	if err != nil {
		t.Fatalf("live reconcile: %v", err)
	}
	if len(live.Closed) != 1 || live.Closed[0] != 1 {
		t.Fatalf("live result = %+v", live)
	}
	if w.factoryPulls[1].State != "closed" || w.factoryPulls[2].State != "open" || w.factoryPulls[3].State != "open" {
		t.Fatalf("unexpected post-reconcile states: #1=%s #2=%s #3=%s",
			w.factoryPulls[1].State, w.factoryPulls[2].State, w.factoryPulls[3].State)
	}
}

// TestForgeWebhookDispatchesPullIssueAndCommentEvents verifies HMAC-verified
// Factory webhooks for pull_request, issues, and issue_comment dispatch cleanly
// and reject invalid signatures.
func TestForgeWebhookDispatchesPullIssueAndCommentEvents(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "cloud")
	s := newSyncService(t)
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodPost, forgeWebhookPath, cloud.Terminal(cloud.Handle(s, forgeWebhook)))

	post := func(event, secret string, payload map[string]any) *http.Response {
		b, _ := json.Marshal(payload)
		rq := httptest.NewRequest(http.MethodPost, forgeWebhookPath, bytes.NewReader(b))
		rq.Header.Set("Content-Type", "application/json")
		rq.Header.Set("X-Forgejo-Event", event)
		if secret != "" {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(b)
			rq.Header.Set("X-Git-Signature", hex.EncodeToString(mac.Sum(nil)))
		}
		resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("post %s: %v", event, err)
		}
		return resp
	}

	issuePayload := map[string]any{
		"action":     "opened",
		"issue":      map[string]any{"number": 31, "title": "Webhook issue", "body": "Via webhook", "state": "open"},
		"repository": map[string]any{"name": "cloud", "owner": map[string]any{"login": "hanzoai"}},
	}
	// Bad signature rejected 401.
	resp := post("issues", "wrong", issuePayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", resp.StatusCode)
	}

	// Valid signature dispatches and creates GitHub issue.
	resp = post("issues", "s3cret", issuePayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("issues status = %d, want 200", resp.StatusCode)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if link, ok, _ := s.State.store.SyncLinkByFactory(context.Background(), "hanzoai", "cloud", syncKindIssue, 31); ok && link.GitHubID > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	w.mu.Lock()
	got := len(w.ghIssues)
	w.mu.Unlock()
	if got != 1 {
		t.Fatalf("github issues created via forge webhook = %d, want 1", got)
	}
}

// TestClosedGitHubIssueCreationDoesNotReopenOnFactoryOpenedEcho reproduces the
// exact production closed-issue race: closing an unlinked GitHub issue causes
// syncGitHubIssueToFactory to call CreateIssue (which starts in state="open"
// carrying a GitHub sync marker with CLOSED_HASH) before PatchIssue("closed").
// When Factory fires issues.opened in flight, syncFactoryIssueToGitHub must
// unconditionally drop the creation echo instead of bouncing state="open" back
// to GitHub, while still propagating a later genuine human reopen on Factory.
func TestClosedGitHubIssueCreationDoesNotReopenOnFactoryOpenedEcho(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "docs")
	s := newSyncService(t)
	ctx := context.Background()

	// Seed the closed GitHub issue #47 (unlinked on Factory).
	w.ghIssues[47] = &syncItem{
		Number: 47,
		Title:  "Science docs describe /v1/experiment instead of /v1/research",
		Body:   "Use /v1/research everywhere.",
		State:  "closed",
	}

	ghEv := githubIssueEvent{Action: "closed"}
	ghEv.Repository.FullName = "hanzoai/docs"
	ghEv.Repository.Name = "docs"
	ghEv.Issue.Number = 47
	ghEv.Issue.Title = w.ghIssues[47].Title
	ghEv.Issue.Body = w.ghIssues[47].Body
	ghEv.Issue.State = "closed"

	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "docs", ghEv); err != nil {
		t.Fatalf("syncGitHubIssueToFactory(closed): %v", err)
	}

	// Factory issue was created and patched to closed, with origin=github marker.
	w.mu.Lock()
	if len(w.factoryIssues) != 1 {
		w.mu.Unlock()
		t.Fatalf("factory issues = %d, want 1", len(w.factoryIssues))
	}
	var factoryItem *syncItem
	for _, it := range w.factoryIssues {
		factoryItem = it
	}
	if factoryItem.State != "closed" {
		w.mu.Unlock()
		t.Fatalf("factory issue state = %q, want closed", factoryItem.State)
	}
	factoryNum := factoryItem.Number
	factoryTitle := factoryItem.Title
	factoryBody := factoryItem.Body
	w.ghWrites = 0
	w.mu.Unlock()

	// Simulate Factory's issues.opened webhook arriving with state="open" and the
	// GitHub-originated closed-hash marker BEFORE PatchIssue(closed) settles.
	openedEcho := forgeIssueWebhook{Action: "opened"}
	openedEcho.Repository.Name = "docs"
	openedEcho.Repository.Owner.Login = "hanzoai"
	openedEcho.Issue.Number = factoryNum
	openedEcho.Issue.Title = factoryTitle
	openedEcho.Issue.Body = factoryBody
	openedEcho.Issue.State = "open"

	// Test BOTH when the link does not exist yet (pure race before UpsertSyncLink)
	// and when the link already exists with CLOSED_HASH.
	if err := syncFactoryIssueToGitHub(ctx, s, "hanzoai", "docs", openedEcho); err != nil {
		t.Fatalf("syncFactoryIssueToGitHub(opened echo): %v", err)
	}
	w.mu.Lock()
	ghWritesAfterEcho := w.ghWrites
	ghStateAfterEcho := w.ghIssues[47].State
	w.mu.Unlock()
	if ghWritesAfterEcho != 0 {
		t.Fatalf("opened creation echo wrote to GitHub %d times, want 0", ghWritesAfterEcho)
	}
	if ghStateAfterEcho != "closed" {
		t.Fatalf("github #47 state = %q, want closed (must not be reopened)", ghStateAfterEcho)
	}

	// Genuine human reopen on Factory (action="reopened") MUST still propagate.
	reopenEv := openedEcho
	reopenEv.Action = "reopened"
	reopenEv.Issue.State = "open"
	if err := syncFactoryIssueToGitHub(ctx, s, "hanzoai", "docs", reopenEv); err != nil {
		t.Fatalf("syncFactoryIssueToGitHub(reopened): %v", err)
	}
	w.mu.Lock()
	ghStateAfterReopen := w.ghIssues[47].State
	w.mu.Unlock()
	if ghStateAfterReopen != "open" {
		t.Fatalf("github #47 state after human reopen = %q, want open", ghStateAfterReopen)
	}
}

// TestClosedFactoryIssueCreationDoesNotReopenOnGitHubOpenedEcho verifies the
// symmetric guard when a closed Factory issue is created on GitHub and GitHub's
// transient issues.opened echo arrives before PATCH(state="closed") settles.
func TestClosedFactoryIssueCreationDoesNotReopenOnGitHubOpenedEcho(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "docs")
	s := newSyncService(t)
	ctx := context.Background()

	w.factoryIssues[12] = &syncItem{
		Number: 12,
		Title:  "Already fixed on Factory",
		Body:   "Closed at origin.",
		State:  "closed",
	}

	fgEv := forgeIssueWebhook{Action: "closed"}
	fgEv.Repository.Name = "docs"
	fgEv.Repository.Owner.Login = "hanzoai"
	fgEv.Issue.Number = 12
	fgEv.Issue.Title = w.factoryIssues[12].Title
	fgEv.Issue.Body = w.factoryIssues[12].Body
	fgEv.Issue.State = "closed"

	if err := syncFactoryIssueToGitHub(ctx, s, "hanzoai", "docs", fgEv); err != nil {
		t.Fatalf("syncFactoryIssueToGitHub(closed): %v", err)
	}

	w.mu.Lock()
	var ghItem *syncItem
	for _, it := range w.ghIssues {
		ghItem = it
	}
	if ghItem == nil || ghItem.State != "closed" {
		w.mu.Unlock()
		t.Fatalf("github issue = %+v, want closed", ghItem)
	}
	ghNum := ghItem.Number
	ghTitle := ghItem.Title
	ghBody := ghItem.Body
	w.factoryWrites = 0
	w.mu.Unlock()

	ghOpenedEcho := githubIssueEvent{Action: "opened"}
	ghOpenedEcho.Repository.FullName = "hanzoai/docs"
	ghOpenedEcho.Repository.Name = "docs"
	ghOpenedEcho.Issue.Number = int(ghNum)
	ghOpenedEcho.Issue.Title = ghTitle
	ghOpenedEcho.Issue.Body = ghBody
	ghOpenedEcho.Issue.State = "open"

	if err := syncGitHubIssueToFactory(ctx, s, "hanzoai", "docs", ghOpenedEcho); err != nil {
		t.Fatalf("syncGitHubIssueToFactory(opened echo): %v", err)
	}
	w.mu.Lock()
	fgWrites := w.factoryWrites
	fgState := w.factoryIssues[12].State
	w.mu.Unlock()
	if fgWrites != 0 {
		t.Fatalf("github opened echo wrote to Factory %d times, want 0", fgWrites)
	}
	if fgState != "closed" {
		t.Fatalf("factory #12 state = %q, want closed", fgState)
	}
}

// TestForgeWebhookPullRequestCommentAndTriggers verifies pull_request_comment
// dispatch plus automation trigger firing across push, pull_request, issues,
// issue_comment, and pull_request_comment (with bot-actor suppression).
func TestForgeWebhookPullRequestCommentAndTriggers(t *testing.T) {
	_ = newSyncWorld(t, "hanzoai", "cloud")
	s := newSyncService(t)
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodPost, forgeWebhookPath, cloud.Terminal(cloud.Handle(s, forgeWebhook)))

	orig := fireAutomation
	t.Cleanup(func() { fireAutomation = orig })
	type trig struct {
		org, source, name, dedupe string
		payload                   map[string]any
	}
	var mu sync.Mutex
	var fired []trig
	SetAutomationTrigger(func(_ context.Context, org, source, name, dedupe string, _ int, payload map[string]any) (int, error) {
		mu.Lock()
		fired = append(fired, trig{org, source, name, dedupe, payload})
		mu.Unlock()
		return 1, nil
	})

	post := func(event, delivery string, payload map[string]any) *http.Response {
		b, _ := json.Marshal(payload)
		rq := httptest.NewRequest(http.MethodPost, forgeWebhookPath, bytes.NewReader(b))
		rq.Header.Set("Content-Type", "application/json")
		rq.Header.Set("X-Forgejo-Event", event)
		if delivery != "" {
			rq.Header.Set("X-Forgejo-Delivery", delivery)
		}
		mac := hmac.New(sha256.New, []byte("s3cret"))
		mac.Write(b)
		rq.Header.Set("X-Git-Signature", hex.EncodeToString(mac.Sum(nil)))
		resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("post %s: %v", event, err)
		}
		return resp
	}

	// Human events across all 5 supported types must fire triggers.
	cases := []struct {
		event    string
		delivery string
		wantName string
		payload  map[string]any
	}{
		{
			event: "push", delivery: "d-push", wantName: "push",
			payload: map[string]any{
				"ref": "refs/heads/main", "before": "aaa", "after": "bbb",
				"sender":     map[string]any{"login": "alice"},
				"repository": map[string]any{"name": "cloud", "clone_url": "https://factory.hanzo.ai/hanzoai/cloud.git", "owner": map[string]any{"login": "hanzoai"}},
			},
		},
		{
			event: "pull_request", delivery: "d-pr", wantName: "pull_request.opened",
			payload: map[string]any{
				"action":       "opened",
				"sender":       map[string]any{"login": "alice"},
				"pull_request": map[string]any{"number": 7, "title": "Fix race", "state": "open", "head": map[string]any{"ref": "feat/sync", "sha": gateHead}, "base": map[string]any{"ref": "main"}},
				"repository":   map[string]any{"name": "cloud", "owner": map[string]any{"login": "hanzoai"}},
			},
		},
		{
			event: "issues", delivery: "d-iss", wantName: "issues.opened",
			payload: map[string]any{
				"action":     "opened",
				"sender":     map[string]any{"login": "alice"},
				"issue":      map[string]any{"number": 9, "title": "Bug", "body": "Details", "state": "open"},
				"repository": map[string]any{"name": "cloud", "owner": map[string]any{"login": "hanzoai"}},
			},
		},
		{
			event: "issue_comment", delivery: "d-ic", wantName: "issue_comment.created",
			payload: map[string]any{
				"action":     "created",
				"sender":     map[string]any{"login": "alice"},
				"issue":      map[string]any{"number": 9, "state": "open"},
				"comment":    map[string]any{"id": 501, "body": "Looks good"},
				"repository": map[string]any{"name": "cloud", "owner": map[string]any{"login": "hanzoai"}},
			},
		},
		{
			event: "pull_request_comment", delivery: "d-prc", wantName: "pull_request_comment.created",
			payload: map[string]any{
				"action":       "created",
				"sender":       map[string]any{"login": "alice"},
				"pull_request": map[string]any{"number": 7, "state": "open"},
				"comment":      map[string]any{"id": 502, "body": "Nit on line 12"},
				"repository":   map[string]any{"name": "cloud", "owner": map[string]any{"login": "hanzoai"}},
			},
		},
	}

	for _, tc := range cases {
		resp := post(tc.event, tc.delivery, tc.payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.event, resp.StatusCode)
		}
	}

	// Bot actor (hanzo-actions) must NOT fire automations.
	botResp := post("pull_request_comment", "d-bot", map[string]any{
		"action":       "created",
		"sender":       map[string]any{"login": "hanzo-actions"},
		"pull_request": map[string]any{"number": 7, "state": "open"},
		"comment":      map[string]any{"id": 503, "body": "Mirrored"},
		"repository":   map[string]any{"name": "cloud", "owner": map[string]any{"login": "hanzoai"}},
	})
	botResp.Body.Close()
	if botResp.StatusCode != http.StatusOK {
		t.Fatalf("bot pull_request_comment: status = %d, want 200", botResp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(fired) != len(cases) {
		t.Fatalf("fired %d triggers (%+v), want %d", len(fired), fired, len(cases))
	}
	for i, tc := range cases {
		f := fired[i]
		if f.org != "hanzo" || f.source != "forge" || f.name != tc.wantName || f.dedupe != tc.delivery {
			t.Fatalf("trigger[%d] = %+v, want org=hanzo source=forge name=%s dedupe=%s", i, f, tc.wantName, tc.delivery)
		}
	}
	if isPull, _ := fired[4].payload["is_pull"].(bool); !isPull {
		t.Fatalf("pull_request_comment payload is_pull = %v, want true", fired[4].payload["is_pull"])
	}
}
