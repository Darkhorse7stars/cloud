# Personal activity pilot

This is a **default-off, Muse-only server pilot** for explicit metadata imports.
It is not an automatic collector, a product release, or an authorization to
upload anyone's local history. Do not enable it in production until an opt-in
client and a signed-in synthetic pilot have been qualified.

In an isolated pilot, set `CLOUD_LINK_ACTIVITY_PILOT_ORG` to one test org.
Reserve a synthetic identity and two ordinary active Muse links with the same
provider account label on separate logical devices. Account and machine labels
are registered by that identity; they are not provider- or device-attested.
The server authorizes ownership of the link, never payload-supplied identity.
The pilot joins only exact registered account labels (under the same provider and
subject). Different aliases for one account remain separate; identical labels
for distinct accounts are ambiguous. Use a single confirmed provider-account ID
across pilot devices and never treat this join as reconciliation of all accounts.

* `POST /v1/link/activity/consent` records, server-side and audited, the signed-in
  person's consent to import. It is the only consent there is: an import for an
  account without it is a 403, whatever a batch says. A support session cannot
  grant it.
* `DELETE /v1/link/activity` erases every event and device observation the
  signed-in person imported, with their consent, under their own org and
  subject only, and audits the erasure with the counts. A support session cannot
  erase. Imports are refused again until consent is granted anew.
* Events are kept 90 days from the moment the server stored them (not from the
  event time). Reads stop seeing an event at that age and an hourly purge deletes
  it with its device observations.
* `POST /v1/link/activity` is an explicit one-batch import with
  `{"linkId":"…","events":[{"eventId":"…","sessionId":"…","occurredMs":0}]}`; a
  `consent` field is accepted and ignored.
  Use only verified original Muse IDs and the original occurrence timestamp.
  A copied envelope ID, inferred fingerprint, or an unknown original session
  is not accepted as a valid collector input. No collector is wired by this PR.
  There is no background import when a link is created. Unknown JSON fields,
  including prompts and transcripts, fail the entire upload. No model names,
  tokens, costs or paths are collected. The exact timestamp is retained to
  support historical windows; account labels are not copied into the activity
  ledger. Devices contribute to coverage, never event identity.
* `GET /v1/link/activity/summary?start=...&end=...[&watermark=...]` reads only
  the authenticated subject's events, sessions and reporting devices, over a
  fixed UTC Unix-millisecond window. Reusing its returned watermark freezes
  the result even after later backfills. No observations means
  `hasCoverage: false`, not proof of no activity. Provider billing snapshots
  and organization totals are separate and are not joined here.

Run `go test ./apps/link -run '^TestActivityPilot'` to replay the same original
event from two devices, then retry it and submit a distinct event on the same
session. The harness checks actor and organization isolation, strict JSON,
revocation, server-side consent, retention, erasure, conflict rejection, and the frozen readback.
