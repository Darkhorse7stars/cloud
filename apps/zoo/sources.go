package zoo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	aipeer "hanzo.ai/cloud/client/ai"
	researchpeer "hanzo.ai/cloud/client/research"
	"hanzo.ai/cloud/sdk/plane"
)

const (
	defaultChainStateURL = "https://api.hanzo.network/v1/cloud/state"
	defaultChainTTL      = 15 * time.Second
	defaultHTTPTimeout   = 2500 * time.Millisecond
	maxChainStateBytes   = 2 << 20
	maxModelsRespBytes   = 8 << 20
)

// ResearchSource reads canonical research data from the single in-process
// apps/research store (zero duplicated storage).
type ResearchSource interface {
	Snapshot(ctx context.Context, org string, includePrivate bool) (ResearchData, error)
}

// ModelSource reads visible model metadata from the live model catalog
// (apps/ai in-process plane or optional HTTP fallback).
type ModelSource interface {
	ListModels(ctx context.Context) ([]CatalogModelEntry, error)
}

// ChainSnapshot is the parsed public consensus state returned by ChainSource.
type ChainSnapshot struct {
	ZooMainnet   *ChainNetworkState
	HanzoMainnet *ChainNetworkState
	QChain       *QChainState
	Quasar       *QuasarState
	FetchedAt    time.Time
	Cached       bool
}

// ChainSource reads live public Zoo/Hanzo/Quasar consensus state with bounded
// timeout and short TTL caching.
type ChainSource interface {
	State(ctx context.Context) (ChainSnapshot, error)
}

// planeResearchSource calls apps/research over the internal plane (zip.Here in
// the fused host; unix socket in split-process deployments).
type planeResearchSource struct{}

func (planeResearchSource) Snapshot(ctx context.Context, org string, includePrivate bool) (ResearchData, error) {
	reqCtx := ctx
	if !includePrivate {
		// Public snapshot queries the target public org without forwarding any
		// private caller identity; apps/research enforces visibility=="public" + served().
		reqCtx = plane.For(ctx, org)
	}
	out, err := researchpeer.ResearchSnapshot(reqCtx, &client.ResearchSnapshotIn{
		Org:            org,
		IncludePrivate: includePrivate,
	})
	if err != nil {
		return ResearchData{Org: org, PublicOnly: !includePrivate}, err
	}
	res := ResearchData{
		Org:        out.Org,
		PublicOnly: out.PublicOnly,
	}
	if len(out.Runs) > 0 {
		_ = json.Unmarshal(out.Runs, &res.Runs)
	}
	if len(out.Studies) > 0 {
		_ = json.Unmarshal(out.Studies, &res.Studies)
	}
	if len(out.Benchmarks) > 0 {
		_ = json.Unmarshal(out.Benchmarks, &res.Benchmarks)
	}
	if len(out.Artifacts) > 0 {
		_ = json.Unmarshal(out.Artifacts, &res.Artifacts)
	}
	if len(out.Experiments) > 0 {
		_ = json.Unmarshal(out.Experiments, &res.Experiments)
	}
	return res, nil
}

// planeModelSource calls apps/ai's AICatalog plane op first (zero-hop in-process),
// with optional HTTP fallback to ZOO_MODELS_URL when configured.
type planeModelSource struct {
	httpClient *http.Client
	fallback   string
}

func newDefaultModelSource() ModelSource {
	return &planeModelSource{
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		fallback:   strings.TrimSpace(os.Getenv("ZOO_MODELS_URL")),
	}
}

func (m *planeModelSource) ListModels(ctx context.Context) ([]CatalogModelEntry, error) {
	out, err := aipeer.AICatalog(ctx, &client.AICatalogIn{})
	if err == nil && out != nil && len(out.Models) > 0 {
		var rows []CatalogModelEntry
		if uerr := json.Unmarshal(out.Models, &rows); uerr == nil && len(rows) > 0 {
			return rows, nil
		}
	}
	if m.fallback != "" {
		rows, ferr := fetchModelsHTTP(ctx, m.httpClient, m.fallback)
		if ferr == nil {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, ferr
	}
	if err != nil {
		return nil, err
	}
	return nil, nil
}

func fetchModelsHTTP(ctx context.Context, hc *http.Client, url string) ([]CatalogModelEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models upstream HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsRespBytes))
	if err != nil {
		return nil, err
	}
	var env struct {
		Data []CatalogModelEntry `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err == nil && len(env.Data) > 0 {
		return env.Data, nil
	}
	var direct []CatalogModelEntry
	if err := json.Unmarshal(body, &direct); err != nil {
		return nil, err
	}
	return direct, nil
}

// cachedChainSource fetches live public chain state with a short in-memory TTL
// cache and zero background goroutines.
type cachedChainSource struct {
	url        string
	ttl        time.Duration
	httpClient *http.Client
	now        func() time.Time

	mu      sync.RWMutex
	has     bool
	cached  ChainSnapshot
	expires time.Time
}

func newDefaultChainSource() *cachedChainSource {
	u := strings.TrimSpace(os.Getenv("ZOO_CHAIN_STATE_URL"))
	if u == "" {
		u = defaultChainStateURL
	}
	return &cachedChainSource{
		url:        u,
		ttl:        defaultChainTTL,
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		now:        time.Now,
	}
}

func (c *cachedChainSource) State(ctx context.Context) (ChainSnapshot, error) {
	now := c.now()
	c.mu.RLock()
	if c.has && now.Before(c.expires) {
		snap := c.cached
		snap.Cached = true
		c.mu.RUnlock()
		return snap, nil
	}
	stale := c.cached
	hasStale := c.has
	c.mu.RUnlock()

	snap, err := c.fetch(ctx)
	if err != nil {
		if hasStale {
			stale.Cached = true
			return stale, err
		}
		return ChainSnapshot{}, err
	}
	c.mu.Lock()
	c.cached = snap
	c.has = true
	c.expires = c.now().Add(c.ttl)
	c.mu.Unlock()
	return snap, nil
}

// wireCloudState matches https://api.hanzo.network/v1/cloud/state.
type wireCloudState struct {
	QChain *struct {
		Height              uint64 `json:"height"`
		TipHash             string `json:"tipHash"`
		Epoch               uint64 `json:"epoch"`
		EpochCommitmentRoot string `json:"epochCommitmentRoot"`
	} `json:"qchain"`
	HA *struct {
		Height                uint64              `json:"height"`
		HeadHash              string              `json:"head_hash"`
		StateRoot             string              `json:"state_root"`
		PublicStateHash       string              `json:"public_state_hash"`
		QuorumTerm            uint64              `json:"quorum_term"`
		HasQuorum             bool                `json:"has_quorum"`
		CommitteeMembersAlive int                 `json:"committee_members_alive"`
		QuorumThreshold       int                 `json:"quorum_threshold"`
		KV                    *QuasarServiceLease `json:"kv"`
		SQL                   *QuasarServiceLease `json:"sql"`
	} `json:"ha"`
	Committee *struct {
		Chains []struct {
			Key            string   `json:"key"`
			Brand          string   `json:"brand"`
			Network        string   `json:"network"`
			NetworkID      uint32   `json:"networkId"`
			ChainID        int64    `json:"chainId"`
			GenesisHash    string   `json:"genesisHash"`
			Aliases        []string `json:"aliases"`
			Height         uint64   `json:"height"`
			Quorum         int      `json:"quorum"`
			CommitteeSize  int      `json:"committeeSize"`
			PeersConnected int      `json:"peersConnected"`
			PeersExpected  int      `json:"peersExpected"`
			HasQuorum      bool     `json:"hasQuorum"`
		} `json:"chains"`
	} `json:"committee"`
}

func (c *cachedChainSource) fetch(ctx context.Context) (ChainSnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return ChainSnapshot{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ChainSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ChainSnapshot{}, fmt.Errorf("chain state HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChainStateBytes))
	if err != nil {
		return ChainSnapshot{}, err
	}
	var w wireCloudState
	if err := json.Unmarshal(body, &w); err != nil {
		return ChainSnapshot{}, fmt.Errorf("chain state decode: %w", err)
	}
	snap := ChainSnapshot{FetchedAt: c.now().UTC()}
	if w.QChain != nil {
		snap.QChain = &QChainState{
			Height:              w.QChain.Height,
			TipHash:             w.QChain.TipHash,
			Epoch:               w.QChain.Epoch,
			EpochCommitmentRoot: w.QChain.EpochCommitmentRoot,
		}
	}
	if w.HA != nil {
		snap.Quasar = &QuasarState{
			Height:                w.HA.Height,
			HeadHash:              w.HA.HeadHash,
			StateRoot:             w.HA.StateRoot,
			PublicStateHash:       w.HA.PublicStateHash,
			QuorumTerm:            w.HA.QuorumTerm,
			HasQuorum:             w.HA.HasQuorum,
			CommitteeMembersAlive: w.HA.CommitteeMembersAlive,
			QuorumThreshold:       w.HA.QuorumThreshold,
			KV:                    w.HA.KV,
			SQL:                   w.HA.SQL,
		}
	}
	if w.Committee != nil {
		for _, ch := range w.Committee.Chains {
			ns := &ChainNetworkState{
				Key:            ch.Key,
				Brand:          ch.Brand,
				Network:        ch.Network,
				NetworkID:      ch.NetworkID,
				ChainID:        ch.ChainID,
				GenesisHash:    ch.GenesisHash,
				Aliases:        ch.Aliases,
				Height:         ch.Height,
				Quorum:         ch.Quorum,
				CommitteeSize:  ch.CommitteeSize,
				PeersConnected: ch.PeersConnected,
				PeersExpected:  ch.PeersExpected,
				HasQuorum:      ch.HasQuorum,
			}
			switch {
			case ch.ChainID == 200200 || strings.EqualFold(ch.Key, "zoo/mainnet"):
				snap.ZooMainnet = ns
			case ch.ChainID == 36963 || strings.EqualFold(ch.Key, "hanzo/mainnet"):
				snap.HanzoMainnet = ns
			}
		}
	}
	return snap, nil
}

func isNoPeerErr(err error) bool {
	return errors.Is(err, plane.ErrNoPeer)
}
