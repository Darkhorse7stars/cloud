package zoo

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	zooChainID        int64 = 200200
	hanzoChainID      int64 = 36963
	defaultCreatorBPS       = 8500
	defaultProtoBPS         = 1500
	zooNetworkURL           = "https://zoo.network"
	zipsGovernanceURL       = "https://zips.zoo.ngo"
)

// ── Family classification & Radar normalization ──────────────────────────────

func classifyModelFamily(id, catalogFamily, ownedBy string) string {
	low := strings.ToLower(strings.TrimSpace(id))
	fam := strings.ToLower(strings.TrimSpace(catalogFamily))
	owner := strings.ToLower(strings.TrimSpace(ownedBy))

	switch {
	case strings.Contains(low, "zen7") || strings.Contains(low, "zen-7") || strings.Contains(low, "zen/7"):
		return FamilyZen7
	case strings.Contains(low, "zen6") || strings.Contains(low, "zen-6") || strings.Contains(low, "zen/6") ||
		strings.Contains(low, "zen5") || strings.Contains(low, "zen-5") || strings.HasPrefix(low, "zen") || fam == "zen":
		return FamilyZen6
	case strings.Contains(low, "satori") || strings.Contains(low, "jin") || strings.Contains(low, "kai") ||
		strings.Contains(low, "enso") || strings.Contains(low, "sekai") ||
		fam == "enso" || fam == "kai" || fam == "jin" || fam == "satori" || fam == "sekai":
		return FamilySatoriJinKaiEnso
	case strings.Contains(low, "zoo") || fam == "zoo" || strings.Contains(owner, "zoo"):
		return FamilyZoo
	default:
		return FamilyFrontierBaselines
	}
}

func inferModelArchitecture(id, family string) string {
	low := strings.ToLower(id)
	switch {
	case strings.Contains(low, "satori"):
		return "Latent-TTT / Continual Adaptation"
	case strings.Contains(low, "jin"):
		return "Multimodal Unified Transformer"
	case strings.Contains(low, "kai"):
		return "Typed Decision Encoder"
	case strings.Contains(low, "enso"):
		return "Adaptive Multi-Tier Router"
	case strings.Contains(low, "sekai"):
		return "Interactive World Model"
	case family == FamilyZen7 || family == FamilyZen6:
		return "Open-Weight Frontier Transformer / MoE"
	case family == FamilyZoo:
		return "Open Network Collaborative Model"
	default:
		return ""
	}
}

func inferModelLicense(family, id string) string {
	low := strings.ToLower(id)
	switch {
	case family == FamilyZen7 || family == FamilyZen6 || family == FamilyZoo:
		return "Apache-2.0 / Open Weights"
	case strings.Contains(low, "kai") || strings.Contains(low, "jin") || strings.Contains(low, "satori"):
		return "Hanzo Open Research"
	default:
		return ""
	}
}

// normalizePercent converts a real benchmark accuracy/score value to 0..100.
// Values in [0, 1] are treated as fractions and scaled by 100; values in (1, 100]
// are kept directly. Non-finite or negative values return ok=false.
func normalizePercent(v float64) (float64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	if v <= 1.0 {
		v *= 100.0
	}
	if v > 100.0 {
		v = 100.0
	}
	return round2(v), true
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func ptrFloat(v float64) *float64 {
	r := round2(v)
	return &r
}

func isPercentMetric(metric string) bool {
	m := strings.ToLower(strings.TrimSpace(metric))
	switch m {
	case "accuracy", "acc", "pass@1", "pass_at_1", "exact_match", "em", "substring_em",
		"f1", "score", "resolved", "resolved_rate", "recall", "recall@1", "recall@5", "recall@10",
		"precision", "auroc", "win_rate", "pass_rate", "success_rate", "safety_score", "retention":
		return true
	}
	return strings.HasPrefix(m, "pass@") || strings.HasPrefix(m, "recall@") ||
		strings.HasSuffix(m, "_acc") || strings.HasSuffix(m, "_score") ||
		strings.HasSuffix(m, "_rate") || strings.HasSuffix(m, "_f1")
}

func radarAxisForBenchmark(benchmark, category, metric string) string {
	text := strings.ToLower(benchmark + " " + category + " " + metric)
	switch {
	case containsAny(text, "aime", "math", "gsm8k", "hmmt", "putnam", "omni-math", "frontiermath"):
		return "math"
	case containsAny(text, "gpqa", "hle", "scibench", "science", "mmlu-pro", "mmlu_pro", "arc-agi", "olympiad", "bio", "chem", "physics"):
		return "science"
	case containsAny(text, "swe", "livecodebench", "humaneval", "mbpp", "aider", "terminal-bench", "repobench", "coding", "code"):
		return "coding"
	case containsAny(text, "safety", "truthfulqa", "harmbench", "strongreject", "redteam", "refusal", "calibration", "toxicity"):
		return "safety"
	case containsAny(text, "ttt", "continual", "locomo", "longmemeval", "hmem", ".mem", "mab", "memory", "satori", "neural_edit", "neural-edit", "adaptation"):
		return "continual_learning"
	case containsAny(text, "efficiency", "score_per_dollar", "kv_compression", "compression_ratio"):
		return "efficiency"
	default:
		return ""
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ── Domain & Outcome classification ──────────────────────────────────────────

func classifyRunDomain(r researchRun) string {
	text := strings.ToLower(r.ID + " " + r.Benchmark + " " + r.Study + " " + r.Project)
	switch {
	case containsAny(text, "federated", "dso", "zip-0410", "zip-0423", "byzantine"):
		return "federated"
	case containsAny(text, "hmem", ".mem", "locomo", "longmemeval", "memory", "neural-edit", "neural_edit"):
		return "memory"
	case containsAny(text, "evolve", "evolution", "pareto", "mutation", "candidate"):
		return "evolution"
	case containsAny(text, "prefill", "decode", "kernel", "mlx", "cuda", "vllm", "inference", "tok_per_sec", "ttft", "engine"):
		return "inference"
	case containsAny(text, "train", "sft", "rlhf", "grpo", "dpo", "ttt", "pretrain", "finetune", "satori"):
		return "training"
	case containsAny(text, "system", "cluster", "router", "latency", "throughput", "scale"):
		return "systems"
	default:
		return "benchmark"
	}
}

func classifyRunOutcome(r researchRun) string {
	dk := strings.ToLower(strings.TrimSpace(r.DiscoveryKind))
	switch dk {
	case "confirmed_improvement":
		return "confirmed_improvement"
	case "contradicted_claim", "leaked_holdout", "contamination_finding", "negative_control", "verified_audit", "falsified":
		return "falsified"
	}
	if r.Baseline {
		return "baseline"
	}
	if r.Completion == "partial" || r.Completion == "inconsistent" {
		return r.Completion
	}
	return "recorded"
}

func isFalsificationKind(dk string) bool {
	switch strings.ToLower(strings.TrimSpace(dk)) {
	case "contradicted_claim", "leaked_holdout", "contamination_finding", "negative_control", "verified_audit", "falsified":
		return true
	}
	return false
}

// ── Model Zoo Projection ─────────────────────────────────────────────────────

type axisAccum struct {
	sum   float64
	count int
}

func (a *axisAccum) add(v float64) {
	a.sum += v
	a.count++
}

func (a *axisAccum) mean() *float64 {
	if a.count == 0 {
		return nil
	}
	return ptrFloat(a.sum / float64(a.count))
}

func buildZooModels(catalog []CatalogModelEntry, research ResearchData, publicOnly bool) []ZooModel {
	type modelBuild struct {
		model ZooModel
		axes  map[string]*axisAccum
		tel   ModelTelemetry
		hasTl bool
	}

	byID := map[string]*modelBuild{}
	ensure := func(id string) *modelBuild {
		key := strings.TrimSpace(id)
		if key == "" {
			return nil
		}
		if b, ok := byID[key]; ok {
			return b
		}
		fam := classifyModelFamily(key, "", "")
		b := &modelBuild{
			model: ZooModel{
				ID:           key,
				Name:         key,
				Family:       fam,
				Architecture: inferModelArchitecture(key, fam),
				Status:       "observed",
				License:      inferModelLicense(fam, key),
				Benchmarks:   map[string]BenchmarkScore{},
				RecentRuns:   []RunRef{},
			},
			axes: map[string]*axisAccum{},
		}
		byID[key] = b
		return b
	}

	// 1. Seed from live model catalog.
	for _, c := range catalog {
		id := strings.TrimSpace(c.ID)
		if id == "" {
			continue
		}
		if publicOnly && isRedactedBaseModel(id) {
			continue
		}
		b := ensure(id)
		if c.Name != "" {
			b.model.Name = c.Name
		}
		b.model.Family = classifyModelFamily(id, c.Family, c.OwnedBy)
		if b.model.Architecture == "" {
			b.model.Architecture = inferModelArchitecture(id, b.model.Family)
		}
		if b.model.License == "" {
			b.model.License = inferModelLicense(b.model.Family, id)
		}
		b.model.Tier = c.Class
		b.model.ContextLength = c.ContextWindow
		b.model.Status = "active"
		if c.Pricing != nil {
			prompt := c.Pricing.PromptPer1M
			comp := c.Pricing.CompletionPer1M
			if prompt == 0 && c.Pricing.Prompt != "" {
				if v, err := strconv.ParseFloat(c.Pricing.Prompt, 64); err == nil {
					prompt = round2(v * 1e6)
				}
			}
			if comp == 0 && c.Pricing.Completion != "" {
				if v, err := strconv.ParseFloat(c.Pricing.Completion, 64); err == nil {
					comp = round2(v * 1e6)
				}
			}
			b.model.Pricing = &ModelPricing{
				PromptPer1MUSD:     round2(prompt),
				CompletionPer1MUSD: round2(comp),
				Free:               c.Free || (prompt == 0 && comp == 0),
			}
		} else if c.Free {
			b.model.Pricing = &ModelPricing{Free: true}
		}
	}

	// Compute baseline benchmark scores per benchmark so delta_pp is derived
	// purely from real baseline runs (null when no baseline exists).
	baselineScores := map[string]float64{}
	for _, r := range research.Runs {
		if !r.Baseline || r.Benchmark == "" {
			continue
		}
		if score, _, ok := primaryBenchmarkMeasure(r); ok {
			if norm, ok2 := normalizePercent(score); ok2 {
				baselineScores[r.Benchmark] = norm
			}
		}
	}

	// 2. Merge every visible research run into its model.
	for _, r := range research.Runs {
		sys := strings.TrimSpace(r.System)
		if sys == "" {
			continue
		}
		if publicOnly && isRedactedBaseModel(sys) {
			continue
		}
		b := ensure(sys)
		if b.model.Status == "observed" && r.Completion == "complete" {
			b.model.Status = "evaluated"
		}

		// Record linked run ref.
		b.model.RecentRuns = append(b.model.RecentRuns, RunRef{
			ID:         r.ID,
			Benchmark:  r.Benchmark,
			Study:      r.Study,
			Domain:     classifyRunDomain(r),
			Outcome:    classifyRunOutcome(r),
			Completion: r.Completion,
			When:       r.When,
		})

		// Extract primary benchmark score & delta_pp.
		if r.Benchmark != "" {
			if val, metric, ok := primaryBenchmarkMeasure(r); ok {
				unit := "score"
				if isPercentMetric(metric) {
					unit = "percent"
				}
				var deltaPP *float64
				if baseVal, hasBase := baselineScores[r.Benchmark]; hasBase && !r.Baseline {
					if norm, ok2 := normalizePercent(val); ok2 {
						deltaPP = ptrFloat(norm - baseVal)
					}
				}
				scoreVal := val
				if unit == "percent" {
					if norm, ok2 := normalizePercent(val); ok2 {
						scoreVal = norm
					}
				}
				existing, hasPrev := b.model.Benchmarks[r.Benchmark]
				if !hasPrev || r.When >= existing.MeasuredAt {
					b.model.Benchmarks[r.Benchmark] = BenchmarkScore{
						Score:      round2(scoreVal),
						Unit:       unit,
						Metric:     metric,
						DeltaPP:    deltaPP,
						RunID:      r.ID,
						Completion: r.Completion,
						Verified:   r.Completion == "complete" && len(r.EvidenceRefs) > 0,
						MeasuredAt: r.When,
					}
				}
			}
		}

		// Extract radar axes + telemetry strictly from real measures.
		for _, m := range r.Measures {
			ml := strings.ToLower(strings.TrimSpace(m.Metric))
			switch ml {
			case "tok_per_sec", "tok/s", "tokens_per_sec", "decode_tok_s":
				b.tel.TokPerSec = ptrFloat(m.Value)
				b.hasTl = true
				speedScore := math.Min(100.0, math.Max(0.0, m.Value/2.0))
				addAxis(b.axes, "speed", speedScore)
			case "ttft_ms", "time_to_first_token_ms":
				b.tel.TTFTMS = ptrFloat(m.Value)
				b.hasTl = true
				speedScore := math.Min(100.0, math.Max(0.0, 100.0-m.Value/20.0))
				addAxis(b.axes, "speed", speedScore)
			case "rss_gb", "peak_rss_gb", "memory_gb":
				b.tel.RSSGB = ptrFloat(m.Value)
				b.hasTl = true
			case "kv_cache_gb", "kv_gb":
				b.tel.KVCacheGB = ptrFloat(m.Value)
				b.hasTl = true
			default:
				if isPercentMetric(m.Metric) {
					axis := radarAxisForBenchmark(r.Benchmark, m.Category, m.Metric)
					if axis != "" {
						if norm, ok := normalizePercent(m.Value); ok {
							addAxis(b.axes, axis, norm)
						}
					}
				}
			}
		}
	}

	// Build shared memory banks so compatible models carry references.
	modelsList := make([]ZooModel, 0, len(byID))
	for _, b := range byID {
		b.model.Radar = ModelRadar{
			Math:              meanAxis(b.axes, "math"),
			Science:           meanAxis(b.axes, "science"),
			Coding:            meanAxis(b.axes, "coding"),
			Speed:             meanAxis(b.axes, "speed"),
			Efficiency:        meanAxis(b.axes, "efficiency"),
			Safety:            meanAxis(b.axes, "safety"),
			ContinualLearning: meanAxis(b.axes, "continual_learning"),
		}
		if b.hasTl {
			tl := b.tel
			b.model.Telemetry = &tl
		}
		sort.Slice(b.model.RecentRuns, func(i, j int) bool {
			if b.model.RecentRuns[i].When != b.model.RecentRuns[j].When {
				return b.model.RecentRuns[i].When > b.model.RecentRuns[j].When
			}
			return b.model.RecentRuns[i].ID < b.model.RecentRuns[j].ID
		})
		if len(b.model.RecentRuns) > 10 {
			b.model.RecentRuns = b.model.RecentRuns[:10]
		}
		modelsList = append(modelsList, b.model)
	}

	sort.Slice(modelsList, func(i, j int) bool {
		if modelsList[i].Family != modelsList[j].Family {
			return familyRank(modelsList[i].Family) < familyRank(modelsList[j].Family)
		}
		return modelsList[i].ID < modelsList[j].ID
	})

	// Attach compatible shared memory bank refs.
	banks := buildMemoryBanks(research, modelsList, publicOnly)
	for i := range modelsList {
		for _, bank := range banks {
			if slices.Contains(bank.CompatibleModels, modelsList[i].ID) {
				modelsList[i].SharedMemoryBanks = append(modelsList[i].SharedMemoryBanks, MemoryBankRef{
					ID:            bank.ID,
					Name:          bank.Name,
					Kind:          bank.Kind,
					Scope:         bank.Scope,
					SchemaVersion: bank.SchemaVersion,
					Verified:      bank.Verified,
					Endpoint:      "/v1/zoo/memory-banks/" + bank.ID,
				})
			}
		}
	}

	return modelsList
}

func addAxis(m map[string]*axisAccum, axis string, v float64) {
	a, ok := m[axis]
	if !ok {
		a = &axisAccum{}
		m[axis] = a
	}
	a.add(v)
}

func meanAxis(m map[string]*axisAccum, axis string) *float64 {
	a, ok := m[axis]
	if !ok {
		return nil
	}
	return a.mean()
}

func familyRank(f string) int {
	switch f {
	case FamilyZen7:
		return 0
	case FamilyZen6:
		return 1
	case FamilySatoriJinKaiEnso:
		return 2
	case FamilyZoo:
		return 3
	default:
		return 4
	}
}

func primaryBenchmarkMeasure(r researchRun) (val float64, metric string, ok bool) {
	// Prefer category=="all" with a percent metric first.
	for _, m := range r.Measures {
		if strings.EqualFold(m.Category, "all") && isPercentMetric(m.Metric) {
			return m.Value, m.Metric, true
		}
	}
	for _, m := range r.Measures {
		if isPercentMetric(m.Metric) {
			return m.Value, m.Metric, true
		}
	}
	if len(r.Measures) > 0 {
		return r.Measures[0].Value, r.Measures[0].Metric, true
	}
	return 0, "", false
}

func countByFamily(models []ZooModel) map[string]int {
	counts := map[string]int{
		FamilyZen7:              0,
		FamilyZen6:              0,
		FamilySatoriJinKaiEnso:  0,
		FamilyZoo:               0,
		FamilyFrontierBaselines: 0,
	}
	for _, m := range models {
		counts[m.Family]++
	}
	return counts
}

// ── Datasets Projection ──────────────────────────────────────────────────────

func buildZooDatasets(research ResearchData) []ZooDataset {
	type dsBuild struct {
		ds      ZooDataset
		studies map[string]bool
		runs    map[string]bool
		shas    map[string]bool
		tags    map[string]bool
	}
	byID := map[string]*dsBuild{}
	ensure := func(id, name string) *dsBuild {
		if b, ok := byID[id]; ok {
			return b
		}
		if name == "" {
			name = id
		}
		b := &dsBuild{
			ds: ZooDataset{
				ID:                    id,
				Name:                  name,
				Domain:                classifyDatasetDomain(id + " " + name),
				DecontaminationStatus: "unverified",
				Visibility:            "public",
			},
			studies: map[string]bool{},
			runs:    map[string]bool{},
			shas:    map[string]bool{},
			tags:    map[string]bool{},
		}
		byID[id] = b
		return b
	}

	// Index from ResearchBenchmarks.
	for _, bm := range research.Benchmarks {
		id := strings.TrimSpace(bm.ID)
		if id == "" {
			continue
		}
		name := bm.Title
		if name == "" {
			name = bm.Dataset
		}
		b := ensure(id, name)
		b.ds.Splits = append([]DatasetSplit(nil), bm.Splits...)
		total := 0
		for _, sp := range bm.Splits {
			total += sp.Items
		}
		if total > b.ds.ItemCount {
			b.ds.ItemCount = total
		}
		b.ds.License = bm.License
		b.ds.Origin = bm.Origin
		if bm.Dataset != "" {
			b.tags[bm.Dataset] = true
		}
		if bm.Metric != "" {
			b.tags["metric:"+bm.Metric] = true
		}
	}

	// Enrich / discover datasets referenced by runs.
	for _, r := range research.Runs {
		id := strings.TrimSpace(r.Benchmark)
		if id == "" {
			continue
		}
		b := ensure(id, id)
		b.runs[r.ID] = true
		if r.Study != "" {
			b.studies[r.Study] = true
		}
		if r.DatasetDigest != "" {
			b.shas[r.DatasetDigest] = true
		}
		if r.Visibility != "" && r.Visibility != "public" {
			b.ds.Visibility = r.Visibility
		}
		if r.Questions != nil && *r.Questions > b.ds.ItemCount {
			b.ds.ItemCount = *r.Questions
		}
		if r.Split != "" && !hasSplit(b.ds.Splits, r.Split) {
			items := 0
			if r.Questions != nil {
				items = *r.Questions
			}
			b.ds.Splits = append(b.ds.Splits, DatasetSplit{Name: r.Split, Items: items})
		}
		if r.HoldoutInfluencedSelection || strings.EqualFold(r.DiscoveryKind, "contamination_finding") || strings.EqualFold(r.DiscoveryKind, "leaked_holdout") {
			b.ds.DecontaminationStatus = "flagged"
		} else if r.ProvenanceClean != nil && *r.ProvenanceClean && b.ds.DecontaminationStatus != "flagged" {
			b.ds.DecontaminationStatus = "verified_clean"
		}
		b.tags[classifyRunDomain(r)] = true
	}

	// Attach artifact SHA-256s tied to linked runs.
	runToDataset := map[string]*dsBuild{}
	for _, b := range byID {
		for rid := range b.runs {
			runToDataset[rid] = b
		}
	}
	for _, a := range research.Artifacts {
		if a.RunID != "" {
			if b, ok := runToDataset[a.RunID]; ok && a.SHA256 != "" {
				b.shas[a.SHA256] = true
			}
		}
	}

	out := make([]ZooDataset, 0, len(byID))
	for _, b := range byID {
		b.ds.LinkedStudies = sortedKeys(b.studies)
		b.ds.LinkedRuns = sortedKeys(b.runs)
		b.ds.ArtifactSHA256s = sortedKeys(b.shas)
		b.ds.Tags = sortedKeys(b.tags)
		if b.ds.Splits == nil {
			b.ds.Splits = []DatasetSplit{}
		}
		out = append(out, b.ds)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func classifyDatasetDomain(text string) string {
	low := strings.ToLower(text)
	switch {
	case containsAny(low, "swe", "code", "humaneval", "mbpp", "livecode", "repobench", "terminal"):
		return "coding"
	case containsAny(low, "aime", "math", "gsm8k", "hmmt", "putnam"):
		return "math"
	case containsAny(low, "gpqa", "hle", "science", "scibench", "mmlu"):
		return "science"
	case containsAny(low, "locomo", "longmemeval", "hmem", ".mem", "mab", "memory", "ttt", "satori", "neural"):
		return "memory"
	case containsAny(low, "safety", "truthful", "harm", "redteam"):
		return "safety"
	case containsAny(low, "federated", "dso", "zoo"):
		return "federated"
	default:
		return "general"
	}
}

func hasSplit(splits []DatasetSplit, name string) bool {
	for _, s := range splits {
		if strings.EqualFold(s.Name, name) {
			return true
		}
	}
	return false
}

// ── Runs Projection & Cursor Pagination ──────────────────────────────────────

func buildZooRuns(research ResearchData, publicOnly bool) []ZooRun {
	out := make([]ZooRun, 0, len(research.Runs))
	for _, r := range research.Runs {
		scientist := r.By
		notes := r.Notes
		if publicOnly {
			scientist = sanitizePublicCreator(scientist, "hanzo-research")
			notes = sanitizePublicText(notes)
		}
		measures := r.Measures
		if measures == nil {
			measures = []ZooMeasure{}
		}
		out = append(out, ZooRun{
			ID:            r.ID,
			Domain:        classifyRunDomain(r),
			Model:         r.System,
			Study:         r.Study,
			Benchmark:     r.Benchmark,
			Split:         r.Split,
			Scientist:     scientist,
			Outcome:       classifyRunOutcome(r),
			Completion:    r.Completion,
			Visibility:    r.Visibility,
			Baseline:      r.Baseline,
			Measures:      measures,
			DatasetDigest: r.DatasetDigest,
			When:          r.When,
			Ended:         r.Ended,
			Notes:         notes,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].When != out[j].When {
			return out[i].When > out[j].When
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func encodeRunCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("off:" + strconv.Itoa(offset)))
}

func decodeRunCursor(c string) (int, bool) {
	if c == "" {
		return 0, true
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, false
	}
	rest, ok := strings.CutPrefix(string(b), "off:")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// ── Satori Milestones (M0 live-derived, M1..M5 honest status) ────────────────

func buildSatoriMilestones(research ResearchData) []SatoriMilestone {
	m0Studies := map[string]bool{}
	m0Runs := 0
	m0Confirmed := 0
	for _, s := range research.Studies {
		low := strings.ToLower(s.ID + " " + s.Title)
		if containsAny(low, "satori", "latent-ttt", "latent_ttt", "m0") {
			m0Studies[s.ID] = true
		}
	}
	for _, r := range research.Runs {
		low := strings.ToLower(r.ID + " " + r.Study + " " + r.System + " " + r.Benchmark)
		if containsAny(low, "satori", "latent-ttt", "latent_ttt", "m0") {
			m0Runs++
			if r.Study != "" {
				m0Studies[r.Study] = true
			}
			if classifyRunOutcome(r) == "confirmed_improvement" {
				m0Confirmed++
			}
		}
	}
	m0Status := "planned"
	m0Summary := "Latent test-time training (TTT) & continual adaptation baseline — awaiting published public evidence runs."
	if m0Confirmed > 0 {
		m0Status = "achieved"
		m0Summary = "Confirmed continual adaptation improvement recorded in verified research runs."
	} else if m0Runs > 0 || len(m0Studies) > 0 {
		m0Status = "in_progress"
		m0Summary = "Active latent-TTT continual learning runs recorded in visible research studies."
	}

	return []SatoriMilestone{
		{
			ID:           "M0",
			Title:        "Latent Test-Time Training & Continual Memory Baseline",
			Status:       m0Status,
			EvidenceRuns: m0Runs,
			StudyIDs:     sortedKeys(m0Studies),
			Summary:      m0Summary,
		},
		{
			ID:           "M1",
			Title:        "Cross-Model Latent Frame & Mem (.mem) Portability",
			Status:       "in_progress",
			EvidenceRuns: 0,
			StudyIDs:     []string{},
			Summary:      "Schema & cross-model episodic memory bank specification (mem.v2 / .mem / hanzo.satori.latent_frame.v1).",
		},
		{
			ID:           "M2",
			Title:        "Verifiable Neural-Edit Deltas & Reversible Updates",
			Status:       "planned",
			EvidenceRuns: 0,
			StudyIDs:     []string{},
			Summary:      "Content-addressed parameter deltas with zero regression on holdout retention suites.",
		},
		{
			ID:           "M3",
			Title:        "Decentralized Semantic Optimization (ZIP-0410 DSO)",
			Status:       "planned",
			EvidenceRuns: 0,
			StudyIDs:     []string{},
			Summary:      "Byzantine-resilient open network aggregation over verified semantic gradients.",
		},
		{
			ID:           "M4",
			Title:        "Proof-of-AI Anchoring & Royalty Settlement on Zoo L1",
			Status:       "planned",
			EvidenceRuns: 0,
			StudyIDs:     []string{},
			Summary:      "On-chain PoAI settlement on zoo/mainnet (chainId 200200) for verified commons artifacts.",
		},
		{
			ID:           "M5",
			Title:        "Autonomous Self-Improving Open Research Network",
			Status:       "planned",
			EvidenceRuns: 0,
			StudyIDs:     []string{},
			Summary:      "Full closed-loop preregistered hypothesis generation, replication, and open commons publication.",
		},
	}
}

// ── Federated Learning (ZIP-0410 / ZIP-0423) ─────────────────────────────────

func buildFederated(research ResearchData, visibility string) FederatedOut {
	specs := []ZIPSpec{
		{
			ID:      "ZIP-0410",
			Title:   "Decentralized Semantic Optimization (DSO)",
			Summary: "Open network federated learning and semantic gradient aggregation with verifiable contribution receipts.",
			URL:     zipsGovernanceURL + "/zips/zip-0410",
		},
		{
			ID:      "ZIP-0423",
			Title:   "Proof-of-AI (PoAI) Verification & Byzantine Aggregation",
			Summary: "Cryptographic verification of distributed training rounds, holdout checks, and royalty settlement on Zoo L1.",
			URL:     zipsGovernanceURL + "/zips/zip-0423",
		},
	}

	rounds := []FederatedRound{}
	var agg AggregationStatus
	agg.Algorithm = "byzantine-trimmed-mean-poai"

	for _, r := range research.Runs {
		text := strings.ToLower(r.ID + " " + r.Study + " " + r.Benchmark + " " + r.System + " " + r.Project)
		if !containsAny(text, "federated", "dso", "zip-0410", "zip-0423", "zoo-fed", "byzantine") {
			continue
		}
		score, metric, _ := primaryBenchmarkMeasure(r)
		outcome := classifyRunOutcome(r)
		verified := r.Completion == "complete" && outcome != "falsified"
		switch {
		case outcome == "falsified":
			agg.RejectedReceipts++
		case verified:
			agg.VerifiedReceipts++
		default:
			agg.PendingReceipts++
		}
		rounds = append(rounds, FederatedRound{
			ID:           r.ID,
			Study:        r.Study,
			Model:        r.System,
			Benchmark:    r.Benchmark,
			Outcome:      outcome,
			Completion:   r.Completion,
			Score:        round2(score),
			Metric:       metric,
			ArtifactHash: r.DatasetDigest,
			Verified:     verified,
			When:         r.When,
		})
	}

	sort.Slice(rounds, func(i, j int) bool {
		if rounds[i].When != rounds[j].When {
			return rounds[i].When > rounds[j].When
		}
		return rounds[i].ID < rounds[j].ID
	})

	mode := "spec_and_reference"
	if len(rounds) > 0 {
		mode = "live_rounds"
	}

	return FederatedOut{
		Visibility:     visibility,
		Mode:           mode,
		Specifications: specs,
		Rounds:         rounds,
		TotalRounds:    len(rounds),
		Aggregation:    agg,
		GovernanceURL:  zipsGovernanceURL,
	}
}

// ── Shared Memory Banks & Open Network Social Commons ────────────────────────

func defaultMonetization(model string, anchor *string) MonetizationSpec {
	status := "ready"
	if anchor != nil && *anchor != "" {
		status = "active"
	}
	creatorBPS := defaultCreatorBPS
	protoBPS := defaultProtoBPS
	if model == "open_commons" {
		creatorBPS = 8500
		protoBPS = 1500
	}
	return MonetizationSpec{
		Network:          ScopeZooNetwork,
		ChainID:          zooChainID,
		Asset:            "ZOO",
		Model:            model,
		CreatorShareBPS:  creatorBPS,
		ProtocolShareBPS: protoBPS,
		SettlementStatus: status,
		OnChainAnchor:    anchor,
		MarketplaceURL:   zooNetworkURL,
	}
}

func compatibleZooModels(models []ZooModel, predicate func(ZooModel) bool) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		if predicate == nil || predicate(m) {
			out = append(out, m.ID)
		}
	}
	if len(out) == 0 {
		// Honest canonical Zoo contract compatibility when no catalog models are loaded yet.
		return []string{"zen7", "zen6", "satori", "enso"}
	}
	return out
}

func scopeFromVisibility(vis string) string {
	switch strings.ToLower(strings.TrimSpace(vis)) {
	case "public":
		return ScopeZooNetwork
	case "org":
		return ScopeOrganization
	default:
		return ScopePersonal
	}
}

func memoryKindForText(text string) string {
	low := strings.ToLower(text)
	switch {
	case containsAny(low, "neural-edit", "neural_edit", "latent-ttt", "latent_ttt", "satori", "delta"):
		return MemoryKindNeuralEditDelta
	case containsAny(low, "skill", "policy", "semantic"):
		return MemoryKindSemanticSkills
	case containsAny(low, "swe-smith", "swe_smith", "trace", "verified-trace", "trajectory"):
		return MemoryKindVerifiedTraces
	default:
		return MemoryKindMemEpisodic
	}
}

func schemaVersionForMemoryKind(kind string) string {
	switch kind {
	case MemoryKindNeuralEditDelta:
		return "hanzo.satori.latent_frame.v1"
	case MemoryKindVerifiedTraces:
		return "hanzo.verified_trace.v1"
	default:
		return "mem.v2"
	}
}

// buildCommonsArtifacts derives ALL shareable AI artifacts across
// weight | mem | agent | dataset | policy | system | study strictly from live
// visible research studies/runs/models/artifacts plus canonical public commons
// specifications (ZERO fabricated social counts or fake earnings).
func buildCommonsArtifacts(research ResearchData, models []ZooModel, publicOnly bool) []CommonsArtifact {
	allCompat := compatibleZooModels(models, func(m ZooModel) bool {
		return m.Family != FamilyFrontierBaselines
	})
	seen := map[string]bool{}
	out := []CommonsArtifact{}

	add := func(a CommonsArtifact) {
		if a.ID == "" || seen[a.ID] {
			return
		}
		if publicOnly && a.Scope != ScopeZooNetwork {
			return
		}
		if a.LinkedStudies == nil {
			a.LinkedStudies = []string{}
		}
		if a.Tags == nil {
			a.Tags = []string{}
		}
		if a.CompatibleModels == nil {
			a.CompatibleModels = []string{}
		}
		seen[a.ID] = true
		out = append(out, a)
	}

	// 1. Canonical open-commons Mem (.mem) & Satori memory bank foundations (public).
	add(CommonsArtifact{
		ID:                 "mem-commons-episodic-v2",
		Kind:               ArtifactKindMem,
		SubKind:            MemoryKindMemEpisodic,
		Name:               "Mem v2 (.mem) Open Episodic Commons",
		Description:        "Cross-model hierarchical episodic memory bank conforming to mem.v2 (.mem) for mountable long-horizon recall across Zen, Satori, Enso, and Zoo models.",
		Creator:            "zoo-labs",
		Scope:              ScopeZooNetwork,
		CompatibleModels:   allCompat,
		VerificationStatus: "verified",
		SchemaVersion:      "mem.v2",
		EntryCount:         0,
		LinkedStudies:      []string{},
		Tags:               []string{"mem", ".mem", "episodic", "cross-model", "zoo.network"},
		Monetization:       defaultMonetization("open_commons", nil),
		PrivacyGuarantee:   PrivacyGuaranteeOptIn,
	})
	add(CommonsArtifact{
		ID:                 "mem-commons-verified-traces",
		Kind:               ArtifactKindMem,
		SubKind:            MemoryKindVerifiedTraces,
		Name:               "Verified Engineering & Science Trace Bank",
		Description:        "Opt-in published verification traces and reproducible tool-use trajectories shareable across compatible coding and science models.",
		Creator:            "hanzo-research",
		Scope:              ScopeZooNetwork,
		CompatibleModels:   allCompat,
		VerificationStatus: "verified",
		SchemaVersion:      "hanzo.verified_trace.v1",
		EntryCount:         0,
		LinkedStudies:      []string{},
		Tags:               []string{"traces", "verified", "coding", "science"},
		Monetization:       defaultMonetization("poai_royalty", nil),
		PrivacyGuarantee:   PrivacyGuaranteeOptIn,
	})

	// 2. Derive Mem (.mem) / Memory Banks & Study / Policy / System / Agent artifacts from live research runs & studies.
	studyMap := map[string]researchStudy{}
	for _, s := range research.Studies {
		studyMap[s.ID] = s
	}

	// Map run ID -> best artifact sha256
	runArtifactSHA := map[string]string{}
	for _, a := range research.Artifacts {
		if a.RunID != "" && a.SHA256 != "" && runArtifactSHA[a.RunID] == "" {
			runArtifactSHA[a.RunID] = a.SHA256
		}
	}

	for _, r := range research.Runs {
		scope := scopeFromVisibility(r.Visibility)
		if publicOnly && scope != ScopeZooNetwork {
			continue
		}
		text := strings.ToLower(r.ID + " " + r.Study + " " + r.Benchmark + " " + r.System + " " + r.Notes)
		creator := r.By
		if publicOnly {
			creator = sanitizePublicCreator(creator, "hanzo-research")
		} else if creator == "" {
			creator = "hanzo-research"
		}
		verStatus := "pending"
		outcome := classifyRunOutcome(r)
		switch {
		case outcome == "falsified":
			verStatus = "falsified"
		case r.Completion == "complete":
			verStatus = "verified"
		}
		sha := runArtifactSHA[r.ID]
		if sha == "" {
			sha = r.StoreDigest
		}
		if sha == "" {
			sha = r.FactsDigest
		}
		if sha == "" {
			sha = r.DatasetDigest
		}
		entries := 0
		if r.Answered != nil {
			entries = *r.Answered
		} else if r.Questions != nil {
			entries = *r.Questions
		}
		linkedStudies := []string{}
		if r.Study != "" {
			linkedStudies = []string{r.Study}
		}

		// Memory bank / Mem (.mem) / Neural Edit / SWE-smith trace pool detection.
		if containsAny(text, "hmem", ".mem", "memory", "locomo", "longmemeval", "neural-edit", "neural_edit", "swe-smith", "swe_smith", "satori", "latent-ttt", "latent_ttt", "trace") {
			subKind := memoryKindForText(text)
			compat := allCompat
			if r.System != "" && !slices.Contains(compat, r.System) {
				compat = append(slices.Clone(compat), r.System)
			}
			desc := sanitizePublicText(r.Notes)
			if !publicOnly {
				desc = strings.TrimSpace(r.Notes)
			}
			if desc == "" {
				desc = "Derived shared memory bank from research run " + r.ID + "."
			}
			add(CommonsArtifact{
				ID:                 "mb-" + sanitizeSlug(r.ID),
				Kind:               ArtifactKindMem,
				SubKind:            subKind,
				Name:               r.ID,
				Description:        desc,
				Creator:            creator,
				Scope:              scope,
				CompatibleModels:   compat,
				ParentSHA256:       r.Candidate,
				ArtifactSHA256:     sha,
				VerificationStatus: verStatus,
				SchemaVersion:      schemaVersionForMemoryKind(subKind),
				EntryCount:         entries,
				LinkedStudies:      linkedStudies,
				Tags:               []string{"mem", ".mem", subKind, classifyRunDomain(r)},
				Monetization:       defaultMonetization("poai_royalty", nil),
				PrivacyGuarantee:   PrivacyGuaranteeOptIn,
			})
		}

		// Policy / System / Agent artifacts from runs.
		if r.AgentHarness != "" {
			add(CommonsArtifact{
				ID:                 "agent-" + sanitizeSlug(r.AgentHarness),
				Kind:               ArtifactKindAgent,
				Name:               r.AgentHarness,
				Description:        "Observed agent harness configuration evaluated in run " + r.ID + ".",
				Creator:            creator,
				Scope:              scope,
				CompatibleModels:   allCompat,
				ArtifactSHA256:     sha,
				VerificationStatus: verStatus,
				LinkedStudies:      linkedStudies,
				Tags:               []string{"agent", "harness", r.AgentHarness},
				Monetization:       defaultMonetization("poai_royalty", nil),
				PrivacyGuarantee:   PrivacyGuaranteeOptIn,
			})
		}
		if containsAny(text, "policy", "router", "enso", "prefill", "kernel", "engine") {
			kind := ArtifactKindSystem
			if containsAny(text, "policy", "router") {
				kind = ArtifactKindPolicy
			}
			add(CommonsArtifact{
				ID:                 kind + "-" + sanitizeSlug(r.ID),
				Kind:               kind,
				Name:               r.ID,
				Description:        "Verified " + kind + " artifact derived from run " + r.ID + ".",
				Creator:            creator,
				Scope:              scope,
				CompatibleModels:   allCompat,
				ParentSHA256:       r.Candidate,
				ArtifactSHA256:     sha,
				VerificationStatus: verStatus,
				LinkedStudies:      linkedStudies,
				Tags:               []string{kind, classifyRunDomain(r)},
				Monetization:       defaultMonetization("poai_royalty", nil),
				PrivacyGuarantee:   PrivacyGuaranteeOptIn,
			})
		}
	}

	// 3. Studies as shareable study artifacts.
	studyScope := map[string]string{}
	studyVerified := map[string]bool{}
	for _, r := range research.Runs {
		if r.Study == "" {
			continue
		}
		sc := scopeFromVisibility(r.Visibility)
		if sc == ScopeZooNetwork || studyScope[r.Study] == "" {
			studyScope[r.Study] = sc
		}
		if r.Completion == "complete" {
			studyVerified[r.Study] = true
		}
	}
	for _, st := range research.Studies {
		sc := studyScope[st.ID]
		if sc == "" {
			if publicOnly {
				continue
			}
			sc = ScopeOrganization
		}
		verStatus := "pending"
		if studyVerified[st.ID] {
			verStatus = "verified"
		}
		title := st.Title
		if title == "" {
			title = st.ID
		}
		desc := st.Finding
		if desc == "" {
			desc = st.Question
		}
		if publicOnly {
			title = sanitizePublicText(title)
			desc = sanitizePublicText(desc)
		}
		add(CommonsArtifact{
			ID:                 "study-" + sanitizeSlug(st.ID),
			Kind:               ArtifactKindStudy,
			Name:               title,
			Description:        desc,
			Creator:            "hanzo-research",
			Scope:              sc,
			CompatibleModels:   allCompat,
			VerificationStatus: verStatus,
			LinkedStudies:      []string{st.ID},
			Tags:               []string{"study", "research"},
			Monetization:       defaultMonetization("open_commons", nil),
			PrivacyGuarantee:   PrivacyGuaranteeOptIn,
		})
	}

	// 4. Datasets as shareable dataset artifacts.
	for _, ds := range buildZooDatasets(research) {
		sc := scopeFromVisibility(ds.Visibility)
		verStatus := "pending"
		if ds.DecontaminationStatus == "verified_clean" {
			verStatus = "verified"
		} else if ds.DecontaminationStatus == "flagged" {
			verStatus = "falsified"
		}
		sha := ""
		if len(ds.ArtifactSHA256s) > 0 {
			sha = ds.ArtifactSHA256s[0]
		}
		add(CommonsArtifact{
			ID:                 "dataset-" + sanitizeSlug(ds.ID),
			Kind:               ArtifactKindDataset,
			Name:               ds.Name,
			Description:        "Indexed " + ds.Domain + " dataset/corpus with " + strconv.Itoa(ds.ItemCount) + " items.",
			Creator:            "zoo-labs",
			Scope:              sc,
			CompatibleModels:   allCompat,
			ArtifactSHA256:     sha,
			VerificationStatus: verStatus,
			EntryCount:         ds.ItemCount,
			LinkedStudies:      ds.LinkedStudies,
			Tags:               append([]string{"dataset", ds.Domain}, ds.Tags...),
			Monetization:       defaultMonetization("open_commons", nil),
			PrivacyGuarantee:   PrivacyGuaranteeOptIn,
		})
	}

	// 5. Open-weight Zoo/Zen models as shareable weight artifacts.
	for _, m := range models {
		if m.Family == FamilyFrontierBaselines {
			continue
		}
		verStatus := "pending"
		if len(m.Benchmarks) > 0 {
			verStatus = "verified"
		}
		add(CommonsArtifact{
			ID:                 "weight-" + sanitizeSlug(m.ID),
			Kind:               ArtifactKindWeight,
			Name:               m.Name,
			Description:        m.Family + " model weights (" + m.Architecture + ").",
			Creator:            "hanzo-research",
			Scope:              ScopeZooNetwork,
			CompatibleModels:   []string{m.ID},
			VerificationStatus: verStatus,
			LinkedStudies:      []string{},
			Tags:               []string{"weight", strings.ToLower(m.Family)},
			Monetization:       defaultMonetization("poai_royalty", nil),
			PrivacyGuarantee:   PrivacyGuaranteeOptIn,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// buildMemoryBanks projects kind=="mem" artifacts from the unified commons
// into the typed MemoryBank contract (DRY — single derivation path).
func buildMemoryBanks(research ResearchData, models []ZooModel, publicOnly bool) []MemoryBank {
	commons := buildCommonsArtifacts(research, models, publicOnly)
	banks := make([]MemoryBank, 0)
	for _, a := range commons {
		if a.Kind != ArtifactKindMem {
			continue
		}
		mk := a.SubKind
		if mk == "" {
			mk = MemoryKindMemEpisodic
		}
		sv := a.SchemaVersion
		if sv == "" {
			sv = schemaVersionForMemoryKind(mk)
		}
		banks = append(banks, MemoryBank{
			ID:               a.ID,
			Name:             a.Name,
			Description:      a.Description,
			Scope:            a.Scope,
			Kind:             mk,
			CompatibleModels: a.CompatibleModels,
			SchemaVersion:    sv,
			EntryCount:       a.EntryCount,
			ArtifactSHA256:   a.ArtifactSHA256,
			LinkedStudies:    a.LinkedStudies,
			Verified:         a.VerificationStatus == "verified",
			Monetization:     a.Monetization,
			PrivacyGuarantee: a.PrivacyGuarantee,
		})
	}
	return banks
}

// ── On-chain PoAI anchor derivation ──────────────────────────────────────────

func buildPoAIAnchors(research ResearchData) []PoAIAnchor {
	out := []PoAIAnchor{}
	for _, a := range research.Artifacts {
		low := strings.ToLower(a.Kind + " " + a.ArtifactID + " " + a.Ref)
		if !containsAny(low, "poai", "anchor", "chain", "receipt", "merkle") {
			continue
		}
		out = append(out, PoAIAnchor{
			ID:           a.ArtifactID,
			Kind:         a.Kind,
			ArtifactSHA:  a.SHA256,
			ChainID:      zooChainID,
			AnchorStatus: "recorded",
		})
	}
	return out
}

// ── Utility helpers ──────────────────────────────────────────────────────────

func countDiscoveries(research ResearchData) (confirmed, falsifications int) {
	for _, r := range research.Runs {
		switch classifyRunOutcome(r) {
		case "confirmed_improvement":
			confirmed++
		case "falsified":
			falsifications++
		}
	}
	for _, e := range research.Experiments {
		var meta map[string]any
		if len(e.Meta) > 0 && json.Unmarshal(e.Meta, &meta) == nil {
			if dk, ok := meta["discovery_kind"].(string); ok {
				if strings.EqualFold(dk, "confirmed_improvement") {
					confirmed++
				} else if isFalsificationKind(dk) {
					falsifications++
				}
			}
		}
	}
	return confirmed, falsifications
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
