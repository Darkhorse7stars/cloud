package forge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// initStub answers the two routes Init touches: the create, and the
// branch-protection read of monotone. It records every call and every JSON body
// sent, so a test can see what Init asked of the repository.
type initStub struct {
	*httptest.Server
	mu     sync.Mutex
	exists bool // the repository is already there: the create answers 409
	calls  []string
	bodies []map[string]any
}

func newInitStub(t *testing.T, exists bool) *initStub {
	t.Helper()
	s := &initStub{exists: exists}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		if len(body) > 0 {
			var in map[string]any
			_ = json.Unmarshal(body, &in)
			s.bodies = append(s.bodies, in)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/orgs/acme/repos"):
			if s.exists {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/branch_protections"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"rule_name": "**", "enable_push": true, "enable_force_push": false}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *initStub) init(t *testing.T) error {
	t.Helper()
	c, err := New(s.URL, "machine-token-value")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c.Init(context.Background(), "acme", "api", "synced from github.com")
}

// leavesActions asserts Init made the create and read the branch rule, and sent
// nothing that names the Actions unit.
func (s *initStub) leavesActions(t *testing.T) {
	t.Helper()
	want := []string{"POST /v1/orgs/acme/repos", "GET /v1/repos/acme/api/branch_protections"}
	if !slices.Equal(s.calls, want) {
		t.Fatalf("calls=%v; want %v", s.calls, want)
	}
	for _, b := range s.bodies {
		if _, ok := b["has_actions"]; ok {
			t.Fatalf("body %v names has_actions; Init must leave the unit as the forge made it", b)
		}
	}
}

// An imported repository runs its workflows on the forge, so Init leaves the
// Actions unit on: it creates the repository with the forge's default units and
// sends no PATCH that turns the unit off.
func TestInit_LeavesActionsOn(t *testing.T) {
	s := newInitStub(t, false)
	if err := s.init(t); err != nil {
		t.Fatalf("Init: %v", err)
	}
	s.leavesActions(t)
}

// A repository already there (409) is the state wanted; Init states the branch
// rule and still leaves the Actions unit alone.
func TestInit_LeavesActionsOnOnARepositoryAlreadyThere(t *testing.T) {
	s := newInitStub(t, true)
	if err := s.init(t); err != nil {
		t.Fatalf("Init on an existing repository: %v", err)
	}
	s.leavesActions(t)
}
