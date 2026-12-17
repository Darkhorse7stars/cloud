# LLM.md — forge

The deployment's client for its Factory (the forge). Cross-cutting rules stay in the root LLM.md.

## Identity: Hanzo IAM, and nothing else

The forge credential is this deployment's own IAM identity. `Source.Client` (`source.go`, `iam_source.go`):

1. Asks the forge `GET /v1/identity-authority` anonymously, before any token exists (`authority.go` `Discover`), and requires `{"authority":"hanzo-iam","issuer":…,"audience":…}` with the issuer trusted against `HANZO_IAM_ISSUER`. `audience` is the forge's ROOT_URL origin, the one `aud` it accepts on an application token; cloud dials `https://factory.hanzo.ai` while the forge's ROOT_URL is `https://git.hanzo.ai`, so the dialed origin is never assumed. The audience must be an origin (https, loopback http) on the dialed host or a host under its parent domain; empty, malformed or foreign is an error. A forge that answers without the field (one predating it) is the only case the dialed origin is used, and a warning says so; which audience was used is logged once per change. 401/403 means discovery is not public (strict sign-in) and is an error; so is any other non-200, another authority or another issuer. Nothing is minted for a forge that fails here.
2. Exchanges the pod's projected ServiceAccount assertion (`HANZO_SA_TOKEN`) at IAM (`HANZO_IAM_URL`, RFC 7523 `jwt-bearer`) asking `scope=forge.Scope`, `write:admin write:repository write:organization write:issue read:user`, with `resource=` that audience (RFC 8707), which IAM writes as the token's `aud`. A process with no assertion is `ErrNoIdentity` before the forge is dialed.
   `secret.WorkloadToken` refuses a token IAM did not grant every scope asked (`secret.ErrScope`): IAM strips a scope its application does not declare, and a token left with no forge scope is read by the forge as unscoped.
3. Holds the client for `min(5m, expiry − 30s)`; `Invalidate` drops it after a 401.

There is no stored forge token, no KMS read of a credential, no environment token, no auth mode, no fallback when the forge does not answer as IAM, and no `/v1/user` probe. KMS is read for the host key pin (`HostKeyRef`) alone, non-fatally. No projected assertion is `ErrNoIdentity` (a local or dev Cloud): the runner queue (`apps/platform`) and the visibility audit (`apps/projects`) say so once at info.

Every request presents `Authorization: Bearer <jwt>`, git transport the same JWT as the Basic password. A refusal is the forge's 403/404 on the call itself.

## What the forge makes of the token

The token is an application token: `type: application`, `sub: admin/hanzo-cloud` (the application's id), `owner: hanzo` (its organization, the `IAM_WORKLOADS` org of `hanzo:cloud`), `scope` as asked and declared, `aud` the forge. The forge resolves it to the bot account linked to that subject and makes it a site administrator iff the token's scope holds `write:admin` and its `aud` is the forge's origin; `read:admin` is read-only and never Sudo, and there is no owner condition. That is what `Client.As` (Sudo), the runner queue's `/admin/actions/*` and member provisioning's `/admin/users` need, so `forge.Scope` carries `write:admin`. Any other token, a build's included, is held to its scope and its bot's team grants.

## What IAM must declare (universe, not here; no IAM code change)

`charts/app/values/hanzo/iam-provision.yaml`, application `cloud` (`hanzo-cloud`, org `hanzo`; `IAM_WORKLOADS` unchanged) declares `scopes: [openid, profile, email, offline_access, write:admin, write:repository, write:organization, write:issue, read:user]`; the OIDC four are what its browser and device sign-ins ask (a declared list is the application's ceiling for every grant). Undeclared, IAM strips the forge scopes and this client refuses the token, so the declaration ships before this client (hanzo-inc/universe#505). The build reader's application, `hanzo-forge-reader` (`hanzo-build:forge-reader` → `hanzo`), declares `[read:repository, read:package]` (below).

IAM answers a machine grant that asks no scope with the application's whole declared list (RFC 6749 §3.3), so once `hanzo-cloud` declares `write:admin` a scope-less mint of it is a forge administrator. Every client_credentials mint in this module is `iam.ClientCredentials` (`sdk/iam/url.go`), which asks `iam.MachineScope` (`openid`): `iam.Machine()` (zero-trust controller, share, network, delegation actor) and the AI M2M client (`sdk/infer`). `TestEveryClientCredentialsMintIsClientCredentials` holds the one construction; only `forge/` mints the forge scopes.

## Follow-up: the person's own token instead of Sudo

Every user-facing call today acts as the person through Sudo, with the site-administrator token, and finds the person's forge login by their verified email (`login.go` `Caller`). The IAM-native shape: cloud forwards the person's own IAM token, exchanged (RFC 8693) for one whose `aud` is the forge, and the forge answers as the account linked to that subject. Then `write:admin` is needed only for the runner queue, and `member.go` (`Provision`, `Enroll`, `Account`: accounts made through `/admin/users` with a `login_name` binding and a throwaway password) and `login.go` are deleted; accounts are IAM's, linked by the forge on first sign-in. Callers to move: `apps/git/link.go`, `apps/git/workspace.go`, `apps/task/source.go`, and every `Client.As`.

## Team grants (follow-up)

A bot without `write:admin`, the build reader above all, reaches an organization only by a team grant. An organization this client creates (`repo.go` `EnsureOrg`, `EnsurePrivateOrg`, `CreateOrg`) has this client's bot as its owner, the forge's rule for a creator; the other platform bots are granted at that same moment: after the read-back, a read team (`member.go` `teamNamed`) and the reader bot as its member. That is two calls plus knowing the reader bot's login, which the forge derives from its subject (`<appName>`, or a suffixed name when taken); a grant keyed on the IAM subject would remove the name lookup. Not done here.

## Builds (`apps/platform`)

A build whose solve is handed a forge credential (an estate build, `solveSecrets`; the artifact lane's prepare step) carries a `factory-identity` init container running `cloud secret token --out /run/hanzo/factory/token --scope "read:repository read:package" --resource <audience>` (`factory_identity.go` `buildScope`, `tokenCommand`), so the solve holds a short-lived JWT for the forge that may clone and read packages and nothing else, and never an admin scope (`TestTheBuildDoorScopeIsReadOnlyAndNeverAdmin`). The solve declares it as `GIT_AUTH_TOKEN` and `REGISTRY_TOKEN` from the tmpfs file; no Secret holds a forge credential, and there is no other lane. `<audience>` is the forge's own answer from the same `forge.Discover`, asked at each launch (`bindForge`, held 5m, kept through a blip): a forge that has never named one refuses the launch before any Job exists, and `cloud secret token` refuses an empty `--resource`, so no build token is minted unbound. `bindForge` also refuses a `CLOUD_FACTORY_TOKEN_IMAGE` not pinned by digest. The index build, which executes nothing, carries no identity.

It needs, in universe: the ServiceAccount `forge-reader` in `hanzo-build` (`CLOUD_FACTORY_BUILD_SA`), mapped in `IAM_WORKLOADS` to `hanzo`; the application `hanzo-forge-reader` with grants `client_credentials` and `urn:ietf:params:oauth:grant-type:jwt-bearer` and `scopes: [read:repository, read:package]`; `CLOUD_FACTORY_TOKEN_IMAGE` pinned by digest to a `cmd/mint` index that knows `--scope` and `--resource` (`forge-token:5` predates both: re-pin it to a mint built from this change in the same rollout as the cloud carrying it); and, on the forge, a read team grant to its bot in each organization it clones from. No forge-side role is asked for: a 401/403 from the forge is the answer.

## Tests

`sdk/forgetest` stands a forge and its IAM up on one loopback server and plays the forge's audience gate: `/v1/identity-authority` answers anonymously (a credential there is a 400) with the issuer and an audience, IAM mints `forgetest.Token` only for a grant whose `resource` is that audience and `forgetest.Misaddressed` otherwise, and a request carrying `Misaddressed` is refused 401; every other request reaches the test's handler. `Serve` advertises the server's own URL; `ServeAs` advertises another origin, as the forge behind `factory.hanzo.ai` names `git.hanzo.ai`. Tests point `CLOUD_FACTORY_HOST` (or a `Source.Host`) at it and assert `forgetest.Bearer`. `apps/platform`'s `TestMain` runs with the audience held and the mint image pinned; `forgetAudience` is an unbound door.
