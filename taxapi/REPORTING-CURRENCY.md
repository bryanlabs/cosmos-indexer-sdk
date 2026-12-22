# Reporting currency API (OPS-761)

Backend contract for the site integration. Methodology changes from **v36
(2026-12-17)** to **v37 (2026-12-20)**. This feature adds reporting translations,
not another authoritative tax ledger. Existing USD figures and classification,
coverage, price-missing and review gates remain in force.

## Request contract

`reporting_currency` is a query parameter on:

- `GET /events`, including `preview=1` and every existing export format.
- `GET /journal` (CSV by default, `format=json` supported).
- `GET /positions` (`date=YYYY-MM-DD`, existing CSV/JSON selection).
- `GET /income` (existing CSV transport).
- `GET /delegator-report` (existing authentication and JSON transport).
- `GET /validator-statement` (existing CSV/JSON selection).
- `GET /balance-statement` (existing `year` or `dates`, CSV/JSON selection).
- `GET /balance?date=YYYY-MM-DD` (historical balance JSON).
- `GET /fx-series` (described below).

Omission, an empty value, and `USD` use the existing USD response schema on
reports, with no extra FX fields. Codes are trimmed and case-insensitive;
responses use upper case codes and lower case field suffixes. Unsupported codes
return 400 before reading report data. Live `/balance` and `history=true` contain
asset quantities, not USD values, and stay unchanged. No currency parameter is
added to US capital gains forms, report-job storage, or commission-flow reports.

Supported codes:

USD, EUR, CHF, GBP, JPY, CAD, AUD, NZD, SEK, NOK, DKK, PLN, CZK, HUF, RON, ISK,
TRY, ILS, INR, SGD, HKD, KRW, CNY, BRL, MXN, ZAR, THB, MYR, PHP, IDR, BGN, CYP,
EEK, HRK, LTL, LVL, MTL, ROL, RUB, SIT, SKK, TRL.

Historical-only codes work over their published history. Carry is limited to
seven calendar days, so a retired or suspended currency cannot silently reuse
a years-old fixing. This engineering guard exceeds every publication gap in
the ECB archive checked on 2026-12-20: the largest gap was five calendar days
between publications over 1999-01-04 through 2026-12-18. Before the first fixing
or after that carry window, reports return 422. Upstream/network/parse
failures return 503, never a manufactured zero. Conversion completes before CSV
headers/body are written, so an error cannot look like a successful partial CSV.
Existing non-FX report errors retain their existing statuses.

## Source, timing, precision

Source: ECB euro foreign exchange reference rates, public EUR-base archive:
https://www.ecb.europa.eu/stats/eurofxref/eurofxref-hist.xml

For each UTC event day:

`fx_rate = currency_per_eur / usd_per_eur`

The unit is **reporting currency per one USD**, not USD per reporting currency.
EUR has `currency_per_eur = 1`. Both legs come from the same most recent ECB
fixing on or before the UTC day. A weekend, holiday, or day before publication
carries the previous published fixing for at most seven calendar days.
`fixing_date` identifies that actual
publication date; `fallback` is true when it differs from the requested day.

The in-process archive refreshes every six hours, shares concurrent loads, and
caches selected rates by UTC day/currency. Recent dates can change after ECB
publication. A cached date is treated as settled only after its day ended at
least seven days before the archive was fetched. Settled points survive
refreshes. Dates already settled at the last successful archive fetch remain
available from that archive during outages, even when not previously requested.
Recent dates fail closed when a needed refresh fails. Failed loads are retried
after five minutes; a cancelled caller does not block later callers for that
interval. No database writes or migrations.

Rates and money use decimal arithmetic, with the cross-rate rounded to 32
fractional decimal places. Monetary reporting fields are decimal strings with
two fractional digits; unit prices remain decimal strings without forced cents.
Income and validator/delegator flow totals sum unrounded daily conversions and
round once. They do not convert a rounded monthly USD total. Positions and
historical balances translate their unrounded USD source values at the
snapshot's UTC date, including USD basis. Existing USD cells retain their
original presentation rounding, so converting only their displayed cents can
differ from the reporting column. This is not a reconstruction
of foreign-regime cost basis, historical acquisition FX basis, or capital gains.

Journal cents are allocated cumulatively per account and debit/credit side:
each cell is the rounded running exact account total less the preceding rounded
total. Each account's displayed total therefore equals its unrounded conversions
rounded once, including reward income's quantity * price_usd * fx_rate cent
identity. An individual cell can differ by a cent from rounding it in isolation.
Journal footers sum displayed cells. Entries can have a presentation discrepancy;
an explicit `Reporting Currency Rounding` line balances the reporting currency
only, with memo `Presentation rounding only; no USD movement` and empty USD
cells. Existing USD rounding is not rewritten. USD entries balance in whole
cents by construction (a swap's `Swap Valuation Difference` line closes its
rounded leg cells). An entry that does not balance in either currency is a
500, never a file, and the footer memo says debits equal credits only when
both currencies' totals do.

## Report CSV contract

For non-USD requests on events, income, journal, positions and balance-statement:

1. Every existing header ending in `_usd` is immediately followed by a header
   with that suffix replaced by `_<ccy>`. Existing columns keep their relative
   order and unchanged USD text.
2. Append exactly these five audit columns:
   `reporting_currency,fx_rate,fx_fixing_date,fx_fallback,fx_source`.
3. Aggregate/footer rows leave rate/fixing/source/fallback blank because they
   may sum several days. `reporting_currency` remains set. `fx_fallback` is
   otherwise the literal `true` or `false`.
4. Empty/unknown USD money cells remain empty in the reporting column; missing
   prices and quantities retain the existing flags and semantics.

Examples of paired names:

- Generic events/income: `unit_price_usd,unit_price_chf` and
  `value_usd,value_chf`. Generic events also pair `manual_value_usd` and
  `manual_cost_basis_usd`. Income TOTAL and jurisdiction subtotals sum the exact
  converted row values before cent rounding.
- Journal: `debit_usd,debit_chf,credit_usd,credit_chf`; also
  `price_usd,price_chf`. The final `entry_id=TOTAL` row is the trial balance in
  both currencies.
- Positions: `cost_basis_usd,cost_basis_chf`,
  `market_price_usd,market_price_chf`, `market_value_usd,market_value_chf`,
  `unrealized_gain_usd,unrealized_gain_chf`.
- Balance statement: `price_usd,price_chf,value_usd,value_chf`. Incomplete dates
  have no reporting monetary values. The total row translates the existing USD
  source values at that date's fixing before presentation rounding.

Non-Generic event export formats, including preview, do not name their
importer-schema USD fields with `_usd`. They retain those original importer
columns, append the five audit columns, then append `unit_price_<ccy>` and
`value_<ccy>` in that order. A currency-enabled export is an augmented audit
file, not a promise that the original tax-software importer accepts extra
columns. The original importer reference price/currency remains USD.

### Validator statement CSV

USD default header is unchanged. For a non-USD request the exact order is:

`validator,moniker,month,symbol,commission_amount,commission_usd,commission_<ccy>,delegator_rewards_amount,delegator_rewards_usd,delegator_rewards_<ccy>,reward_events,unique_delegators,price_missing_days,price_missing_events,incomplete,reporting_currency,fx_convention`

Monthly rows and the existing TOTAL row have both reporting totals. They sum
per-day converted amounts, not a monthly fixing. `fx_convention` explains that
rule; individual daily rates can be checked with `/fx-series`. Quantities,
event counts, distinct recipients and coverage remain unchanged.

## Report JSON contract

Non-USD report envelopes add:

- `reporting_currency`: upper case code.
- `fx_convention`: the conversion/timing/aggregation explanation.
- `fx_rates`: a date-sorted array of the used daily `FXPoint` objects below.

Specific additions:

- `/journal`: each existing line gains `debit_<ccy>`, `credit_<ccy>`,
  `price_<ccy>`, `reporting_currency`, `fx_rate`, `fx_fixing_date`, `fx_fallback`
  (boolean), and `fx_source`. `trial_balance` contains `debit_usd`, `credit_usd`,
  `debit_<ccy>`, and `credit_<ccy>`, all cent strings. Reporting-only rounding
  lines have the same shape. USD-default JSON keeps its old lines-only schema.
- `/positions`: each item in `positions` gains `cost_basis_<ccy>`,
  `market_price_<ccy>`, `market_value_<ccy>`, `unrealized_gain_<ccy>`, `fx_rate`,
  `fx_fixing_date`, `fx_fallback` (boolean), and `fx_source`.
- `/delegator-report`: adds `rewards_<ccy>` next to the unchanged `rewards_usd`.
- `/validator-statement`: each `months` item and `total` gains
  `commission_<ccy>` and `delegator_rewards_<ccy>`. Daily audit rates live in
  envelope `fx_rates`, not a fictitious monthly `fx_rate`.
- Historical `/balance` and each item of `/balance-statement.balances`: adds
  `total_<ccy>` and day-level `fx_rate`, `fx_fixing_date`, `fx_fallback`,
  `fx_source`. Each holding adds `price_<ccy>`, `value_<ccy>` and the same FX
  provenance. Missing holding values remain null; incomplete/unreached dates
  have `total_<ccy>: null`, with no invented fixing.

`GET /methodology` adds a `reporting_currency` explanation and returns
`version: v37`, `effective_date: 2026-12-20`.

## fx-series contract

`GET /fx-series?reporting_currency=CHF&start=2026-05-20&end=2026-05-24`

No chain or denomination is required. `start` and `end` are strict ISO UTC
calendar dates, inclusive, like price-series (unlike report event windows,
whose end is exclusive). End defaults to today UTC; start defaults to 90 days
before end. End must not precede start; maximum distance is 730 days, hence
at most 731 daily points. `format=csv` selects CSV; otherwise JSON.

JSON envelope fields:

- `reporting_currency`: e.g. `CHF`.
- `base_currency`: always `USD`.
- `rate_units`: e.g. `CHF per USD`.
- `methodology_version`: `v37`.
- `fx_convention`: conversion explanation.
- `points`: ordered daily objects with exactly:
  `date` (requested UTC date), `fx_rate` (decimal string), `fixing_date`
  (actual ECB date), `currency_per_eur` (decimal string), `usd_per_eur`
  (decimal string), `source` (source label), `source_url` (ECB archive URL),
  `fallback` (boolean), `found` (boolean).

A day before the first fixing or more than seven calendar days after the last
usable fixing is retained with `found: false`, empty rate and
fixing fields, and the ECB source metadata. That is not a zero rate. An archive
failure returns 503 instead of a partial series. USD works without contacting
ECB: `fx_rate: "1"`, `found: true`, `fallback: false`, `source: "identity (USD)"`,
and empty fixing, EUR-leg and URL strings.

Exact CSV header, in order:

`date,reporting_currency,fx_rate,fixing_date,currency_per_eur,usd_per_eur,source,source_url,fallback,found,methodology_version`

The filename is `fx-series.csv`. Decimal values have the same units and
precision as JSON; boolean columns contain `true` or `false`.

## Verification and integration boundary

New tests start with `TestFX`. Pure tests cover ECB XML validation, cross-rate
precision, same-day/common-fixing selection, weekend and Christmas fallback,
cache sharing/refresh/failure/cancellation, supported codes, range validation,
export/preview columns, explicit journal rounding and trial balance, methodology
and the unrounded CHF income cent identity. Postgres handler fixtures exercise
USD/CHF/EUR/GBP on every affected endpoint and explicit USD versus the omitted
parameter. They use only a disposable loopback database and synthetic data.

Run pure tests with `go test ./taxapi -run '^TestFX'`. Handler fixtures require
`COSMOS_TAX_TEST_ISOLATED_DSN` set to a disposable loopback PostgreSQL URL; they
skip without it. The existing fixture helper enforces loopback and creates a
new schema per test, then drops only its own schema. Set `TAX_FX_LIVE=1` to
also run the optional public ECB archive interoperability test; it verifies all
42 supported currencies over their published history and the first archive day.

Cross-review identified four in-scope issues, fixed with regression tests:
retired-rate over-carry, availability of settled history during an ECB outage,
pre-conversion snapshot rounding, and JSON Content-Type on new FX branches.
A request to extend the parameter to report-job, US capital gains forms,
staking dashboards and commission-flow reports was outside this backend scope;
those routes remain unchanged and are not advertised as currency-enabled here.

### Acceptance results (2026-12-20)

Executed from this private worktree, without prompts, using only the disposable
loopback PostgreSQL fixture server. Success means the stated Go commands exited
zero; no production database was read or written.

- `go test ./taxapi ./tax -count=1 -timeout=23m -json`: 1,662 passing test/subtest
  results, 28 existing conditional/opt-in skips, no failures. Public ECB live
  interoperability was enabled; the taxapi package finished in 709.145 seconds.
- `go test ./taxapi -run '^(TestFX|TestSingleWalletDigestUnchanged)' -count=1`:
  24 passing test/subtest results (20 top-level tests), no skips or failures.
  This includes the 19 FX tests, the USD golden-output digest, loopback handler
  fixtures and the public ECB archive check over all 42 currencies.
- `go vet ./taxapi ./tax`: passed.
- `go test ./taxapid ./taxledger -run '^$' -count=1`: both entrypoints compiled.
- `git diff --check`: passed.

The initial broad attempt encountered a missing libz3 dependency in the
throwaway PostgreSQL JIT environment. That local test environment was repaired
and the complete suites above were rerun successfully. No persistent or
pre-existing code-test failure was found. Four in-scope review findings were
fixed and regression-tested; the scope-expansion finding remains deliberately
out of scope as listed above.

This branch is backend-only. Locale defaults, persisted account preferences,
dual-column rendering and the platform OpenAPI/llms.txt/coverage documentation
still need their site changes. No push, merge, deployment or production database
mutation is part of this change. A production sample-wallet proof is not claimed;
the reconciliation proof here uses synthetic native-Postgres endpoint fixtures.
