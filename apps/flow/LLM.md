# apps/flow — Hanzo Flow on /v1/flow (typed passthrough to the product service)

Hanzo Flow is the visual AI workflow product: github.com/hanzoai/flow, a
Python/FastAPI service (the builder UI, the graph engine, the component
library). cloud does not reimplement it. This app is the product-repo model
with an HTTP client — the same posture apps/iam takes for its Go product, except
the product is Python so the mount is a typed passthrough to the service
instead of an in-process handler. cloud adds IAM auth, the org boundary, and
the unified projection (OpenAPI, MCP tool, CLI command, SDK method — all from
the eight typed ops).

## The served slice (8 typed ops, 0 untyped)

Every op below was proven against a LIVE flow v1.8.2 server before it shipped —
create → list → get → patch → run (a real graph execution returning the run's
outputs) → run records → delete, all answered by the product, not by a stub.

| op | upstream call |
|---|---|
| GET /v1/flow/status | /health + /v1/version composed (honest reachability lens) |
| GET /v1/flow/workflows | GET /v1/flows/?get_all=false&folder_id={org project} (paged) |
| POST /v1/flow/workflows | POST /v1/flows/ with folder_id pinned server-side |
| GET /v1/flow/workflows/{id} | GET /v1/flows/{id} after the ownership gate |
| PATCH /v1/flow/workflows/{id} | PATCH /v1/flows/{id} after the ownership gate |
| DELETE /v1/flow/workflows/{id} | DELETE /v1/flows/{id} after the ownership gate |
| POST /v1/flow/runs | Native Go DAG executor (`hanzo-flow-go`) when `data.schema == "hanzo.flow/v1"`; else POST /v1/run/{id}?stream=false (sync execution, ≤300s) |
| GET /v1/flow/runs?workflow= | Merges bounded per-org native Go run traces (`runs`) with upstream GET /v1/monitor/builds?flow_id= (`vertex_builds`) |

Responses relay the product's own payloads VERBATIM (`flowResult`, a
RawMessage relay — the cfResult pattern): a workflow is the product's FlowRead,
a page is its paginated envelope, a run is its RunResponse. This plane does not
remodel the product's shapes and therefore cannot drift from them.

## Tenancy and auth

Every upstream call executes AS the caller: the Hanzo IAM bearer the request was
admitted on is relayed unchanged (`send`), and cloud holds no credential of its
own for the product — no service key, no fallback. A request with no relayable
bearer answers 401 before any upstream byte; the product's own 401/403 is its
answer to the caller's identity and is relayed as that status. An issuer or
membership problem is fixed in IAM, never by substituting a credential here.

The org boundary is enforced in THIS app too, on the product's own project
primitive: each org's workflows live in a flow project named by the org id
(resolved and cached per caller; created on first use). The org comes from the
validated principal (principal.Org), never an In field. Creates pin the project
server-side; every per-workflow op passes the `owned` gate — a foreign or
unknown id is the same 404, so existence never leaks. typed_wire_test.go's
TestWorkflowsAreOrgScoped measures all of it.

Config: FLOW_UPSTREAM (default `http://flow.hanzo.svc.cluster.local`). Upstream
5xx → 502; unreachable → 503.

## Protected runs

A workflow whose definition declares `requires_approval` or any `gated_stages`
is protected as a whole: every run of it consumes one apps/auto approval
(gate.go), bound to the server's sha256 of exactly what executes — workflow,
version digest, input, session, canonical tweaks (numbers kept as written),
stage, the server-derived action, target, object. The request carries no
receipt and no hash; the receipt Auto mints is persisted on the run's durable
row before any effect, and the executor Auto names is the IAM subject the plane
attested (cloud.RequireCaller), never a body field. Idempotency claims bind to
the caller's subject, workflow, stage and digest and name the run they
admitted, so crash recovery answers from that run alone and another subject
presenting the key is refused.

## The refused intent (and why)

hanzoai/openapi authored 87 paths for this product and deleted them as
UNSERVED (commit d86248f: every probe answered a route-level 404 everywhere).
Much of that spec was Activepieces-shaped — pieces, app-connections, triggers,
store-entries — surface this product has never had; the rest is product
surface not yet proven against a real backend. Neither ships as a route:
`intentRefused` in typed_wire_test.go is the closed ledger, measured (each
family 404s on the live router and is absent from the document), so reviving a
family is a deliberate edit to the ledger plus a proven op, never a drive-by.

Families and reasons (full prose in the ledger):

- pieces / app-connections / trigger-events / store-entries / templates — not
  this product's primitives; the piece runtime is apps/automations, connectors
  are /v1/integrations, KV is /v1/kv, templates are /v1/templates.
- folders/projects — internal here BY DESIGN: they ARE the tenant boundary;
  exposing them would let a caller address another org's project.
- users — product user table is service-internal; identity is IAM.
- ai-providers — deployment-global upstream today; per-org custody needs the
  integrations KMS client first.
- webhooks — needs a public ingress contract (signatures, replay) first.
- mcp — overlaps apps/tools' MCP catalog; composition is task-level work.

## Growing the slice

1. Prove the upstream op against a live flow server (the bar: statuses and
   shapes measured, not read from the product's docs).
2. Add the typed op + extend the fake upstream in typed_wire_test.go with the
   measured wire.
3. Delete the family's `intentRefused` row — the test forces this ordering.
4. `make -C apps/flow describe` and re-weave (check).

## Product-repo health (2026-07)

Reviving the product surfaced that hanzoai/flow's API layer had been
import-stripped on main (NameError at request time on core routes). Repaired in
the product repo, measured green afterwards: settings (os/logger/copy2/
AGENTIC_VARIABLES/sanitize_database_url imports; root_path and
allow_custom_components fields), main.py (DeploymentGuardError), flows.py /
projects.py / monitor.py / endpoints.py (route-helper imports), vertex_builds
+ message crud (Flow import), folder/utils (guard import), api/utils/core
(uuid, session_scope), tracing/native (UUID alias + the dropped `resolved`
collection loop). The flow repo's own suite is the gate for those; this app's
fake upstream mirrors the measured wire of the repaired server.
