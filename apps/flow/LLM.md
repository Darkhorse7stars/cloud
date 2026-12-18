# apps/flow — Hanzo Flow on /v1/flows

Hanzo Flow is the visual AI workflow product. This package is all of it on the
server: flow storage, the graph engine, durable hanzoai/tasks scheduling, the
approval gate, billing and the unified projection (OpenAPI, MCP tool, CLI
command, SDK method — all from the eleven typed ops). Nothing is relayed to
another service.

## The served slice (11 typed ops, 0 untyped)

| op | what it does |
|---|---|
| GET /v1/flows/status | engine + schema, whether the org's store and shared scheduler opened |
| GET /v1/flows | one page of the org's flows, newest first |
| POST /v1/flows | mint `wf_…`, store name/description/graph/enabled/schedule; arm if enabled |
| GET /v1/flows/{flow} | the record, graph included |
| PATCH /v1/flows/{flow} | name, description, graph, locked, enabled, schedule; moves `updated_at` & syncs schedule |
| DELETE /v1/flows/{flow} | disarm durable schedule and delete the flow, its runs and its idempotency claims |
| POST /v1/flows/{flow}/enable | enable flow and arm durable hanzoai/tasks schedule if a schedule trigger is present |
| POST /v1/flows/{flow}/disable | disable flow and disarm any durable hanzoai/tasks schedule |
| POST /v1/flows/{flow}/run | run the addressed flow's graph synchronously; protected runs through gate.go |
| POST /v1/flows/runs | run the graph in dag.go; protected runs through gate.go |
| GET /v1/flows/runs?flow= | durable ledger rows + the recent in-memory traces |

A workflow's `data` must be a `hanzo.flow/v1` document (`checkGraph`); any other
schema is a 400 at save time. Shape beyond the schema — cycles, node and edge
limits — is judged when the graph runs, so an unfinished canvas can be saved.

## Tenancy and auth

The org comes from the validated principal (principal.Acting), never an In
field. Each org has its own store (`cloud.OrgStore`, `flowStoreSubsystem`),
holding `flow_workflows`, `flow_runs` and `flow_idempotency`. `load` is the one
ownership gate: id shape (`idRE`), then the org's store; a foreign or unknown
id is the same 404. `owned` is `load` for the run path and returns the record's
JSON — the bytes the approval digest and the executor both read.

A step that calls a platform service carries the caller's own Hanzo IAM bearer
and the validated `X-Org-Id`; a step that calls a tenant URL goes through
hanzoai/outbound and carries no credential. There is no service credential in
this package and nothing to fall back to.

## Protected runs

A workflow whose definition declares `requires_approval` or any `gated_stages`
is protected as a whole: every run consumes one apps/auto approval (gate.go),
bound to the server's digest of exactly what executes — the workflow record,
input, session, canonical tweaks (numbers kept as written), stage, the
server-derived action, target and object. The receipt is persisted on the
reserved `flow_runs` row before the first step. Idempotency claims are
(org, key) bound to subject + workflow + stage + digest and the minted run id;
replay by another subject is refused. An edit to the workflow moves
`updated_at`, which is part of the version digest, so approvals granted on the
previous version no longer bind.

## Tests

- typed_wire_test.go — every route typed, the refusal ledger, 401 without a
  principal, org scoping across the full loop, the graph schema gate, the id
  shape gate, status.
- dag_test.go — the engine: topological execution, cycles, SSRF refusal,
  platform calls, condition operators, org isolation, races, notify and base
  steps.
- approval_security_test.go, durability_test.go — whole-graph approval,
  digest binding, idempotent replay, stage uniqueness, crash recovery, restart.
  Executions are counted by an external `http` step hitting a test server
  (`counter`), so a replay that executes nothing is measured as zero.

Run: `CGO_ENABLED=0 go test -tags "sqlite_fts5 sqlite_math_functions" ./apps/flow/`.
