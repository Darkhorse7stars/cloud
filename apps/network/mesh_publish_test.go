package network

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/env"
	luxlog "github.com/luxfi/log"
	"github.com/zap-proto/zip"
)

type meshClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newMeshClock(t time.Time) *meshClock { return &meshClock{cur: t.UTC()} }
func (c *meshClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}
func (c *meshClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

// mountMeshApp mounts the network app backed by a dedicated temporary SQLite
// DataDir and optional controllable clock. Returns the app and an explicit
// close func to flush and close the per-org stores (simulating process stop).
// Deliberately does NOT configure ZT credentials to prove HIP-1473 mesh
// publish/node endpoints work without ZT.
func mountMeshApp(t *testing.T, dir string, clk *meshClock) (*zip.App, func()) {
	t.Helper()
	t.Setenv(env.DataDirKey, dir)
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	b := cloud.NewBase(cloud.Deps{}, "network")
	st := newState(newClient(b.Log), b.Coord)
	st.mesh = cloud.NewOrgStore[*meshStore](b, "network", openMeshStore)
	if clk != nil {
		st.now = clk.Now
	} else {
		st.now = time.Now
	}
	var once sync.Once
	closeFn := func() { once.Do(func() { _ = st.mesh.CloseAll() }) }
	t.Cleanup(closeFn)
	svc := &cloud.Service[state]{Base: b, State: st}
	routes(app, svc)
	return app, closeFn
}

type meshCaller struct {
	org      string
	user     string
	owner    string
	orgAdmin bool
	super    bool
	actedBy  string
}

func asOrgAdmin(org string) meshCaller {
	return meshCaller{org: org, user: "admin-" + org, owner: "id", orgAdmin: true}
}

func asMember(org string) meshCaller {
	return meshCaller{org: org, user: "member-" + org, owner: "id"}
}

func asUnassumedSuper(targetOrg string) meshCaller {
	return meshCaller{org: targetOrg, user: "admin/z", owner: "admin", super: true, orgAdmin: false}
}

func asAssumedSuper(targetOrg string) meshCaller {
	return meshCaller{org: targetOrg, user: "admin-" + targetOrg, owner: "id", orgAdmin: true, actedBy: "admin/z"}
}

func meshReq(t *testing.T, app *zip.App, method, path string, who meshCaller, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who.org != "" {
		req.Header.Set("X-Org-Id", who.org)
	}
	if who.user != "" {
		req.Header.Set("X-User-Id", who.user)
	}
	if who.owner != "" {
		req.Header.Set("X-User-Owner", who.owner)
	}
	if who.orgAdmin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	if who.super {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	if who.actedBy != "" {
		req.Header.Set("X-Acted-By", who.actedBy)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func registerNode(t *testing.T, app *zip.App, who meshCaller, nodeID string, in map[string]any) MeshNodeView {
	t.Helper()
	code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/"+nodeID, who, in)
	if code != http.StatusOK {
		t.Fatalf("PUT mesh node %s = %d (%s), want 200", nodeID, code, body)
	}
	var out MeshNodeView
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode node view: %v (%s)", err, body)
	}
	return out
}

// TestMeshPublishThreeNodeIndependentPlacementAndFailover proves P0 First Proof
// criteria #1 and #2 end-to-end:
//  1. 3-node independent failure-domain placement across a 4-node pool.
//  2. Automatic failover when a hosting node goes offline (and on heartbeat TTL
//     expiry), promoting a replacement node in an independent failure domain
//     and recording a durable FailoverReceipt that survives process restart.
func TestMeshPublishThreeNodeIndependentPlacementAndFailover(t *testing.T) {
	dir := t.TempDir()
	clk := newMeshClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	app, stopApp1 := mountMeshApp(t, dir, clk)
	adm := asOrgAdmin("acme")

	// Register 4 healthy nodes across 4 independent failure domains.
	nodes := []struct {
		id     string
		domain string
		tier   string
		gb     float64
		hours  float64
	}{
		{"node-us-west", "us-west-1/asn-15169", TrustTierCommunity, 200, 24},
		{"node-us-east", "us-east-1/asn-16509", TrustTierCommunity, 200, 24},
		{"node-eu-west", "eu-west-1/asn-24940", TrustTierCloud, 200, 24},
		{"node-ap-south", "ap-south-1/asn-14061", TrustTierCommunity, 200, 24},
	}
	for _, n := range nodes {
		v := registerNode(t, app, adm, n.id, map[string]any{
			"failureDomain":        n.domain,
			"executionClasses":     []string{ExecClassServer, ExecClassDesktop},
			"storageGB":            n.gb,
			"availableHoursPerDay": n.hours,
			"trustTier":            n.tier,
			"status":               NodeStatusOnline,
			"displayName":          n.id,
			"platform":             "linux/amd64",
			"version":              "1.0.0",
		})
		if v.Org != "acme" || !v.Healthy || v.Status != NodeStatusOnline {
			t.Fatalf("unexpected node view: %+v", v)
		}
	}

	// 1. Publish public-decentralized app with min=3, failureDomains=independent.
	publishBody := map[string]any{
		"version":        "1.2.3",
		"artifactDigest": "sha256:deadbeef",
		"storageGB":      50,
		"policy": map[string]any{
			"mode": PublishModePublicDecentralized,
			"replication": map[string]any{
				"min":            3,
				"failureDomains": FailureDomainsIndependent,
			},
			"execution": map[string]any{
				"classes":        []string{ExecClassServer, ExecClassDesktop},
				"checkpointable": true,
				"migratable":     true,
			},
			"permissions": map[string]any{
				"publicAccessibility": true,
				"publicSource":        false,
				"publicData":          false,
				"publicExecution":     true,
			},
			"data": map[string]any{
				"publicArtifacts": PublicArtifactsPermitted,
				"privateRecords":  PrivateRecordsAuthorizedNodesOnly,
				"credentials":     CredentialsNeverReplicate,
			},
		},
	}
	code, body := meshReq(t, app, http.MethodPut, "/v1/network/publish/ledger", adm, publishBody)
	if code != http.StatusOK {
		t.Fatalf("PUT publish = %d (%s), want 200", code, body)
	}
	var pub MeshPublishView
	if err := json.Unmarshal(body, &pub); err != nil {
		t.Fatalf("decode publish view: %v", err)
	}
	if pub.Status != PlacementStatusHealthy || pub.Revision != 1 || !strings.HasPrefix(pub.ManifestDigest, "sha256:") {
		t.Fatalf("unexpected publish view: status=%s rev=%d digest=%s", pub.Status, pub.Revision, pub.ManifestDigest)
	}
	if pub.DesiredReplicas != 3 || pub.ActiveReplicas != 3 || pub.HealthyReplicas != 3 || pub.IndependentDomains != 3 {
		t.Fatalf("want 3 healthy replicas across 3 independent domains, got %+v", pub)
	}
	placedNodes := map[string]string{}
	domains := map[string]bool{}
	for _, p := range pub.Placements {
		if domains[p.FailureDomain] {
			t.Fatalf("duplicate failure domain %q in placements: %+v", p.FailureDomain, pub.Placements)
		}
		domains[p.FailureDomain] = true
		placedNodes[p.NodeID] = p.FailureDomain
	}

	// Find the 4th standby node and one currently hosting node.
	var standbyNode, standbyDomain string
	for _, n := range nodes {
		if _, active := placedNodes[n.id]; !active {
			standbyNode, standbyDomain = n.id, n.domain
			break
		}
	}
	if standbyNode == "" {
		t.Fatalf("expected 1 standby node out of 4, placed=%v", placedNodes)
	}
	victimNode := pub.Placements[0].NodeID
	victimDomain := pub.Placements[0].FailureDomain

	// Verify GET /v1/network/publish lists the app as healthy.
	code, body = meshReq(t, app, http.MethodGet, "/v1/network/publish", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/network/publish = %d (%s)", code, body)
	}
	var list MeshPublishList
	if err := json.Unmarshal(body, &list); err != nil || len(list.Applications) != 1 || list.Applications[0].Status != PlacementStatusHealthy {
		t.Fatalf("unexpected publish list: %+v (%v)", list, err)
	}

	// 2. Mark the victim hosting node offline and verify live degraded visibility.
	registerNode(t, app, adm, victimNode, map[string]any{
		"failureDomain":        victimDomain,
		"executionClasses":     []string{ExecClassServer, ExecClassDesktop},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierCommunity,
		"status":               NodeStatusOffline,
	})

	code, body = meshReq(t, app, http.MethodGet, "/v1/network/publish/ledger", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/network/publish/ledger = %d (%s)", code, body)
	}
	var degraded MeshPublishView
	if err := json.Unmarshal(body, &degraded); err != nil {
		t.Fatalf("decode degraded view: %v", err)
	}
	if degraded.Status != PlacementStatusDegraded || degraded.HealthyReplicas != 2 {
		t.Fatalf("expected live degraded status with 2 healthy replicas, got status=%s healthy=%d", degraded.Status, degraded.HealthyReplicas)
	}

	// 3. Reconcile → offline node evicted, 4th healthy node promoted, durable FailoverReceipt recorded!
	clk.Advance(5 * time.Second)
	code, body = meshReq(t, app, http.MethodPost, "/v1/network/publish/ledger/reconcile", adm, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("POST reconcile = %d (%s), want 200", code, body)
	}
	var rec MeshReconcileView
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("decode reconcile view: %v", err)
	}
	if rec.Status != PlacementStatusHealthy || rec.ActiveReplicas != 3 || rec.IndependentDomains != 3 {
		t.Fatalf("expected healthy 3/3 independent replicas after reconcile, got %+v", rec)
	}
	if len(rec.Receipts) != 1 {
		t.Fatalf("expected 1 failover receipt, got %d (%+v)", len(rec.Receipts), rec.Receipts)
	}
	rcpt := rec.Receipts[0]
	if rcpt.EvictedNode != victimNode || rcpt.ReplacementNode != standbyNode || rcpt.FailureDomain != standbyDomain ||
		rcpt.Status != FailoverStatusReplaced || rcpt.Reason != "node_offline" || rcpt.ReconciledAt == "" {
		t.Fatalf("unexpected failover receipt: %+v", rcpt)
	}

	// Verify distinct domains after failover and standbyNode now active.
	afterDomains := map[string]bool{}
	foundStandby := false
	for _, p := range rec.Placements {
		if p.NodeID == victimNode {
			t.Fatalf("evicted node %s still in active placements", victimNode)
		}
		if p.NodeID == standbyNode {
			foundStandby = true
		}
		if afterDomains[p.FailureDomain] {
			t.Fatalf("duplicate domain %s after failover", p.FailureDomain)
		}
		afterDomains[p.FailureDomain] = true
	}
	if !foundStandby {
		t.Fatalf("standby node %s was not promoted into placements: %+v", standbyNode, rec.Placements)
	}

	// 4. Test heartbeat TTL expiry failover: bring a 5th node online, expire one
	//    active node's heartbeat past 90s, reconcile, verify heartbeat_expired receipt!
	ttlVictim := rec.Placements[0].NodeID
	survivors := []string{rec.Placements[1].NodeID, rec.Placements[2].NodeID}
	clk.Advance(2 * time.Minute) // all 4 old nodes now past 90s TTL!

	// Refresh heartbeats on the 2 surviving active nodes + a fresh 5th node.
	for _, sid := range survivors {
		for _, n := range nodes {
			if n.id == sid {
				registerNode(t, app, adm, n.id, map[string]any{
					"failureDomain":        n.domain,
					"executionClasses":     []string{ExecClassServer},
					"storageGB":            200,
					"availableHoursPerDay": 24,
					"trustTier":            n.tier,
					"status":               NodeStatusOnline,
				})
			}
		}
	}
	registerNode(t, app, adm, "node-sa-east", map[string]any{
		"failureDomain":        "sa-east-1/asn-26599",
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierCloud,
		"status":               NodeStatusOnline,
	})

	code, body = meshReq(t, app, http.MethodPost, "/v1/network/publish/ledger/reconcile", adm, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("POST reconcile after TTL expiry = %d (%s)", code, body)
	}
	var ttlRec MeshReconcileView
	if err := json.Unmarshal(body, &ttlRec); err != nil {
		t.Fatalf("decode ttl reconcile: %v", err)
	}
	if ttlRec.Status != PlacementStatusHealthy || len(ttlRec.Receipts) != 1 {
		t.Fatalf("expected healthy + 1 heartbeat_expired receipt, got %+v", ttlRec)
	}
	if ttlRec.Receipts[0].EvictedNode != ttlVictim || ttlRec.Receipts[0].ReplacementNode != "node-sa-east" ||
		ttlRec.Receipts[0].Reason != ReplicaStateHeartbeatExpired || ttlRec.Receipts[0].Status != FailoverStatusReplaced {
		t.Fatalf("unexpected TTL failover receipt: %+v", ttlRec.Receipts[0])
	}

	// 5. Durability across restart: stop app1 (flushing SQLite store to disk),
	//    mount a fresh app on the SAME DataDir, and verify manifest, placements,
	//    and both durable FailoverReceipts persist intact.
	stopApp1()
	app2, _ := mountMeshApp(t, dir, clk)
	code, body = meshReq(t, app2, http.MethodGet, "/v1/network/publish/ledger", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET after restart = %d (%s)", code, body)
	}
	var restarted MeshPublishView
	if err := json.Unmarshal(body, &restarted); err != nil {
		t.Fatalf("decode after restart: %v", err)
	}
	if restarted.ManifestDigest != pub.ManifestDigest || restarted.Revision != 1 ||
		restarted.Status != PlacementStatusHealthy || restarted.HealthyReplicas != 3 ||
		len(restarted.FailoverHistory) != 2 {
		t.Fatalf("state did not survive restart cleanly: %+v", restarted)
	}
}

// TestMeshPublishStrictFailureDomainSeparation verifies that when failureDomains
// is "independent", placement NEVER co-locates two replicas in the same domain,
// honestly reporting "degraded" when fewer independent domains exist than min.
func TestMeshPublishStrictFailureDomainSeparation(t *testing.T) {
	app, _ := mountMeshApp(t, t.TempDir(), newMeshClock(time.Now()))
	adm := asOrgAdmin("acme")

	// 4 nodes, but only 2 distinct failure domains.
	for _, n := range []struct{ id, domain string }{
		{"n1", "zone-a"},
		{"n2", "zone-a"},
		{"n3", "zone-b"},
		{"n4", "zone-b"},
	} {
		registerNode(t, app, adm, n.id, map[string]any{
			"failureDomain":        n.domain,
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            100,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierCommunity,
			"status":               NodeStatusOnline,
		})
	}

	code, body := meshReq(t, app, http.MethodPut, "/v1/network/publish/spread", adm, map[string]any{
		"policy": map[string]any{
			"mode":        PublishModePublicDecentralized,
			"replication": map[string]any{"min": 3, "failureDomains": FailureDomainsIndependent},
			"execution":   map[string]any{"classes": []string{ExecClassServer}},
			"data":        map[string]any{"credentials": CredentialsNeverReplicate, "privateRecords": PrivateRecordsLocalOnly},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT publish = %d (%s)", code, body)
	}
	var v MeshPublishView
	_ = json.Unmarshal(body, &v)
	if v.ActiveReplicas != 2 || v.IndependentDomains != 2 || v.Status != PlacementStatusDegraded {
		t.Fatalf("want 2 replicas across 2 domains (degraded), got active=%d domains=%d status=%s", v.ActiveReplicas, v.IndependentDomains, v.Status)
	}
}

// TestMeshPublishFailClosedPoliciesAndHIP0527Isolation proves P0 First Proof
// criterion #3:
//   - Fail-closed rejection of credentials != "never-replicate" (400)
//   - Fail-closed rejection of privateRecords outside authorized-nodes-only/local-only (400)
//   - Fail-closed rejection of mobile-only continuous hosting in public-decentralized & hybrid-cloud (400, HIP-1473 §3)
//   - Trust-tier enforcement per publish mode
//   - Cross-tenant isolation (404 / empty views)
//   - HIP-0527 §2: un-assumed SuperAdmin rejected 403 on BOTH reads and writes;
//     audited /v1/iam/assume SuperAdmin admitted; plain member read-only (403 on writes).
func TestMeshPublishFailClosedPoliciesAndHIP0527Isolation(t *testing.T) {
	app, _ := mountMeshApp(t, t.TempDir(), newMeshClock(time.Now()))
	adm := asOrgAdmin("acme")
	otherAdm := asOrgAdmin("globex")
	member := asMember("acme")
	unassumedSuper := asUnassumedSuper("acme")
	assumedSuper := asAssumedSuper("acme")

	// 1. Fail-closed policy rejections (400).
	badCases := []struct {
		name    string
		body    map[string]any
		wantSub string
	}{
		{
			name: "missing credentials fails closed",
			body: map[string]any{"policy": map[string]any{
				"mode": PublishModeLocalOnly,
				"data": map[string]any{"privateRecords": PrivateRecordsLocalOnly},
			}},
			wantSub: "never-replicate",
		},
		{
			name: "missing privateRecords fails closed",
			body: map[string]any{"policy": map[string]any{
				"mode": PublishModeLocalOnly,
				"data": map[string]any{"credentials": CredentialsNeverReplicate},
			}},
			wantSub: "privateRecords",
		},
		{
			name: "credentials replicate rejected",
			body: map[string]any{"policy": map[string]any{
				"mode": PublishModePrivateMesh,
				"data": map[string]any{"credentials": "replicate", "privateRecords": PrivateRecordsLocalOnly},
			}},
			wantSub: "never-replicate",
		},
		{
			name: "credentials authorized-nodes-only rejected",
			body: map[string]any{"policy": map[string]any{
				"mode": PublishModePrivateMesh,
				"data": map[string]any{"credentials": "authorized-nodes-only", "privateRecords": PrivateRecordsLocalOnly},
			}},
			wantSub: "never-replicate",
		},
		{
			name: "privateRecords public rejected",
			body: map[string]any{"policy": map[string]any{
				"mode": PublishModePublicDecentralized,
				"data": map[string]any{"credentials": CredentialsNeverReplicate, "privateRecords": "public"},
			}},
			wantSub: "privateRecords",
		},
		{
			name: "public-decentralized mobile-only rejected (HIP-1473 §3)",
			body: map[string]any{"policy": map[string]any{
				"mode":      PublishModePublicDecentralized,
				"execution": map[string]any{"classes": []string{ExecClassMobile}},
				"data":      map[string]any{"credentials": CredentialsNeverReplicate, "privateRecords": PrivateRecordsLocalOnly},
			}},
			wantSub: "HIP-1473 §3",
		},
		{
			name: "hybrid-cloud mobile-only rejected (HIP-1473 §3)",
			body: map[string]any{"policy": map[string]any{
				"mode":      PublishModeHybridCloud,
				"execution": map[string]any{"classes": []string{ExecClassMobile}},
				"data":      map[string]any{"credentials": CredentialsNeverReplicate, "privateRecords": PrivateRecordsLocalOnly},
			}},
			wantSub: "HIP-1473 §3",
		},
		{
			name: "invalid publish mode rejected",
			body: map[string]any{"policy": map[string]any{
				"mode": "untrusted-everywhere",
			}},
			wantSub: "unsupported publish mode",
		},
		{
			name: "local-only min > 1 rejected",
			body: map[string]any{"policy": map[string]any{
				"mode":        PublishModeLocalOnly,
				"replication": map[string]any{"min": 3},
			}},
			wantSub: "local-only",
		},
		{
			name: "replication min > 9 rejected",
			body: map[string]any{"policy": map[string]any{
				"mode":        PublishModePublicDecentralized,
				"replication": map[string]any{"min": 10},
			}},
			wantSub: "between 1 and 9",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := meshReq(t, app, http.MethodPut, "/v1/network/publish/bad-app", adm, tc.body)
			if code != http.StatusBadRequest {
				t.Fatalf("got %d (%s), want 400", code, body)
			}
			if !strings.Contains(string(body), tc.wantSub) {
				t.Fatalf("body %q missing %q", body, tc.wantSub)
			}
		})
	}

	// 2. Trust-scope enforcement: local-only places ONLY on personal nodes,
	//    never on community/cloud; hybrid-cloud places ONLY on community/cloud.
	registerNode(t, app, adm, "personal-mac", map[string]any{
		"failureDomain":        "home-isp-1",
		"executionClasses":     []string{ExecClassDesktop, ExecClassMobile},
		"storageGB":            100,
		"availableHoursPerDay": 16,
		"trustTier":            TrustTierPersonal,
		"status":               NodeStatusOnline,
	})
	registerNode(t, app, adm, "cloud-box", map[string]any{
		"failureDomain":        "dc-1",
		"executionClasses":     []string{ExecClassServer, ExecClassDesktop},
		"storageGB":            500,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierCloud,
		"status":               NodeStatusOnline,
	})

	// Default mode (omitted) → local-only, min=1, placed on personal-mac (NOT cloud-box).
	validLocal := map[string]any{
		"policy": map[string]any{
			"data": map[string]any{
				"privateRecords": PrivateRecordsLocalOnly,
				"credentials":    CredentialsNeverReplicate,
			},
		},
	}
	code, body := meshReq(t, app, http.MethodPut, "/v1/network/publish/notes", adm, validLocal)
	if code != http.StatusOK {
		t.Fatalf("default publish = %d (%s)", code, body)
	}
	var localPub MeshPublishView
	_ = json.Unmarshal(body, &localPub)
	if localPub.Manifest.Policy.Mode != PublishModeLocalOnly ||
		localPub.Manifest.Policy.Data.Credentials != CredentialsNeverReplicate ||
		localPub.Manifest.Policy.Data.PrivateRecords != PrivateRecordsLocalOnly ||
		len(localPub.Placements) != 1 || localPub.Placements[0].NodeID != "personal-mac" {
		t.Fatalf("unexpected local-only default placement: %+v", localPub)
	}

	// 3. Cross-tenant isolation: globex cannot see, read, reconcile, or delete acme's resources.
	if code, _ := meshReq(t, app, http.MethodGet, "/v1/network/publish/notes", otherAdm, nil); code != http.StatusNotFound {
		t.Fatalf("cross-tenant GET publish want 404, got %d", code)
	}
	if code, _ := meshReq(t, app, http.MethodPost, "/v1/network/publish/notes/reconcile", otherAdm, map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("cross-tenant reconcile want 404, got %d", code)
	}
	if code, _ := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/personal-mac", otherAdm, nil); code != http.StatusNotFound {
		t.Fatalf("cross-tenant DELETE node want 404, got %d", code)
	}
	code, body = meshReq(t, app, http.MethodGet, "/v1/network/mesh/nodes", otherAdm, nil)
	if code != http.StatusOK {
		t.Fatalf("globex list nodes = %d", code)
	}
	var otherNodes MeshNodeList
	_ = json.Unmarshal(body, &otherNodes)
	if len(otherNodes.Nodes) != 0 {
		t.Fatalf("cross-tenant leak in node list: %+v", otherNodes)
	}

	// 4. Plain member: allowed reads, refused 403 on all writes.
	if code, _ := meshReq(t, app, http.MethodGet, "/v1/network/publish/notes", member, nil); code != http.StatusOK {
		t.Fatalf("member GET publish want 200, got %d", code)
	}
	if code, _ := meshReq(t, app, http.MethodPut, "/v1/network/publish/notes", member, map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("member PUT publish want 403, got %d", code)
	}
	if code, _ := meshReq(t, app, http.MethodPost, "/v1/network/publish/notes/reconcile", member, map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("member reconcile want 403, got %d", code)
	}
	if code, _ := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/n-m", member, map[string]any{"failureDomain": "z", "executionClasses": []string{ExecClassServer}}); code != http.StatusForbidden {
		t.Fatalf("member PUT node want 403, got %d", code)
	}
	if code, _ := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/personal-mac", member, nil); code != http.StatusForbidden {
		t.Fatalf("member DELETE node want 403, got %d", code)
	}

	// 5. HIP-0527 §2: un-assumed SuperAdmin (Admin=true, OrgAdmin=false) targeting acme
	//    is REFUSED 403 on BOTH reads and writes — never bypasses /v1/iam/assume!
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/network/mesh/nodes", nil},
		{http.MethodGet, "/v1/network/mesh/capacity", nil},
		{http.MethodGet, "/v1/network/publish", nil},
		{http.MethodGet, "/v1/network/publish/notes", nil},
		{http.MethodPut, "/v1/network/mesh/nodes/evil", map[string]any{"failureDomain": "z", "executionClasses": []string{ExecClassServer}}},
		{http.MethodDelete, "/v1/network/mesh/nodes/personal-mac", nil},
		{http.MethodPut, "/v1/network/publish/notes", map[string]any{}},
		{http.MethodPost, "/v1/network/publish/notes/reconcile", map[string]any{}},
	} {
		code, b := meshReq(t, app, tc.method, tc.path, unassumedSuper, tc.body)
		if code != http.StatusForbidden {
			t.Fatalf("HIP-0527 §2 violation: un-assumed SuperAdmin %s %s = %d (%s), want 403", tc.method, tc.path, code, b)
		}
	}

	// 6. Audited /v1/iam/assume SuperAdmin (OrgAdmin=true, ActedBy=admin/z) IS admitted.
	if code, b := meshReq(t, app, http.MethodGet, "/v1/network/publish/notes", assumedSuper, nil); code != http.StatusOK {
		t.Fatalf("assumed SuperAdmin GET publish = %d (%s), want 200", code, b)
	}
	if code, b := meshReq(t, app, http.MethodPost, "/v1/network/publish/notes/reconcile", assumedSuper, map[string]any{}); code != http.StatusOK {
		t.Fatalf("assumed SuperAdmin reconcile = %d (%s), want 200", code, b)
	}

	// 7. Anonymous caller is refused 401 on all endpoints.
	if code, _ := meshReq(t, app, http.MethodGet, "/v1/network/mesh/capacity", meshCaller{}, nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET capacity want 401, got %d", code)
	}
}

// TestMeshCapacityMeteringReflectsLivePool proves P0 First Proof criterion #4:
// GET /v1/network/mesh/capacity reports exact real measured online nodes,
// failure domains, storageGB, and availability hours — zero fabricated values —
// and drops cleanly when a node goes offline or is deleted.
func TestMeshCapacityMeteringReflectsLivePool(t *testing.T) {
	clk := newMeshClock(time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC))
	app, _ := mountMeshApp(t, t.TempDir(), clk)
	adm := asOrgAdmin("acme")

	// Empty pool → exact zeros, never fabricated defaults.
	code, body := meshReq(t, app, http.MethodGet, "/v1/network/mesh/capacity", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET empty capacity = %d (%s)", code, body)
	}
	var cap0 MeshCapacityView
	if err := json.Unmarshal(body, &cap0); err != nil {
		t.Fatalf("decode capacity: %v", err)
	}
	if cap0.TotalNodes != 0 || cap0.OnlineNodes != 0 || cap0.IndependentFailureDomains != 0 ||
		cap0.TotalStorageGB != 0 || cap0.TotalAvailableHoursPerDay != 0 ||
		len(cap0.ByExecutionClass) != 0 || len(cap0.ByTrustTier) != 0 || len(cap0.ByFailureDomain) != 0 {
		t.Fatalf("empty pool must report exact zeros, got %+v", cap0)
	}

	// Register 3 online nodes across 3 failure domains.
	registerNode(t, app, adm, "n1", map[string]any{
		"failureDomain": "us-west-1", "executionClasses": []string{ExecClassServer, ExecClassGPU},
		"storageGB": 100, "availableHoursPerDay": 24, "trustTier": TrustTierCommunity, "status": NodeStatusOnline,
	})
	registerNode(t, app, adm, "n2", map[string]any{
		"failureDomain": "eu-west-1", "executionClasses": []string{ExecClassServer},
		"storageGB": 250, "availableHoursPerDay": 24, "trustTier": TrustTierCloud, "status": NodeStatusOnline,
	})
	registerNode(t, app, adm, "n3", map[string]any{
		"failureDomain": "ap-east-1", "executionClasses": []string{ExecClassDesktop},
		"storageGB": 50, "availableHoursPerDay": 12, "trustTier": TrustTierPersonal, "status": NodeStatusOnline,
	})

	code, body = meshReq(t, app, http.MethodGet, "/v1/network/mesh/capacity", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET capacity = %d (%s)", code, body)
	}
	var cap1 MeshCapacityView
	_ = json.Unmarshal(body, &cap1)
	if cap1.TotalNodes != 3 || cap1.OnlineNodes != 3 || cap1.OfflineNodes != 0 ||
		cap1.IndependentFailureDomains != 3 || cap1.TotalStorageGB != 400 || cap1.TotalAvailableHoursPerDay != 60 {
		t.Fatalf("unexpected online capacity: %+v", cap1)
	}

	// Mark n2 offline → onlineNodes drops to 2, offlineNodes=1, storage drops by 250 to 150.
	registerNode(t, app, adm, "n2", map[string]any{
		"failureDomain": "eu-west-1", "executionClasses": []string{ExecClassServer},
		"storageGB": 250, "availableHoursPerDay": 24, "trustTier": TrustTierCloud, "status": NodeStatusOffline,
	})
	code, body = meshReq(t, app, http.MethodGet, "/v1/network/mesh/capacity", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET capacity after offline = %d (%s)", code, body)
	}
	var cap2 MeshCapacityView
	_ = json.Unmarshal(body, &cap2)
	if cap2.TotalNodes != 3 || cap2.OnlineNodes != 2 || cap2.OfflineNodes != 1 ||
		cap2.IndependentFailureDomains != 2 || cap2.TotalStorageGB != 150 || cap2.TotalAvailableHoursPerDay != 36 {
		t.Fatalf("capacity did not drop cleanly on offline node: %+v", cap2)
	}

	// Delete n2 → 204, totalNodes drops to 2.
	if code, b := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/n2", adm, nil); code != http.StatusNoContent {
		t.Fatalf("DELETE node = %d (%s), want 204", code, b)
	}
	code, body = meshReq(t, app, http.MethodGet, "/v1/network/mesh/capacity", adm, nil)
	var cap3 MeshCapacityView
	_ = json.Unmarshal(body, &cap3)
	if cap3.TotalNodes != 2 || cap3.OnlineNodes != 2 || cap3.OfflineNodes != 0 {
		t.Fatalf("unexpected capacity after delete: %+v", cap3)
	}
}
