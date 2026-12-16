# LLM.md — apps/platform

Guidance for apps/platform. Moved from the root LLM.md; cross-cutting rules stay in the root.

### `/v1/platform/runner` builds ANY project, not only a Dockerfile

`/v1/platform/runner` has two lanes, and a request is in exactly one of them:

- **image** (`image:`) → `launchDirectBuild` → rootless BuildKit → a pushed OCI ref.
- **artifact** (`binaries:`) → `launchArtifactBuild` (`apps/platform/artifact.go`) → a
  Job whose initContainers are ONE PER RECIPE ENTRY, each in that entry's toolchain image
  (`image:`, default `golang:1.26-bookworm`), sharing `/w`; then a publisher that hashes
  everything the recipe left in `/w/dist`, PUTs it to hanzoai/s3 and writes `binaries.json`
  last. Output: `https://s3.hanzo.ai/<bucket>/<owner>/<repo>/<tag>/binaries.json`, the same
  layout hanzoai/ci publishes to — one index, two front endpoints.

The recipe is the EXISTING `hanzo.yml` contract, extended by exactly two optional fields:
`run:` (a build command for any toolchain that is not Go) and `out:` (the glob of what it
produced). `main:` stays the zero-config Go lane. Nothing here is a second recipe format.

Why the split in the Job matters: `run:` is arbitrary shell by design (same trust as a
Dockerfile `RUN`), so it must never see a credential — the initContainers carry no
object-store env and no service-account token; only the publisher, which runs a constant
script, mounts `artifact-s3` (a KMSSecret; cloud holds no secrets grant in `hanzo-build`).
The publisher writes over the INTERNAL endpoint (`s3.hanzo.svc:9000`) and records the
PUBLIC URL, because `s3.hanzo.ai` is this cluster's own LoadBalancer and does not hairpin —
a pod dialling it times out. Its egress hole is `artifact-publish-egress` in universe,
selecting the pod label `hanzo.ai/publish=artifact`.

### The delivery board is typed, and the gate had to move for it to be safe

`GET /v1/platform/{apps, apps/:app, apps/:app/cd, cd}` are typed ops
(`apps/platform/delivery.go`), so the fleet's delivery board is an MCP tool, a CLI
command and a typed SDK method where it published an operationId and nothing else
— an agent asked "what is deployed" had nothing to call. **platform 30 → 34 of 37;
the fleet catalogue 1502 → 1506.**

**THE DISCRIMINATOR FOR WHICH ROUTES CONVERTED IS "READS NO BODY", NOT THE VERB.**
All four are GETs, so zip's decode is skipped and there is no 400-before-403 to
trade; `POST /v1/platform/apps` beside them stays raw for exactly that trade, and
says so in `apps/platform/delivery_wire_test.go`. Reading the class as "GETs
convert, POSTs do not" gets the next package wrong in both directions.

**`admit` became a FUNCTION**, because it read nothing off its `board` receiver
and a second surface needed it — and a second copy of an authorization rule is two
rules.

Two things this cost that are worth knowing before the next conversion:

- **zipdoc needs a router whose TYPE it can resolve, and widening a parameter to
  an interface is what breaks it.** `appsRoutes(app cloud.Router, …)` was already
  being CALLED with the concrete `zapp`; the declaration alone made zipdoc refuse
  every op in the file ("cannot resolve the path prefix of the router"). One word —
  `*zip.App` — fixed it. Note this REFINES failure mode #13, which reads as though
  the absolute-on-the-app form cannot carry prose at all: it can, and apps/world,
  pricing, plan, prefs, share and now these four all do. What it cannot resolve is
  an INTERFACE-typed router, whatever the path.
- **A harness that never installed `cloud.Bridge` measures a gate that can only
  refuse.** `mountDelivery` built a bare app, which was fine while the handlers
  read identity straight off the `*zip.Ctx` and broke the moment they read it off a
  context — 403 to a genuine admin, in tests only.

## A forge runner's registration never reaches its job

A forge runner registers with its owner's token (`forge.Client.RunnerToken`, `POST
/orgs/{owner}/actions/runners/registration-token`), never the site's: the runner takes only that
owner's jobs. The token is a credential for the owner's whole pool, so the pod splits in two: the init container `register` reads the token from the Job's Secret,
registers an ephemeral runner and writes `.runner` to an emptyDir at `/data`; the runner container
runs `git-runner daemon --once` from that file (`daemonScript`, with the 10-minute idle exit) and
carries no registration in its environment, which a job's steps can read. The queue asks each
owner's token once a pass. GitHub runners are unchanged: a just-in-time configuration is single-use.

## A queued GitHub job is counted against the runners that will take it

A job's runners are named try 0 (the delivery's) and `-r1`…`-r9` (the
reconcile's), and the id is never truncated — the repository is; a run of
separators holding a dot collapses to one dot, so every name is a valid object
name and label value (`FuzzRunnerName` checks with apimachinery's validators). A name held by a
runner busy with another job, counted for an older one, or finished (returned in
`Reclaim`, which platform deletes) is passed over to the next try. A runner stuck
on the cluster leaves the job alone, so stuck pods do not pile up. A registration
with no Job leaves it alone too — it may be a delivery's whose Job is not listed
yet — and is withdrawn only when the previous reconcile saw the same id so.

`cloud.Podless` is the one rule for a label naming macOS or Windows (parts
between `-`/`_`, any case: macos*, windows*, osx, darwin, mac, m1–m4, win,
win32, win64; a label naming linux never is). Provider's `ours` refuses on it
before reading `self-hosted`, which alone does not say Linux, and platform's
`runnerNode` refuses a launch on it.

Budget per installation per pass: 1 runner listing, 1 per hundred granted
repositories, 60 run listings, 1 per active run — ~750/h of the 5,000/h token
limit. A delivery's `queuedFor` reads queued runs only: 1 per hundred
repositories, 30, and 1 per queued run.

## A build waits its turn and is never refused for the others

Every build Job (image, index, artifact) is created suspended by `createBuildJob`, which
then runs `dispatchBuilds`; a suspended Job is the queue entry, so the line is the
apiserver's and survives every replica. `dispatchBuilds` resumes builds, not Jobs, under two
numbers an operator sets on admin.hanzo.ai's board, `platform_builds` (whole cluster, seed 48)
and `platform_builds_per_org` (seed 20): the org running the fewest goes next, within an org
an admin's build before a member's and then the oldest, and a build with one Job started takes
the rest at once (the index of a fan-out never waits). The reconcile tick dispatches too, which
is when a finished build frees its place. The only refusal is `errBuildQueueFull` (429): an org's
line holds ten times its concurrency.

A build row is `queued` until its first Job starts, then `building`; `GET /v1/build/{id}` says
`position` while it is queued. The 45-minute deadline runs from the first Job's `startTime`
(`buildOverdue`), so waiting is not running.

A door build keeps what it was asked (`Build.Request`, `Attempt`; retry.go). When its source fetch
fails for the forge's sake (`failed to fetch remote … error: 5xx`, a timeout, a dropped connection)
a single-platform build is launched again under its own Job name, up to three times after 30 s,
2 min and 5 min; any other failure, a fan-out and a build with no kept request fail at once. The
failed Job is deleted to free its name, and the next reconcile tick (`askAgain`) launches it.

## A runner is sized by what its workload ran and placed where there is room

There are no runner classes. Each launch reads the cluster (`capacity.go`, `readCluster`): Nodes
(allocatable, labels, taints, Ready, pressure conditions, cordon), every live pod's requests with its
RuntimeClass overhead, runner Jobs pinned but not yet bound, node usage from `metrics.k8s.io`, and the
runner namespace's ResourceQuotas and LimitRanges. A failed read refuses the launch, except metrics:
without them placement goes by requests alone and no history is recorded.

- **Size** (`size`). A workload is `<provider>/<repo>/<labels, sorted>` per architecture. With no
  history a runner asks 1.5 cores / 1.5Gi and may burst to 6 cores / 24Gi. With history it asks the
  p90 of its runs' mean CPU and peak memory, plus headroom. Its limit has a floor: 6 cores, and the
  larger of 24Gi and the largest memory peak in the window plus headroom — one key mixes heavy and
  light jobs, so neither the newest run nor a percentile sets it. Its CPU limit is the largest of the
  floor, 4x the request and the p90 of its CPU peaks plus headroom; its memory limit the larger of the
  floor and 2x the request. Limits are held to the LimitRange max and the node's allocatable, then to
  what each quota's limits have left (logged as `limit_clamped_by`); a limit that would fall below
  its floor or its request is refused, never shrunk. A request is held to the node's room and to half
  of each quota's requests. The microVM boots at its memory limit.
- **History** (`usage.go`). The leader samples runner pods' metrics every 15 s; when a pod is gone it
  writes one row to `platform_runner_usage` (org, pod, workload, arch, mean CPU, peak CPU, peak
  memory) and keeps the newest 200 per workload. A container terminated `OOMKilled` or with exit 137
  records its memory peak as its pod's memory limit (limits plus overhead). A runner takes any queued
  job its labels match, so a row is what a runner launched under that key ran.
- **Place** (`place`). A node qualifies when it is Ready, unpressured (no Memory/Disk/PID pressure,
  `hanzo.ai/disk` not `pressure`, not cordoned), carries the microVM label and the RuntimeClass
  selector, matches the arch and tolerates its NoSchedule/NoExecute taints. The pod plus overhead must
  fit in allocatable less the reservation less what is requested there; memory must also fit what is
  in use. The memory limits of the runners on or pinned to the node, plus this one's and the
  overhead, must fit in allocatable less the reservation less what non-runner pods hold (their
  requests, or the node's use less the runners' use when metrics say more): each microVM boots at
  its limit, so live evo and dgx hold three baseline runners apiece. The highest score wins: the smaller of CPU and memory share left (requested or used,
  whichever is more), plus 0.1 for the accelerator a `cuda`/`rocm`/`gpu` label asks for
  (`hanzo.ai/gpu=nvidia|amd`, or `nvidia.com/gpu` / `amd.com/gpu` allocatable), less 0.1 for one a
  plain job would leave idle and 0.1 for a PreferNoSchedule taint; a tie goes to the first name. The
  accelerator is a preference: the microVM is not handed the device, so a runner tolerates only
  `hanzo.ai/no-ci` and the RuntimeClass's taints, never a GPU taint. The pod is pinned by required
  node affinity on `metadata.name`.
- **Admit** (`admitRunner`). A launch is refused with `errTooManyRunners` (the queue retries) when no
  node has room, when a quota would overflow (overhead and unbound Jobs counted), when the forge's
  runners with this one would hold more than half of any quota's pods, requests or limits (across
  every architecture), or when one org's runners with this one would hold more than half of any
  quota's requests. An apiserver "exceeded quota" is the same refusal; so is no node of the job's
  architecture (`errNoNode`). Both are `cloud.ErrRunnerCapacity`, which the job op answers 429. The queue holds back only the refused (arch,
  accelerator) lane, logs why once per lane, and asks providers for `view.room` runners: the baseline
  count the nodes and the quotas' pods, requests and limits all hold.
- **Deploy priority.** `hanzo-deploy` goes only to the `admin` org's jobs whose labels say deploy;
  every other job is `hanzo-ci`, whatever its labels. A deploy runner is held to the quota that holds
  `hanzo-ci` whether or not its scope names `hanzo-deploy` (`quota.counts`).
- **Stranded runners.** Each queue pass deletes a runner whose pod has waited unbound on its pinned
  node for 5 minutes — the node gone, not Ready, under pressure, cordoned, tainted, or without room —
  so its job is placed again rather than holding the quota until the 3-hour deadline. The Secret goes
  first, then the Job, deleted with its UID as precondition. A failed delete is logged as an Error.

Knobs are platform switches on admin.hanzo.ai's board (`flagsplane`); a value out of range is its seed.

| switch | seed | range | what |
|---|---|---|---|
| `platform_runner_reserve` | 20 | 0-90 | percent of each node's allocatable runner requests leave to serving pods |
| `platform_runner_headroom` | 25 | 0-200 | percent added over a workload's p90 |
| `platform_runner_window` | 20 | 1-200 | newest runs a workload's size reads |

Ceilings are not knobs. hanzo-inc/universe `infra/k8s/priority/runner-quota.yaml` (the LimitRange and
ResourceQuota of the runner namespace) is the single policy source, read on every launch, never
assumed. `CLOUD_PLATFORM_MAX_CONCURRENT_RUNNERS` is gone; the quota's `pods` is the count.

The service account needs: `runtimeclasses` get, `nodes` and `pods` list in every namespace,
`metrics.k8s.io` `nodes` list and `pods` list, and in the runner namespace `jobs` list/create/delete, `secrets` create/delete (no update: a Secret
left under a runner's name is deleted and made again), and `resourcequotas` and `limitranges` list.
At start, `checkRunnerGrants` asks the apiserver for each and logs an Error naming every one it lacks
and what fails without it.
