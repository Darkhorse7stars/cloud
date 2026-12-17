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

### One build Job: rootless BuildKit, unconfined only inside kata-clh

`buildJobSpec` is the one build Job template and `createBuildJob` the one place a build Job
is created. A build Job applied by hand is a second template; fix the door instead.

The estate lane's buildkitd container runs `rootlessContext` (`sandbox_runtime.go`): uid 1000, not
privileged, `allowPrivilegeEscalation: true`, capabilities `drop [ALL]` + `add [SETUID,
SETGID]`, seccomp and AppArmor `Unconfined`, `BUILDKITD_FLAGS=--oci-worker-no-process-sandbox`.
Every other container (factory-identity, crane push, builder client, artifact, runner) keeps
`hardenedContainerSecurityContext`, and the pod-level profiles stay `RuntimeDefault`.

A customer's solve keeps `hardenedContainerSecurityContext` as well. Rootless BuildKit does
not start under it, so customer image builds fail until that lane has a builder that runs
confined.

Why each value:

- `newuidmap`/`newgidmap` in `moby/buildkit:*-rootless` carry file capabilities
  (`cap_setuid+ep`, `cap_setgid+ep`). The kernel refuses the exec (EPERM) when the bounding
  set lacks them, which `drop ALL` alone does, and no_new_privs strips them.
- rootlesskit unshares user and mount namespaces and mounts; the default seccomp and
  AppArmor profiles refuse that without CAP_SYS_ADMIN. Inside kata-clh today neither is
  enforced, so every `RuntimeDefault` in these pods is inert: the shim runs
  `disable_guest_seccomp=true` (`Seccomp: 0` in a confined companion, probed) until universe's
  `budget/kata-seccomp.toml` reaches dgx and van, and the guest has no AppArmor.
- Nothing else is added: a new user namespace starts with a full bounding set of its own.
- The process sandbox needs a fresh procfs, which the kernel refuses under a masked `/proc`.
  `procMount: Unmasked` needs `hostUsers: false`, and the kubelet refuses that on kata-clh:
  containerd 2.2.3-k3s1 advertises user namespaces for runc only (node `runtimeHandlers`:
  kata-clh `userNamespaces: false` on dgx and van; the probe pod got `RuntimeClass handler
  "kata-clh" does not support user namespaces`). The sandbox stays off until Kata does.
- With it off, a RUN step cannot read buildkitd or anything outside rootlesskit (EPERM on
  `/proc/<pid>/environ` and `/root`: caps it lacks, another user namespace). It shares PID
  namespace, user and caps with the solve's other RUN steps, so it can read their environ and
  `/proc/<pid>/root/run/secrets/*` and kill them. Only the fabric's own Dockerfiles run so.

Rootful buildkitd was the alternative. It needs `privileged` (a privileged Kata container is
handed the host's devices) or root with CAP_SYS_ADMIN. Rootless keeps uid 1000 and adds two
capabilities.

`microVMOnly` (at `createBuildJob` and the runner create) and universe's
`infra/k8s/zt/runtime-isolation-admission.yaml` (variable `microVM`) state one rule. The
cluster policy is the fence; `microVMOnly` is the early refusal with a readable reason. It
reads the spec as the API server does: JSON-encoded as the dynamic client sends it, decoded
case-sensitively into a `corev1.PodSpec`. A field carried as `[]map[string]any`, `[]string`
or `uint32` is checked like any other; a spec that does not decode is refused.

- On every class, never: privileged, hostPID/hostNetwork/hostIPC, hostPath, root (uid or gid
  0, `runAsNonRoot: false`), Localhost profiles, procMount other than Default, pod-level profiles other than
  `RuntimeDefault`, a container not dropping ALL or leaving `allowPrivilegeEscalation` unset,
  an added capability other than SETUID/SETGID.
- In `kata-clh` a container may also run Unconfined, escalate, and add SETUID/SETGID. Off
  it, a container keeps `hardenedContainerSecurityContext`. The rule names the class,
  because a policy cannot read a handler: a Kata handler that schedules only on
  `hanzo.ai.node-restriction.kubernetes.io/kvm-isolated`, a label kubelets cannot write.
  `kata-fc` selects `hanzo.ai/kata`, which a node can set on itself, so it relaxes nothing.
- Placement is the RuntimeClass's `scheduling`, which the API server merges into the pod,
  and universe's `kata-runtime-contract.yaml` pins it.

Build Jobs reach `hanzo-build` only through this door: universe's
`infra/k8s/zt/build-door.yaml` refuses Jobs, CronJobs, bare pods, exec and ephemeral
containers from anyone but `system:serviceaccount:hanzo:cloud`. A probe goes through the
door or into its own namespace.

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
carries no registration in its environment, which a job's steps can read. The daemon declares
before it asks for work; a declare that never left the pod ends it, and the script runs it again
as register is run (below), matching only the line the daemon ends on (`fail to invoke Declare`):
git-runner's own warning of a declare it tries again names the same failure, and a daemon that
declared, ran and died is not run again. Once every runner image is 9.1.2 the script's retry can
go. git-runner itself sends such a declare again from hanzoai/git-runner#1
on (typed: `*net.DNSError`, a dial `*net.OpError`); the runner image carries it once hanzoai/ci
`runner/Dockerfile` `GIT_RUNNER_REV` names that merge (`runner/VERSION` 9.1.2) and universe's
`RUNNER_IMAGE` pins that image. The queue asks each
owner's token once a pass. GitHub runners are unchanged: a just-in-time configuration is single-use.

Each Job's registration Secret is its own: named for the Job with a random part
(`registrationName`), created after it with the Job as owner, so the garbage collector deletes it
with the Job and a former Job's Secret of the same runner name is never read or touched. Both
containers run in `/data` (`workingDir`), whatever the image's WORKDIR. The register container's
resources go through the LimitRange as a runner's do (`registerShape`: its min raises both, its max
holds the limits, its ratio raises the requests). The register step (`registerScript`) sends a
register again only when it never left the pod (`unsent`): zip's transport failure, `zip: call
<op> at <host>: `, on `lookup ` (DNS), `error when dialing ` or `dial tcp` — six tries, 2 to 10 s
apart. Any answer the forge gave, and a reply that never came after the request was sent (`error
when reading response headers: read tcp ...`), fails at once: the forge may have registered it. The
register container gets the daemon's `RUNNER_FETCH_TIMEOUT`, so a slow answer is waited for rather
than given up on. The script prints the token nowhere. A 401 on
the token ask is `forge.ErrCredentialRejected` and drops the cached forge credential, as a 401 on
the queue read does; the pass stops there. The forge answers the
owner's latest active token; it has no call that retires one, so the token is not rotated per
runner. The token is asked by platform (queue pass, forge webhook), never from the pod: a refusal
is one Error line naming the route and status, and no Job is made.

Next step, not built: cloud registers the runner itself and hands the pod only the single-use
`.runner` credential, and the forge gains a route that resets an owner's token. Until then the
owner token reaches the register init container's environment and is never rotated.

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

Every build Job carries `activeDeadlineSeconds` (artifact Jobs the paid tier's,
`buildDeadlineForTier(tierPaid)`). When the reconciler gives a build up, `releaseOverdue` deletes
each unfinished Job nothing else will end: one whose pod never reached a node, and a running one
with no deadline or past its own. A running Job inside its deadline is the Job controller's to end.

A door build keeps what it was asked (`Build.Request`, `Attempt`; retry.go). When its source fetch
fails for the forge's sake (`failed to fetch remote … error: 5xx`, a timeout, a dropped connection)
a single-platform build is launched again under its own Job name, up to three times after 30 s,
2 min and 5 min; any other failure, a fan-out and a build with no kept request fail at once. The
failed Job is deleted to free its name, and the next reconcile tick (`askAgain`) launches it.

## A runner is sized by what its workload ran and placed where there is room

There are no runner classes. Each launch reads the cluster (`capacity.go`, `readCluster`): Nodes
(allocatable, labels, taints, Ready, pressure conditions, cordon), every live pod's requests with its
RuntimeClass overhead, runner Jobs pinned but not yet bound, node usage from `metrics.k8s.io`, and the
runner namespace's ResourceQuotas and LimitRanges. One list of every pod gives both what each node
holds and which runner Jobs have a pod, so a runner bound while the cluster is read is charged once,
by its pod or by its Job's pin. A failed read refuses the launch, except metrics:
without them placement goes by requests alone and no history is recorded.

Launches are admitted one at a time (`admitting`): read, place, and create the Job and Secret under
one process lock, and only on the process holding the queue's lease (`queueLease`,
`platform:queue`) — taken every time, since any number of processes may run whatever the
deployment declares — with the pass's context ending when the lease does. The lease is fenced
(`coord.Fence`): it never runs on the object store's silence, so while the store fails no process
admits, even where `CLOUD_REPLICAS`/`CLOUD_PEERS` under-declare the writers. Another process
refuses with `errElsewhere` (an `errTooManyRunners`) and marks the org waiting; the holder asks
the lease again (`Hold`) right before it creates the Job, so a process that stalled since it read
the cluster creates nothing after a takeover. The job stays
queued, and the holder's queue loop starts it — a forge job within a tick, a GitHub job at the next
reconcile (5 minutes). A launch whose context ends after its Job is made deletes the Job on a
context of its own (`cleanupTimeout`).

- **Size** (`size`). A workload is a pool, `<provider>/<owner>/<labels, sorted>` per architecture:
  a runner registers under its job's owner (forge owner, GitHub org) with its job's labels, and
  takes that owner's oldest queued job its labels cover, from any repository. CPU: with no
  history a runner asks 1.5 cores and may burst to 6; with history it asks the p90 of its runs' mean
  CPU plus headroom, and its CPU limit is the largest of 6 cores, 4x the request and the p90 of its
  CPU peaks plus headroom. Memory is one figure, request = limit (Guaranteed for memory): the
  microVM boots at its limit and keeps what its guest touched, so the scheduler, the quota and
  placement all charge the pod's whole `memory.max` (limit + RuntimeClass overhead). With no history
  it is `baselineMem`, 16Gi (the heaviest runner measured, cloud's gate at 12144Mi, plus 25%); with
  history the largest memory peak in the window plus headroom, never below `floorMem`, 8Gi (every
  other runner's whole sandbox measured at most 5.5Gi of host memory) — one key mixes heavy and
  light jobs, so neither the newest run nor a percentile sets it, and never below that peak with half
  the headroom (above it at none). Memory is held to the LimitRange min/max and to what the node's
  room leaves beside its other pods (which no runner finishing frees), so a workload whose headroom
  does not fit is sized toward its peak, but never below the peak with half its headroom: a node
  that cannot give that refuses the runner, so one killed for memory — at its limit, or by its
  guest at a sampled peak just under it — is next sized past it or not at all; the CPU limit to the LimitRange max and the node's
  allocatable, then to what each quota's limits have left (logged as `limit_clamped_by`). A limit
  that would fall below its floor — any memory, or CPU below its floor or request — is refused,
  never shrunk. Under a LimitRange `maxLimitRequestRatio` the CPU request is raised to what the
  floor needs, never the limit lowered. A request is held to the node's room and to half of each
  quota's requests.
- **History** (`usage.go`). The leader samples runner pods' metrics every 15 s, each reading held to
  the pod's limits; when a pod ends it writes one row to `platform_runner_usage` (org, pod, workload,
  arch, mean CPU, peak CPU, peak memory) and keeps the newest 200 per workload. A container the
  kubelet terminated `OOMKilled` records its memory peak as its containers' memory limit (not the
  RuntimeClass overhead), also when it was killed before its first reading. Exit 137 alone is not read as memory:
  preemption and the deadline send it too. A microVM's guest kernel can kill for memory before the
  pod's cgroup limit and the kubelet then reports exit 137, so such a run is recorded at its sampled
  peak; that is not read from the exit code, and the half headroom kept above every peak sizes the
  next runner past the limit it died at (or refuses it). A replica that takes the lease records no run that started before
  it did, unless the run is `OOMKilled`. A run sizes its workload for `historyAge`, 7 days: an older
  peak, an OOM's too, no longer governs, so a workload no node could size above its peak runs again.
- **Place** (`place`). A node qualifies when it is Ready, unpressured (no Memory/Disk/PID pressure,
  `hanzo.ai/disk` not `pressure`, not cordoned), carries the microVM label and the RuntimeClass
  selector, matches the arch and tolerates its NoSchedule/NoExecute taints. The pod plus overhead must
  fit in allocatable less the reservation less what is requested there; memory must also fit what is
  in use. The memory limits of the microVMs on the node — runners bound or pinned, and every other
  pod whose RuntimeClass has a Kata handler (`kata-clh`, a sandbox's `kata-fc`), a build's too — plus
  this one's and the overhead, must fit in allocatable less the reservation less what other pods
  hold: each pod that is no microVM at its request or its own use (`metrics.k8s.io` pod metrics in
  every namespace, which universe's ClusterRole `cloud` grants), whichever is more, and no less than
  the node's use less every microVM's `memory.max` — a microVM's pod metrics read only its guest's
  container, not the sandbox it holds on the host: each microVM boots at its limit. On the live LAN
  van's other pods request 18.00Gi and use 1.29Gi more, so van gives one runner at most 18899Mi at a
  time (80% of 54.68Gi, less 19.29Gi, less the 6Gi overhead), and an amd64 workload whose peak is
  above 16799Mi (18899Mi with half its headroom) is `errOutgrown` there; the `PlatformRunnerReserve`
  setting moves that line (15: 21699Mi, 10: 24499Mi, 5: 27298Mi). A runner pod is matched to its Job by controller uid, never name. The highest score wins: the smaller of CPU and memory share left (requested or used,
  whichever is more), plus 0.1 for the accelerator a `cuda`/`rocm`/`gpu` label asks for
  (`hanzo.ai/gpu=nvidia|amd`, or `nvidia.com/gpu` / `amd.com/gpu` allocatable), less 0.1 for one a
  plain job would leave idle and 0.1 for a PreferNoSchedule taint; a tie goes to the first name. The
  accelerator is a preference: the microVM is not handed the device, so a runner tolerates only
  `hanzo.ai/no-ci` and the RuntimeClass's taints, never a GPU taint. The pod is pinned by required
  node affinity on `metadata.name`.
- **Admit** (`admitRunner`). A launch is refused with `errTooManyRunners` (the queue retries) when no
  node has room, when a quota would overflow (overhead and unbound Jobs counted), when the forge's
  runners with this one would hold more than half of any quota's pods, requests or limits (across
  every architecture) while a runner of another provider holds that quota or waits for room on
  this runner's architecture or any (`state.rivals`, a second `demand` keyed by provider: a GitHub
  launch refused for room — never for its org's share or the lease — waits on `waitsOn`'s
  architecture, `contends`, KV set `platform:rivals`; a wait ends only by age, since a runner of
  the provider admitted says nothing of its other jobs and holds the quota itself while it runs, and
  each admission marks the wait again on any architecture, so a burst served one job at a time
  never outlives its one refusal; a full pass, and a pass whose forge runners took the room before GitHub's queue was asked, stop
  the waits' age and mark them again, `ledger.renew`, so a wait outlives the lease moving; full
  passes renew the orgs' waits the same way; with no other provider the forge takes what the quota
  and the nodes hold. Two gaps stand: the forge's queue is asked before GitHub's, as on main, so
  while the forge's oldest pool is amd64 it takes van's room first and GitHub's amd64 jobs wait
  behind it (asking GitHub first while a GitHub wait lives, or halving the waited architecture's
  node room, would close it); and where a lane's node room is less than the forge's half (van),
  the forge fills it without reaching its half, GitHub is not asked, and its wait, renewed each
  such pass, stays alive for as long as that lasts), or when one org's runners with this one would hold more than half of any
  quota's pods, requests or limits, or of the memory the nodes have for microVMs (`vmRoom`), or
  when deploy runners with this one would hold more than half of any quota. Fairness between orgs
  is a contention rule, not a cap: the org half applies only while another org holds a runner or
  waits for room on nodes of this runner's architecture (`demand`: a launch in flight, a refusal
  not served since, a forge job held behind its lane or pool), and only to an org that holds a runner, so
  an org alone takes what the quota and the nodes hold and an org's first runner is never refused
  by its share (`quota.half` likewise never refuses a group's first: forge, deploy, org). A wait
  is per architecture: one refused only for its nodes' room (`errLane`) or by a replica without
  the lease (`errElsewhere`) waits on its job's; one a quota or a share refused waits on every one,
  since a quota is every lane's. A wait ages only while the cluster has room: its age is the time
  since it was seen less the time the cluster was full since, each full pass (`drain`'s `free <=
  0`, `stall`) counting until the next is due; it lapses at 10 minutes of age, and ends when its
  org's runner is admitted on that architecture (`serves`, which also ends its any-architecture
  wait, and marks both served in the KV, set `platform:served`, 20-minute TTL, so the next lease
  holder ends them too). A mark no later than a wait's end, plus the KV's 5 s clock skew for a
  serve, is not heard again; a serve heard again ends nothing seen since. Every process marks its waits in
  the KV (`coord.Mark`, set `platform:waiting`, `<arch>/<org>`, 10-minute TTL, signed with its
  own key over the set's name, so a mark is no live-set member); the lease holder
  adds them to its own on every pass and admission (`heard`), so a refusal on any replica is demand
  on the one that admits. With the KV down each process sees only its own. A deploy runner holds no
  org's share and is no org's demand. An apiserver "exceeded quota" is the same refusal; so is no node of the job's
  architecture (`errNoNode`). A workload whose peak is at or above the most memory every node of its
  kind gives one runner beside its other pods (`van: no room above its largest peak: 21248Mi needed,
  18899Mi at most`) is `errOutgrown`: no runner finishing admits it, so it holds no lane, its job
  stays queued, and the queue says why once an hour per job with what an operator can change. All
  three are `cloud.ErrRunnerCapacity`, which the job op answers 429. A forge job whose runner Job is
  made and not finished is not asked again while it registers, so its own runner holds no lane. The
  queue holds back the refused pool (`workload`: owner and labels, whose jobs are sized alike) for a
  room, quota or forge-half refusal, so a heavy job at the head of a lane holds back only its own
  pool and a smaller job behind it still takes the room — for `patience` (3) passes in a row; from
  then the job holds its lane as long as it is refused, so the room it needs gathers as the lane's
  runners finish, and at `starved` (20) passes it is warned of once an hour; the refused (arch,
  accelerator) lane for a refusal no size changes (`errNoNode`, `errElsewhere`); and only the refused share in that lane —
  that org's jobs, or the deploy runners' — for an org-half or deploy-half refusal (`errShare`), so
  another org's job in the lane still takes the room and the org's job in another lane is still
  asked. A pass reads the cluster once for its launches and again only after a Job is made
  (`readView`, `state.made`): a refusal changes nothing; a pod a build or deploy places within the
  pass can strand a runner placed on that read, which `reapStranded` deletes to place again. After
  a lane hold gathers room, the forge may hand the runner an older job of the same owner its labels
  cover (its pool's, or a job asking no labels), so the held job's count restarts: the wait is
  bounded by the forge's oldest-first order, not starved. It logs
  why once per refusal, each node's reason and each quota's with what was asked and what is free
  (`van: no room for memory: 14Gi asked, 5885Mi free`), and asks providers for `view.room`
  runners: how many of the least size (1.5 cores, `floorMem`) the nodes and the quotas' pods,
  requests and limits all hold. A pass with room for none reads no queue and logs `runner queue: no
  room for a runner; queued jobs wait` with the same reasons.
- **Deploy priority.** `hanzo-deploy` goes only to the `admin` org's jobs whose labels say deploy;
  every other job is `hanzo-ci`, whatever its labels. A deploy runner is held to the quota that holds
  `hanzo-ci` whether or not its scope names `hanzo-deploy` (`quota.counts`).
- **Stranded runners.** Each queue pass deletes a runner whose pod has waited unbound on its pinned
  node for 5 minutes — the node gone, not Ready, under pressure, cordoned, tainted, or without room —
  or unbound and pinned to no node (a runner made without admission), or whose Job has had no pod, or whose pod waits in `CreateContainerConfigError` (its Secret gone),
  for 5 minutes — counted from the later of the Job, the pod and the kubelet taking the pod
  (`status.startTime`), since the error starts no sooner — so its job is placed again rather than holding the quota until the 3-hour
  deadline. A Job whose pod ran and ended (its status a moment behind) had a pod: runner pods are
  read in every phase for this. Only the Job is deleted, with its UID as precondition; its Secret goes
  with it. A failed delete is logged as an Error, and the Job keeps its Secret. A spent forge runner
  (`reclaimSpentRunner`) is deleted the same way, by the UID read finished.
- **A runner Job is never judged by its job.** An ephemeral runner takes whichever queued job its
  labels cover, so the job a runner is named for says nothing of what it runs. Platform deletes a
  runner Job only once it has finished (`reclaimSpentRunner`, read again before the delete) or when
  its pod never started (stranded). A running runner is left to finish and exit, even when the
  reconcile names it in `Reclaim` (`TestARunnerIsReapedOnlyWhenItEndedOrNeverStarted`). Every runner
  Job is made by `launch` under admission, and a Job whose pod does not exist yet is charged to the
  quota, so no delivery makes a Job whose pod the quota would refuse
  (`TestGitHubDeliveriesMakeNoJobPastTheQuota`).
- **Forge queue order** (`fairOrder`). One pool at a time: each pool's oldest job, then each one's
  next. The forge decides which of a pool's jobs a runner takes, so the order shares runners between
  pools, not repositories.

Knobs are platform switches on admin.hanzo.ai's board (`flagsplane`); a value out of range is its seed.

| switch | seed | range | what |
|---|---|---|---|
| `platform_runner_reserve` | 20 | 0-90 | percent of each node's allocatable runner requests leave to serving pods |
| `platform_runner_headroom` | 25 | 0-200 | percent added over a workload's p90 |
| `platform_runner_window` | 20 | 1-200 | newest runs a workload's size reads |

Ceilings are not knobs. hanzo-inc/universe `infra/k8s/priority/runner-quota.yaml` (the LimitRange and
ResourceQuota of the runner namespace) is the single policy source, read on every launch, never
assumed. `CLOUD_PLATFORM_MAX_CONCURRENT_RUNNERS` is gone; the quota's `pods` is the count. universe's
`deploy/k3s-cloud/cloud-k3s.yaml` still sets it to 4, and `runner-quota.yaml` says the two must agree;
this code never reads it, and they do not agree: the declared quota (5 pods, 18 cores of limits)
holds two regular runners (8Gi asked, 7 cores of limits each with the overhead), and limits.cpu,
not pods, is what binds. A
runner namespace no quota holds runners in is warned once at start (`checkRunnerGrants`): only the
nodes bound them then.

The service account needs: `runtimeclasses` get, `nodes` and `pods` list in every namespace,
`metrics.k8s.io` `nodes` list and `pods` list, and in the runner namespace `jobs` list/get/create/delete,
`secrets` create (no update or delete: each Job has its own, which goes with it), and
`resourcequotas` and `limitranges` list.
At start, `checkRunnerGrants` asks the apiserver for each and logs an Error naming every one it lacks
and what fails without it.
