# LLM.md — forge

The deployment's client for its Factory (the forge). Cross-cutting rules stay in the root LLM.md.

## Identity: Hanzo IAM, and nothing else

The forge credential is this deployment's own IAM identity. `Source.Client` (`source.go`, `iam_source.go`):

1. Asks the forge `GET /v1/identity-authority` anonymously, before any token exists (`authority.go` `Discover`), and requires `{"authority":"hanzo-iam","issuer":…,"audience":…}` with the issuer trusted against `HANZO_IAM_ISSUER`. `audience` is the forge's ROOT_URL origin, the one `aud` it accepts on an application token; cloud dials `https://factory.hanzo.ai` while the forge's ROOT_URL is `https://git.hanzo.ai`, so the dialed origin is never assumed. The audience must be an origin (https, loopback http). It is taken when it is the dialed origin, or when it attests to itself: the same anonymous question asked at the audience answers the same authority, issuer and audience. Empty, malformed, or an origin that does not answer for itself is an error, so a forge cannot point a token at a host that does not say it is that forge. A forge that answers without the field (one predating it) is the only case the dialed origin is used, and a warning says so; which audience was used is logged once per change. 401/403 means discovery is not public (strict sign-in) and is an error; so is any other non-200, another authority or another issuer. Nothing is minted for a forge that fails here.
2. Exchanges the pod's projected ServiceAccount assertion (`HANZO_SA_TOKEN`) at IAM (`HANZO_IAM_URL`, RFC 7523 `jwt-bearer`) asking `scope=forge.Scope`, `write:admin write:repository write:organization write:issue read:user`, with `resource=` that audience (RFC 8707), which IAM writes as the token's `aud`. A process with no assertion is `ErrNoIdentity` before the forge is dialed.
   `secret.WorkloadToken` refuses a token IAM did not grant every scope asked (`secret.ErrScope`): IAM strips a scope its application does not declare, and a token left with no forge scope is read by the forge as unscoped.
3. Holds the client for `min(5m, expiry − 30s)`; `Invalidate` drops it after a 401.

There is no stored forge token, no KMS read of a credential, no environment token, no auth mode, no fallback when the forge does not answer as IAM, and no `/v1/user` probe. KMS is read for the host key pin (`HostKeyRef`) alone, non-fatally. No projected assertion is `ErrNoIdentity` (a local or dev Cloud): the runner queue (`apps/platform`) and the visibility audit (`apps/projects`) say so once at info.

Every request presents `Authorization: Bearer <jwt>`, git transport the same JWT as the Basic password. A refusal is the forge's 403/404 on the call itself.

## What the forge makes of the token

The token is an application token: `type: application`, `sub: admin/hanzo-cloud` (the application's id), `owner: hanzo` (its organization, the `IAM_WORKLOADS` org of `hanzo:cloud`), `scope` as asked and declared, `aud` the forge. The forge resolves it to the bot account linked to that subject and makes it a site administrator iff the token's scope holds `write:admin` and its `aud` is the forge's origin; `read:admin` is read-only and never Sudo, and there is no owner condition. That is what `Client.As` (Sudo), the runner queue's `/admin/actions/*` and member provisioning's `/admin/users` need, so `forge.Scope` carries `write:admin`. Any other token, a build's included, is held to its scope and its bot's team grants.

## What IAM must declare (universe, not here; no IAM code change)

`charts/app/values/hanzo/iam-provision.yaml`, application `cloud` (`hanzo-cloud`, org `hanzo`; `IAM_WORKLOADS` unchanged) declares `scopes: [openid, profile, email, offline_access, write:admin, write:repository, write:organization, write:issue, read:user]`; the OIDC four are what its browser and device sign-ins ask (a declared list is the application's ceiling for every grant). Undeclared, IAM strips the forge scopes and this client refuses the token, so the declaration ships before this client (hanzo-inc/universe#505). The build reader's application, `hanzo-forge-reader` (`hanzo-build:forge-reader` → `hanzo`), declares `[read:repository, read:package]` (below).

IAM answers a machine grant that asks no scope with the application's whole declared list (RFC 6749 §3.3), so once `hanzo-cloud` declares `write:admin` a scope-less mint of it is a forge administrator. Every client_credentials mint at IAM in this module is `iam.ClientCredentials` (`sdk/iam/url.go`), which asks `iam.MachineScope` (`openid`): `iam.Machine()` (zero-trust controller, share, network, delegation actor), the AI M2M client (`sdk/infer`), the KMS login broker (`apps/kms/login.go`) and `anchorctl`. Every workload (`jwt-bearer`) mint is `package secret`, which refuses to ask no scope: `secret.Boot` and `cloud secret fetch` ask `openid`, the forge client `forge.Scope`, a build `buildScope`. `TestEveryMachineMintIsTheOneConstruction` (`sdk/iam`) refuses a hand-built `client_credentials` form or `jwt-bearer` grant anywhere else; the two `client_credentials` forms to other providers (Microsoft, PayPal) are named in it. Only `forge/` and a build mint the forge scopes.

## A forge token is the forge's alone

IAM writes a `resource` as the token's only `aud`. The cloud boundary (`sdk/auth_identity.go` `addressedHere`) refuses a token addressed to a resource other than an API host this binary answers as (`https://api.<brand apex>`, or `CLOUD_DOMAIN`): a forge or build token replayed at `api.hanzo.ai` is no session there. A token addressed to a client by id, which every first-party app presents, is accepted as before.

## Follow-up: the person's own token instead of Sudo

Every user-facing call today acts as the person through Sudo, with the site-administrator token, and finds the person's forge login by their verified email (`login.go` `Caller`). The IAM-native shape: cloud forwards the person's own IAM token, exchanged (RFC 8693) for one whose `aud` is the forge, and the forge answers as the account linked to that subject. Then `write:admin` is needed only for the runner queue, and `member.go` (`Provision`, `Enroll`, `Account`: accounts made through `/admin/users` with a `login_name` binding and a throwaway password) and `login.go` are deleted; accounts are IAM's, linked by the forge on first sign-in. Callers to move: `apps/git/link.go`, `apps/git/workspace.go`, `apps/task/source.go`, and every `Client.As`.

## Team grants (follow-up)

A bot without `write:admin`, the build reader above all, reaches an organization only by a team grant. An organization this client creates (`repo.go` `EnsureOrg`, `EnsurePrivateOrg`, `CreateOrg`) has this client's bot as its owner, the forge's rule for a creator; the other platform bots are granted at that same moment: after the read-back, a read team (`member.go` `teamNamed`) and the reader bot as its member. That is two calls plus knowing the reader bot's login, which the forge derives from its subject (`<appName>`, or a suffixed name when taken); a grant keyed on the IAM subject would remove the name lookup. Not done here.

## Builds (`apps/platform`)

Only an estate build (`laneOf`: staff of an org in `forge.Owner`) is handed a forge credential: an image build whose solve reads the forge (`solveSecrets`), and an artifact build's prepare step. A customer's artifact build clones and downloads anonymously; its Job carries no identity, no token and no module routes, so nothing it runs or prints names a forge repository or tag (`TestACustomerArtifactBuildIsHandedNoForgeIdentity`).

An estate build carries a `factory-identity` init container running this deployment's own image, `/cloud secret token --out /run/hanzo/factory/token --scope "read:repository read:package" --resource <audience>` (`factory_identity.go` `buildScope`, `tokenCommand`), so the solve holds a short-lived JWT for the forge that may clone and read packages and nothing else, and never an admin scope (`TestTheBuildDoorScopeIsReadOnlyAndNeverAdmin`). The image is the pod's own, read from its status as the digest the kubelet pulled (`ownImage`): the mint and the server that renders its flags are one commit by construction, and there is no mint image to pin. The solve declares the token as `GIT_AUTH_TOKEN` and `REGISTRY_TOKEN` from the tmpfs file; the artifact prepare step hands it to git for the forge's two origins only (`artifact_forge.sh`: `FORGE_URL` where it is reached, `FORGE_AUDIENCE` its ROOT_URL), never for the repository's host, so a clone from github.com carries nothing. No Secret holds a forge credential, and there is no other lane.

`<audience>` is the forge's own answer from the same `forge.Discover` (`bindForge`). It is asked at most once at a time; a launch arriving meanwhile waits for that answer or uses a held one inside its interval (5m). A failed ask is not repeated for a wait that doubles from 5s to 5m, and the last answer serves one more interval at most; then the launch is refused before any Job exists. `cloud secret token` refuses an empty `--resource`, so no build token is minted unbound. The index build, which executes nothing, carries no identity.

It needs, in universe: the ServiceAccount `forge-reader` in `hanzo-build` (`CLOUD_FACTORY_BUILD_SA`), mapped in `IAM_WORKLOADS` to `hanzo` (on the LAN that mapping lives in the `cloud-env-*` Secrets, outside git); the application `hanzo-forge-reader` with grants `client_credentials` and `urn:ietf:params:oauth:grant-type:jwt-bearer` and `scopes: [read:repository, read:package]`; the build namespace's pull secret `ghcr-secret` able to pull the image cloud runs; the cloud pod allowed to `get` its own pod; and, on the forge, a read team grant to its bot in each organization it clones from. No forge-side role is asked for: a 401/403 from the forge is the answer.

## Rollout order (fail-closed)

1. LAN IAM holds the declared scopes: a provisioner that parses `scopes:` applies `iam-provision.yaml` (hanzo-inc/universe#505). Probe: a `hanzo-cloud` mint asking `forge.Scope` and a `hanzo-forge-reader` mint asking `buildScope` each come back with every scope.
2. `ghcr-secret` in `hanzo-build` pulls the cloud image; `git.hanzo.ai` answers `GET /v1/identity-authority` anonymously with the forge's document (it answers 403 today).
3. hanzo-inc/cloud bumps to an OSS version carrying this change. The mint is the same image.
4. The forge's strict audience check (hanzo-inc/git#45).

Out of order: 3 before 1, IAM strips the undeclared forge scopes, `secret.WorkloadToken` refuses (`ErrScope`), and the forge client and every estate build stop. 4 before 3, the running cloud mints for its client or the dialed origin and the forge answers 401 to the client and every build. 4 before 2, the forge names `https://git.hanzo.ai`, which does not attest to itself, and cloud refuses every forge mint. 3 before the pull secret, the `factory-identity` init is `ImagePullBackOff` and estate builds wait. While 4 rolls, pods of both forge versions answer, and a 401 is followed by a fresh mint (`Invalidate`).

## Tests

`sdk/forgetest` stands a forge and its IAM up on one loopback server and plays the forge's audience gate: `/v1/identity-authority` answers anonymously (a credential there is a 400) with the issuer and an audience, IAM mints `forgetest.Token` only for a grant whose `resource` is that audience and `forgetest.Misaddressed` otherwise, and a request carrying `Misaddressed` is refused 401; every other request reaches the test's handler. `Serve` advertises the server's own URL; `Aliased` advertises the same server as `localhost`, which attests to itself, as the forge reached at `factory.hanzo.ai` names `git.hanzo.ai`. Tests point `CLOUD_FACTORY_HOST` (or a `Source.Host`) at it and assert `forgetest.Bearer`. `apps/platform`'s `TestMain` runs with the door bound (`door`: a mint image by digest and the forge's answer); `forgetAudience` is an unbound door, `keepDoor` restores it.
