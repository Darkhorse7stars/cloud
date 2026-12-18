// Package science is the Unified Hanzo Science composition layer (/v1/science).
//
// It composes Hanzo's eight existing scientific and telemetry planes WITHOUT
// introducing a duplicate evidence database:
//
//   - /v1/research   — durable evidence ledger, studies, runs, papers, candidates, promotions
//   - /v1/dataset    — versioned datasets and deterministic splits
//   - /v1/benchmark  — standardized public/arena benchmarks, claims, Factory dispatch
//   - /v1/eval       — rubric scoring, LLM judges, item traces and score events
//   - /v1/experiment — controlled online trials, immutable exposure ledgers, A/B stats
//   - /v1/o11y       — production spans, latency, cost, and gen_ai observations
//   - /v1/analytics  — warehouse aggregations and event funnels
//   - /v1/flag       — deterministic assignment and rollout control
//
// This subsystem owns ONLY lightweight per-org governance and orchestration
// metadata:
//
//   1. Programs (owner, charter, compute budget, acceptance policies) — with
//      built-in canonical definitions for Zen, Kai, Enso, Hanzo Engine,
//      Hanzo Agents, Infrastructure, Product Science, and Research Methods.
//   2. Studies with explicit epistemic modes (exploratory, confirmatory,
//      replication, qualification, monitoring), enforcing server-side that
//      exploratory studies cannot silently become confirmatory and that every
//      failed or partial run is preserved permanently.
//   3. Composable operations (design, execute, observe, score, aggregate,
//      compare, infer, review, publish) linked via a shared typed RunRef
//      carrying shared run_id alongside distinct study_id, benchmark_id,
//      candidate_id, item_id, and trace_id.
package science
