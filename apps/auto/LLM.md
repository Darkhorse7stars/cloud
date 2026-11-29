# LLM.md — apps/auto

Guidance for apps/auto. Read it before changing the approval step.

## An approval step is a decision by a person, and a decision is a record (CBE-09, #1126)

`core.wait_for_approval` used to be a bare engine signal. Any JSON body to
`POST /v1/auto/runs/:id/resume` released it, and the only caller the route admitted was the run's
own person, so the automation's identity approved its own wait. It is now an approval REQUEST
(`approval.go`, table `automations_approvals`) that one authorized human decides.

- **The workflow writes the request** when it reaches the step (`RequestApprovalActivity`,
  idempotent per (org, run, step)) and awaits its decision IN THE STORE (`AwaitApprovalActivity`, a
  bounded poll of the row, `approval_flow.go`), not on a signal: the tasks engine this ships on
  replays a workflow per task and does not deliver signals into the replay, so a signal could never
  carry the decision. The activity re-reads the row and recomputes the digest from the step the
  workflow is parked on; a row altered since the request (digest, policy version, target) fails the
  run closed. Denial and expiry end the run FAILED; the effect behind the step never runs. A parked
  run holds one ACTIVITY goroutine on the worker (the await) and costs one store read per poll
  (backing off 250 ms to 4 s, each read a heartbeat); it holds no workflow task. A day parked is
  about 96 await activities of 15 minutes (`approvalWindow`), a few hundred history events. It
  survives a restart because request, expiry and decision are rows; the engine runs the await again
  when its heartbeat stops (`approvalBeat`, 30 s).
- **A request is bound to** the operation, the actor (the run's own identity: its person, else its
  flow's person), the org, the target (`flows/<flow>/runs/<run>/steps/<step>`), the parameters (the
  step's input and every step after it, which is the effect being approved), the expiry
  (`ttl_seconds`, default 1 day, at most 7) and `approvalPolicyVersion`. The approver is shown a
  sha256 of the canonical JSON of org, operation, actor, target and parameters (expiry and policy
  version are columns the guarded update checks, not part of the digest) and must present it back.
  The parameters are RENDERED from the run's own snapshot of its steps (`FlowRunInput.Steps`, not
  the flow as edited later) with the trigger payload and the outputs so far substituted; the 428
  returns them as `params`. A reference to a step that has not run stays as text. They may hold
  whatever the flow's inputs hold, and are shown only to an authorized approver.
- **Who decides** (`approverFor`, the one place): `principal.Signed` (a person's own IAM token, held
  by them: not an application, an id_token, an API key, an `as()` token, a support session or a
  SuperAdmin switched into another org), no `Agent` or `Act`, and an admin of THIS org
  (`principal.IsOrgAdmin`). A step's `approver` narrows that to one person, who must still be an org
  admin. The requester is never the approver: not the run's person, who pressed Run, the flow's person
  or the request's actor, whatever their admin bit. A requester is compared by everything that names
  the approver (IAM sub, subject, and the holder row `<owner>/<name>` that an API key of theirs carries
  as its user), so running a flow with a key and approving with a token is still self-approval. A
  run whose requester is an application (`app:<owner>/<name>`) opens NO approval and fails with that
  reason: the IAM record of an application does not name the person who made it, so an admin who made
  one and ran the gated flow as it could approve it with their own token, one human releasing it, and
  nobody can be proven distinct from the machine. (If IAM ever names an app's creator, bind that
  person as a requester instead.) A caller who may not see the run (a key, an application, an
  id_token, a delegate, another org) is answered 404; the requester, who may, is answered 403. No attested principal, no decision.
- **One guarded update** decides (`DecideApproval`): `status='pending' AND expires_at>now AND
  policy_version=<current> AND params_digest=<presented>`. First decision wins; every later one is 409.
  Raising `approvalPolicyVersion` voids every open request.
- **The wire**: `?approval=<id>&digest=<sha256>[&decision=deny]`; none presented answers an
  authorized caller 428 with the request (the only way to learn the id and digest, so no extra
  route). 403 requester/app/delegate, 404 an ordinary member or another org's run, 409 wrong id,
  digest, policy or already decided, 410 expired. The body stays an arbitrary JSON note
  (`payload` in the step's output beside `approved`, `by`, `approval`).
- **Direct invocation** (`core.wait_for_approval` through MCP/tools) refuses: there is no run, requester
  or approver to decide. It used to answer `{"approved": true}`.

Clocks: expiry is compared on the deciding or awaiting process's clock, not the database's (no portable
now()), so pods differ by their skew over a window of hours. An automation's run (one at a time) caps
its request's expiry at `staleRun - 1h`, so a parked run cannot outlive the age at which a second run
may start beside it.

Not covered: approvals are per step of a run, not a reusable grant; the `hanzo` CLI/console do not yet
render the 428 card; who counts as an org admin is IAM's `X-User-IsOrgAdmin`, minted by the boundary.
