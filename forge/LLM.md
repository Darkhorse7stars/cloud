# LLM.md — forge

The deployment's client for its Factory (the forge). Cross-cutting rules stay in the root LLM.md.

## Identity: Hanzo IAM, and nothing else

The forge credential is this deployment's own IAM identity. `Source.Client` (`source.go`, `iam_source.go`):

1. Exchanges the pod's projected ServiceAccount assertion (`HANZO_SA_TOKEN`) at IAM (`HANZO_IAM_URL`, RFC 7523 `jwt-bearer`) asking `scope=forge.Scope`, `write:admin write:repository write:organization write:issue read:user`, with `resource=` the forge's origin as this deployment dials it (`forge.Resource`, from `CLOUD_FACTORY_HOST`: `https://factory.hanzo.ai` in production; RFC 8707), which IAM writes as the token's `aud`. The forge's `aud` check must accept that origin as its own.
   `secret.WorkloadToken` refuses a token IAM did not grant every scope asked (`secret.ErrScope`): IAM strips a scope its application does not declare, and a token left with no forge scope is read by the forge as unscoped.
2. Asks `GET /v1/identity-authority` with that bearer and requires `{"authority":"hanzo-iam","issuer":…}` with the issuer trusted against `HANZO_IAM_ISSUER`. That is the whole admission. 401/403 is `ErrCredentialRejected`; any other non-200, another authority or another issuer is an error.
3. Holds the client for `min(5m, expiry − 30s)`; `Invalidate` drops it after a 401.

There is no stored forge token, no KMS read of a credential, no environment token, no auth mode, no fallback when the forge does not answer as IAM, and no `/v1/user` probe. KMS is read for the host key pin (`HostKeyRef`) alone, non-fatally. No projected assertion is `ErrNoIdentity` (a local or dev Cloud): the runner queue (`apps/platform`) and the visibility audit (`apps/projects`) say so once at info.

Every request presents `Authorization: Bearer <jwt>`, git transport the same JWT as the Basic password. A refusal is the forge's 403/404 on the call itself.

## What the forge makes of the token

The token is an application token: `type: application`, `sub: admin/hanzo-cloud` (the application's id), `owner: hanzo` (its organization, the `IAM_WORKLOADS` org of `hanzo:cloud`), `scope` as asked and declared, `aud` the forge. The forge resolves it to the bot account linked to that subject and makes it a site administrator iff the token's scope holds `write:admin` and its `aud` is the forge's origin; `read:admin` is read-only and never Sudo, and there is no owner condition. That is what `Client.As` (Sudo), the runner queue's `/admin/actions/*` and member provisioning's `/admin/users` need, so `forge.Scope` carries `write:admin`. Any other token, a build's included, is held to its scope and its bot's team grants.

## What IAM must declare (universe, not here; no IAM code change)

`charts/app/values/hanzo/iam-provision.yaml`, application `cloud` (`hanzo-cloud`, org `hanzo`; `IAM_WORKLOADS` unchanged) declares `scopes: [openid, profile, email, offline_access, write:admin, write:repository, write:organization, write:issue, read:user]`; the OIDC four are what its browser and device sign-ins ask (a declared list is the application's ceiling for every grant). Undeclared, IAM strips the forge scopes and this client refuses the token, so the declaration ships before this client (hanzo-inc/universe#505). The build reader's application, `factory-builder` (`hanzo-build:factory-builder` → `hanzo`), declares `[read:repository, read:package]` (below).

## Follow-up: the person's own token instead of Sudo

Every user-facing call today acts as the person through Sudo, with the site-administrator token, and finds the person's forge login by their verified email (`login.go` `Caller`). The IAM-native shape: cloud forwards the person's own IAM token, exchanged (RFC 8693) for one whose `aud` is the forge, and the forge answers as the account linked to that subject. Then `write:admin` is needed only for the runner queue, and `member.go` (`Provision`, `Enroll`, `Account`: accounts made through `/admin/users` with a `login_name` binding and a throwaway password) and `login.go` are deleted; accounts are IAM's, linked by the forge on first sign-in. Callers to move: `apps/git/link.go`, `apps/git/workspace.go`, `apps/task/source.go`, and every `Client.As`.

## Team grants (follow-up)

A bot without `write:admin`, the build reader above all, reaches an organization only by a team grant. An organization this client creates (`repo.go` `EnsureOrg`, `EnsurePrivateOrg`, `CreateOrg`) has this client's bot as its owner, the forge's rule for a creator; the other platform bots are granted at that same moment: after the read-back, a read team (`member.go` `teamNamed`) and the reader bot as its member. That is two calls plus knowing the reader bot's login, which the forge derives from its subject (`<appName>`, or a suffixed name when taken); a grant keyed on the IAM subject would remove the name lookup. Not done here.

## Builds (`apps/platform`)

An estate build's `factory-identity` init container runs `cloud secret token --out /run/hanzo/factory/token --scope "read:repository read:package" --resource <forge origin>` (`factory_identity.go` `buildScope`, `tokenCommand`), so the solve holds a short-lived JWT for the forge that may clone and read packages and nothing else, and never an admin scope (`TestTheBuildDoorScopeIsReadOnlyAndNeverAdmin`). `read:package` is used: the same token is the solve's `REGISTRY_TOKEN` for the forge's registry. A token carrying exactly those scopes is also confined to reads on this deployment's own surfaces (`sdk/repo_scope.go`). It needs, in universe: a ServiceAccount in `hanzo-build` named by `CLOUD_FACTORY_BUILD_SA` (`factory-builder`) and mapped in `IAM_WORKLOADS` to `hanzo`; the application `hanzo-<sa>` with grants `client_credentials` and `urn:ietf:params:oauth:grant-type:jwt-bearer` and `scopes: [read:repository, read:package]`; `CLOUD_FACTORY_TOKEN_IMAGE` pinned by digest to a `cmd/mint` index that knows `--scope` and `--resource` (`forge-token:5` predates both: re-pin it to a mint built from this change before a cloud carrying it runs estate builds); and, on the forge, a read team grant to its bot in each organization it clones from. No forge-side role is asked for: a 401/403 from the forge is the answer.

This lane is the one `CLOUD_FACTORY_BUILD_AUTH=iam` selects, as universe sets it for production (the chart and the LAN fleet). Any other value still hands the solve the `forge-token` / `forge-registry-token` Secrets (`apps/platform/k8s.go` `forgeTokenSecret`, `registryTokenSecret`), which universe no longer declares; that lane goes with the one build job template (`buildJobSpec`).

## Tests

`sdk/forgetest` stands a forge and its IAM up on one loopback server: it mints `forgetest.Token` for the projected assertion it writes, grants the scope asked, and answers `/v1/identity-authority`; every other request reaches the test's handler. Tests point `CLOUD_FACTORY_HOST` (or a `Source.Host`) at it and assert `forgetest.Bearer`.
