# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package finance

struct AskRequest {
    Question text @0
    From     text @8
    To       text @16
}

struct AskResponse {
    Answer    text        @0
    Figures   list<bytes> @8
    Followups list<text>  @16
    Sources   list<text>  @24
}

struct BalanceSheet {
    AsOf             text        @0
    Assets           list<bytes> @8
    Liabilities      list<bytes> @16
    Equity           list<bytes> @24
    TotalAssets      i64         @32
    TotalLiabilities i64         @40
    TotalEquity      i64         @48
    Balanced         bool        @56
}

struct BankTally {
    Ingested   i64 @0
    Posted     i64 @8
    Reconciled i64 @16
    Questions  i64 @24
    Transfers  i64 @32
    Skipped    i64 @40
}

struct BookRequest {
    ScanID   text  @0
    Voucher  bytes @8
    Override bool  @16
}

struct BookResponse {
    ScanID text @0
    Posted bool @8
}

struct ClosePeriodRequest {
    Sandbox      bool @0
    Period       text @8
    RunSchedules bool @16
    Strict       bool @17
}

struct ClosePeriodResponse {
    Certificate     bytes      @0
    SchedulesPosted i64        @8
    TrialBalance    bytes      @16
    PnL             bytes      @24
    BalanceSheet    bytes      @32
    Blockers        list<text> @40
}

struct CloseReadiness {
    Period             text        @0
    From               text        @8
    To                 text        @16
    TrialBalanced      bool        @24
    EquationBalanced   bool        @25
    UncategorizedCount i64         @32
    UncategorizedCents i64         @40
    UnreconciledCount  i64         @48
    OpenInboxCount     i64         @56
    AnomalyCount       i64         @64
    Anomalies          list<bytes> @72
    SchedulesDue       i64         @80
    Locked             bool        @88
    LockedThrough      text        @96
    Certificate        bytes       @104
    ClosedPeriods      list<bytes> @112
    Blockers           list<text>  @120
    Ready              bool        @128
}

struct CloseReadinessIn {
    Sandbox text @0
    Period  text @8
}

struct ConsolidatedIn {
    Sandbox text @0
    From    text @8
    To      text @16
}

struct ConsolidatedReport {
    Org                        text        @0
    From                       text        @8
    To                         text        @16
    Entities                   list<bytes> @24
    ExcludedEntities           list<bytes> @32
    Eliminations               list<bytes> @40
    TotalEliminatedAssets      i64         @48
    TotalEliminatedLiabilities i64         @56
    TotalEliminatedRevenue     i64         @64
    TotalEliminatedExpense     i64         @72
    ConsolidatedPnL            bytes       @80
    ConsolidatedBalanceSheet   bytes       @88
    ConsolidatedTrialBalance   bytes       @96
    ControllingNetIncome       i64         @104
    NoncontrollingNetIncome    i64         @112
    ControllingEquity          i64         @120
    NoncontrollingEquity       i64         @128
    Balanced                   bool        @136
    PackageHash                text        @144
}

struct Contribution {
    Ref               text        @0
    Revenue           bytes       @8
    Refunds           bytes       @16
    COGS              bytes       @24
    OtherCosts        bytes       @32
    ContributionCents i64         @40
    Attribution       bytes       @48
    Vouchers          list<bytes> @56
}

struct CreateScheduleRequest {
    Sandbox       bool @0
    ID            text @8
    Name          text @16
    Kind          text @24
    DebitAccount  text @32
    CreditAccount text @40
    TotalCents    i64  @48
    MonthlyCents  i64  @56
    StartMonth    text @64
    Months        i64  @72
}

struct DiligenceIn {
    Sandbox text @0
    From    text @8
    To      text @16
    Period  text @24
}

struct DiligencePackage {
    Org               text        @0
    From              text        @8
    To                text        @16
    GeneratedAt       text        @24
    PackageHash       text        @32
    TrialBalance      bytes       @40
    PnL               bytes       @48
    BalanceSheet      bytes       @56
    Metrics           bytes       @64
    AssetRegister     list<bytes> @72
    LiabilityRegister list<bytes> @80
    EquityRegister    list<bytes> @88
    CloseStatus       bytes       @96
    GLCount           i64         @104
    GLHash            text        @112
    CrossChecks       list<bytes> @120
}

struct EntitiesIn {
    Sandbox text @0
}

struct EntitiesResponse {
    Entities list<bytes> @0
}

struct Entity {
    ID           text @0
    Name         text @8
    Role         text @16
    OwnershipBps i64  @24
    OwnershipPct text @32
    Consolidate  bool @40
    Source       text @48
    CreatedAt    text @56
}

struct FinancialPackage {
    Org          text        @0
    From         text        @8
    To           text        @16
    GeneratedAt  text        @24
    TrialBalance bytes       @32
    PnL          bytes       @40
    BalanceSheet bytes       @48
    GL           list<bytes> @56
}

struct GoogleDriveImportRequest {
    Sandbox  bool @0
    FolderID text @8
    FileID   text @16
    Kind     text @24
    Query    text @32
}

struct GoogleDriveImportResponse {
    FilesScanned     i64        @0
    FilesImported    i64        @8
    VouchersPosted   i64        @16
    BankTxnsImported i64        @24
    Errors           list<text> @32
}

struct ManualEntryRequest {
    Sandbox     bool        @0
    Entity      text        @8
    EffectiveAt text        @16
    SourceID    text        @24
    Memo        text        @32
    Lines       list<bytes> @40
}

struct ManualEntryResponse {
    SourceKind  text @0
    SourceID    text @8
    EffectiveAt text @16
    Posted      bool @24
    TotalCents  i64  @32
    LineCount   i64  @40
}

struct MetricsResponse {
    From            text        @0
    To              text        @8
    Period          text        @16
    Months          i64         @24
    MRR             i64         @32
    ARR             i64         @40
    Revenue         i64         @48
    COGS            i64         @56
    Burn            i64         @64
    GrossProfit     i64         @72
    GrossMarginBps  i64         @80
    NetIncome       i64         @88
    Cash            i64         @96
    DeferredRevenue i64         @104
    MonthlyBurn     i64         @112
    RunwayMonths    i64         @120
    Figures         list<bytes> @128
}

struct PnL {
    From         text        @0
    To           text        @8
    Income       list<bytes> @16
    Expense      list<bytes> @24
    TotalIncome  i64         @32
    TotalExpense i64         @40
    NetIncome    i64         @48
}

struct QuestionsResponse {
    Questions list<bytes> @0
}

struct QuickBooksImportRequest {
    Sandbox      bool        @0
    Entity       text        @8
    Format       text        @16
    CSV          text        @24
    Entries      list<bytes> @32
    SourcePrefix text        @40
}

struct QuickBooksImportResponse {
    Posted      i64        @0
    Skipped     i64        @8
    TotalDebit  i64        @16
    TotalCredit i64        @24
    Warnings    list<text> @32
}

struct Rule {
    Pattern  text @0
    Category text @8
    Priority i64  @16
}

struct RunSchedulesRequest {
    Sandbox bool @0
    Month   text @8
}

struct RunSchedulesResponse {
    Month      text        @0
    Posted     i64         @8
    Skipped    i64         @16
    TotalCents i64         @24
    Entries    list<bytes> @32
}

struct Schedule {
    ID            text @0
    Name          text @8
    Kind          text @16
    DebitAccount  text @24
    CreditAccount text @32
    TotalCents    i64  @40
    MonthlyCents  i64  @48
    StartMonth    text @56
    Months        i64  @64
    PostedMonths  i64  @72
    Active        bool @80
    CreatedAt     text @88
}

struct ScheduleListResponse {
    Schedules list<bytes> @0
}

struct SyncQuickBooksRequest {
    Sandbox  bool @0
    RealmID  text @8
    EntityID text @16
    From     text @24
    To       text @32
    SyncAll  bool @40
}

struct SyncQuickBooksResponse {
    SyncedCompanies   list<bytes> @0
    AccountsSynced    i64         @8
    VouchersPosted    i64         @16
    SkippedDuplicates i64         @24
    Entities          list<bytes> @32
    Consolidated      bytes       @40
}

struct TrialBalance {
    From        text        @0
    To          text        @8
    Rows        list<bytes> @16
    TotalDebit  i64         @24
    TotalCredit i64         @32
    Balanced    bool        @40
}

struct UpsertEntityRequest {
    Sandbox      bool @0
    ID           text @8
    Name         text @16
    Role         text @24
    OwnershipBps i64  @32
    Source       text @40
}

struct VendorRow {
    Canonical       text       @0
    Aliases         list<text> @8
    DefaultCategory text       @16
}

struct asOfIn {
    Sandbox text @0
    To      text @8
    Entity  text @16
}

struct bankLimitIn {
    Sandbox text @0
    Limit   i64  @8
}

struct contributionIn {
    Sandbox text @0
    Ref     text @8
}

struct exportIn {
    Sandbox text @0
    From    text @8
    To      text @16
    Format  text @24
    Limit   i64  @32
}

struct glIn {
    Sandbox text @0
    Limit   i64  @8
    Entity  text @16
}

struct inboxOut {
    Items list<bytes> @0
}

struct ledgerIn {
    Sandbox text @0
    Entity  text @8
}

struct periodIn {
    Sandbox text @0
    From    text @8
    To      text @16
    Entity  text @24
}

struct rulesOut {
    Rules list<bytes> @0
}

struct syncTally {
    Live    i64 @0
    Sandbox i64 @8
}

struct transactionsOut {
    Transactions list<bytes> @0
}

struct txnQuery {
    Sandbox  text @0
    From     text @8
    To       text @16
    Category text @24
    Vendor   text @32
    Limit    i64  @40
}

struct unreconciledOut {
    Questions    list<bytes> @0
    Transactions list<bytes> @8
}

struct vendorsOut {
    Vendors list<bytes> @0
}

interface finance {
    # Returns the org's chart of accounts — the seeded fixed chart every
    # posting key in the ledger refers to.
    get_finance_accounts(req: ledgerIn)
    # Returns the org's normalized bank transactions, newest first —
    # every row the import and connector paths have ingested, with its amount in exact cents,
    # its direction, and whether it has been matched to a voucher yet.
    get_finance_bank_transactions(req: bankLimitIn)
    # Returns the org's unmatched bank inflows and their open clarifying
    # questions — the queue a human answers so an unexplained deposit is never guessed into
    # revenue.
    get_finance_bank_unreconciled(req: ledgerIn) returns (rep: unreconciledOut)
    # Computes the live Agentic Month-End Close Readiness Checklist for a
    # YYYY-MM period: Trial Balance proof, Balance Sheet equation proof, 5900 Uncategorized
    # balance and count, unreconciled bank transactions, open inbox documents, ledger
    # anomalies, due active schedules, and current period-lock status.
    get_finance_close(req: CloseReadinessIn) returns (rep: CloseReadiness)
    # Executes full ASC 810 multi-entity holding-company consolidation for
    # the caller's org over an optional (from, to] window: reads standalone P&L and Balance
    # Sheet for the parent and every >= 51%-owned subsidiary (explicitly excluding < 51%
    # minority affiliates into excludedEntities), automatically eliminates matching
    # intercompany receivables/payables and revenue/expense tagged with party prefix
    # "intercompany:" or "ic:", attributes Noncontrolling Interest (NCI) for every < 100%
    # controlled subsidiary, proves Assets == Liabilities + Equity and TotalDebit == TotalCredit,
    # and emits a deterministic SHA-256 packageHash.
    get_finance_consolidated(req: ConsolidatedIn) returns (rep: ConsolidatedReport)
    # Returns what one reference earned and cost in the caller's own books:
    # revenue, refunds, cloud cost and any other cost actually posted under it, summed in
    # whole cents from the vouchers already in the ledger, each component naming the
    # vouchers it came from. It posts nothing. Shipping, payment fees, supplier cost and ad
    # spend are not in it because the commerce ledger carries none; attribution is
    # "unknown" because no consented attribution input exists. An unknown reference is 404.
    # It gives NO figure (409) when the ledger holds commerce vouchers that carry no reference
    # (posted before references were kept; `incomplete_references`) and when the reference
    # names more than one act, such as a usage row and a payment row (`ambiguous_ref`).
    get_finance_contribution(req: contributionIn) returns (rep: Contribution)
    # Assembles a single atomic Republic Reg CF financial diligence bundle
    # over the caller's own ledger: Trial Balance, accrual P&L, Balance Sheet, deterministic
    # SaaS metrics, Asset/Liability/Equity registers, Month-End Close status & certificate,
    # full GL audit-trail count and SHA-256 digest, a deterministic packageHash, and
    # structured cross-checks tying ledger balances to /v1/captable, /v1/dataroom, and /v1/esign.
    get_finance_diligence(req: DiligenceIn) returns (rep: DiligencePackage)
    # Returns every legal entity registered in the caller's holding-company
    # hierarchy, including ownership percentage in basis points, ASC 810 consolidation
    # eligibility (parent or >= 51% ownership), and accounting source tags.
    get_finance_entities(req: EntitiesIn) returns (rep: EntitiesResponse)
    # Returns the complete financial package for the caller's org over
    # (from, to]: the trial balance, the P&L, the balance sheet, and the GL detail behind
    # them — the four statements a tax preparer or an investor asks for, assembled from the
    # one ledger in a single read so they cannot disagree with each other.
    get_finance_export(req: exportIn) returns (rep: FinancialPackage)
    # Returns the org's most recent GL Entry rows, newest first. This is the raw
    # double-entry detail behind every statement: one row per leg, with its debit, credit,
    # posting time and the source that booked it.
    get_finance_gl(req: glIn)
    # Returns the org's open document queue — everything uploaded but not yet
    # booked, newest first, each with its extracted summary and the confidence the scanner
    # resolved its category at. A booked document drops out of the queue.
    get_finance_inbox(req: ledgerIn) returns (rep: inboxOut)
    # Returns the org's deterministic SaaS-metrics snapshot over an optional
    # (from, to] window — MRR, ARR, revenue, COGS, burn, gross margin, net income, cash,
    # deferred revenue, monthly burn and runway — as raw int64-cent figures AND the same
    # figures already formatted. Every number is the ledger, aggregated the one way the books
    # define it, never a guess; it is the grounded read the unified /v1/ask advisor replays.
    get_finance_metrics(req: periodIn) returns (rep: MetricsResponse)
    # Returns the org's accrual-basis Profit & Loss over an optional (from, to]
    # window of RFC3339 posting times: recognized revenue, matched cost, and the net.
    get_finance_pnl(req: periodIn) returns (rep: PnL)
    # Returns the org's Balance Sheet as of `to` (empty = all time), with the
    # Assets == Liabilities + Equity equation proof.
    get_finance_position(req: asOfIn) returns (rep: BalanceSheet)
    # Returns the clarifying questions the caller's own recent GL raises — the
    # unusual postings a founder should look at (outliers, reversals, round-offs, uncosted
    # revenue, an overdrawn wallet), sharpest first. An empty list means the books look clean;
    # the detector is deterministic over the ledger and invents nothing.
    get_finance_questions(req: ledgerIn) returns (rep: QuestionsResponse)
    # Returns the org's auto-categorization rules, highest priority first. A rule
    # is a standing instruction — "anything whose merchant contains X books to category Y" —
    # and it overrides a vendor's default category, so this is the list that decides how a
    # future bill classifies itself.
    get_finance_rules(req: ledgerIn) returns (rep: rulesOut)
    # Returns all automated accrual, prepaid amortization, depreciation, and
    # deferred-revenue schedules persisted for the caller's org.
    get_finance_schedules(req: ledgerIn) returns (rep: ScheduleListResponse)
    # Returns the org's booked ledger as a single-line register, newest
    # first: one row per voucher, with its date, description, vendor, category, source and
    # amount in exact cents. It is the double-entry ledger projected to the register a human
    # reads, filterable by posting-time window, category and vendor. Strictly read-only — it
    # restates the books, it never moves them.
    get_finance_transactions(req: txnQuery) returns (rep: transactionsOut)
    # Returns the org's trial balance over an optional [from, to] window of
    # RFC3339 posting times, including the opening/closing columns and the
    # TotalDebit == TotalCredit proof that the books balance.
    get_finance_trial(req: periodIn) returns (rep: TrialBalance)
    # Returns the org's vendor book: each canonical vendor, the alias spellings a
    # receipt may print it under, and the expense account new bills from it default to. A
    # vendor here is what makes a scanned bill self-classify instead of asking again.
    get_finance_vendors(req: ledgerIn) returns (rep: vendorsOut)
    # Answers a plain-language question about the caller's own books — "what is my
    # MRR?", "how long is my runway?" — with figures taken from their ledger, never a guessed
    # number. A deterministic keyword router picks the intent and reads the real metrics, and
    # those figures, followups and report sources are computed BEFORE any model call and are
    # never altered by one: the optional narration client only rephrases the sentence, and it
    # degrades silently to the templated answer when no AI plane is wired. It is strictly
    # read-only — it restates the books, it never posts to them.
    post_finance_ask(req: AskRequest) returns (rep: AskResponse)
    # Pulls every connected bank (Plaid/Teller) for the caller's org, maps each
    # fetched transaction to a posting and books it idempotently, then advances that
    # connector's cursor so the next sync resumes where this one stopped. One connector's
    # outage is skipped rather than failing the whole sync. It reports the batch: how many
    # transactions were seen, how many vouchers posted, how many inflows reconciled against
    # the processor clearing account, how many raised a question, how many were own-account
    # transfers, and how many were already-processed no-ops. It is READ-ONLY against the
    # bank — it ingests, it never sends money.
    post_finance_bank_sync() returns (rep: BankTally)
    # Executes the Agentic Month-End Close for a YYYY-MM period: optionally runs
    # all due active schedules (`runSchedules: true`), verifies the Trial Balance and
    # Balance Sheet accounting equation (always failing closed 409 if unbalanced, or 409
    # `close_blocked` when `strict: true` and open blockers remain), locks the period in
    # closed_period, ships the ledger, and returns the deterministic SHA-256 Close Certificate.
    post_finance_close(req: ClosePeriodRequest) returns (rep: ClosePeriodResponse)
    # Registers or updates a legal entity (parent holding company, subsidiary,
    # or minority affiliate) in the caller's org registry for ASC 810 consolidation. Validates
    # ownershipBps in 0..10000 and role in parent|subsidiary|affiliate, computes consolidation
    # eligibility (role == "parent" || ownershipBps >= 5100), and ships the ledger durably.
    post_finance_entities(req: UpsertEntityRequest) returns (rep: Entity)
    # Posts a strictly balanced manual or AI/MCP double-entry journal voucher to
    # the caller's own ledger. It enforces at least two legs, valid chart-of-accounts numbers,
    # non-negative integer cents, exact Σdebit == Σcredit > 0 (zero round-off plug), and
    # refuses 409 (`period_closed`) when effectiveAt falls on or before a locked closed
    # period. Idempotent on ("manual", sourceId) and ships the ledger durably on write.
    post_finance_entries(req: ManualEntryRequest) returns (rep: ManualEntryResponse)
    # Fetches QuickBooks CSV exports, Google Sheets (exported as CSV), and
    # Bank CSV/OFX statements from the caller's connected Google Drive via
    # `/v1/provider/google/drive/files` and `/v1/provider/google/drive/files/:id?includeContent=true`
    # and routes each file idempotently into the QuickBooks or Bank importer. Returns 403
    # (`google_not_connected`) with a connect hint (`POST /v1/provider/google/user/connect`)
    # when the caller has not connected Google Drive.
    post_finance_import_gdrive(req: GoogleDriveImportRequest) returns (rep: GoogleDriveImportResponse)
    # Imports QuickBooks Online financial exports into the caller's own
    # double-entry ledger. Supports both QuickBooks CSV exports (General Ledger, Trial
    # Balance, or Journal CSV with Date, Account, Split/Name, Memo/Description, Debit,
    # Credit, or Amount columns) and structured JSON journal entries. QuickBooks account
    # names are auto-mapped onto Hanzo's fixed GAAP chart of accounts (falling back to 5900
    # UncategorizedExpense for unknown accounts and 1000 Bank for single-sided CSV offsets),
    # balanced multi-line entries are grouped by Date+Reference, period locks are enforced
    # (409 `period_closed`), postings are idempotent on ("qbo", sourceId), and writes ship
    # durably.
    post_finance_import_quickbooks(req: QuickBooksImportRequest) returns (rep: QuickBooksImportResponse)
    # Creates or updates one auto-categorization rule, keyed by its pattern —
    # writing a pattern that already exists REPLACES that row's category and priority. The
    # category is normalized to a real COA expense account, and anything unrecognized becomes
    # 5900 Uncategorized rather than a guessed real account. It answers the row exactly as
    # stored, so the caller sees the normalization. A rule overrides a vendor's default
    # category, so this is the standing instruction that decides how a future bill classifies.
    post_finance_rules(req: Rule) returns (rep: Rule)
    # Posts a reviewed scanned bill to the ledger. It is the scanner's ONLY write:
    # the voucher goes through the same post() choke point every other source uses, so it is
    # checked to balance (Σdebit == Σcredit) and is idempotent by (scan, scanId) — re-booking
    # the same scan answers posted=false and writes nothing. A bill whose economic identity
    # (vendor, total, issue date) already posted under a DIFFERENT scan is refused 409 unless
    # override is set, which is what stops the same receipt re-scanned into a new file hash
    # from double-booking. An unbalanced voucher is refused 400.
    post_finance_scan_book(req: BookRequest) returns (rep: BookResponse)
    # Creates a recurring monthly prepaid amortization, depreciation, accrual,
    # or deferred-revenue recognition schedule in the caller's own ledger. Running schedules
    # for a month posts balanced double-entry vouchers idempotently under sourceKind "schedule".
    post_finance_schedules(req: CreateScheduleRequest) returns (rep: Schedule)
    # Evaluates every active schedule covering the requested YYYY-MM month and
    # posts balanced monthly journal entries idempotently under sourceKind "schedule" and
    # sourceId "<scheduleId>:<month>". Refuses 409 (`period_closed`) if the target month falls
    # on or before a locked closed period.
    post_finance_schedules_run(req: RunSchedulesRequest) returns (rep: RunSchedulesResponse)
    # Ingests the caller's OWN org from commerce into BOTH ledgers (live and sandbox)
    # and reports how many new vouchers posted to each. It is idempotent — money that has
    # already been booked posts nothing on a repeat — and it is read-only against commerce:
    # it never mints a deposit, a credit or a payout, only the accounting twin of money that
    # already moved.
    post_finance_sync() returns (rep: syncTally)
    # Pulls live Chart of Accounts, Trial Balance reports, and recent Journal
    # Entries from connected QuickBooks Online companies for the caller's org, resolves or
    # registers each company's ASC 810 Legal Entity, maps QuickBooks accounts onto Hanzo's
    # fixed GAAP chart of accounts, posts idempotent balanced double-entry vouchers tagged
    # `qbo:{realmId}:...`, and recomputes the full ASC 810 consolidated package. Repeated
    # calls are 100% idempotent and skip previously posted vouchers without double-posting.
    post_finance_sync_quickbooks(req: SyncQuickBooksRequest) returns (rep: SyncQuickBooksResponse)
    # Creates or updates one vendor in the org's vendor book, keyed by its
    # canonical name — writing a canonical name that already exists REPLACES that row's
    # aliases and default category. A category given as a slug ("software") is normalized to
    # its real COA expense account, and anything unrecognized becomes 5900 Uncategorized
    # rather than a guessed real account. It answers the row exactly as stored, so the caller
    # sees the normalization. Recording a vendor is what makes future bills from it
    # self-classify instead of asking again.
    post_finance_vendors(req: VendorRow) returns (rep: VendorRow)
}

# ---------------------------------------------------------------------
# 34 op(s) here. What follows is what this schema does not carry.
#
# opaque (56) — crosses, arrives without its name:
#   AskResponse.Figures  books.Figure (list element)
#   BalanceSheet.Assets  books.BalanceLine (list element)
#   BalanceSheet.Equity  books.BalanceLine (list element)
#   BalanceSheet.Liabilities  books.BalanceLine (list element)
#   BookRequest.Voucher  books.Voucher
#   ClosePeriodResponse.BalanceSheet  books.BalanceSheet
#   ClosePeriodResponse.Certificate  books.CloseCertificate
#   ClosePeriodResponse.PnL  books.PnL
#   ClosePeriodResponse.TrialBalance  books.TrialBalance
#   CloseReadiness.Anomalies  books.Question (list element)
#   CloseReadiness.Certificate  books.CloseCertificate
#   CloseReadiness.ClosedPeriods  books.CloseCertificate (list element)
#   ConsolidatedReport.ConsolidatedBalanceSheet  books.BalanceSheet
#   ConsolidatedReport.ConsolidatedPnL  books.PnL
#   ConsolidatedReport.ConsolidatedTrialBalance  books.TrialBalance
#   ConsolidatedReport.Eliminations  books.IntercompanyElimination (list element)
#   ConsolidatedReport.Entities  books.ConsolidatedEntityReport (list element)
#   ConsolidatedReport.ExcludedEntities  books.Entity (list element)
#   Contribution.Attribution  books.Attribution
#   Contribution.COGS  books.Component
#   Contribution.OtherCosts  books.Component
#   Contribution.Refunds  books.Component
#   Contribution.Revenue  books.Component
#   Contribution.Vouchers  books.VoucherRef (list element)
#   DiligencePackage.AssetRegister  books.BalanceLine (list element)
#   DiligencePackage.BalanceSheet  books.BalanceSheet
#   DiligencePackage.CloseStatus  books.CloseStatusSummary
#   DiligencePackage.CrossChecks  books.DiligenceCrossCheck (list element)
#   DiligencePackage.EquityRegister  books.BalanceLine (list element)
#   DiligencePackage.LiabilityRegister  books.BalanceLine (list element)
#   DiligencePackage.Metrics  books.MetricsResponse
#   DiligencePackage.PnL  books.PnL
#   DiligencePackage.TrialBalance  books.TrialBalance
#   EntitiesResponse.Entities  books.Entity (list element)
#   FinancialPackage.BalanceSheet  books.BalanceSheet
#   FinancialPackage.GL  books.GLRow (list element)
#   FinancialPackage.PnL  books.PnL
#   FinancialPackage.TrialBalance  books.TrialBalance
#   ManualEntryRequest.Lines  books.ManualEntryLine (list element)
#   MetricsResponse.Figures  books.Figure (list element)
#   PnL.Expense  books.PnLLine (list element)
#   PnL.Income  books.PnLLine (list element)
#   QuestionsResponse.Questions  books.Question (list element)
#   QuickBooksImportRequest.Entries  books.QuickBooksImportEntry (list element)
#   RunSchedulesResponse.Entries  books.ScheduleRunEntry (list element)
#   ScheduleListResponse.Schedules  books.Schedule (list element)
#   SyncQuickBooksResponse.Consolidated  books.ConsolidatedReport
#   SyncQuickBooksResponse.Entities  books.Entity (list element)
#   SyncQuickBooksResponse.SyncedCompanies  books.QuickBooksSyncedCompany (list element)
#   TrialBalance.Rows  books.TrialBalanceRow (list element)
#   inboxOut.Items  books.InboxItem (list element)
#   rulesOut.Rules  books.Rule (list element)
#   transactionsOut.Transactions  books.Txn (list element)
#   unreconciledOut.Questions  books.BankQuestion (list element)
#   unreconciledOut.Transactions  books.BankTxnRow (list element)
#   vendorsOut.Vendors  books.VendorRow (list element)
