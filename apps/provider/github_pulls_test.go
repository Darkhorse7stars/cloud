package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// asSuper issues one request as an un-assumed platform SuperAdmin
// (owner=="admin" / X-User-IsAdmin:true) without X-User-IsOrgAdmin set, to
// verify HIP-0527 §2: un-assumed SuperAdmins cannot read or mutate a tenant's
// org-bound GitHub App pull requests without entering /v1/iam/assume.
func asSuper(t *testing.T, app *zip.App, method, path, org, user string, body any) httpResult {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	rq.Header.Set("X-Org-Id", org)
	rq.Header.Set("X-User-Id", user)
	rq.Header.Set("X-User-IsAdmin", "true")
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return httpResult{Code: resp.StatusCode, Location: resp.Header.Get("Location"), Body: b}
}

// pullHub stands up a stateful fake GitHub API covering installation tokens,
// user OAuth tokens, repository listings, and full pull request read/write ops.
type pullHub struct {
	mu           sync.Mutex
	repos        map[int64][]map[string]any // installID -> repos
	userInstalls map[string][]int64         // userToken -> installIDs
	pulls        map[string][]map[string]any
	pullDetail   map[string]map[string]any
	pullFiles    map[string][]map[string]any
	statuses     map[string][]map[string]any
	checkRuns    map[string]map[string]any
	failListRepo map[string]int

	mergeStatus  int
	mergeResp    map[string]any
	createStatus int
	createResp   map[string]any

	lastMethod string
	lastPath   string
	lastAuth   string
	lastBody   map[string]any
}

func newPullHub(t *testing.T) (*pullHub, *zip.App) {
	t.Helper()
	ph := &pullHub{
		repos:        map[int64][]map[string]any{},
		userInstalls: map[string][]int64{},
		pulls:        map[string][]map[string]any{},
		pullDetail:   map[string]map[string]any{},
		pullFiles:    map[string][]map[string]any{},
		statuses:     map[string][]map[string]any{},
		checkRuns:    map[string]map[string]any{},
		failListRepo: map[string]int{},
		mergeStatus:  http.StatusOK,
		mergeResp:    map[string]any{"merged": true, "sha": "merge-sha-1", "message": "Pull Request successfully merged"},
		createStatus: http.StatusCreated,
	}
	srv := httptest.NewServer(http.HandlerFunc(ph.serve))
	t.Cleanup(srv.Close)
	withGithubApp(t, srv)
	oldWeb := githubWebBase
	githubWebBase = srv.URL
	t.Cleanup(func() { githubWebBase = oldWeb })
	t.Setenv(githubClientIDEnv, "Iv23test")
	t.Setenv(githubClientSecretEnv, "shh")
	repoIndex = newIndexCache()
	t.Cleanup(func() { repoIndex = newIndexCache() })
	return ph, newApp(t, newKMS(t))
}

func (ph *pullHub) serve(w http.ResponseWriter, r *http.Request) {
	ph.mu.Lock()
	defer ph.mu.Unlock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	p := r.URL.Path

	switch {
	case p == "/login/oauth/access_token":
		_ = r.ParseForm()
		login := strings.TrimPrefix(r.Form.Get("code"), "code-")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-" + login,
			"refresh_token": "ref-" + login,
			"expires_in":    28800,
		})
		return
	case p == "/user":
		login := strings.TrimPrefix(auth, "tok-")
		_ = json.NewEncoder(w).Encode(map[string]any{"login": login})
		return
	case p == "/user/installations":
		ids := ph.userInstalls[auth]
		var items []map[string]any
		for _, id := range ids {
			items = append(items, map[string]any{"id": id, "app_id": 424242, "account": map[string]any{"login": "hanzoai", "type": "Organization"}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(items), "installations": items})
		return
	case strings.HasPrefix(p, "/user/installations/") && strings.HasSuffix(p, "/repositories"):
		var id int64
		for _, cand := range ph.userInstalls[auth] {
			if strings.Contains(p, "/"+itoa64(cand)+"/") {
				id = cand
			}
		}
		rs := ph.repos[id]
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(rs), "repositories": rs})
		return
	case strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/app/installations/"), "/access_tokens")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs-app-" + id,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
		return
	case p == "/installation/repositories":
		idStr := strings.TrimPrefix(auth, "ghs-app-")
		var rs []map[string]any
		for id, list := range ph.repos {
			if itoa64(id) == idStr {
				rs = list
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(rs), "repositories": rs})
		return
	}

	if !strings.HasPrefix(p, "/repos/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	parts := strings.Split(strings.TrimPrefix(p, "/repos/"), "/")
	if len(parts) < 3 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	repoFull := parts[0] + "/" + parts[1]
	rest := strings.Join(parts[2:], "/")

	switch {
	case r.Method == http.MethodGet && rest == "pulls":
		if code, fail := ph.failListRepo[repoFull]; fail {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"message":"upstream boom"}`))
			return
		}
		ph.lastAuth = auth
		list := ph.pulls[repoFull]
		if list == nil {
			list = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(list)

	case r.Method == http.MethodPost && rest == "pulls":
		ph.lastMethod, ph.lastPath, ph.lastAuth = r.Method, p, auth
		ph.lastBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&ph.lastBody)
		w.WriteHeader(ph.createStatus)
		if ph.createResp != nil {
			_ = json.NewEncoder(w).Encode(ph.createResp)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 99, "title": ph.lastBody["title"], "state": "open", "draft": ph.lastBody["draft"],
			"html_url":   "https://github.com/" + repoFull + "/pull/99",
			"body":       ph.lastBody["body"],
			"head":       map[string]any{"ref": ph.lastBody["head"], "sha": "head99", "repo": map[string]any{"full_name": repoFull}},
			"base":       map[string]any{"ref": ph.lastBody["base"], "repo": map[string]any{"full_name": repoFull}},
			"user":       map[string]any{"login": "hanzo-platform[bot]", "avatar_url": "https://avatars.githubusercontent.com/in/1"},
			"created_at": "2026-11-28T18:00:00Z", "updated_at": "2026-11-28T18:00:00Z",
		})

	case r.Method == http.MethodGet && strings.HasPrefix(rest, "pulls/") && strings.HasSuffix(rest, "/files"):
		num := strings.TrimSuffix(strings.TrimPrefix(rest, "pulls/"), "/files")
		files := ph.pullFiles[repoFull+"#"+num]
		if files == nil {
			files = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(files)

	case r.Method == http.MethodPut && strings.HasPrefix(rest, "pulls/") && strings.HasSuffix(rest, "/merge"):
		ph.lastMethod, ph.lastPath, ph.lastAuth = r.Method, p, auth
		ph.lastBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&ph.lastBody)
		w.WriteHeader(ph.mergeStatus)
		_ = json.NewEncoder(w).Encode(ph.mergeResp)

	case r.Method == http.MethodPatch && strings.HasPrefix(rest, "pulls/"):
		num := strings.TrimPrefix(rest, "pulls/")
		ph.lastMethod, ph.lastPath, ph.lastAuth = r.Method, p, auth
		ph.lastBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&ph.lastBody)
		detail, ok := ph.pullDetail[repoFull+"#"+num]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		resp := map[string]any{}
		for k, v := range detail {
			resp[k] = v
		}
		if v, ok := ph.lastBody["title"]; ok {
			resp["title"] = v
		}
		if v, ok := ph.lastBody["body"]; ok {
			resp["body"] = v
		}
		if v, ok := ph.lastBody["state"]; ok {
			resp["state"] = v
		}
		if v, ok := ph.lastBody["base"]; ok {
			resp["base"] = map[string]any{"ref": v, "repo": map[string]any{"full_name": repoFull}}
		}
		_ = json.NewEncoder(w).Encode(resp)

	case r.Method == http.MethodGet && strings.HasPrefix(rest, "pulls/"):
		num := strings.TrimPrefix(rest, "pulls/")
		detail, ok := ph.pullDetail[repoFull+"#"+num]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(detail)

	case r.Method == http.MethodPost && strings.HasPrefix(rest, "issues/") && strings.HasSuffix(rest, "/comments"):
		num := strings.TrimSuffix(strings.TrimPrefix(rest, "issues/"), "/comments")
		ph.lastMethod, ph.lastPath, ph.lastAuth = r.Method, p, auth
		ph.lastBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&ph.lastBody)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         777,
			"html_url":   "https://github.com/" + repoFull + "/pull/" + num + "#issuecomment-777",
			"body":       ph.lastBody["body"],
			"created_at": "2026-11-28T19:00:00Z",
			"user":       map[string]any{"login": "hanzo-platform[bot]"},
		})

	case r.Method == http.MethodGet && strings.HasPrefix(rest, "commits/") && strings.HasSuffix(rest, "/status"):
		sha := strings.TrimSuffix(strings.TrimPrefix(rest, "commits/"), "/status")
		st := ph.statuses[sha]
		if st == nil {
			st = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"statuses": st})

	case r.Method == http.MethodGet && strings.HasPrefix(rest, "commits/") && strings.HasSuffix(rest, "/check-runs"):
		sha := strings.TrimSuffix(strings.TrimPrefix(rest, "commits/"), "/check-runs")
		cr := ph.checkRuns[sha]
		if cr == nil {
			cr = map[string]any{"total_count": 0, "check_runs": []map[string]any{}}
		}
		_ = json.NewEncoder(w).Encode(cr)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func makeRepoRow(owner, name, pushed string) map[string]any {
	return map[string]any{
		"name": name, "full_name": owner + "/" + name,
		"owner": map[string]any{"login": owner}, "default_branch": "main", "pushed_at": pushed,
	}
}

func makePullRow(repo string, num int, title, state, updatedAt, mergedAt string) map[string]any {
	row := map[string]any{
		"number": num, "title": title, "state": state, "draft": false,
		"html_url": "https://github.com/" + repo + "/pull/" + itoa64(int64(num)),
		"head":     map[string]any{"ref": "feat/p", "sha": "sha-" + itoa64(int64(num)), "repo": map[string]any{"full_name": repo}},
		"base":     map[string]any{"ref": "main", "repo": map[string]any{"full_name": repo}},
		"user":     map[string]any{"login": "zeekay", "avatar_url": "https://avatars.githubusercontent.com/u/1"},
		"body":     "pr body", "created_at": "2026-11-28T10:00:00Z", "updated_at": updatedAt,
	}
	if mergedAt != "" {
		row["merged_at"] = mergedAt
	}
	return row
}

// TestGitHubPullsOrgListAndFilters proves org-wide PR listing across multiple
// connected repos sorted by updatedAt descending, partial-repo error tolerance,
// ?repo= filtering, limit clamping, and connected:false with non-null pulls:[].
func TestGitHubPullsOrgListAndFilters(t *testing.T) {
	ph, app := newPullHub(t)
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", Label: "hanzoai", ExternalID: "101", AccountLabel: "hanzoai",
	})
	ph.repos[101] = []map[string]any{
		makeRepoRow("hanzoai", "cloud", "2026-11-28T18:00:00Z"),
		makeRepoRow("hanzoai", "web", "2026-11-28T17:00:00Z"),
		makeRepoRow("hanzoai", "broken", "2026-11-28T16:00:00Z"),
	}
	ph.pulls["hanzoai/cloud"] = []map[string]any{
		makePullRow("hanzoai/cloud", 10, "oldest", "open", "2026-11-28T11:00:00Z", ""),
		makePullRow("hanzoai/cloud", 12, "newest", "open", "2026-11-28T15:00:00Z", ""),
	}
	ph.pulls["hanzoai/web"] = []map[string]any{
		makePullRow("hanzoai/web", 3, "middle", "open", "2026-11-28T13:00:00Z", ""),
	}
	// One repo failing must be logged and skipped, never failing the org listing.
	ph.failListRepo["hanzoai/broken"] = http.StatusInternalServerError

	// Org admin gets all 3 PRs merged across repos, sorted by updatedAt desc.
	r := asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls", "acme", "admin-u", true, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("GET /pulls want 200, got %d (%s)", r.Code, r.Body)
	}
	var out githubPullsOut
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Connected || out.Total != 3 || len(out.Pulls) != 3 {
		t.Fatalf("org pulls = %+v", out)
	}
	gotOrder := []string{out.Pulls[0].Title, out.Pulls[1].Title, out.Pulls[2].Title}
	if !slices.Equal(gotOrder, []string{"newest", "middle", "oldest"}) {
		t.Fatalf("sort order = %v, want [newest middle oldest]", gotOrder)
	}

	// Limit truncates results while preserving total.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls?limit=2", "acme", "admin-u", true, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("GET /pulls?limit=2 want 200, got %d (%s)", r.Code, r.Body)
	}
	out = githubPullsOut{}
	_ = json.Unmarshal(r.Body, &out)
	if len(out.Pulls) != 2 || out.Total != 3 || out.Pulls[0].Title != "newest" || out.Pulls[1].Title != "middle" {
		t.Fatalf("limited pulls = %+v", out)
	}

	// ?repo= narrows to one connected repo.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls?repo=hanzoai/web", "acme", "admin-u", true, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("GET /pulls?repo=hanzoai/web want 200, got %d (%s)", r.Code, r.Body)
	}
	out = githubPullsOut{}
	_ = json.Unmarshal(r.Body, &out)
	if !out.Connected || out.Total != 1 || len(out.Pulls) != 1 || out.Pulls[0].Repo != "hanzoai/web" || out.Pulls[0].Number != 3 {
		t.Fatalf("filtered pulls = %+v", out)
	}

	// ?repo= for an ungranted repo is 404; invalid repo shape or state is 400.
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls?repo=stranger/secret", "acme", "admin-u", true, nil); r.Code != http.StatusNotFound {
		t.Fatalf("ungranted ?repo= want 404, got %d (%s)", r.Code, r.Body)
	}
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls?repo=no-slash", "acme", "admin-u", true, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("bad ?repo= want 400, got %d (%s)", r.Code, r.Body)
	}
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls?state=bogus", "acme", "admin-u", true, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("bad ?state= want 400, got %d (%s)", r.Code, r.Body)
	}

	// Unconnected caller (non-admin with no personal GitHub, or admin of unconnected org)
	// gets 200 with connected:false and non-null pulls:[].
	for _, tc := range []struct {
		org, user string
		admin     bool
	}{
		{"acme", "member-u", false},
		{"unconnected-org", "admin-u", true},
	} {
		r = asPerson(t, app, http.MethodGet, "/v1/provider/github/pulls", tc.org, tc.user, tc.admin, nil)
		if r.Code != http.StatusOK {
			t.Fatalf("unconnected (%s/%s) want 200, got %d (%s)", tc.org, tc.user, r.Code, r.Body)
		}
		if !strings.Contains(string(r.Body), `"pulls":[]`) {
			t.Fatalf("unconnected must serialize non-null pulls:[], got %s", r.Body)
		}
		var u githubPullsOut
		_ = json.Unmarshal(r.Body, &u)
		if u.Connected || u.Total != 0 || len(u.Pulls) != 0 {
			t.Fatalf("unconnected out = %+v", u)
		}
	}
}

// TestGitHubRepoPullsStateNormalizationAndIsolation proves per-repo listing
// normalizes merged PRs (state:"closed" + merged_at set -> state:"merged") and
// refuses ungranted repositories with 404.
func TestGitHubRepoPullsStateNormalizationAndIsolation(t *testing.T) {
	ph, app := newPullHub(t)
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", Label: "hanzoai", ExternalID: "101", AccountLabel: "hanzoai",
	})
	ph.repos[101] = []map[string]any{makeRepoRow("hanzoai", "cloud", "2026-11-28T18:00:00Z")}
	ph.pulls["hanzoai/cloud"] = []map[string]any{
		makePullRow("hanzoai/cloud", 1, "open pr", "open", "2026-11-28T15:00:00Z", ""),
		makePullRow("hanzoai/cloud", 2, "merged pr", "closed", "2026-11-28T14:00:00Z", "2026-11-28T14:00:00Z"),
		makePullRow("hanzoai/cloud", 3, "closed pr", "closed", "2026-11-28T13:00:00Z", ""),
	}

	r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/hanzoai/cloud/pulls?state=all", "acme", "admin-u", true, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("per-repo pulls want 200, got %d (%s)", r.Code, r.Body)
	}
	var out githubPullsOut
	_ = json.Unmarshal(r.Body, &out)
	if !out.Connected || out.Total != 3 || len(out.Pulls) != 3 {
		t.Fatalf("out = %+v", out)
	}
	if out.Pulls[0].State != "open" || out.Pulls[1].State != "merged" || out.Pulls[1].MergedAt == "" || out.Pulls[2].State != "closed" {
		t.Fatalf("state normalization failed: %+v", out.Pulls)
	}

	// Ungranted repo -> 404.
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/private/vault/pulls", "acme", "admin-u", true, nil); r.Code != http.StatusNotFound {
		t.Fatalf("ungranted repo want 404, got %d (%s)", r.Code, r.Body)
	}
	// Non-admin with no personal GitHub -> 404.
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/hanzoai/cloud/pulls", "acme", "bob", false, nil); r.Code != http.StatusNotFound {
		t.Fatalf("non-admin without personal GH want 404, got %d (%s)", r.Code, r.Body)
	}
}

// TestGitHubRepoPullDetailFilesAndChecks proves PR detail returns mergeability,
// diff stats, comment count, files (including rename history), commit statuses
// and check runs mapped to success/pending/failure.
func TestGitHubRepoPullDetailFilesAndChecks(t *testing.T) {
	ph, app := newPullHub(t)
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", Label: "hanzoai", ExternalID: "101", AccountLabel: "hanzoai",
	})
	ph.repos[101] = []map[string]any{makeRepoRow("hanzoai", "cloud", "2026-11-28T18:00:00Z")}
	mergeable := true
	ph.pullDetail["hanzoai/cloud#7"] = map[string]any{
		"number": 7, "title": "Wire PR API", "state": "open", "draft": false,
		"html_url": "https://github.com/hanzoai/cloud/pull/7", "body": "details",
		"head":       map[string]any{"ref": "feat/pr", "sha": "h7", "repo": map[string]any{"full_name": "zeekay/cloud"}},
		"base":       map[string]any{"ref": "main", "repo": map[string]any{"full_name": "hanzoai/cloud"}},
		"user":       map[string]any{"login": "zeekay", "avatar_url": "https://avatars.githubusercontent.com/u/1"},
		"created_at": "2026-11-28T10:00:00Z", "updated_at": "2026-11-28T12:00:00Z",
		"mergeable": mergeable, "mergeable_state": "clean",
		"additions": 150, "deletions": 12, "changed_files": 2, "commits": 3, "comments": 4,
	}
	ph.pullFiles["hanzoai/cloud#7"] = []map[string]any{
		{"filename": "apps/provider/github_pulls.go"},
		{"filename": "new.go", "previous_filename": "old.go"},
	}
	ph.statuses["h7"] = []map[string]any{
		{"context": "hanzo/ci", "state": "success"},
		{"context": "lint", "state": "error"},
		{"context": "e2e", "state": "pending"},
	}
	ph.checkRuns["h7"] = map[string]any{
		"total_count": 101,
		"check_runs": []map[string]any{
			{"name": "unit", "status": "completed", "conclusion": "success"},
			{"name": "skip", "status": "completed", "conclusion": "skipped"},
			{"name": "vet", "status": "completed", "conclusion": "failure"},
			{"name": "build", "status": "in_progress", "conclusion": ""},
		},
	}

	r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/hanzoai/cloud/pulls/7", "acme", "admin-u", true, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("PR detail want 200, got %d (%s)", r.Code, r.Body)
	}
	var out githubPullDetailOut
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Number != 7 || out.Repo != "hanzoai/cloud" || out.HeadRepo != "zeekay/cloud" || out.HeadSHA != "h7" ||
		out.Mergeable == nil || !*out.Mergeable || out.MergeableState != "clean" ||
		out.Additions != 150 || out.Deletions != 12 || out.ChangedFiles != 2 || out.Commits != 3 || out.Comments != 4 {
		t.Fatalf("PR detail mismatch: %+v", out)
	}
	if want := []string{"apps/provider/github_pulls.go", "new.go", "old.go"}; !slices.Equal(out.Files, want) {
		t.Fatalf("files = %v, want %v", out.Files, want)
	}
	gotChecks := map[string]string{}
	for _, c := range out.Checks {
		gotChecks[c.Name] = c.State
	}
	wantChecks := map[string]string{
		"hanzo/ci": "success", "lint": "failure", "e2e": "pending",
		"unit": "success", "skip": "success", "vet": "failure", "build": "pending", "(checks not read)": "pending",
	}
	if len(gotChecks) != len(wantChecks) {
		t.Fatalf("checks = %v, want %v", gotChecks, wantChecks)
	}
	for k, v := range wantChecks {
		if gotChecks[k] != v {
			t.Errorf("check %s = %q, want %q", k, gotChecks[k], v)
		}
	}

	// Missing PR -> 404, invalid number -> 400, ungranted repo -> 404.
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/hanzoai/cloud/pulls/999", "acme", "admin-u", true, nil); r.Code != http.StatusNotFound {
		t.Fatalf("missing PR want 404, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/hanzoai/cloud/pulls/0", "acme", "admin-u", true, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("PR #0 want 400, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/github/repos/other/repo/pulls/7", "acme", "admin-u", true, nil); r.Code != http.StatusNotFound {
		t.Fatalf("ungranted repo want 404, got %d", r.Code)
	}
}

// TestGitHubRepoPullMergePermissionsAndErrors proves org App merge requires org
// admin or SuperAdmin (403 for non-admin), personal-token users merge with their
// own token, conflicts/drafts map to 409, invalid methods map to 400, and
// ungranted repos map to 404.
func TestGitHubRepoPullMergePermissionsAndErrors(t *testing.T) {
	ph, app := newPullHub(t)
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", Label: "hanzoai", ExternalID: "101", AccountLabel: "hanzoai",
	})
	ph.repos[101] = []map[string]any{makeRepoRow("hanzoai", "cloud", "2026-11-28T18:00:00Z")}

	// 1. Org admin merges via Hanzo Platform GitHub App installation token.
	r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/42/merge", "acme", "admin-u", true, map[string]any{
		"method": "squash", "sha": "h42", "title": "Merge #42", "message": "shipped",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("org admin merge want 200, got %d (%s)", r.Code, r.Body)
	}
	var out githubPullMergeOut
	_ = json.Unmarshal(r.Body, &out)
	if !out.Merged || out.SHA != "merge-sha-1" || out.Number != 42 || out.Repo != "hanzoai/cloud" ||
		out.URL != "https://github.com/hanzoai/cloud/pull/42" || out.Method != "squash" {
		t.Fatalf("merge out = %+v", out)
	}
	ph.mu.Lock()
	if ph.lastAuth != "ghs-app-101" || ph.lastBody["merge_method"] != "squash" || ph.lastBody["sha"] != "h42" ||
		ph.lastBody["commit_title"] != "Merge #42" || ph.lastBody["commit_message"] != "shipped" {
		t.Fatalf("github merge call auth=%q body=%v", ph.lastAuth, ph.lastBody)
	}
	ph.mu.Unlock()

	// 2. Un-assumed SuperAdmin (without X-User-IsOrgAdmin) is REFUSED per HIP-0527 §2
	//    on both reads and writes until entering an audited /v1/iam/assume session.
	r = asSuper(t, app, http.MethodGet, "/v1/provider/github/pulls?state=open", "acme", "super-u", nil)
	if r.Code != http.StatusOK {
		t.Fatalf("un-assumed superadmin list want 200 unconnected, got %d (%s)", r.Code, r.Body)
	}
	var superList githubPullsOut
	_ = json.Unmarshal(r.Body, &superList)
	if superList.Connected || len(superList.Pulls) != 0 {
		t.Fatalf("un-assumed superadmin must not read tenant org pulls without /v1/iam/assume, got %+v", superList)
	}
	r = asSuper(t, app, http.MethodGet, "/v1/provider/github/repos/hanzoai/cloud/pulls", "acme", "super-u", nil)
	if r.Code != http.StatusNotFound {
		t.Fatalf("un-assumed superadmin repo pulls want 404, got %d (%s)", r.Code, r.Body)
	}
	r = asSuper(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/42/merge", "acme", "super-u", map[string]any{"method": "rebase"})
	if r.Code != http.StatusForbidden {
		t.Fatalf("un-assumed superadmin merge want 403, got %d (%s)", r.Code, r.Body)
	}

	// 3. Non-admin (no personal GitHub) is refused 403.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/42/merge", "acme", "member-u", false, map[string]any{"method": "squash"})
	if r.Code != http.StatusForbidden || !strings.Contains(string(r.Body), "requires org admin") {
		t.Fatalf("non-admin merge want 403 requires org admin, got %d (%s)", r.Code, r.Body)
	}

	// 4. Non-admin with personal GitHub connected merges using their personal token.
	ph.mu.Lock()
	ph.userInstalls["tok-octo-alice"] = []int64{101}
	ph.mu.Unlock()
	connectAs(t, app, "acme", "alice", "octo-alice")
	r = asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/42/merge", "acme", "alice", false, map[string]any{"method": "merge"})
	if r.Code != http.StatusOK {
		t.Fatalf("personal merge want 200, got %d (%s)", r.Code, r.Body)
	}
	ph.mu.Lock()
	if ph.lastAuth != "tok-octo-alice" {
		t.Fatalf("personal merge used token %q, want tok-octo-alice", ph.lastAuth)
	}
	ph.mu.Unlock()

	// 5. Draft / conflict (405, 409, 422) maps to 409 Conflict in GitHub's words.
	for _, ghCode := range []int{http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity} {
		ph.mu.Lock()
		ph.mergeStatus = ghCode
		ph.mergeResp = map[string]any{"message": "Pull Request is still a draft"}
		ph.mu.Unlock()
		r = asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/42/merge", "acme", "admin-u", true, nil)
		if r.Code != http.StatusConflict || !strings.Contains(string(r.Body), "still a draft") {
			t.Fatalf("github %d want 409 carrying message, got %d (%s)", ghCode, r.Code, r.Body)
		}
	}

	// 6. Invalid method -> 400; ungranted repo -> 404.
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/42/merge", "acme", "admin-u", true, map[string]any{"method": "fast-forward"}); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid method want 400, got %d (%s)", r.Code, r.Body)
	}
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/stranger/nope/pulls/42/merge", "acme", "admin-u", true, nil); r.Code != http.StatusNotFound {
		t.Fatalf("ungranted repo want 404, got %d (%s)", r.Code, r.Body)
	}
}

// TestGitHubRepoPullCreateUpdateAndComment proves bi-directional PR creation
// (201), editing/closing (PATCH), commenting (201), mirroring into the native
// task store, and org-admin / validation / error enforcement.
func TestGitHubRepoPullCreateUpdateAndComment(t *testing.T) {
	ph, app := newPullHub(t)
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", Label: "hanzoai", ExternalID: "101", AccountLabel: "hanzoai",
	})
	ph.repos[101] = []map[string]any{makeRepoRow("hanzoai", "cloud", "2026-11-28T18:00:00Z")}
	ph.pullDetail["hanzoai/cloud#99"] = makePullRow("hanzoai/cloud", 99, "Initial title", "open", "2026-11-28T18:00:00Z", "")

	var (
		mirrorMu sync.Mutex
		mirrored []cloud.IssueUpsert
	)
	cloud.RegisterIssueSink(func(_ context.Context, in cloud.IssueUpsert) (cloud.IssueUpsertResult, error) {
		mirrorMu.Lock()
		mirrored = append(mirrored, in)
		mirrorMu.Unlock()
		return cloud.IssueUpsertResult{Created: true, Number: 1}, nil
	})
	t.Cleanup(func() { cloud.RegisterIssueSink(nil) })

	// Create PR (201 Created) via org App token.
	r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls", "acme", "admin-u", true, map[string]any{
		"title": "Add PR lifecycle", "head": "feat/pr", "base": "main", "body": "full support", "draft": true,
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("create PR want 201, got %d (%s)", r.Code, r.Body)
	}
	var created githubPull
	_ = json.Unmarshal(r.Body, &created)
	if created.Number != 99 || created.Title != "Add PR lifecycle" || !created.Draft || created.Head != "feat/pr" || created.Base != "main" {
		t.Fatalf("created PR = %+v", created)
	}
	ph.mu.Lock()
	if ph.lastAuth != "ghs-app-101" {
		t.Fatalf("create PR auth = %q, want ghs-app-101", ph.lastAuth)
	}
	ph.mu.Unlock()

	// Validation & permissions on create.
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls", "acme", "admin-u", true, map[string]any{"title": "only title"}); r.Code != http.StatusBadRequest {
		t.Fatalf("missing head/base want 400, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls", "acme", "member-u", false, map[string]any{"title": "x", "head": "a", "base": "main"}); r.Code != http.StatusForbidden {
		t.Fatalf("non-admin create want 403, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/other/repo/pulls", "acme", "admin-u", true, map[string]any{"title": "x", "head": "a", "base": "main"}); r.Code != http.StatusNotFound {
		t.Fatalf("ungranted create want 404, got %d", r.Code)
	}

	// Update PR (PATCH) sends only provided fields and mirrors state change.
	r = asPerson(t, app, http.MethodPatch, "/v1/provider/github/repos/hanzoai/cloud/pulls/99", "acme", "admin-u", true, map[string]any{
		"title": "Updated title", "state": "closed",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("patch PR want 200, got %d (%s)", r.Code, r.Body)
	}
	var updated githubPull
	_ = json.Unmarshal(r.Body, &updated)
	if updated.Title != "Updated title" || updated.State != "closed" {
		t.Fatalf("updated PR = %+v", updated)
	}
	ph.mu.Lock()
	if _, sentBody := ph.lastBody["body"]; sentBody {
		t.Fatalf("patch without body must not overwrite body: %v", ph.lastBody)
	}
	ph.mu.Unlock()

	// Empty patch -> 400, invalid state -> 400, non-admin -> 403.
	if r := asPerson(t, app, http.MethodPatch, "/v1/provider/github/repos/hanzoai/cloud/pulls/99", "acme", "admin-u", true, map[string]any{}); r.Code != http.StatusBadRequest {
		t.Fatalf("empty patch want 400, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodPatch, "/v1/provider/github/repos/hanzoai/cloud/pulls/99", "acme", "admin-u", true, map[string]any{"state": "merged"}); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch state want 400, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodPatch, "/v1/provider/github/repos/hanzoai/cloud/pulls/99", "acme", "member-u", false, map[string]any{"state": "closed"}); r.Code != http.StatusForbidden {
		t.Fatalf("non-admin patch want 403, got %d", r.Code)
	}

	// Comment on PR (201 Created) via GitHub /issues/{number}/comments.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/99/comments", "acme", "admin-u", true, map[string]any{
		"body": "LGTM, ready to merge",
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("comment PR want 201, got %d (%s)", r.Code, r.Body)
	}
	var cm githubPullCommentOut
	_ = json.Unmarshal(r.Body, &cm)
	if cm.ID != 777 || cm.Body != "LGTM, ready to merge" || cm.Author != "hanzo-platform[bot]" || cm.CreatedAt == "" ||
		!strings.Contains(cm.URL, "/pull/99#issuecomment-777") {
		t.Fatalf("comment out = %+v", cm)
	}
	ph.mu.Lock()
	if ph.lastPath != "/repos/hanzoai/cloud/issues/99/comments" {
		t.Fatalf("comment posted to %q, want /repos/hanzoai/cloud/issues/99/comments", ph.lastPath)
	}
	ph.mu.Unlock()

	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/99/comments", "acme", "admin-u", true, map[string]any{"body": "   "}); r.Code != http.StatusBadRequest {
		t.Fatalf("blank comment want 400, got %d", r.Code)
	}
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/github/repos/hanzoai/cloud/pulls/99/comments", "acme", "member-u", false, map[string]any{"body": "hi"}); r.Code != http.StatusForbidden {
		t.Fatalf("non-admin comment want 403, got %d", r.Code)
	}

	// Both create and update mirrored Kind:"pr" rows into the native task store.
	mirrorMu.Lock()
	defer mirrorMu.Unlock()
	if len(mirrored) != 2 || mirrored[0].Kind != "pr" || mirrored[0].ExtRef != "github:hanzoai/cloud#99" || mirrored[0].State != "open" ||
		mirrored[1].Kind != "pr" || mirrored[1].State != "closed" {
		t.Fatalf("mirrored PR rows = %+v", mirrored)
	}
}

// TestGitHubPullWebhookMirrorsToTaskBoard proves inbound pull_request webhooks
// (opened, edited, closed) mirror PR rows into the org's native task store with
// Kind:"pr" and Source:"git".
func TestGitHubPullWebhookMirrorsToTaskBoard(t *testing.T) {
	const secret = "wh_secret_pr_mirror"
	t.Setenv(githubWebhookSecretEnv, secret)
	t.Setenv(githubAppSlugEnv, "hanzo-platform")
	app := newApp(t, newKMS(t))
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", Label: "acme", ExternalID: "202", AccountLabel: "acme",
	})

	var (
		mu       sync.Mutex
		mirrored []cloud.IssueUpsert
	)
	cloud.RegisterIssueSink(func(_ context.Context, in cloud.IssueUpsert) (cloud.IssueUpsertResult, error) {
		mu.Lock()
		mirrored = append(mirrored, in)
		mu.Unlock()
		return cloud.IssueUpsertResult{Created: true, Number: 1}, nil
	})
	t.Cleanup(func() { cloud.RegisterIssueSink(nil) })

	send := func(action, title, state string, merged bool) {
		body, _ := json.Marshal(map[string]any{
			"action": action,
			"pull_request": map[string]any{
				"number": 19, "title": title, "body": "desc", "state": state, "merged": merged,
				"html_url": "https://github.com/acme/api/pull/19",
				"user":     map[string]any{"login": "zeekay"},
			},
			"repository":   map[string]any{"name": "api", "full_name": "acme/api"},
			"installation": map[string]any{"id": 202},
			"sender":       map[string]any{"login": "hanzo-platform[bot]", "type": "Bot"},
		})
		if r := webhookPost(t, app, "pull_request", ghSign(secret, body), "", body); r.Code != http.StatusOK {
			t.Fatalf("pull_request %s want 200, got %d (%s)", action, r.Code, r.Body)
		}
	}

	send("opened", "PR title", "open", false)
	send("edited", "PR title v2", "open", false)
	send("closed", "PR title v2", "closed", true)

	mu.Lock()
	defer mu.Unlock()
	if len(mirrored) != 3 {
		t.Fatalf("mirrored %d rows, want 3: %+v", len(mirrored), mirrored)
	}
	if mirrored[0].Org != "acme" || mirrored[0].Kind != "pr" || mirrored[0].Source != "git" ||
		mirrored[0].ExtRef != "github:acme/api#19" || mirrored[0].State != "open" ||
		mirrored[1].Title != "PR title v2" || mirrored[2].State != "closed" {
		t.Fatalf("mirrored webhook PRs = %+v", mirrored)
	}
}
