# LLM.md — apps/books

Double-entry books for `/v1/finance`. One ledger per org (and per sandbox); every source
posts through `store.post`, which enforces Σdebit == Σcredit and is idempotent on
`(source_kind, source_id)`.

## Per-reference contribution (`GET /v1/finance/contribution?ref=`, HIP CBE-11)

What one act earned and cost, READ from the vouchers the ledger already holds. No second
ledger, nothing posted.

- **The reference is the commerce ledger row's `Ref`.** The row is `id, kind, ref, memo,
  amount, createdAt`; there is no order or invoice id. `voucher_ref(source_kind, source_id,
  ref, base, target_id, owner)` (refs.go) keeps it beside each commerce voucher (a table, not
  a column, so an old store needs no ALTER; a store made with the first three-column shape
  is migrated in place by `migrateVoucherRef`, which drops its unplaceable rows). It is written AFTER posting, in one transaction
  per delivery, skipping keys already present, and never as part of a posting: a ref the
  store refuses is recorded as no ref, and a link that fails leaves the voucher unlinked,
  never a failed or stalled posting.
- **The group** is the base ref closed over the ledger's own spellings: `<ref>#<n>` (a
  retry after a refund; draw.go writes it for PAYMENTS only, so a usage ref `job#2` is its own
  act and the suffix is stripped for payments alone), `refund:<ref>[#<n>]` (draw.go), `return:<ref>` (hold.go),
  `reverse:<entry id>` (reverse.go, which names an entry), plus the `cogs_accrual` voucher
  keyed by each entry id. A plain ref is never read as an entry id. The closure is bounded
  (`maxRounds`, 16): a group still growing is 422 `reference_group_too_large`, never read
  short. IN lists are chunked (`inChunk`, 500).
- **Refusals, never a wrong number.**
  - 409 `incomplete_references`: commerce vouchers, entries or their `cogs_accrual` cost accruals,
    with NO `voucher_ref` row exist (posted before references were kept, or a link that failed;
    failures are logged). Commerce sends only its newest 2,000 rows (`txnLimit`), so
    a voucher older than that window is never linked by a later sync, and the ref is not
    recoverable from the voucher or GL rows (the memo is Notes first and is sealed). Any
    such voucher could belong to the group, so the read gives no figure for the org until
    those are linked. Linking them needs a paged ledger read (not built); this is a hard
    limit for orgs with history older than one page.
  - 409 `ambiguous_ref`: a ref is unique per (kind, wallet), not per org. A group whose
    origin entries span more than one kind, or hold one exact `(kind, ref)` twice (two
    wallets; the wallet is not on the row), is refused with the owners listed, never added.
    There is no disambiguating parameter: the row carries no wallet to select by.
  - 404 for a reference this org holds nothing for, which is also what another org's
    reference reads as: an org's books are its own store (a schema on hanzo-sql, a file under
    embedded SQLite).
- **Components** (integer cents, each lists `{id, sourceKind, sourceId}` vouchers):
  `revenue` (income net credit), `refunds` (income net debit, positive magnitude),
  `cogs` (5000, net of reversal), `otherCosts` (any other expense account posted under the
  ref: 5200 promo credit today). `contribution = revenue − refunds − cogs − otherCosts`.
- **Attribution** is always `{confidence: "unknown"}`. No consented attribution input exists
  in this repository (affiliate referral is a payout rule, not order attribution).

### Blocked on commerce emitting the amounts

The commerce txn the books read has no field for any of these, so nothing posts them and
nothing is invented: **shipping**, **payment-processor fees** (account 5100 exists and
nothing posts to it), **supplier / physical COGS**, **ad spend**. Each needs commerce to
emit a typed amount carrying the order's `Ref`; then a voucher kind per cost lands in
`ingest.go` and appears in `otherCosts` with no change to the read. The cloud/GPU cost
still arrives only through `costSource`, whose default books nothing until the
cloud_usage projection is wired.
