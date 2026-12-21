package cloud

import (
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
)

type stubStore struct{}

func (*stubStore) Close() error { return nil }

// TestEachOwnedSkipsNonOwnedSQLNamespacesBeforeOpen proves that on hanzo-sql,
// EachOwned checks lease ownership BEFORE opening/migrating a store so peer
// replicas never re-run migrations or dial broker role pools for orgs they do
// not own.
func TestEachOwnedSkipsNonOwnedSQLNamespacesBeforeOpen(t *testing.T) {
	var opens atomic.Int32
	c := NewOrgStore(Base{DataDir: t.TempDir()}, "agents", func(*sql.DB) (*stubStore, error) {
		opens.Add(1)
		return &stubStore{}, nil
	})
	t.Cleanup(func() { _ = c.CloseAll() })

	mine := principal.MustOrgNamespace("org-owned", "")
	peer := principal.MustOrgNamespace("org-peer", "")
	peer2 := principal.MustOrgNamespace("org-peer-2", "")

	// Simulate hanzo-sql mode with 3 pending namespaces in memory:
	// - mine is open and leased by this replica
	// - peer and peer2 are denied (owned by peer replicas) and NOT open in byNS
	c.mu.Lock()
	c.sql = true
	c.sqlLoadedAt = time.Now()
	c.sqlSeen = map[namespace.Namespace]bool{mine: true, peer: true, peer2: true}
	c.pending = map[namespace.Namespace]bool{mine: true, peer: true, peer2: true}
	c.byNS[mine] = &stubStore{}
	c.mu.Unlock()

	c.leaseMu.Lock()
	c.leases = map[namespace.Namespace]time.Time{mine: time.Now().Add(time.Minute)}
	c.denied = map[namespace.Namespace]time.Time{
		peer:  time.Now().Add(time.Minute),
		peer2: time.Now().Add(time.Minute),
	}
	c.leaseMu.Unlock()

	var visited []string
	if err := c.EachOwned(func(ns namespace.Namespace, _ *stubStore, err error) {
		if err != nil {
			t.Errorf("EachOwned(%s): %v", ns, err)
		}
		visited = append(visited, ns.ID())
	}); err != nil {
		t.Fatalf("EachOwned: %v", err)
	}

	if len(visited) != 1 || visited[0] != "org-owned" {
		t.Fatalf("EachOwned visited %v; want [org-owned]", visited)
	}
	if opens.Load() != 0 {
		t.Fatalf("EachOwned called open %d times for non-owned namespaces; want 0", opens.Load())
	}
	// here() must recognize sqlSeen namespaces directly from memory.
	if !c.here(peer) {
		t.Fatal("here(peer) = false; want true from sqlSeen cache")
	}
}
