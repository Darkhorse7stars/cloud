package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
)

// ── Stateful httptest.Server mocks for GitHub, Hanzo Forge, and GitLab ───────

type mockWriteCounts struct {
	issueCreates          int
	issueUpdates          int
	prCreates             int
	prUpdates             int
	prMerges              int
	commentCreates        int
	commentUpdates        int
	reviewReplyCreates    int
	discussionNoteCreates int
	statusWrites          int
}

func (c mockWriteCounts) total() int {
	return c.issueCreates + c.issueUpdates + c.prCreates + c.prUpdates + c.prMerges +
		c.commentCreates + c.commentUpdates + c.reviewReplyCreates + c.discussionNoteCreates + c.statusWrites
}

// mockGitHubServer simulates api.github.com REST v3 for issues, PRs, issue
// comments, PR review comments/replies, PR merges, and commit statuses.
type mockGitHubServer struct {
	mu             sync.Mutex
	srv            *httptest.Server
	wantToken      string
	nextNum        int
	nextCommentID  int64
	issues         map[int]*ghIssue
	prs            map[int]*ghPR
	issueComments  map[int][]*ghComment
	reviewComments map[int][]*ghComment
	statuses       map[string]map[string]ghStatus // sha -> context -> status
	writes         mockWriteCounts
}

func newMockGitHub(t *testing.T, wantToken string) *mockGitHubServer {
	t.Helper()
	m := &mockGitHubServer{
		wantToken:      wantToken,
		issues:         map[int]*ghIssue{},
		prs:            map[int]*ghPR{},
		issueComments:  map[int][]*ghComment{},
		reviewComments: map[int][]*ghComment{},
		statuses:       map[string]map[string]ghStatus{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockGitHubServer) URL() string { return m.srv.URL }

func (m *mockGitHubServer) counts() mockWriteCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

func (m *mockGitHubServer) seedIssue(title, body, author string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextNum++
	n := m.nextNum
	m.issues[n] = &ghIssue{
		Number:    n,
		Title:     title,
		Body:      body,
		State:     "open",
		User:      ghUser{Login: author},
		HTMLURL:   fmt.Sprintf("https://github.com/acme/widgets/issues/%d", n),
		UpdatedAt: time.Now().UTC(),
	}
	return n
}

func (m *mockGitHubServer) seedPR(title, body, head, base, sha, author string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextNum++
	n := m.nextNum
	m.prs[n] = &ghPR{
		Number:    n,
		Title:     title,
		Body:      body,
		State:     "open",
		Head:      ghPRRef{Ref: head, SHA: sha},
		Base:      ghPRRef{Ref: base},
		User:      ghUser{Login: author},
		HTMLURL:   fmt.Sprintf("https://github.com/acme/widgets/pull/%d", n),
		UpdatedAt: time.Now().UTC(),
	}
	return n
}

func (m *mockGitHubServer) seedReviewComment(prNum int, path string, line int, commitID, author, body string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextCommentID++
	id := m.nextCommentID
	m.reviewComments[prNum] = append(m.reviewComments[prNum], &ghComment{
		ID:        id,
		Body:      body,
		User:      ghUser{Login: author},
		HTMLURL:   fmt.Sprintf("https://github.com/acme/widgets/pull/%d#discussion_r%d", prNum, id),
		Path:      path,
		Line:      line,
		CommitID:  commitID,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	})
	return id
}

func (m *mockGitHubServer) seedIssueComment(num int, author, body string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextCommentID++
	id := m.nextCommentID
	m.issueComments[num] = append(m.issueComments[num], &ghComment{
		ID:        id,
		Body:      body,
		User:      ghUser{Login: author},
		HTMLURL:   fmt.Sprintf("https://github.com/acme/widgets/issues/%d#issuecomment-%d", num, id),
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	})
	return id
}

func (m *mockGitHubServer) seedStatus(sha, ctxName, state, desc, targetURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statuses[sha] == nil {
		m.statuses[sha] = map[string]ghStatus{}
	}
	m.statuses[sha][ctxName] = ghStatus{
		Context:     ctxName,
		State:       state,
		Description: desc,
		TargetURL:   targetURL,
		UpdatedAt:   time.Now().UTC(),
	}
}

func (m *mockGitHubServer) serve(w http.ResponseWriter, r *http.Request) {
	if m.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+m.wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// /repos/{o}/{r}/...
	if len(parts) < 4 || parts[0] != "repos" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := parts[3:]
	switch {
	case len(rest) == 1 && rest[0] == "issues" && r.Method == http.MethodGet:
		var out []ghIssue
		for _, it := range m.issues {
			out = append(out, *it)
		}
		// Include PRs with pull_request marker to prove client filters them out.
		for _, pr := range m.prs {
			out = append(out, ghIssue{
				Number: pr.Number, Title: pr.Title, Body: pr.Body, State: pr.State,
				PullRequest: map[string]any{"url": pr.HTMLURL},
			})
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 1 && rest[0] == "issues" && r.Method == http.MethodPost:
		var in struct {
			Title  string   `json:"title"`
			Body   string   `json:"body"`
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextNum++
		n := m.nextNum
		it := &ghIssue{
			Number: n, Title: in.Title, Body: in.Body, State: "open",
			User: ghUser{Login: "sync-bot"}, HTMLURL: fmt.Sprintf("https://github.com/acme/widgets/issues/%d", n),
			UpdatedAt: time.Now().UTC(),
		}
		m.issues[n] = it
		m.writes.issueCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(it)

	case len(rest) == 2 && rest[0] == "issues" && r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(rest[1])
		it, ok := m.issues[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if v, ok := in["title"]; ok {
			it.Title = v
		}
		if v, ok := in["body"]; ok {
			it.Body = v
		}
		if v, ok := in["state"]; ok && v != "" {
			it.State = v
		}
		it.UpdatedAt = time.Now().UTC()
		m.writes.issueUpdates++
		_ = json.NewEncoder(w).Encode(it)

	case len(rest) == 3 && rest[0] == "issues" && rest[2] == "comments" && r.Method == http.MethodGet:
		n, _ := strconv.Atoi(rest[1])
		var out []ghComment
		for _, c := range m.issueComments[n] {
			out = append(out, *c)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 3 && rest[0] == "issues" && rest[2] == "comments" && r.Method == http.MethodPost:
		n, _ := strconv.Atoi(rest[1])
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextCommentID++
		cm := &ghComment{
			ID: m.nextCommentID, Body: in.Body, User: ghUser{Login: "sync-bot"},
			HTMLURL:   fmt.Sprintf("https://github.com/acme/widgets/issues/%d#issuecomment-%d", n, m.nextCommentID),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		m.issueComments[n] = append(m.issueComments[n], cm)
		m.writes.commentCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(cm)

	case len(rest) == 3 && rest[0] == "issues" && rest[1] == "comments" && r.Method == http.MethodPatch:
		cid, _ := strconv.ParseInt(rest[2], 10, 64)
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, list := range m.issueComments {
			for _, cm := range list {
				if cm.ID == cid {
					cm.Body = in.Body
					cm.UpdatedAt = time.Now().UTC()
					m.writes.commentUpdates++
					_ = json.NewEncoder(w).Encode(cm)
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)

	case len(rest) == 1 && rest[0] == "pulls" && r.Method == http.MethodGet:
		var out []ghPR
		for _, pr := range m.prs {
			out = append(out, *pr)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 1 && rest[0] == "pulls" && r.Method == http.MethodPost:
		var in struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextNum++
		n := m.nextNum
		pr := &ghPR{
			Number: n, Title: in.Title, Body: in.Body, State: "open",
			Head: ghPRRef{Ref: in.Head}, Base: ghPRRef{Ref: in.Base},
			User: ghUser{Login: "sync-bot"}, HTMLURL: fmt.Sprintf("https://github.com/acme/widgets/pull/%d", n),
			UpdatedAt: time.Now().UTC(),
		}
		m.prs[n] = pr
		m.writes.prCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pr)

	case len(rest) == 2 && rest[0] == "pulls" && r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(rest[1])
		pr, ok := m.prs[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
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
		if v, ok := in["state"]; ok && v != "" {
			pr.State = v
		}
		pr.UpdatedAt = time.Now().UTC()
		m.writes.prUpdates++
		_ = json.NewEncoder(w).Encode(pr)

	case len(rest) == 3 && rest[0] == "pulls" && rest[2] == "merge" && r.Method == http.MethodPut:
		n, _ := strconv.Atoi(rest[1])
		pr, ok := m.prs[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		now := time.Now().UTC()
		pr.State = "closed"
		pr.Merged = true
		pr.MergedAt = &now
		m.writes.prMerges++
		_ = json.NewEncoder(w).Encode(map[string]any{"merged": true})

	case len(rest) == 3 && rest[0] == "pulls" && rest[2] == "comments" && r.Method == http.MethodGet:
		n, _ := strconv.Atoi(rest[1])
		var out []ghComment
		for _, c := range m.reviewComments[n] {
			out = append(out, *c)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 5 && rest[0] == "pulls" && rest[2] == "comments" && rest[4] == "replies" && r.Method == http.MethodPost:
		n, _ := strconv.Atoi(rest[1])
		replyTo, _ := strconv.ParseInt(rest[3], 10, 64)
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextCommentID++
		cm := &ghComment{
			ID: m.nextCommentID, Body: in.Body, User: ghUser{Login: "sync-bot"},
			InReplyToID: replyTo,
			HTMLURL:     fmt.Sprintf("https://github.com/acme/widgets/pull/%d#discussion_r%d", n, m.nextCommentID),
			CreatedAt:   time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		m.reviewComments[n] = append(m.reviewComments[n], cm)
		m.writes.reviewReplyCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(cm)

	case len(rest) == 3 && rest[0] == "pulls" && rest[1] == "comments" && r.Method == http.MethodPatch:
		cid, _ := strconv.ParseInt(rest[2], 10, 64)
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, list := range m.reviewComments {
			for _, cm := range list {
				if cm.ID == cid {
					cm.Body = in.Body
					cm.UpdatedAt = time.Now().UTC()
					m.writes.commentUpdates++
					_ = json.NewEncoder(w).Encode(cm)
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)

	case len(rest) == 3 && rest[0] == "commits" && rest[2] == "status" && r.Method == http.MethodGet:
		sha := rest[1]
		var list []ghStatus
		for _, st := range m.statuses[sha] {
			list = append(list, st)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"statuses": list})

	case len(rest) == 2 && rest[0] == "statuses" && r.Method == http.MethodPost:
		sha := rest[1]
		var in ghStatus
		_ = json.NewDecoder(r.Body).Decode(&in)
		in.UpdatedAt = time.Now().UTC()
		if m.statuses[sha] == nil {
			m.statuses[sha] = map[string]ghStatus{}
		}
		m.statuses[sha][in.Context] = in
		m.writes.statusWrites++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(in)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// mockForgeServer simulates the forge's REST API (<origin>/v1).
type mockForgeServer struct {
	mu            sync.Mutex
	srv           *httptest.Server
	wantToken     string
	nextNum       int
	nextCommentID int64
	issues        map[int]*giteaIssue
	prs           map[int]*giteaPR
	comments      map[int][]*giteaComment
	statuses      map[string][]giteaStatus // sha -> newest-first history
	writes        mockWriteCounts
}

func newMockForge(t *testing.T, wantToken string) *mockForgeServer {
	t.Helper()
	m := &mockForgeServer{
		wantToken: wantToken,
		issues:    map[int]*giteaIssue{},
		prs:       map[int]*giteaPR{},
		comments:  map[int][]*giteaComment{},
		statuses:  map[string][]giteaStatus{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockForgeServer) URL() string { return m.srv.URL }

func (m *mockForgeServer) counts() mockWriteCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

func (m *mockForgeServer) seedPR(title, body, head, base, sha, author string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextNum++
	n := m.nextNum
	m.prs[n] = &giteaPR{
		Number:    n,
		Title:     title,
		Body:      body,
		State:     "open",
		Head:      ghPRRef{Ref: head, SHA: sha},
		Base:      ghPRRef{Ref: base},
		User:      giteaUser{Login: author},
		HTMLURL:   fmt.Sprintf("https://forge.hanzo.ai/acme/widgets/pulls/%d", n),
		UpdatedAt: time.Now().UTC(),
	}
	return n
}

func (m *mockForgeServer) seedStatus(sha, ctxName, state, desc, targetURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Prepend newest-first, matching Gitea's GET /commits/{sha}/statuses.
	m.statuses[sha] = append([]giteaStatus{{
		Context:     ctxName,
		Status:      state,
		Description: desc,
		TargetURL:   targetURL,
		UpdatedAt:   time.Now().UTC(),
	}}, m.statuses[sha]...)
}

func (m *mockForgeServer) latestStatuses(sha string) map[string]giteaStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]giteaStatus{}
	for _, st := range m.statuses[sha] {
		if _, seen := out[st.Context]; !seen {
			out[st.Context] = st
		}
	}
	return out
}

func (m *mockForgeServer) serve(w http.ResponseWriter, r *http.Request) {
	if m.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+m.wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	trimmed := strings.TrimPrefix(strings.Trim(r.URL.Path, "/"), "api/v1/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 4 || parts[0] != "repos" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := parts[3:]
	switch {
	case len(rest) == 1 && rest[0] == "issues" && r.Method == http.MethodGet:
		var out []giteaIssue
		for _, it := range m.issues {
			out = append(out, *it)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 1 && rest[0] == "issues" && r.Method == http.MethodPost:
		var in struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextNum++
		n := m.nextNum
		it := &giteaIssue{
			Number: n, Title: in.Title, Body: in.Body, State: "open",
			User: giteaUser{Login: "sync-bot"}, HTMLURL: fmt.Sprintf("https://forge.hanzo.ai/acme/widgets/issues/%d", n),
			UpdatedAt: time.Now().UTC(),
		}
		m.issues[n] = it
		m.writes.issueCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(it)

	case len(rest) == 2 && rest[0] == "issues" && r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(rest[1])
		it, ok := m.issues[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if v, ok := in["title"]; ok {
			it.Title = v
		}
		if v, ok := in["body"]; ok {
			it.Body = v
		}
		if v, ok := in["state"]; ok && v != "" {
			it.State = v
		}
		it.UpdatedAt = time.Now().UTC()
		m.writes.issueUpdates++
		_ = json.NewEncoder(w).Encode(it)

	case len(rest) == 3 && rest[0] == "issues" && rest[2] == "comments" && r.Method == http.MethodGet:
		n, _ := strconv.Atoi(rest[1])
		var out []giteaComment
		for _, c := range m.comments[n] {
			out = append(out, *c)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 3 && rest[0] == "issues" && rest[2] == "comments" && r.Method == http.MethodPost:
		n, _ := strconv.Atoi(rest[1])
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextCommentID++
		cm := &giteaComment{
			ID: m.nextCommentID, Body: in.Body, User: giteaUser{Login: "sync-bot"},
			HTMLURL:   fmt.Sprintf("https://forge.hanzo.ai/acme/widgets/issues/%d#issuecomment-%d", n, m.nextCommentID),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		m.comments[n] = append(m.comments[n], cm)
		m.writes.commentCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(cm)

	case len(rest) == 3 && rest[0] == "issues" && rest[1] == "comments" && r.Method == http.MethodPatch:
		cid, _ := strconv.ParseInt(rest[2], 10, 64)
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, list := range m.comments {
			for _, cm := range list {
				if cm.ID == cid {
					cm.Body = in.Body
					cm.UpdatedAt = time.Now().UTC()
					m.writes.commentUpdates++
					_ = json.NewEncoder(w).Encode(cm)
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)

	case len(rest) == 1 && rest[0] == "pulls" && r.Method == http.MethodGet:
		var out []giteaPR
		for _, pr := range m.prs {
			out = append(out, *pr)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 1 && rest[0] == "pulls" && r.Method == http.MethodPost:
		var in struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextNum++
		n := m.nextNum
		pr := &giteaPR{
			Number: n, Title: in.Title, Body: in.Body, State: "open",
			Head: ghPRRef{Ref: in.Head}, Base: ghPRRef{Ref: in.Base},
			User: giteaUser{Login: "sync-bot"}, HTMLURL: fmt.Sprintf("https://forge.hanzo.ai/acme/widgets/pulls/%d", n),
			UpdatedAt: time.Now().UTC(),
		}
		m.prs[n] = pr
		m.writes.prCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pr)

	case len(rest) == 2 && rest[0] == "pulls" && r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(rest[1])
		pr, ok := m.prs[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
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
		if v, ok := in["state"]; ok && v != "" {
			pr.State = v
		}
		pr.UpdatedAt = time.Now().UTC()
		m.writes.prUpdates++
		_ = json.NewEncoder(w).Encode(pr)

	case len(rest) == 3 && rest[0] == "pulls" && rest[2] == "merge" && r.Method == http.MethodPost:
		n, _ := strconv.Atoi(rest[1])
		pr, ok := m.prs[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		now := time.Now().UTC()
		pr.State = "closed"
		pr.Merged = true
		pr.MergedAt = &now
		m.writes.prMerges++
		w.WriteHeader(http.StatusOK)

	case len(rest) == 3 && rest[0] == "commits" && rest[2] == "statuses" && r.Method == http.MethodGet:
		sha := rest[1]
		list := m.statuses[sha]
		if list == nil {
			list = []giteaStatus{}
		}
		_ = json.NewEncoder(w).Encode(list)

	case len(rest) == 2 && rest[0] == "statuses" && r.Method == http.MethodPost:
		sha := rest[1]
		var in struct {
			State       string `json:"state"`
			Context     string `json:"context"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		st := giteaStatus{
			Context:     in.Context,
			Status:      in.State,
			Description: in.Description,
			TargetURL:   in.TargetURL,
			UpdatedAt:   time.Now().UTC(),
		}
		m.statuses[sha] = append([]giteaStatus{st}, m.statuses[sha]...)
		m.writes.statusWrites++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(st)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// mockGitLabServer simulates gitlab.com/api/v4 for issues, MRs, issue notes,
// MR discussions & thread replies, MR merges, and commit statuses.
type mockGitLabServer struct {
	mu          sync.Mutex
	srv         *httptest.Server
	wantToken   string
	nextIssue   int
	nextMR      int
	nextNoteID  int64
	nextDiscNum int
	issues      map[int]*glIssue
	mrs         map[int]*glMR
	issueNotes  map[int][]*glNote
	discussions map[int][]*glDiscussion // mrIID -> discussions
	statuses    map[string][]glStatus   // sha -> history
	writes      mockWriteCounts
}

func newMockGitLab(t *testing.T, wantToken string) *mockGitLabServer {
	t.Helper()
	m := &mockGitLabServer{
		wantToken:   wantToken,
		issues:      map[int]*glIssue{},
		mrs:         map[int]*glMR{},
		issueNotes:  map[int][]*glNote{},
		discussions: map[int][]*glDiscussion{},
		statuses:    map[string][]glStatus{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockGitLabServer) URL() string { return m.srv.URL }

func (m *mockGitLabServer) counts() mockWriteCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

func (m *mockGitLabServer) seedIssueNote(iid int, author, body string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextNoteID++
	id := m.nextNoteID
	m.issueNotes[iid] = append(m.issueNotes[iid], &glNote{
		ID:        id,
		Body:      body,
		Author:    glAuthor{Username: author},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	})
	return id
}

func (m *mockGitLabServer) seedDiscussionReply(mrIID int, discID, author, body string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextNoteID++
	id := m.nextNoteID
	for _, d := range m.discussions[mrIID] {
		if d.ID == discID {
			d.Notes = append(d.Notes, glNote{
				ID:        id,
				Body:      body,
				Author:    glAuthor{Username: author},
				CreatedAt: time.Now().UTC(),
				UpdatedAt: time.Now().UTC(),
			})
			return id
		}
	}
	return 0
}

func (m *mockGitLabServer) seedStatus(sha, name, status, desc, targetURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[sha] = append(m.statuses[sha], glStatus{
		Name:        name,
		Status:      status,
		Description: desc,
		TargetURL:   targetURL,
		UpdatedAt:   time.Now().UTC(),
	})
}

func (m *mockGitLabServer) latestStatuses(sha string) map[string]glStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]glStatus{}
	for _, st := range m.statuses[sha] {
		out[st.Name] = st
	}
	return out
}

func (m *mockGitLabServer) serve(w http.ResponseWriter, r *http.Request) {
	if m.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+m.wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Use EscapedPath so URL-encoded project id ("acme%2Fwidgets") stays one segment.
	rawPath := r.URL.EscapedPath()
	trimmed := strings.TrimPrefix(strings.Trim(rawPath, "/"), "api/v4/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 || parts[0] != "projects" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if proj, err := url.PathUnescape(parts[1]); err != nil || proj == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	rest := parts[2:]
	switch {
	case len(rest) == 1 && rest[0] == "issues" && r.Method == http.MethodGet:
		var out []glIssue
		for _, it := range m.issues {
			out = append(out, *it)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 1 && rest[0] == "issues" && r.Method == http.MethodPost:
		var in struct {
			Title       string `json:"title"`
			Description string `json:"description"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextIssue++
		iid := m.nextIssue
		it := &glIssue{
			IID: iid, Title: in.Title, Description: in.Description, State: "opened",
			Author: glAuthor{Username: "sync-bot"}, WebURL: fmt.Sprintf("https://gitlab.com/acme/widgets/-/issues/%d", iid),
			UpdatedAt: time.Now().UTC(),
		}
		m.issues[iid] = it
		m.writes.issueCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(it)

	case len(rest) == 2 && rest[0] == "issues" && r.Method == http.MethodPut:
		iid, _ := strconv.Atoi(rest[1])
		it, ok := m.issues[iid]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if v, ok := in["title"]; ok {
			it.Title = v
		}
		if v, ok := in["description"]; ok {
			it.Description = v
		}
		if v := in["state_event"]; v == "close" {
			it.State = "closed"
		} else if v == "reopen" {
			it.State = "opened"
		}
		it.UpdatedAt = time.Now().UTC()
		m.writes.issueUpdates++
		_ = json.NewEncoder(w).Encode(it)

	case len(rest) == 3 && rest[0] == "issues" && rest[2] == "notes" && r.Method == http.MethodGet:
		iid, _ := strconv.Atoi(rest[1])
		var out []glNote
		for _, n := range m.issueNotes[iid] {
			out = append(out, *n)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 3 && rest[0] == "issues" && rest[2] == "notes" && r.Method == http.MethodPost:
		iid, _ := strconv.Atoi(rest[1])
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextNoteID++
		n := &glNote{
			ID: m.nextNoteID, Body: in.Body, Author: glAuthor{Username: "sync-bot"},
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		m.issueNotes[iid] = append(m.issueNotes[iid], n)
		m.writes.commentCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(n)

	case len(rest) == 4 && rest[0] == "issues" && rest[2] == "notes" && r.Method == http.MethodPut:
		iid, _ := strconv.Atoi(rest[1])
		nid, _ := strconv.ParseInt(rest[3], 10, 64)
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, n := range m.issueNotes[iid] {
			if n.ID == nid {
				n.Body = in.Body
				n.UpdatedAt = time.Now().UTC()
				m.writes.commentUpdates++
				_ = json.NewEncoder(w).Encode(n)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)

	case len(rest) == 1 && rest[0] == "merge_requests" && r.Method == http.MethodGet:
		var out []glMR
		for _, mr := range m.mrs {
			out = append(out, *mr)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 1 && rest[0] == "merge_requests" && r.Method == http.MethodPost:
		var in struct {
			Title        string `json:"title"`
			Description  string `json:"description"`
			SourceBranch string `json:"source_branch"`
			TargetBranch string `json:"target_branch"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextMR++
		iid := m.nextMR
		mr := &glMR{
			IID: iid, Title: in.Title, Description: in.Description, State: "opened",
			SourceBranch: in.SourceBranch, TargetBranch: in.TargetBranch,
			Author: glAuthor{Username: "sync-bot"}, WebURL: fmt.Sprintf("https://gitlab.com/acme/widgets/-/merge_requests/%d", iid),
			UpdatedAt: time.Now().UTC(),
		}
		m.mrs[iid] = mr
		m.writes.prCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(mr)

	case len(rest) == 2 && rest[0] == "merge_requests" && r.Method == http.MethodPut:
		iid, _ := strconv.Atoi(rest[1])
		mr, ok := m.mrs[iid]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if v, ok := in["title"]; ok {
			mr.Title = v
		}
		if v, ok := in["description"]; ok {
			mr.Description = v
		}
		if v := in["state_event"]; v == "close" {
			mr.State = "closed"
		} else if v == "reopen" {
			mr.State = "opened"
		}
		mr.UpdatedAt = time.Now().UTC()
		m.writes.prUpdates++
		_ = json.NewEncoder(w).Encode(mr)

	case len(rest) == 3 && rest[0] == "merge_requests" && rest[2] == "merge" && r.Method == http.MethodPut:
		iid, _ := strconv.Atoi(rest[1])
		mr, ok := m.mrs[iid]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mr.State = "merged"
		mr.UpdatedAt = time.Now().UTC()
		m.writes.prMerges++
		_ = json.NewEncoder(w).Encode(mr)

	case len(rest) == 3 && rest[0] == "merge_requests" && rest[2] == "discussions" && r.Method == http.MethodGet:
		iid, _ := strconv.Atoi(rest[1])
		var out []glDiscussion
		for _, d := range m.discussions[iid] {
			out = append(out, *d)
		}
		_ = json.NewEncoder(w).Encode(out)

	case len(rest) == 3 && rest[0] == "merge_requests" && rest[2] == "discussions" && r.Method == http.MethodPost:
		iid, _ := strconv.Atoi(rest[1])
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.nextDiscNum++
		m.nextNoteID++
		d := &glDiscussion{
			ID: fmt.Sprintf("disc_%d", m.nextDiscNum),
			Notes: []glNote{{
				ID: m.nextNoteID, Body: in.Body, Author: glAuthor{Username: "sync-bot"},
				CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}},
		}
		m.discussions[iid] = append(m.discussions[iid], d)
		m.writes.commentCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(d)

	case len(rest) == 5 && rest[0] == "merge_requests" && rest[2] == "discussions" && rest[4] == "notes" && r.Method == http.MethodPost:
		iid, _ := strconv.Atoi(rest[1])
		discID := rest[3]
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, d := range m.discussions[iid] {
			if d.ID == discID {
				m.nextNoteID++
				n := glNote{
					ID: m.nextNoteID, Body: in.Body, Author: glAuthor{Username: "sync-bot"},
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}
				d.Notes = append(d.Notes, n)
				m.writes.discussionNoteCreates++
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(n)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)

	case len(rest) == 4 && rest[0] == "merge_requests" && rest[2] == "notes" && r.Method == http.MethodPut:
		iid, _ := strconv.Atoi(rest[1])
		nid, _ := strconv.ParseInt(rest[3], 10, 64)
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, d := range m.discussions[iid] {
			for i := range d.Notes {
				if d.Notes[i].ID == nid {
					d.Notes[i].Body = in.Body
					d.Notes[i].UpdatedAt = time.Now().UTC()
					m.writes.commentUpdates++
					_ = json.NewEncoder(w).Encode(d.Notes[i])
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)

	case len(rest) == 4 && rest[0] == "repository" && rest[1] == "commits" && rest[3] == "statuses" && r.Method == http.MethodGet:
		sha := rest[2]
		list := m.statuses[sha]
		if list == nil {
			list = []glStatus{}
		}
		_ = json.NewEncoder(w).Encode(list)

	case len(rest) == 2 && rest[0] == "statuses" && r.Method == http.MethodPost:
		sha := rest[1]
		var in struct {
			State       string `json:"state"`
			Name        string `json:"name"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		st := glStatus{
			Name:        in.Name,
			Status:      in.State,
			Description: in.Description,
			TargetURL:   in.TargetURL,
			UpdatedAt:   time.Now().UTC(),
		}
		m.statuses[sha] = append(m.statuses[sha], st)
		m.writes.statusWrites++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(st)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ── Test harness wiring 3 real httptest.Servers simultaneously ───────────────

type threeWayHarness struct {
	gh    *mockGitHubServer
	forge *mockForgeServer
	gl    *mockGitLabServer
	st    *store
	syGF  Sync
	syFL  Sync
}

func setupThreeWay(t *testing.T, kind string) *threeWayHarness {
	t.Helper()
	mountSync(t)
	gh := newMockGitHub(t, "gh-tok")
	fg := newMockForge(t, "forge-tok")
	gl := newMockGitLab(t, "gl-tok")

	setCollabClientFactory(func(_ context.Context, _ string, ep Endpoint, _ Event) (collabClient, collabRepo, error) {
		repo, _, err := parseCollabRepo(ep.Provider, ep.Locator)
		if err != nil {
			return nil, collabRepo{}, err
		}
		switch canonicalCollabProvider(ep.Provider) {
		case provGitHub:
			return newGitHubCollabClient(gh.URL(), "gh-tok", gh.srv.Client()), repo, nil
		case provForge:
			return newForgeCollabClient(fg.URL(), "Bearer forge-tok", fg.srv.Client()), repo, nil
		case provGitLab:
			return newGitLabCollabClient(gl.URL(), "gl-tok", gl.srv.Client()), repo, nil
		default:
			return nil, collabRepo{}, fmt.Errorf("unexpected provider %s", ep.Provider)
		}
	})
	t.Cleanup(func() { setCollabClientFactory(nil) })

	st := testStore(t)
	syGF := seed(t, st, Sync{
		ID:        "sync_gf",
		Kind:      kind,
		Direction: dirBoth,
		Trigger:   trigWebhook,
		Actor:     "hanzo-sync",
		Source:    Endpoint{Provider: provGitHub, Locator: "https://github.com/acme/widgets"},
		Target:    Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/acme/widgets"},
	})
	syFL := seed(t, st, Sync{
		ID:        "sync_fl",
		Kind:      kind,
		Direction: dirBoth,
		Trigger:   trigWebhook,
		Actor:     "hanzo-sync",
		Source:    Endpoint{Provider: provGitLab, Locator: "https://gitlab.com/acme/widgets"},
		Target:    Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/acme/widgets"},
	})

	return &threeWayHarness{gh: gh, forge: fg, gl: gl, st: st, syGF: syGF, syFL: syFL}
}

// ── Scenario 1: 3-Way Issues + Comments + Zero Loops ─────────────────────────

func TestCollab3WayIssuesAndCommentsZeroLoop(t *testing.T) {
	h := setupThreeWay(t, kindCollab)
	ctx := context.Background()

	// 1. Open issue on GitHub → syncs to Forge AND GitLab in one event chain.
	h.gh.seedIssue("Fix OAuth callback timeout", "Callbacks over 10s drop state.", "octocat")
	res, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme",
		Locator: "https://github.com/acme/widgets", Actor: "octocat",
	})
	if err != nil {
		t.Fatalf("sync github->forge->gitlab: %v", err)
	}
	if res.Ran != 1 {
		t.Fatalf("expected 1 top-level sync to run (and chain to peer), got %+v", res)
	}

	if len(h.gh.issues) != 1 || len(h.forge.issues) != 1 || len(h.gl.issues) != 1 {
		t.Fatalf("expected 1 issue on each forge, got gh=%d forge=%d gl=%d", len(h.gh.issues), len(h.forge.issues), len(h.gl.issues))
	}
	wantOrigin := "<!-- hanzo-sync:origin=github:acme/widgets:issue:1 -->"
	if !strings.Contains(h.forge.issues[1].Body, wantOrigin) {
		t.Fatalf("forge issue missing provenance marker: %q", h.forge.issues[1].Body)
	}
	if !strings.Contains(h.gl.issues[1].Description, wantOrigin) {
		t.Fatalf("gitlab issue missing original github provenance marker: %q", h.gl.issues[1].Description)
	}

	// 2. Post comment on GitLab issue → syncs back to Forge AND GitHub!
	h.gl.seedIssueNote(1, "gl_alice", "Reproduced on staging with slow IdP.")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitLab, Org: "acme",
		Locator: "https://gitlab.com/acme/widgets", Actor: "gl_alice",
	}); err != nil {
		t.Fatalf("sync gitlab comment->forge->github: %v", err)
	}

	if len(h.forge.comments[1]) != 1 {
		t.Fatalf("expected 1 comment on forge issue, got %d", len(h.forge.comments[1]))
	}
	if len(h.gh.issueComments[1]) != 1 {
		t.Fatalf("expected 1 comment on github issue, got %d", len(h.gh.issueComments[1]))
	}
	ghBody := h.gh.issueComments[1][0].Body
	if !strings.Contains(ghBody, "**@gl_alice** on GitLab") {
		t.Fatalf("github comment missing original author attribution: %q", ghBody)
	}
	if strings.Contains(ghBody, "on Hanzo Forge") {
		t.Fatalf("github comment must NOT double-wrap hub attribution: %q", ghBody)
	}
	if !strings.Contains(ghBody, "<!-- hanzo-sync:origin=gitlab:acme/widgets:comment:1 -->") {
		t.Fatalf("github comment missing gitlab origin marker: %q", ghBody)
	}

	// 3. Re-run reconciles repeatedly from all 3 forges → 0 duplicates, 0 writes, 0 echo loops!
	beforeGH := h.gh.counts().total()
	beforeFG := h.forge.counts().total()
	beforeGL := h.gl.counts().total()

	for i := 0; i < 3; i++ {
		for _, prov := range []string{provGitHub, provForge, provGitLab} {
			r, err := cloud.Sync(ctx, cloud.SyncEvent{
				Kind: kindCollab, Provider: prov, Org: "acme", Actor: "tester", Manual: true,
			})
			if err != nil {
				t.Fatalf("repeat reconcile %d (%s): %v", i, prov, err)
			}
			if r.Ran != 0 {
				t.Fatalf("repeat reconcile %d (%s) must be 0-change no-op, got %+v", i, prov, r)
			}
		}
	}

	if len(h.gh.issues) != 1 || len(h.forge.issues) != 1 || len(h.gl.issues) != 1 {
		t.Fatalf("duplicate issues created: gh=%d forge=%d gl=%d", len(h.gh.issues), len(h.forge.issues), len(h.gl.issues))
	}
	if len(h.gh.issueComments[1]) != 1 || len(h.forge.comments[1]) != 1 || len(h.gl.issueNotes[1]) != 1 {
		t.Fatalf("duplicate comments created: gh=%d forge=%d gl=%d", len(h.gh.issueComments[1]), len(h.forge.comments[1]), len(h.gl.issueNotes[1]))
	}
	if h.gh.counts().total() != beforeGH || h.forge.counts().total() != beforeFG || h.gl.counts().total() != beforeGL {
		t.Fatalf("echo writes occurred on idempotent reconcile: gh=%+v forge=%+v gl=%+v", h.gh.counts(), h.forge.counts(), h.gl.counts())
	}
}

// ── Scenario 2: 3-Way PR/MR + Review Thread Replies + Close/Merge ────────────

func TestCollab3WayPRReviewThreadsAndLifecycle(t *testing.T) {
	h := setupThreeWay(t, kindCollab)
	ctx := context.Background()

	// 1. Open PR on Forge with branch refs → mirrored as PR on GitHub & MR on GitLab.
	h.forge.seedPR("Add OIDC PKCE", "Implements PKCE S256.", "feat/pkce", "main", "sha111111", "forge_dev")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provForge, Org: "acme",
		Locator: "https://forge.hanzo.ai/acme/widgets", Actor: "forge_dev",
	}); err != nil {
		t.Fatalf("sync forge PR: %v", err)
	}
	if len(h.gh.prs) != 1 || len(h.gl.mrs) != 1 {
		t.Fatalf("expected 1 PR/MR on GitHub & GitLab, got gh=%d gl=%d", len(h.gh.prs), len(h.gl.mrs))
	}
	if h.gh.prs[1].Head.Ref != "feat/pkce" || h.gh.prs[1].Base.Ref != "main" {
		t.Fatalf("github PR branch refs wrong: %+v -> %+v", h.gh.prs[1].Head, h.gh.prs[1].Base)
	}
	if h.gl.mrs[1].SourceBranch != "feat/pkce" || h.gl.mrs[1].TargetBranch != "main" {
		t.Fatalf("gitlab MR branch refs wrong: %s -> %s", h.gl.mrs[1].SourceBranch, h.gl.mrs[1].TargetBranch)
	}

	// 2. Post review thread comment on GitHub PR → synced to Forge & GitLab MR discussion.
	rootReviewID := h.gh.seedReviewComment(1, "auth.go", 42, "sha111111", "gh_reviewer", "Please guard nil verifier.")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme",
		Locator: "https://github.com/acme/widgets", Actor: "gh_reviewer",
	}); err != nil {
		t.Fatalf("sync github review comment: %v", err)
	}
	if len(h.forge.comments[1]) != 1 {
		t.Fatalf("expected 1 forge comment on PR, got %d", len(h.forge.comments[1]))
	}
	if len(h.gl.discussions[1]) != 1 || len(h.gl.discussions[1][0].Notes) != 1 {
		t.Fatalf("expected 1 gitlab MR discussion with 1 note, got %+v", h.gl.discussions[1])
	}
	glNoteBody := h.gl.discussions[1][0].Notes[0].Body
	if !strings.Contains(glNoteBody, "**@gh_reviewer** on GitHub") || !strings.Contains(glNoteBody, "`auth.go:42`") {
		t.Fatalf("gitlab discussion note missing reviewer/diff context: %q", glNoteBody)
	}

	// 3. Reply inside the GitLab MR discussion → synced back to Forge AND directly
	// into the EXACT GitHub PR review thread (/pulls/1/comments/{root}/replies)!
	discID := h.gl.discussions[1][0].ID
	h.gl.seedDiscussionReply(1, discID, "gl_maintainer", "Good catch, nil check added.")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitLab, Org: "acme",
		Locator: "https://gitlab.com/acme/widgets", Actor: "gl_maintainer",
	}); err != nil {
		t.Fatalf("sync gitlab discussion reply: %v", err)
	}
	if h.gh.counts().reviewReplyCreates != 1 {
		t.Fatalf("expected 1 GitHub PR review thread reply, got %+v", h.gh.counts())
	}
	if len(h.gh.reviewComments[1]) != 2 || h.gh.reviewComments[1][1].InReplyToID != rootReviewID {
		t.Fatalf("reply did not land in root GitHub review thread %d: %+v", rootReviewID, h.gh.reviewComments[1])
	}
	if !strings.Contains(h.gh.reviewComments[1][1].Body, "**@gl_maintainer** on GitLab") {
		t.Fatalf("github review reply missing gitlab author attribution: %q", h.gh.reviewComments[1][1].Body)
	}

	// 4. Merge PR #1 on Forge → propagates merged state to GitHub & GitLab!
	now := time.Now().UTC()
	h.forge.mu.Lock()
	h.forge.prs[1].State = "closed"
	h.forge.prs[1].Merged = true
	h.forge.prs[1].MergedAt = &now
	h.forge.mu.Unlock()

	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provForge, Org: "acme",
		Locator: "https://forge.hanzo.ai/acme/widgets", Actor: "forge_dev",
	}); err != nil {
		t.Fatalf("sync forge merge: %v", err)
	}
	if !h.gh.prs[1].Merged || h.gl.mrs[1].State != "merged" {
		t.Fatalf("merge did not propagate cleanly: gh.merged=%v gl.state=%q", h.gh.prs[1].Merged, h.gl.mrs[1].State)
	}

	// 5. Open a second PR on GitHub and close WITHOUT merging → propagates as "closed" (not merged).
	pr2 := h.gh.seedPR("Draft spike", "Experimental", "spike/x", "main", "sha222222", "octocat")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme",
		Locator: "https://github.com/acme/widgets", Actor: "octocat",
	}); err != nil {
		t.Fatalf("sync spike PR: %v", err)
	}
	h.gh.mu.Lock()
	h.gh.prs[pr2].State = "closed"
	h.gh.prs[pr2].Merged = false
	h.gh.mu.Unlock()
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme",
		Locator: "https://github.com/acme/widgets", Actor: "octocat",
	}); err != nil {
		t.Fatalf("sync spike close: %v", err)
	}
	if h.forge.prs[2].State != "closed" || h.forge.prs[2].Merged {
		t.Fatalf("forge spike PR want closed (not merged), got state=%q merged=%v", h.forge.prs[2].State, h.forge.prs[2].Merged)
	}
	if h.gl.mrs[2].State != "closed" {
		t.Fatalf("gitlab spike MR want closed, got %q", h.gl.mrs[2].State)
	}

	// 6. Repeat reconciles → 0 extra writes, 0 duplicates, 0 echo loops.
	beforeGH := h.gh.counts().total()
	beforeFG := h.forge.counts().total()
	beforeGL := h.gl.counts().total()
	for _, prov := range []string{provGitHub, provForge, provGitLab} {
		r, err := cloud.Sync(ctx, cloud.SyncEvent{Kind: kindCollab, Provider: prov, Org: "acme", Manual: true})
		if err != nil {
			t.Fatalf("idempotent PR reconcile (%s): %v", prov, err)
		}
		if r.Ran != 0 {
			t.Fatalf("idempotent PR reconcile (%s) changed=%+v", prov, r)
		}
	}
	if h.gh.counts().total() != beforeGH || h.forge.counts().total() != beforeFG || h.gl.counts().total() != beforeGL {
		t.Fatalf("unexpected writes on idempotent PR pass: gh=%+v forge=%+v gl=%+v", h.gh.counts(), h.forge.counts(), h.gl.counts())
	}
}

// ── Scenario 3: 3-Way CI/CD Commit Status Sync + Zero Loops ──────────────────

func TestCollab3WayCICommitStatusSyncZeroLoop(t *testing.T) {
	h := setupThreeWay(t, kindCollab)
	ctx := context.Background()
	const sha = "deadbeef0123456789abcdef"

	// 1. Forge CI emits pending -> synced to GitHub & GitLab.
	h.forge.seedStatus(sha, "hanzo/ci", "pending", "Building", "https://forge.hanzo.ai/acme/widgets/actions/runs/1")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provForge, Org: "acme",
		Locator: "https://forge.hanzo.ai/acme/widgets", Ref: "status", After: sha, Actor: "forge-ci",
	}); err != nil {
		t.Fatalf("sync forge pending status: %v", err)
	}
	if got := h.gh.statuses[sha]["hanzo/ci [sync:forge]"]; got.State != "pending" || got.TargetURL != "https://forge.hanzo.ai/acme/widgets/actions/runs/1" {
		t.Fatalf("github missing forge pending status: %+v", got)
	}
	if got := h.gl.latestStatuses(sha)["hanzo/ci [sync:forge]"]; got.Status != "pending" {
		t.Fatalf("gitlab missing forge pending status: %+v", got)
	}

	// 2. Forge CI transitions pending -> success on the SAME SHA (must NOT be dropped by cursor!).
	h.forge.seedStatus(sha, "hanzo/ci", "success", "All checks passed", "https://forge.hanzo.ai/acme/widgets/actions/runs/1")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provForge, Org: "acme",
		Locator: "https://forge.hanzo.ai/acme/widgets", Ref: "status", After: sha, Actor: "forge-ci",
	}); err != nil {
		t.Fatalf("sync forge success status: %v", err)
	}
	if got := h.gh.statuses[sha]["hanzo/ci [sync:forge]"]; got.State != "success" {
		t.Fatalf("github did not receive forge success transition: %+v", got)
	}
	if got := h.gl.latestStatuses(sha)["hanzo/ci [sync:forge]"]; got.Status != "success" {
		t.Fatalf("gitlab did not receive forge success transition: %+v", got)
	}

	// 3. GitHub Actions emits failure -> synced to Forge ("failure") & GitLab ("failed").
	h.gh.seedStatus(sha, "github/test", "failure", "1 test failed", "https://github.com/acme/widgets/actions/runs/9")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme",
		Locator: "https://github.com/acme/widgets", Ref: "status", After: sha, Actor: "github-actions",
	}); err != nil {
		t.Fatalf("sync github failure status: %v", err)
	}
	if got := h.forge.latestStatuses(sha)["github/test [sync:github]"]; got.Status != "failure" {
		t.Fatalf("forge missing github failure status: %+v", got)
	}
	if got := h.gl.latestStatuses(sha)["github/test [sync:github]"]; got.Status != "failed" {
		t.Fatalf("gitlab missing github failure status (mapped to 'failed'): %+v", got)
	}

	// 4. GitLab CI emits running -> mapped to "pending" on Forge & GitHub; repeated reconcile is 0 writes;
	// then transitions to "success" -> updates both Forge & GitHub!
	h.gl.seedStatus(sha, "gitlab-ci/lint", "running", "Linting", "https://gitlab.com/acme/widgets/-/pipelines/7")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitLab, Org: "acme",
		Locator: "https://gitlab.com/acme/widgets", Ref: "status", After: sha, Actor: "gitlab-ci",
	}); err != nil {
		t.Fatalf("sync gitlab running status: %v", err)
	}
	if got := h.forge.latestStatuses(sha)["gitlab-ci/lint [sync:gitlab]"]; got.Status != "pending" {
		t.Fatalf("forge missing gitlab running->pending status: %+v", got)
	}
	if got := h.gh.statuses[sha]["gitlab-ci/lint [sync:gitlab]"]; got.State != "pending" {
		t.Fatalf("github missing gitlab running->pending status: %+v", got)
	}

	// Verify running->pending normalization does NOT re-trigger writes on repeat reconcile!
	beforeGH := h.gh.counts().statusWrites
	beforeFG := h.forge.counts().statusWrites
	beforeGL := h.gl.counts().statusWrites
	for _, prov := range []string{provGitLab, provForge, provGitHub} {
		if _, err := cloud.Sync(ctx, cloud.SyncEvent{
			Kind: kindCollab, Provider: prov, Org: "acme", After: sha, Manual: true,
		}); err != nil {
			t.Fatalf("repeat status reconcile (%s): %v", prov, err)
		}
	}
	if h.gh.counts().statusWrites != beforeGH || h.forge.counts().statusWrites != beforeFG || h.gl.counts().statusWrites != beforeGL {
		t.Fatalf("running->pending caused loop writes: gh=%d->%d forge=%d->%d gl=%d->%d",
			beforeGH, h.gh.counts().statusWrites, beforeFG, h.forge.counts().statusWrites, beforeGL, h.gl.counts().statusWrites)
	}

	// Transition GitLab CI to success -> propagates to Forge & GitHub.
	h.gl.seedStatus(sha, "gitlab-ci/lint", "success", "Clean", "https://gitlab.com/acme/widgets/-/pipelines/7")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitLab, Org: "acme",
		Locator: "https://gitlab.com/acme/widgets", Ref: "status", After: sha, Actor: "gitlab-ci",
	}); err != nil {
		t.Fatalf("sync gitlab success status: %v", err)
	}
	if got := h.forge.latestStatuses(sha)["gitlab-ci/lint [sync:gitlab]"]; got.Status != "success" {
		t.Fatalf("forge missing gitlab success status: %+v", got)
	}
	if got := h.gh.statuses[sha]["gitlab-ci/lint [sync:gitlab]"]; got.State != "success" {
		t.Fatalf("github missing gitlab success status: %+v", got)
	}

	// Final 3x idempotency check across all 3 forges: ZERO status writes, ZERO nested tags.
	beforeGH = h.gh.counts().statusWrites
	beforeFG = h.forge.counts().statusWrites
	beforeGL = h.gl.counts().statusWrites
	for i := 0; i < 3; i++ {
		for _, prov := range []string{provGitHub, provForge, provGitLab} {
			r, err := cloud.Sync(ctx, cloud.SyncEvent{Kind: kindCollab, Provider: prov, Org: "acme", After: sha, Manual: true})
			if err != nil {
				t.Fatalf("final status reconcile %d (%s): %v", i, prov, err)
			}
			if r.Ran != 0 {
				t.Fatalf("final status reconcile %d (%s) must be no-op, got %+v", i, prov, r)
			}
		}
	}
	if h.gh.counts().statusWrites != beforeGH || h.forge.counts().statusWrites != beforeFG || h.gl.counts().statusWrites != beforeGL {
		t.Fatalf("status echo loop detected: gh=%d->%d forge=%d->%d gl=%d->%d",
			beforeGH, h.gh.counts().statusWrites, beforeFG, h.forge.counts().statusWrites, beforeGL, h.gl.counts().statusWrites)
	}
	// Verify no forge ever received its own status echoed back with [sync:<self>].
	if _, echoed := h.gh.statuses[sha]["github/test [sync:github]"]; echoed {
		t.Fatal("github received echoed self-status")
	}
	if _, echoed := h.forge.latestStatuses(sha)["hanzo/ci [sync:forge]"]; echoed {
		t.Fatal("forge received echoed self-status")
	}
	if _, echoed := h.gl.latestStatuses(sha)["gitlab-ci/lint [sync:gitlab]"]; echoed {
		t.Fatal("gitlab received echoed self-status")
	}
}

func TestCIProviderStandaloneStatusSync(t *testing.T) {
	h := setupThreeWay(t, kindCI)
	ctx := context.Background()
	const sha = "cafebabe12345678"

	h.forge.seedStatus(sha, "hanzo/build", "success", "Built", "https://forge.hanzo.ai/builds/1")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCI, Provider: provForge, Org: "acme", After: sha, Actor: "ci",
	}); err != nil {
		t.Fatalf("ci sync: %v", err)
	}
	if got := h.gh.statuses[sha]["hanzo/build [sync:forge]"]; got.State != "success" {
		t.Fatalf("ci provider github status missing: %+v", got)
	}
	if got := h.gl.latestStatuses(sha)["hanzo/build [sync:forge]"]; got.Status != "success" {
		t.Fatalf("ci provider gitlab status missing: %+v", got)
	}
}

// ── Scenario 4: In-Place Edit Propagation via content_hash ───────────────────

func TestCollabEditPropagationInPlace(t *testing.T) {
	h := setupThreeWay(t, kindCollab)
	ctx := context.Background()

	// Create issue + comment on GitHub and sync to Forge & GitLab.
	h.gh.seedIssue("Initial title", "Initial body", "octocat")
	cid := h.gh.seedIssueComment(1, "octocat", "Initial comment")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme", Actor: "octocat",
	}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	if len(h.forge.issues) != 1 || len(h.gl.issues) != 1 {
		t.Fatalf("expected 1 issue each, got forge=%d gl=%d", len(h.forge.issues), len(h.gl.issues))
	}

	// Edit title + body + comment on GitHub -> must UPDATE in place (0 new creates!).
	h.gh.mu.Lock()
	h.gh.issues[1].Title = "Updated title"
	h.gh.issues[1].Body = "Updated body with root cause"
	for _, cm := range h.gh.issueComments[1] {
		if cm.ID == cid {
			cm.Body = "Updated comment text"
		}
	}
	h.gh.mu.Unlock()

	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitHub, Org: "acme", Actor: "octocat",
	}); err != nil {
		t.Fatalf("edit sync: %v", err)
	}
	if len(h.forge.issues) != 1 || len(h.gl.issues) != 1 {
		t.Fatalf("edit created duplicate issues: forge=%d gl=%d", len(h.forge.issues), len(h.gl.issues))
	}
	if h.forge.issues[1].Title != "Updated title" || !strings.Contains(h.forge.issues[1].Body, "Updated body with root cause") {
		t.Fatalf("forge issue not updated in place: %+v", h.forge.issues[1])
	}
	if h.gl.issues[1].Title != "Updated title" || !strings.Contains(h.gl.issues[1].Description, "Updated body with root cause") {
		t.Fatalf("gitlab issue not updated in place: %+v", h.gl.issues[1])
	}
	if h.forge.counts().issueCreates != 1 || h.forge.counts().issueUpdates != 1 {
		t.Fatalf("forge expected 1 create + 1 update, got %+v", h.forge.counts())
	}
	if h.gl.counts().issueCreates != 1 || h.gl.counts().issueUpdates != 1 {
		t.Fatalf("gitlab expected 1 create + 1 update, got %+v", h.gl.counts())
	}
	if !strings.Contains(h.forge.comments[1][0].Body, "Updated comment text") || !strings.Contains(h.gl.issueNotes[1][0].Body, "Updated comment text") {
		t.Fatalf("comment edit did not propagate in place: forge=%q gl=%q", h.forge.comments[1][0].Body, h.gl.issueNotes[1][0].Body)
	}
	if len(h.forge.comments[1]) != 1 || len(h.gl.issueNotes[1]) != 1 {
		t.Fatalf("comment edit duplicated comments: forge=%d gl=%d", len(h.forge.comments[1]), len(h.gl.issueNotes[1]))
	}

	// Close issue from GitLab side -> propagates back to Forge & GitHub (origin body stays clean!).
	h.gl.mu.Lock()
	h.gl.issues[1].State = "closed"
	h.gl.mu.Unlock()
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provGitLab, Org: "acme", Actor: "gl_user",
	}); err != nil {
		t.Fatalf("gitlab close sync: %v", err)
	}
	if h.forge.issues[1].State != "closed" || h.gh.issues[1].State != "closed" {
		t.Fatalf("close did not propagate: forge=%q gh=%q", h.forge.issues[1].State, h.gh.issues[1].State)
	}
	if strings.Contains(h.gh.issues[1].Body, provenancePrefix) {
		t.Fatalf("origin GitHub issue body must NOT gain self-referential provenance marker: %q", h.gh.issues[1].Body)
	}

	// Repeat reconcile -> 0 writes!
	beforeGH := h.gh.counts().total()
	beforeFG := h.forge.counts().total()
	beforeGL := h.gl.counts().total()
	for _, prov := range []string{provGitHub, provForge, provGitLab} {
		r, err := cloud.Sync(ctx, cloud.SyncEvent{Kind: kindCollab, Provider: prov, Org: "acme", Manual: true})
		if err != nil {
			t.Fatalf("post-edit idempotency (%s): %v", prov, err)
		}
		if r.Ran != 0 {
			t.Fatalf("post-edit idempotency (%s) ran=%d", prov, r.Ran)
		}
	}
	if h.gh.counts().total() != beforeGH || h.forge.counts().total() != beforeFG || h.gl.counts().total() != beforeGL {
		t.Fatalf("writes occurred after edit convergence: gh=%+v forge=%+v gl=%+v", h.gh.counts(), h.forge.counts(), h.gl.counts())
	}
}

// ── Scenario 5: /v1/sync API CRUD & Validation for collab and ci kinds ───────

func TestCollabSyncAPICRUDAndValidation(t *testing.T) {
	app := mountSync(t)

	// Create collab sync with omitted target -> derives https://forge.hanzo.ai/acme/widgets.
	code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
		"kind":      "collab",
		"source":    map[string]any{"provider": "github", "locator": "https://github.com/acme/widgets"},
		"direction": "both",
	})
	if code != http.StatusOK {
		t.Fatalf("create collab want 200, got %d (%s)", code, body)
	}
	var v syncView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("json: %v", err)
	}
	if v.Kind != "collab" || v.Target.Provider != provForge || v.Target.Locator != "https://forge.hanzo.ai/acme/widgets" {
		t.Fatalf("unexpected collab view: %+v", v)
	}

	// Create ci sync explicitly linking GitLab -> Forge.
	code, body = do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
		"kind":   "ci",
		"source": map[string]any{"provider": "gitlab", "locator": "https://gitlab.com/acme/widgets"},
		"target": map[string]any{"provider": "forge", "locator": "acme/widgets"},
	})
	if code != http.StatusOK {
		t.Fatalf("create ci want 200, got %d (%s)", code, body)
	}

	// Validation guards: same endpoint, bad provider, non-https URL, host mismatch.
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"same endpoints", map[string]any{
			"kind":   "collab",
			"source": map[string]any{"provider": "github", "locator": "https://github.com/acme/widgets"},
			"target": map[string]any{"provider": "github", "locator": "https://github.com/acme/widgets"},
		}},
		{"bad provider", map[string]any{
			"kind":   "collab",
			"source": map[string]any{"provider": "bitbucket", "locator": "https://bitbucket.org/acme/widgets"},
		}},
		{"forge without target", map[string]any{
			"kind":   "collab",
			"source": map[string]any{"provider": "forge", "locator": "https://forge.hanzo.ai/acme/widgets"},
		}},
		{"http url rejected", map[string]any{
			"kind":   "collab",
			"source": map[string]any{"provider": "github", "locator": "http://github.com/acme/widgets"},
		}},
	} {
		if c, b := do(t, app, http.MethodPost, "/v1/sync", "acme", tc.body); c != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d (%s)", tc.name, c, b)
		}
	}
}

// ── Scenario 6: Store collab_link idempotency & cascade delete ───────────────

func TestCollabStoreLinkIdempotency(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		st := memStore(t, open)
		ctx := context.Background()

		sy := Sync{
			ID: "sync_c1", Org: "acme", Kind: kindCollab, Direction: dirBoth, Trigger: trigWebhook,
			Source:    Endpoint{Provider: provGitHub, Locator: "https://github.com/acme/widgets"},
			Target:    Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/acme/widgets"},
			CreatedAt: 100, UpdatedAt: 100,
		}
		if err := st.Upsert(ctx, sy); err != nil {
			t.Fatal(err)
		}

		link := CollabLink{
			SyncID: sy.ID, Kind: "issue",
			SrcProvider: provGitHub, SrcID: "1",
			DstProvider: provForge, DstID: "10",
			ContentHash: "hash1", UpdatedAt: 100,
		}
		if err := st.UpsertCollabLink(ctx, link); err != nil {
			t.Fatal(err)
		}
		// Idempotent upsert updates content_hash in place.
		link.ContentHash = "hash2"
		link.UpdatedAt = 200
		if err := st.UpsertCollabLink(ctx, link); err != nil {
			t.Fatal(err)
		}

		got, ok, err := st.GetCollabLink(ctx, sy.ID, "issue", provGitHub, "1", provForge)
		if err != nil || !ok || got.DstID != "10" || got.ContentHash != "hash2" {
			t.Fatalf("GetCollabLink unexpected: ok=%v err=%v got=%+v", ok, err, got)
		}
		rev, ok, err := st.FindCollabLinkByDst(ctx, sy.ID, "issue", provForge, "10")
		if err != nil || !ok || rev.SrcID != "1" {
			t.Fatalf("FindCollabLinkByDst unexpected: ok=%v err=%v got=%+v", ok, err, rev)
		}

		// Deleting the sync cleans up its collab_link rows.
		deleted, err := st.Delete(ctx, "acme", sy.ID)
		if err != nil || !deleted {
			t.Fatalf("delete sync: deleted=%v err=%v", deleted, err)
		}
		_, ok, err = st.GetCollabLink(ctx, sy.ID, "issue", provGitHub, "1", provForge)
		if err != nil || ok {
			t.Fatalf("collab_link should be removed on sync delete: ok=%v err=%v", ok, err)
		}
	})
}

// ── Scenario 7: PR/MR CI/CD Status Summary Comments across all 3 forges ──────

func TestCollab3WayPRCISummaryCommentsZeroLoop(t *testing.T) {
	h := setupThreeWay(t, kindCollab)
	ctx := context.Background()
	const sha = "abc987654321fedcba001122"

	// 1. Open PR on Forge -> mirrored to GitHub PR #1 and GitLab MR !1.
	h.forge.seedPR("Add CI summary comment", "Tracks checks across forges.", "feat/ci-summary", "main", sha, "forge_dev")
	if _, err := cloud.Sync(ctx, cloud.SyncEvent{
		Kind: kindCollab, Provider: provForge, Org: "acme",
		Locator: "https://forge.hanzo.ai/acme/widgets", Actor: "forge_dev",
	}); err != nil {
		t.Fatalf("sync PR: %v", err)
	}
	if len(h.gh.prs) != 1 || len(h.gl.mrs) != 1 {
		t.Fatalf("expected 1 PR/MR on each forge, got gh=%d gl=%d", len(h.gh.prs), len(h.gl.mrs))
	}
	// No statuses yet -> no CI summary comments posted prematurely.
	if len(h.gh.issueComments[1]) != 0 || len(h.forge.comments[1]) != 0 || len(h.gl.discussions[1]) != 0 {
		t.Fatalf("expected 0 comments before CI statuses exist, got gh=%d forge=%d gl=%d",
			len(h.gh.issueComments[1]), len(h.forge.comments[1]), len(h.gl.discussions[1]))
	}

	// 2. Emit CI statuses from ALL THREE forges on the open PR head SHA.
	h.forge.seedStatus(sha, "hanzo/ci", "pending", "Building binary", "https://forge.hanzo.ai/acme/widgets/actions/runs/42")
	h.gh.seedStatus(sha, "github/unit", "failure", "2 tests failed", "https://github.com/acme/widgets/actions/runs/99")
	h.gl.seedStatus(sha, "gitlab-ci/lint", "running", "Running golangci-lint", "https://gitlab.com/acme/widgets/-/pipelines/77")

	for _, prov := range []string{provForge, provGitHub, provGitLab} {
		if _, err := cloud.Sync(ctx, cloud.SyncEvent{
			Kind: kindCollab, Provider: prov, Org: "acme", Ref: "status", After: sha, Actor: "ci-bot",
		}); err != nil {
			t.Fatalf("sync initial statuses (%s): %v", prov, err)
		}
	}

	// Verify EXACTLY ONE CI summary comment exists on each of GitHub, Forge, and GitLab.
	if len(h.gh.issueComments[1]) != 1 {
		t.Fatalf("github PR want exactly 1 CI summary comment, got %d", len(h.gh.issueComments[1]))
	}
	if len(h.forge.comments[1]) != 1 {
		t.Fatalf("forge PR want exactly 1 CI summary comment, got %d", len(h.forge.comments[1]))
	}
	if len(h.gl.discussions[1]) != 1 || len(h.gl.discussions[1][0].Notes) != 1 {
		t.Fatalf("gitlab MR want exactly 1 CI summary discussion note, got %+v", h.gl.discussions[1])
	}

	checkSummary := func(platform, body string, wantSubstrings ...string) {
		t.Helper()
		for _, sub := range wantSubstrings {
			if !strings.Contains(body, sub) {
				t.Fatalf("%s CI summary missing %q:\n%s", platform, sub, body)
			}
		}
		if strings.Contains(body, "**@sync-bot**") {
			t.Fatalf("%s CI summary was wrongly cross-mirrored as user comment:\n%s", platform, body)
		}
	}

	commonInitial := []string{
		"### CI/CD Status (`abc987654321`)",
		"| `hanzo/ci` | Hanzo Forge | ⏳ pending | Building binary | [logs](https://forge.hanzo.ai/acme/widgets/actions/runs/42) |",
		"| `github/unit` | GitHub | ❌ failure | 2 tests failed | [logs](https://github.com/acme/widgets/actions/runs/99) |",
		"[logs](https://gitlab.com/acme/widgets/-/pipelines/77)",
		"<!-- hanzo-sync:ci-summary:acme/widgets#1 -->",
	}
	checkSummary("GitHub", h.gh.issueComments[1][0].Body, append(commonInitial, "⏳ pending | Running golangci-lint")...)
	checkSummary("Forge", h.forge.comments[1][0].Body, append(commonInitial, "⏳ pending | Running golangci-lint")...)
	checkSummary("GitLab", h.gl.discussions[1][0].Notes[0].Body, append(commonInitial, "⏳ running | Running golangci-lint")...)

	// 3. Transition all 3 CI checks to success -> MUST update the SAME single comment IN PLACE on all 3 forges!
	h.forge.seedStatus(sha, "hanzo/ci", "success", "Build green", "https://forge.hanzo.ai/acme/widgets/actions/runs/42")
	h.gh.seedStatus(sha, "github/unit", "success", "All 142 tests passed", "https://github.com/acme/widgets/actions/runs/99")
	h.gl.seedStatus(sha, "gitlab-ci/lint", "success", "Zero lint issues", "https://gitlab.com/acme/widgets/-/pipelines/77")

	for _, prov := range []string{provForge, provGitHub, provGitLab} {
		if _, err := cloud.Sync(ctx, cloud.SyncEvent{
			Kind: kindCollab, Provider: prov, Org: "acme", Ref: "status", After: sha, Actor: "ci-bot",
		}); err != nil {
			t.Fatalf("sync green statuses (%s): %v", prov, err)
		}
	}

	if len(h.gh.issueComments[1]) != 1 || len(h.forge.comments[1]) != 1 || len(h.gl.discussions[1]) != 1 || len(h.gl.discussions[1][0].Notes) != 1 {
		t.Fatalf("status update duplicated CI summary comments: gh=%d forge=%d gl=%+v",
			len(h.gh.issueComments[1]), len(h.forge.comments[1]), h.gl.discussions[1])
	}
	if h.gh.counts().commentCreates != 1 || h.gh.counts().commentUpdates < 1 {
		t.Fatalf("github expected 1 create + in-place update, got %+v", h.gh.counts())
	}
	if h.forge.counts().commentCreates != 1 || h.forge.counts().commentUpdates < 1 {
		t.Fatalf("forge expected 1 create + in-place update, got %+v", h.forge.counts())
	}
	if h.gl.counts().commentCreates != 1 || h.gl.counts().commentUpdates < 1 {
		t.Fatalf("gitlab expected 1 create + in-place update, got %+v", h.gl.counts())
	}

	commonGreen := []string{
		"| `hanzo/ci` | Hanzo Forge | ✅ success | Build green | [logs](https://forge.hanzo.ai/acme/widgets/actions/runs/42) |",
		"| `github/unit` | GitHub | ✅ success | All 142 tests passed | [logs](https://github.com/acme/widgets/actions/runs/99) |",
		"| `gitlab-ci/lint` | GitLab | ✅ success | Zero lint issues | [logs](https://gitlab.com/acme/widgets/-/pipelines/77) |",
		"<!-- hanzo-sync:ci-summary:acme/widgets#1 -->",
	}
	checkSummary("GitHub", h.gh.issueComments[1][0].Body, commonGreen...)
	checkSummary("Forge", h.forge.comments[1][0].Body, commonGreen...)
	checkSummary("GitLab", h.gl.discussions[1][0].Notes[0].Body, commonGreen...)

	// 4. Repeat reconciles 3x from all 3 forges -> ZERO extra writes, ZERO duplicates, ZERO loops!
	beforeGH := h.gh.counts().total()
	beforeFG := h.forge.counts().total()
	beforeGL := h.gl.counts().total()

	for i := 0; i < 3; i++ {
		for _, prov := range []string{provGitHub, provForge, provGitLab} {
			r, err := cloud.Sync(ctx, cloud.SyncEvent{
				Kind: kindCollab, Provider: prov, Org: "acme", After: sha, Manual: true,
			})
			if err != nil {
				t.Fatalf("repeat CI summary reconcile %d (%s): %v", i, prov, err)
			}
			if r.Ran != 0 {
				t.Fatalf("repeat CI summary reconcile %d (%s) must be no-op, got %+v", i, prov, r)
			}
		}
	}
	if h.gh.counts().total() != beforeGH || h.forge.counts().total() != beforeFG || h.gl.counts().total() != beforeGL {
		t.Fatalf("echo writes occurred after CI summary convergence: gh=%+v forge=%+v gl=%+v",
			h.gh.counts(), h.forge.counts(), h.gl.counts())
	}
}
