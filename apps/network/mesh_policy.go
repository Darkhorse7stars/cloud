package network

// mesh_policy.go — canonical HIP-1473 Universal Publish Policy, validation,
// SHA-256 manifest digesting, and deterministic failure-domain-independent
// replica placement and failover planning.
//
// Everything in this file is PURE: no I/O, no global state, no clocks. Given
// the same (app, manifest, nodes, existing placements, now, ttl) it always
// produces the exact same placement and failover plan.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// Publish modes defined by HIP-1473 §4.
const (
	PublishModeLocalOnly           = "local-only"
	PublishModePrivateMesh         = "private-mesh"
	PublishModeCommunityMesh       = "community-mesh"
	PublishModePublicDecentralized = "public-decentralized"
	PublishModeHybridCloud         = "hybrid-cloud"
)

// Failure-domain placement strategies defined by HIP-1473 §4.
const (
	FailureDomainsIndependent = "independent"
	FailureDomainsAny         = "any"
)

// Execution classes defined by HIP-1473 §3 and §4.
const (
	ExecClassBrowserWasmWebGPU = "browser-wasm-webgpu"
	ExecClassMobile            = "mobile"
	ExecClassDesktop           = "desktop"
	ExecClassServer            = "server"
	ExecClassGPU               = "gpu"
	ExecClassTrustedEnterprise = "trusted-enterprise"
)

// Data safety policies defined by HIP-1473 §5 (fail-closed).
const (
	PublicArtifactsPermitted = "permitted"
	PublicArtifactsDisabled  = "disabled"

	PrivateRecordsAuthorizedNodesOnly = "authorized-nodes-only"
	PrivateRecordsLocalOnly           = "local-only"

	CredentialsNeverReplicate = "never-replicate"
)

// Node trust tiers and health states.
const (
	TrustTierPersonal  = "personal"
	TrustTierOrg       = "org"
	TrustTierCommunity = "community"
	TrustTierCloud     = "cloud"

	NodeStatusOnline   = "online"
	NodeStatusDegraded = "degraded"
	NodeStatusOffline  = "offline"
)

// Application placement health statuses.
const (
	PlacementStatusHealthy              = "healthy"
	PlacementStatusDegraded             = "degraded"
	PlacementStatusInsufficientCapacity = "insufficient_capacity"
)

// Replica placement states and failover receipt outcomes.
const (
	ReplicaStateActive           = "active"
	ReplicaStateDegraded         = "degraded"
	ReplicaStateOffline          = "offline"
	ReplicaStateHeartbeatExpired = "heartbeat_expired"
	ReplicaStateNodeDeleted      = "node_deleted"

	FailoverStatusReplaced   = "replaced"
	FailoverStatusUnreplaced = "unreplaced"
	FailoverStatusPlaced     = "placed"
)

const (
	// minReplicas and maxReplicas bound replication.min per HIP-1473 §4.
	minReplicas = 1
	maxReplicas = 9

	// defaultMeshReplicas is the default replication factor for non-local modes.
	defaultMeshReplicas = 3

	// defaultHeartbeatTTL is how long a mesh node's heartbeat remains fresh
	// before failover reconciliation treats the node as offline.
	defaultHeartbeatTTL = 90 * time.Second

	// maxHeartbeatTTL bounds caller-supplied heartbeatTtlSeconds overrides.
	maxHeartbeatTTL = 24 * time.Hour
)

// MeshReplicationPolicy controls replica count and failure-domain separation
// for a published mesh application (HIP-1473 §4).
type MeshReplicationPolicy struct {
	// Min is the minimum active replica count: 1 for local-only, or 1..9
	// (typically 3, 5, or 9; defaults to 3) for mesh and hybrid modes.
	Min int `json:"min"`
	// FailureDomains controls replica spread across failure domains:
	// "independent" (default for mesh/hybrid) requires distinct failure domains
	// per replica; "any" permits co-location (default for local-only).
	FailureDomains string `json:"failureDomains"`
}

// MeshExecutionPolicy constrains which node execution classes may host an
// application and whether execution state can be checkpointed or migrated.
type MeshExecutionPolicy struct {
	// Classes lists permitted execution targets: browser-wasm-webgpu, mobile,
	// desktop, server, gpu, or trusted-enterprise. Continuous hosting in
	// public-decentralized or hybrid-cloud modes cannot target mobile alone
	// (HIP-1473 §3).
	Classes []string `json:"classes"`
	// Checkpointable reports whether workload state can be periodically
	// checkpointed for restart on another node.
	Checkpointable bool `json:"checkpointable"`
	// Migratable reports whether running replicas can migrate across eligible
	// nodes during failover or rebalancing.
	Migratable bool `json:"migratable"`
}

// MeshPermissions captures the four orthogonal public visibility dimensions
// defined by HIP-1473 §4.
type MeshPermissions struct {
	// PublicAccessibility allows public network access to the published app
	// endpoints independent of source or data visibility.
	PublicAccessibility bool `json:"publicAccessibility"`
	// PublicSource permits public inspection of the application source bundle.
	PublicSource bool `json:"publicSource"`
	// PublicData permits serving explicitly designated public data artifacts.
	PublicData bool `json:"publicData"`
	// PublicExecution permits running the application on community or public
	// mesh compute nodes.
	PublicExecution bool `json:"publicExecution"`
}

// MeshDataPolicy enforces fail-closed data and credential handling rules
// across replicated nodes (HIP-1473 §5).
type MeshDataPolicy struct {
	// PublicArtifacts controls replication of public artifacts: "permitted" or
	// "disabled" (default when omitted).
	PublicArtifacts string `json:"publicArtifacts"`
	// PrivateRecords explicitly controls placement of private application
	// records: MUST be "authorized-nodes-only" or "local-only". Missing or any
	// other value fails closed with 400 Bad Request.
	PrivateRecords string `json:"privateRecords"`
	// Credentials MUST be explicitly set to "never-replicate". Missing or any
	// other value fails closed with 400 Bad Request.
	Credentials string `json:"credentials"`
}

// MeshPublishPolicy is the canonical HIP-1473 publish policy governing mode,
// replication, execution classes, orthogonal permissions, and data safety.
type MeshPublishPolicy struct {
	// Mode selects the publication trust scope: local-only (default),
	// private-mesh, community-mesh, public-decentralized, or hybrid-cloud.
	Mode string `json:"mode"`
	// Replication specifies replica count and failure-domain independence.
	Replication MeshReplicationPolicy `json:"replication"`
	// Execution specifies eligible runtime classes and checkpoint/migration
	// capabilities.
	Execution MeshExecutionPolicy `json:"execution"`
	// Permissions specifies the four orthogonal public access permissions.
	Permissions MeshPermissions `json:"permissions"`
	// Data specifies fail-closed artifact, private record, and credential
	// replication rules.
	Data MeshDataPolicy `json:"data"`
}

// MeshApplicationManifest is the canonical versioned manifest persisted for a
// published mesh application (HIP-1473 §§4–5, HIP-1471, HIP-0014).
type MeshApplicationManifest struct {
	// App is the DNS-label application name within the owning organization.
	App string `json:"app"`
	// Version is an optional semantic version or release tag supplied by the
	// publisher.
	Version string `json:"version,omitempty"`
	// ArtifactDigest is an optional content-addressed artifact digest (e.g.
	// sha256:...) pinned by this manifest revision.
	ArtifactDigest string `json:"artifactDigest,omitempty"`
	// StorageGB is the minimum free storage per replica required on eligible
	// hosting nodes, in gigabytes.
	StorageGB float64 `json:"storageGB,omitempty"`
	// Policy is the normalized, validated HIP-1473 publish policy.
	Policy MeshPublishPolicy `json:"policy"`
}

var executionClassRank = map[string]int{
	ExecClassTrustedEnterprise: 6,
	ExecClassGPU:               5,
	ExecClassServer:            4,
	ExecClassDesktop:           3,
	ExecClassBrowserWasmWebGPU: 2,
	ExecClassMobile:            1,
}

func validPublishMode(mode string) bool {
	switch mode {
	case PublishModeLocalOnly, PublishModePrivateMesh, PublishModeCommunityMesh,
		PublishModePublicDecentralized, PublishModeHybridCloud:
		return true
	default:
		return false
	}
}

func validTrustTier(tier string) bool {
	switch tier {
	case TrustTierPersonal, TrustTierOrg, TrustTierCommunity, TrustTierCloud:
		return true
	default:
		return false
	}
}

func validNodeStatus(status string) bool {
	switch status {
	case NodeStatusOnline, NodeStatusDegraded, NodeStatusOffline:
		return true
	default:
		return false
	}
}

func validExecutionClass(cls string) bool {
	_, ok := executionClassRank[cls]
	return ok
}

func continuousPublicMode(mode string) bool {
	return mode == PublishModePublicDecentralized || mode == PublishModeHybridCloud
}

// normalizeExecutionClasses trims, validates, and deduplicates execution class
// identifiers while preserving caller order.
func normalizeExecutionClasses(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for _, c := range raw {
		cls := strings.ToLower(strings.TrimSpace(c))
		if !validExecutionClass(cls) {
			return nil, fmt.Errorf("unsupported execution class %q: must be one of browser-wasm-webgpu, mobile, desktop, server, gpu, trusted-enterprise", c)
		}
		if !slices.Contains(out, cls) {
			out = append(out, cls)
		}
	}
	return out, nil
}

// normalizeManifest validates and applies safe fail-closed defaults to m.
// Any invalid publish mode, replication bound, execution class, mobile-only
// continuous-hosting target, private record policy, or credential policy fails
// closed with an error.
func normalizeManifest(m MeshApplicationManifest) (MeshApplicationManifest, string, error) {
	app, err := label(m.App)
	if err != nil {
		return MeshApplicationManifest{}, "", fmt.Errorf("app: %w", err)
	}
	m.App = app

	m.Version = strings.TrimSpace(m.Version)
	if len(m.Version) > 64 {
		return MeshApplicationManifest{}, "", fmt.Errorf("version must be at most 64 characters")
	}
	m.ArtifactDigest = strings.TrimSpace(m.ArtifactDigest)
	if len(m.ArtifactDigest) > 128 {
		return MeshApplicationManifest{}, "", fmt.Errorf("artifactDigest must be at most 128 characters")
	}
	if math.IsNaN(m.StorageGB) || math.IsInf(m.StorageGB, 0) || m.StorageGB < 0 {
		return MeshApplicationManifest{}, "", fmt.Errorf("storageGB must be a non-negative finite number")
	}

	p := m.Policy
	p.Mode = strings.ToLower(strings.TrimSpace(p.Mode))
	if p.Mode == "" {
		p.Mode = PublishModeLocalOnly
	}
	if !validPublishMode(p.Mode) {
		return MeshApplicationManifest{}, "", fmt.Errorf("unsupported publish mode %q: must be one of local-only, private-mesh, community-mesh, public-decentralized, hybrid-cloud", p.Mode)
	}

	// Replication bounds & defaults.
	if p.Replication.Min == 0 {
		if p.Mode == PublishModeLocalOnly {
			p.Replication.Min = 1
		} else {
			p.Replication.Min = defaultMeshReplicas
		}
	}
	if p.Replication.Min < minReplicas || p.Replication.Min > maxReplicas {
		return MeshApplicationManifest{}, "", fmt.Errorf("replication.min must be between %d and %d", minReplicas, maxReplicas)
	}
	if p.Mode == PublishModeLocalOnly && p.Replication.Min > 1 {
		return MeshApplicationManifest{}, "", fmt.Errorf("local-only publish mode requires replication.min of 1")
	}

	p.Replication.FailureDomains = strings.ToLower(strings.TrimSpace(p.Replication.FailureDomains))
	if p.Replication.FailureDomains == "" {
		if p.Mode == PublishModeLocalOnly {
			p.Replication.FailureDomains = FailureDomainsAny
		} else {
			p.Replication.FailureDomains = FailureDomainsIndependent
		}
	}
	if p.Replication.FailureDomains != FailureDomainsIndependent && p.Replication.FailureDomains != FailureDomainsAny {
		return MeshApplicationManifest{}, "", fmt.Errorf("replication.failureDomains must be %q or %q", FailureDomainsIndependent, FailureDomainsAny)
	}

	// Execution classes & HIP-1473 §3 mobile compliance guardrail.
	if len(p.Execution.Classes) == 0 {
		if p.Mode == PublishModeLocalOnly {
			p.Execution.Classes = []string{ExecClassDesktop}
		} else {
			p.Execution.Classes = []string{ExecClassDesktop, ExecClassServer}
		}
	} else {
		classes, err := normalizeExecutionClasses(p.Execution.Classes)
		if err != nil {
			return MeshApplicationManifest{}, "", err
		}
		p.Execution.Classes = classes
	}
	if continuousPublicMode(p.Mode) {
		hasNonMobile := false
		for _, cls := range p.Execution.Classes {
			if cls != ExecClassMobile {
				hasNonMobile = true
				break
			}
		}
		if !hasNonMobile {
			return MeshApplicationManifest{}, "", fmt.Errorf("HIP-1473 §3 violation: %s continuous hosting cannot target mobile exclusively due to mobile OS background execution and app-store policy limits; add at least one non-mobile execution class", p.Mode)
		}
	}

	// Data & credential safety policy (HIP-1473 §5 fail-closed).
	p.Data.PublicArtifacts = strings.ToLower(strings.TrimSpace(p.Data.PublicArtifacts))
	if p.Data.PublicArtifacts == "" {
		p.Data.PublicArtifacts = PublicArtifactsDisabled
	}
	if p.Data.PublicArtifacts != PublicArtifactsPermitted && p.Data.PublicArtifacts != PublicArtifactsDisabled {
		return MeshApplicationManifest{}, "", fmt.Errorf("data.publicArtifacts must be %q or %q", PublicArtifactsPermitted, PublicArtifactsDisabled)
	}

	p.Data.PrivateRecords = strings.ToLower(strings.TrimSpace(p.Data.PrivateRecords))
	if p.Data.PrivateRecords != PrivateRecordsAuthorizedNodesOnly && p.Data.PrivateRecords != PrivateRecordsLocalOnly {
		return MeshApplicationManifest{}, "", fmt.Errorf("HIP-1473 §5 fail-closed: data.privateRecords %q is forbidden; must be explicitly set to %q or %q", p.Data.PrivateRecords, PrivateRecordsAuthorizedNodesOnly, PrivateRecordsLocalOnly)
	}

	p.Data.Credentials = strings.ToLower(strings.TrimSpace(p.Data.Credentials))
	if p.Data.Credentials != CredentialsNeverReplicate {
		return MeshApplicationManifest{}, "", fmt.Errorf("HIP-1473 §5 fail-closed: data.credentials %q is forbidden; credentials must be explicitly set to %q", p.Data.Credentials, CredentialsNeverReplicate)
	}

	m.Policy = p
	canon, err := json.Marshal(m)
	if err != nil {
		return MeshApplicationManifest{}, "", fmt.Errorf("encode manifest: %w", err)
	}
	sum := sha256.Sum256(canon)
	return m, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// trustTierAllowed reports whether a node with trustTier is inside the trust
// scope of publishMode (HIP-1473 §4):
//
//   - local-only           → org personal nodes
//   - private-mesh         → org personal + org nodes
//   - community-mesh       → org personal + org + community nodes
//   - public-decentralized → qualified community + cloud nodes
//   - hybrid-cloud         → community + cloud nodes
func trustTierAllowed(mode, trustTier string) bool {
	switch mode {
	case PublishModeLocalOnly:
		return trustTier == TrustTierPersonal
	case PublishModePrivateMesh:
		return trustTier == TrustTierPersonal || trustTier == TrustTierOrg
	case PublishModeCommunityMesh:
		return trustTier == TrustTierPersonal || trustTier == TrustTierOrg || trustTier == TrustTierCommunity
	case PublishModePublicDecentralized, PublishModeHybridCloud:
		return trustTier == TrustTierCommunity || trustTier == TrustTierCloud
	default:
		return false
	}
}

// effectiveNodeStatus resolves a node's live operational status taking both
// its reported status and heartbeat freshness TTL into account.
func effectiveNodeStatus(n meshNodeRow, now time.Time, ttl time.Duration) (status string, expired bool) {
	if n.Status == NodeStatusOffline {
		return NodeStatusOffline, false
	}
	if ttl > 0 && now.Sub(n.LastHeartbeatAt) > ttl {
		return NodeStatusOffline, true
	}
	if n.Status == NodeStatusDegraded {
		return NodeStatusDegraded, false
	}
	return NodeStatusOnline, false
}

// matchingExecutionClass returns the highest-continuity execution class in the
// intersection of manifest classes and node classes. For continuous hosting in
// public-decentralized and hybrid-cloud modes, mobile is never selected as a
// continuous-hosting target (HIP-1473 §3).
func matchingExecutionClass(mode string, wanted, offered []string) (string, bool) {
	best := ""
	bestRank := 0
	for _, cls := range offered {
		if continuousPublicMode(mode) && cls == ExecClassMobile {
			continue
		}
		if !slices.Contains(wanted, cls) {
			continue
		}
		if r := executionClassRank[cls]; r > bestRank {
			best = cls
			bestRank = r
		}
	}
	return best, best != ""
}

// placementReason returns the eviction reason if node is not currently
// eligible to host manifest, or "" along with the selected execution class
// when eligible.
func nodeEligibility(m MeshApplicationManifest, n meshNodeRow, exists bool, now time.Time, ttl time.Duration) (execClass, reason string) {
	if !exists {
		return "", ReplicaStateNodeDeleted
	}
	eff, expired := effectiveNodeStatus(n, now, ttl)
	if expired {
		return "", ReplicaStateHeartbeatExpired
	}
	switch eff {
	case NodeStatusOffline:
		return "", "node_offline"
	case NodeStatusDegraded:
		return "", "node_degraded"
	}
	if !trustTierAllowed(m.Policy.Mode, n.TrustTier) {
		return "", "policy_mismatch"
	}
	if n.StorageGB < m.StorageGB {
		return "", "insufficient_storage"
	}
	cls, ok := matchingExecutionClass(m.Policy.Mode, m.Policy.Execution.Classes, n.ExecutionClasses)
	if !ok {
		return "", "policy_mismatch"
	}
	return cls, ""
}

type evictedReplica struct {
	placement meshPlacementRow
	reason    string
}

type placementPlan struct {
	active             []meshPlacementRow
	evicted            []evictedReplica
	added              []meshPlacementRow
	status             string
	independentDomains int
}

// planPlacements computes the deterministic next placement set for app under
// manifest. Healthy eligible existing placements are kept sticky to avoid
// unnecessary churn; unhealthy or policy-violating placements are evicted and
// replaced on healthy eligible nodes respecting failure-domain independence.
func planPlacements(app string, m MeshApplicationManifest, nodes []meshNodeRow, existing []meshPlacementRow, now time.Time, ttl time.Duration) placementPlan {
	byID := make(map[string]meshNodeRow, len(nodes))
	for _, n := range nodes {
		byID[n.NodeID] = n
	}

	target := m.Policy.Replication.Min
	requireIndependent := m.Policy.Replication.FailureDomains == FailureDomainsIndependent

	usedNodes := make(map[string]bool, target)
	usedDomains := make(map[string]bool, target)
	kept := make([]meshPlacementRow, 0, target)
	var evicted []evictedReplica

	// Deterministic pass over existing placements (oldest placed first, then nodeId).
	sortedExisting := slices.Clone(existing)
	sort.Slice(sortedExisting, func(i, j int) bool {
		if !sortedExisting[i].PlacedAt.Equal(sortedExisting[j].PlacedAt) {
			return sortedExisting[i].PlacedAt.Before(sortedExisting[j].PlacedAt)
		}
		return sortedExisting[i].NodeID < sortedExisting[j].NodeID
	})

	for _, p := range sortedExisting {
		n, exists := byID[p.NodeID]
		cls, reason := nodeEligibility(m, n, exists, now, ttl)
		if reason != "" {
			evicted = append(evicted, evictedReplica{placement: p, reason: reason})
			continue
		}
		if requireIndependent && usedDomains[n.FailureDomain] {
			evicted = append(evicted, evictedReplica{placement: p, reason: "duplicate_failure_domain"})
			continue
		}
		if len(kept) >= target {
			evicted = append(evicted, evictedReplica{placement: p, reason: "scaled_down"})
			continue
		}
		p.FailureDomain = n.FailureDomain
		p.ExecutionClass = cls
		p.TrustTier = n.TrustTier
		p.Status = ReplicaStateActive
		p.UpdatedAt = now
		kept = append(kept, p)
		usedNodes[n.NodeID] = true
		usedDomains[n.FailureDomain] = true
	}

	type candidate struct {
		node      meshNodeRow
		execClass string
		classRank int
		tieHash   string
	}
	var cands []candidate
	for _, n := range nodes {
		if usedNodes[n.NodeID] {
			continue
		}
		cls, reason := nodeEligibility(m, n, true, now, ttl)
		if reason != "" {
			continue
		}
		h := sha256.Sum256([]byte(app + "\x00" + n.NodeID))
		cands = append(cands, candidate{
			node:      n,
			execClass: cls,
			classRank: executionClassRank[cls],
			tieHash:   hex.EncodeToString(h[:]),
		})
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].classRank != cands[j].classRank {
			return cands[i].classRank > cands[j].classRank
		}
		if cands[i].node.AvailableHoursPerDay != cands[j].node.AvailableHoursPerDay {
			return cands[i].node.AvailableHoursPerDay > cands[j].node.AvailableHoursPerDay
		}
		if cands[i].node.StorageGB != cands[j].node.StorageGB {
			return cands[i].node.StorageGB > cands[j].node.StorageGB
		}
		return cands[i].tieHash < cands[j].tieHash
	})

	var added []meshPlacementRow
	for _, c := range cands {
		if len(kept)+len(added) >= target {
			break
		}
		if requireIndependent && usedDomains[c.node.FailureDomain] {
			continue
		}
		row := meshPlacementRow{
			App:            app,
			NodeID:         c.node.NodeID,
			FailureDomain:  c.node.FailureDomain,
			ExecutionClass: c.execClass,
			TrustTier:      c.node.TrustTier,
			Status:         ReplicaStateActive,
			PlacedAt:       now,
			UpdatedAt:      now,
		}
		added = append(added, row)
		usedNodes[c.node.NodeID] = true
		usedDomains[c.node.FailureDomain] = true
	}

	active := make([]meshPlacementRow, 0, len(kept)+len(added))
	active = append(active, kept...)
	active = append(active, added...)
	sort.Slice(active, func(i, j int) bool { return active[i].NodeID < active[j].NodeID })

	return placementPlan{
		active:             active,
		evicted:            evicted,
		added:              added,
		status:             placementHealthStatus(len(active), target),
		independentDomains: countDomains(active),
	}
}

func placementHealthStatus(healthy, desired int) string {
	switch {
	case healthy >= desired && desired > 0:
		return PlacementStatusHealthy
	case healthy > 0:
		return PlacementStatusDegraded
	default:
		return PlacementStatusInsufficientCapacity
	}
}

func countDomains(placements []meshPlacementRow) int {
	domains := make(map[string]struct{}, len(placements))
	for _, p := range placements {
		if p.FailureDomain != "" {
			domains[p.FailureDomain] = struct{}{}
		}
	}
	return len(domains)
}

// buildFailoverReceipts pairs evicted replicas with newly placed replacement
// replicas (and records any unreplaced evictions or shortfall-filling placements).
func buildFailoverReceipts(app string, plan placementPlan, now time.Time, startSeq int64) []MeshFailoverReceipt {
	stamp := now.UTC().Format(time.RFC3339Nano)
	receipts := make([]MeshFailoverReceipt, 0, max(len(plan.evicted), len(plan.added)))
	seq := startSeq

	nextID := func(evictedNode, replacementNode string, s int64) string {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", app, evictedNode, replacementNode, now.UnixNano(), s)))
		return "fr-" + hex.EncodeToString(h[:8])
	}

	nEv := len(plan.evicted)
	nAdd := len(plan.added)
	paired := min(nEv, nAdd)

	for i := 0; i < paired; i++ {
		seq++
		ev := plan.evicted[i]
		rep := plan.added[i]
		receipts = append(receipts, MeshFailoverReceipt{
			ID:              nextID(ev.placement.NodeID, rep.NodeID, seq),
			App:             app,
			EvictedNode:     ev.placement.NodeID,
			EvictedDomain:   ev.placement.FailureDomain,
			ReplacementNode: rep.NodeID,
			FailureDomain:   rep.FailureDomain,
			Reason:          ev.reason,
			ReconciledAt:    stamp,
			Status:          FailoverStatusReplaced,
		})
	}
	for i := paired; i < nEv; i++ {
		seq++
		ev := plan.evicted[i]
		receipts = append(receipts, MeshFailoverReceipt{
			ID:            nextID(ev.placement.NodeID, "", seq),
			App:           app,
			EvictedNode:   ev.placement.NodeID,
			EvictedDomain: ev.placement.FailureDomain,
			Reason:        ev.reason,
			ReconciledAt:  stamp,
			Status:        FailoverStatusUnreplaced,
		})
	}
	for i := paired; i < nAdd; i++ {
		seq++
		rep := plan.added[i]
		receipts = append(receipts, MeshFailoverReceipt{
			ID:              nextID("", rep.NodeID, seq),
			App:             app,
			ReplacementNode: rep.NodeID,
			FailureDomain:   rep.FailureDomain,
			Reason:          "capacity_restored",
			ReconciledAt:    stamp,
			Status:          FailoverStatusPlaced,
		})
	}
	return receipts
}

// computeCapacity aggregates real measured capacity across stored mesh nodes
// at time now with heartbeat TTL ttl. Zero fabricated values.
func computeCapacity(nodes []meshNodeRow, now time.Time, ttl time.Duration) *MeshCapacityView {
	out := &MeshCapacityView{
		MeasuredAt:       now.UTC().Format(time.RFC3339),
		TotalNodes:       len(nodes),
		ByExecutionClass: []MeshCapacityBucket{},
		ByTrustTier:      []MeshCapacityBucket{},
		ByFailureDomain:  []MeshCapacityBucket{},
	}
	byClass := map[string]*MeshCapacityBucket{}
	byTier := map[string]*MeshCapacityBucket{}
	byDomain := map[string]*MeshCapacityBucket{}

	add := func(m map[string]*MeshCapacityBucket, key string, storageGB, hours float64) {
		b, ok := m[key]
		if !ok {
			b = &MeshCapacityBucket{Key: key}
			m[key] = b
		}
		b.OnlineNodes++
		b.TotalStorageGB += storageGB
		b.TotalAvailableHoursPerDay += hours
	}

	for _, n := range nodes {
		eff, _ := effectiveNodeStatus(n, now, ttl)
		switch eff {
		case NodeStatusOnline:
			out.OnlineNodes++
			out.TotalStorageGB += n.StorageGB
			out.TotalAvailableHoursPerDay += n.AvailableHoursPerDay
			for _, cls := range n.ExecutionClasses {
				add(byClass, cls, n.StorageGB, n.AvailableHoursPerDay)
			}
			add(byTier, n.TrustTier, n.StorageGB, n.AvailableHoursPerDay)
			add(byDomain, n.FailureDomain, n.StorageGB, n.AvailableHoursPerDay)
		case NodeStatusDegraded:
			out.DegradedNodes++
		default:
			out.OfflineNodes++
		}
	}

	out.IndependentFailureDomains = len(byDomain)
	out.ByExecutionClass = sortedBuckets(byClass)
	out.ByTrustTier = sortedBuckets(byTier)
	out.ByFailureDomain = sortedBuckets(byDomain)
	return out
}

func sortedBuckets(m map[string]*MeshCapacityBucket) []MeshCapacityBucket {
	out := make([]MeshCapacityBucket, 0, len(m))
	for _, b := range m {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
