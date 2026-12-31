# Lot selection: FIFO and HIFO (OPS-893)

Backend contract for choosing which lots a disposal takes. FIFO stays the
default and is byte-identical to every earlier report. HIFO (highest cost
first) is a standing specific identification a report opts into when it is
created. Specific identification by hand, one disposal at a time, is designed
below but not built.

Methodology stays at v37. FIFO output, cache keys, CSV columns and JSON fields
do not change. HIFO is a new opt-in report kind, and every HIFO response says
which method it used.

## Rules that do not change

- Lots stay per wallet. A disposal only ever takes lots of its own wallet, as
  Rev. Proc. 2024-28 requires. No lots are pooled across wallets.
- Own transfers (OPS-827) still carry the sender's lots FIFO, keeping their
  acquisition dates and basis. A transfer is not a disposal, and the carry is
  what makes the receiver's lots line up with the sender's history. Only the
  receiver's later disposals pick lots by the report's method, choosing among
  its own lots and the carried ones.
- Reward moves still take the reward lot of their message. An NFT is still its
  own lot. Limit-order and stream legs are unchanged.
- Genesis lots, manual-basis lots from asset review, and reporting currency
  translations all feed the same queues, and HIFO ranks them like any other
  lot.
- A slash loss (`slash_loss`, OPS-897, methodology v44) takes the wallet's lots by
  the report's method. Its lines are kept apart from Form 8949 unless the
  request says `slash_losses=form_8949`. The slashed ATOM is fungible staked ATOM, so FIFO takes
  the oldest lot and HIFO the dearest from its start date on.
- A transfer sent and tagged gift (OPS-897, methodology v45) takes the
  wallet's lots by the report's method. Its lines are never on Form 8949; they
  are listed at `GET /gifts-given`.
- Coins paid for an NFT (methodology v46) take the wallet's lots by the
  report's method, and coins received for one open a lot.
- Commission flows (`/staking/where-atom-goes`, the commission-flow engines
  with `fifo` and `pro_rata`) are analytics about where rewards went. They do
  not identify tax lots, and this method does not touch them.

## Request contract

Two query parameters:

- `lot_method`: `fifo` (the default when absent) or `hifo`. The value is
  trimmed and case-insensitive.
- `lot_method_since`: `YYYY-MM-DD`. Required with `hifo`, refused with `fifo`.
  This is the first UTC day HIFO identifies disposals. Every disposal before it
  is identified FIFO.

They are accepted on:

- `GET /8949` and `GET /schedule-d` (the lot method changes the lines and the
  totals)
- `GET /positions` (open lots are whatever the disposals left)
- `GET /report-job`
- `GET /journal`, `GET /events` and `GET /income`, which do not use lots but
  pair own transfers through `walletRowsForRequest`. The pairing rule replays
  the lot engines, so it uses the report's method too, and all parts of one
  report agree on which transfers are paired.

Errors return 400 before any report data is read:

- either parameter supplied twice
- a `lot_method` other than `fifo` or `hifo` (`specific` is not accepted yet)
- `hifo` without `lot_method_since`
- `lot_method_since` that is not a date
- `lot_method_since` with `fifo` or with no method

### Why `lot_method_since`

An identification has to be in place before the sale. A standing HIFO order
therefore covers sales from the day it was made, never sales already reported.
With `since`, a report can switch to HIFO for 2026 while every 2025 disposal,
already filed or closed under FIFO, keeps its lines and leaves the same lots.
The backend accepts any date. The site records when the person gave the
instruction and defaults `since` to that day. It warns, or refuses, when the
person sets an earlier date (see Website follow-up).

## Output

FIFO responses keep their shape exactly: no new column, field, header or cache
key part. `TestLotMethodFIFOGolden` holds this. It is a sha256 over every Form
8949 CSV and position for 144 random multi-wallet histories (12 seeds, joint
and alone), taken on c74764e before this change.

HIFO responses add:

- Form 8949 CSV: a last column `Lot method`, set to `hifo` or `fifo` per line
  (`fifo` for lines before `since`). It comes after the optional `Chain ID`,
  so columns 0 to 9 keep their places.
- `Form8949Row.LotMethod` on every line, and the same value in the oracle's
  `lineText`, so the carry rule compares it.
- Schedule D JSON: `lot_method` and `lot_method_since`.
- Positions JSON: `lot_method` and `lot_method_since`, plus a note naming the
  method ("HIFO from <since> and FIFO before it").
- `X-Lot-Method` and `X-Lot-Method-Since` headers on `/8949`, `/schedule-d`
  and `/positions` (both CSV and JSON), so a downloaded file still records its
  method.
- `/report-job`: the cache key gains `|lots:hifo:<since>`, so a HIFO job never
  reuses or overwrites a FIFO one. The ready response gains `lot_method` and
  `lot_method_since`. The preview CSV holds no lot data, so its rows change
  only where own-transfer pairing changes.

## HIFO selection

`highestCostLot` (taxapi/lotselection.go) chooses within one wallet's queue
for one asset, which is kept in FIFO order (acquisition date, then tie):

1. Known-basis lots acquired at or before the sale, highest cost per unit
   first. Equal costs go in queue order, which is the order FIFO would take
   them, so ties are deterministic.
2. Unknown-basis lots, in queue order.
3. Lots dated after the sale (a backdated manual basis, or an acquisition the
   engine queued before a sale in the same block), in queue order.

A sale larger than the chosen lot takes it whole and picks again. A partial
take leaves the rest of the lot with its own date and cost. The holding period
on each line comes from the lot that was actually taken.

### Unknown-basis lots

A lot with no basis (a receipt from outside the wallet set, an unpriced
receipt, an undecided genesis lot) is taken only after every lot with a known
basis is gone. Its line stays `Basis unknown` with the existing note and no
basis. It is never given a basis of zero that is treated as known, and it is
never ranked by its receipt-time price, because that price is not a cost the
person can defend.

This rule is conservative. Taking known high-cost lots first keeps the report
from claiming basis it cannot prove, and unknown-basis lines still show as
items to complete. It is deterministic, so the same history always gives the
same lines.

## Carry rule under HIFO

`markOwnTransfers` keeps a carry only when the lot engines give the same
figures in every order a block's rows could have run in (order_oracle.go).
FIFO is insensitive to some orders that HIFO is not. For example, take a lot
at 3, then one block holding an acquisition at 5 and a sale: FIFO takes the
lot at 3 in either order, but HIFO takes whichever is in the queue at the
sale. So `MarkOwnTransfersWith(rows, wallets, sel)` runs the whole oracle
(`keepCarriesWith`) with the report's engines. A HIFO report may therefore
pair a transfer differently from its FIFO twin, but only where HIFO's result
really depends on an order the chain does not give. A FIFO report runs
exactly the code it ran before.

`TestLotMethodHIFOReadOrderProperty` reruns the read-order property
(TestFifteenthReadOrderProperty: 720 histories, 16,695 read orders) under
HIFO. Verdicts and carried figures do not depend on the order rows were read
in.

## How it flows

- Form 8949 and Schedule D: both engines (`engine8949`, `enginePositions`)
  call `sel.pick(q, sold)` and take the lot with `takeLot`. A FIFO report
  picks index 0 and slices `q[1:]`, exactly as before.
- Positions: the same replay, so the open lots are whatever the disposals
  left. `TestLotMethodHIFOPositionsAgree` checks that basis sold plus basis
  open equals basis acquired.
- Income, journal and exports: these use fair market value at receipt and
  disposal proceeds, so they do not change, apart from own-transfer pairing
  as above. A HIFO journal still posts proceeds at fair market value. A
  controller who books realized gain from the journal takes the gain figure
  from Form 8949 for the same method.
- Period close and scheduled closes live on the site. A close stores its
  report's method with the package and re-requests with the same parameters.
  A closed period is never recomputed under another method. `since` also
  makes reopening safe: a later year's switch to HIFO leaves the closed
  year's lines alone.
- Organizations: the method is a property of the entity's report, so every
  wallet in an entity report uses one method and one `since`. Lots are still
  per wallet within it.

## Specific identification (design only)

This is not built. It needs stable lot and disposal ids that the API does
not expose yet, and building it halfway would risk wrong lines.

- Ids: a lot is named by the row key of the row that acquired it,
  `<tx_hash>#<message_index>#<sub_index>` (tags.go `rowKey`, which needs
  `loadMessageIndexes`). A carried lot keeps its origin's row key. A split
  lot keeps its key, and the quantity says how much of it is taken. A
  disposal is named by its own row key.
- Request: `POST /8949` (and the other lot routes) with `lot_method=hifo` or
  `fifo` as the fallback, plus a JSON body:

  ```json
  {"lot_identifications": {"<disposal row key>": [{"lot": "<acquisition row key>", "quantity": "1.5"}]}}
  ```

- Validation, refused with 400 and the reason per disposal: the lot exists in
  the disposal's own wallet and asset queue at that moment (after carries); it
  was acquired at or before the sale; the quantities named do not exceed what
  is left in each lot; the total does not exceed the disposal. Whatever the
  identification leaves uncovered falls back to the report's method.
- Output: `Lot method` becomes `specific` on identified lines. The CSV and
  JSON gain `Lot id` and `Disposal id` columns. Schedule D and positions
  record that identifications were applied, plus a digest of them.
- Storage: the site keeps identifications with the saved report, dated when
  they were made, and only for disposals still open (not closed or filed).
  They are frozen with the report at close.

## Website follow-up (platform repo, not changed here)

1. `saved_reports` (and the entity report record) gain `lot_method` and
   `lot_method_since`. They are set when a report is created, default `fifo`,
   and are immutable afterward. Existing rows backfill to `fifo` with no
   `since`, so every saved report stays FIFO.
2. Creating a report offers FIFO (default) or HIFO, with an effective date
   that defaults to today. Picking a date earlier than today warns that only
   disposals made after the instruction was given qualify, and a date inside
   a closed period is refused.
3. Every call for that report passes both parameters: `/8949`,
   `/schedule-d`, `/positions`, `/report-job`, `/journal`, `/events` and
   `/income`, including scheduled and close-time calls.
4. Close schema: `scheduleDShape`, `positionsShape` and `readyReportJobShape`
   add optional string fields `lot_method` and `lot_method_since`. Today
   `unlisted()` drops them silently. `form8949Check` accepts the optional
   last `Lot method` column.
5. Lock and close packages record the method and `since`, and the package
   view shows them. A closed or locked report has no method control at all,
   so there is no toggle after the fact.
6. An organization or entity setting holds a standing instruction (method and
   effective date) that new reports default to.
7. Report pages and share views show "Lots: FIFO" or "Lots: HIFO from
   <date>" next to the methodology version.
8. Update `apps/web/app/tax/AGENTS.md` with the parameters and the
   immutability rule.

## Tests

`taxapi/lotselection_test.go` and `taxapi/lotselection_golden_test.go`:

- FIFO golden (digest over 144 histories)
- HIFO picks: highest cost first, partial lots, equal-cost ties, unknown
  basis last and flagged, short versus long term taken from the chosen lot,
  separate assets, fee disposals, the effective date boundary, and a sale
  with no lot
- same-date ties, and the tiers in `highestCostLot`
- own transfers that carry FIFO lots under HIFO
- positions agreeing with Form 8949
- a property test over the random histories: under HIFO, each wallet's units
  disposed and proceeds equal FIFO's and its open quantities match, while
  basis differs (174 wallet reports). HIFO from after every row is FIFO.
- the read-order property under HIFO
- query validation, FIFO output shape, cache key suffix, headers and fields

Run them with `go test ./tax/... ./taxapi/... ./taxledger/...`. Do not set
`GOFLAGS=-mod=mod`.

Database-gated tests read `COSMOS_TAX_TEST_DSN` and skip without it. To run
them, point it at a throwaway Postgres, never the production database on
port 15432:

```sh
docker run --rm -d --name taxtest -e POSTGRES_PASSWORD=test -p 55432:5432 postgres:16
COSMOS_TAX_TEST_DSN='postgres://postgres:test@127.0.0.1:55432/postgres?sslmode=disable' \
  go test ./db/... ./taxapi/... ./taxledger/...
docker rm -f taxtest
```

Tests that use dockertest need a Docker socket and fail with
`dial unix /var/run/docker.sock` where there is none. Those failures come
from the environment, not from this change.
