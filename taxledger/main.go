// taxledger extends the past-date balance ledger to heights the serving node
// no longer holds: it scans blocks from the archive block cache back from the
// start of the scanned span, then records validator rates for those days from
// an archive node's REST API. Both steps resume where the last run stopped.
// The scan is a dry run unless --apply, which needs a new --backup file:
// every chunk's plan is synced there before its database transaction.
//
// With -days-from it instead stores every address's holdings at the end of
// each day from -days-from to -days-to, walking back from the serving node
// (NODE_REST_API) the way the API does. It resumes an interrupted build of
// the same span.
//
// With -days-append it extends a finished build with the days after it that
// the index, the ledger scan and the validator rates cover, up to yesterday,
// rebuilding only the wallets those days can have changed.
//
// With -days-rebuild it rebuilds the stored days of the addresses the file
// lists, by address id or by address, over the whole built span, after a correction to their
// history, writing the rows it replaces, the rows it stores and a rollback
// script to -days-rebuild-out. Without -days-rebuild-write it writes only
// those files and its session is read only.
//
// With -days-deferred it builds the wallets the stored build deferred as too
// heavy to load whole (module accounts and the busiest wallets) over the
// built span, reading -days-segment blocks at a time for all of them
// together, and clears their deferral. -days-only limits it to a
// comma-separated list of those wallets.
//
// With -days-supply-backfill it sums the stored days of the built span into
// the per-day supply rollup (tax_balance_supply_days), reading the table in
// page ranges of -days-supply-backfill-pages, each one statement inside
// -days-rebuild-statement-timeout; -days-supply-backfill-write stores it.
// -days-append -days-supply-rollup then adds each appended day to it.
//
// -days-append also rebuilds the accounts whose history changed at a day
// already stored, within -days-stale-budget of its start; -days-stale-baseline
// sets the point changes are followed from.
// -days-stale-dry-run counts, read only, what the next run would queue.
// -days-hold-add keeps the listed accounts out of it until
// -days-hold-release. -days-stale-long rebuilds, with no time limit, the
// accounts whose walk the end of two hourly runs cut off. Run the hourly job
// with -days-stale-budget=0 while a one-off job writes, rather than
// suspending it: it still appends new days and queues changes.
//
// With -days-unseeded it lists, read only, the accounts a holder list or a
// range of newly indexed blocks names that have no stored day at all, and
// -days-rebuild with -days-seed builds those over the whole built span.
//
// With -commission-flows it traces every validator's withdrawn commission
// from -commission-flows-from to today and stores where it went (OPS-818).
//
// With -failed-fees-to it instead settles the fee outcome of every failed
// transaction from -floor up to that height that has none yet, reading the
// archive block cache, and records them with -failed-fees-write. Before Gaia v6 the block results carry no coin
// events, so the outcome follows from where the transaction failed.
//
// Env: DB_HOST DB_PORT DB_NAME DB_USER DB_PASS, and NODE_REST_API for
// -days-from, -days-append, -days-rebuild, -days-deferred and -commission-flows (which also reads
// ORACLE_URL for denoms).
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	indexerDB "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/taxapi"
	"github.com/spf13/viper"
	"gorm.io/gorm"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// commissionRuntimeParams is the session settings a commission flow run
// connects with. The Go driver does not read PGOPTIONS, and the flow Jobs'
// PGOPTIONS stays unapplied on purpose: with its 15 minute statement
// timeout and no parallel workers, the operator account's message event
// read failed for every validator tried.
// The trace's stop rules run the same statements thousands of times with
// very different wallets, and the driver prepares each once per connection:
// after five runs Postgres may switch to a generic plan, which for the
// deposit-sweep count scans the whole window's time index once per sender
// and ran for over an hour. Custom plans keep each wallet's own plan.
// A run's pod can end while one of its reads is still running (a deleted
// proof pod left two such reads competing with the daily shards for
// hours). client_connection_check_interval makes Postgres notice the
// closed connection between rows and cancel the read. The statement
// timeout is only a backstop against a read that never ends: two hours,
// eight times the 15 minutes the operator account's message event read
// outran with parallel workers off. Reads inside a private read snapshot
// keep their own, shorter, transaction timeout.
func commissionRuntimeParams(flows bool, version string) []string {
	if !flows {
		return nil
	}
	params := []string{"jit=off", "plan_cache_mode=force_custom_plan", "client_connection_check_interval=5000", "statement_timeout=7200000"}
	if version != "" {
		// Private full-history bitmap reads benefit from page prefetch. This
		// is a connection startup parameter, never a global database change.
		params = append(params, "effective_io_concurrency=200")
	}
	return params
}

func validateCommissionReadTimeout(flows bool, version string, timeout time.Duration) error {
	if timeout < 0 {
		return fmt.Errorf("commission read snapshot timeout must not be negative")
	}
	if timeout != 0 && (!flows || strings.TrimSpace(version) == "") {
		return fmt.Errorf("commission read snapshot timeout requires private versioned commission collection")
	}
	return nil
}

func main() {
	chain := flag.String("chain", "mainnet", "chain the ledger scan belongs to")
	cache := flag.String("cache", "/cache", "archive block cache directory for this chain")
	archive := flag.String("archive-rest", os.Getenv("ARCHIVE_REST"), "archive node REST origin for validator state")
	archiveRPC := flag.String("archive-rpc", os.Getenv("ARCHIVE_RPC"), "archive node RPC origin for staking store reads where its delegation query fails")
	floor := flag.Int64("floor", 0, "lowest height to scan back to")
	chunk := flag.Int64("chunk", 5000, "blocks recorded per database transaction")
	workers := flag.Int("workers", 16, "blocks read in parallel")
	rates := flag.Bool("rates", true, "record validator rates for the scanned days afterwards")
	daysFrom := flag.String("days-from", "", "first day (YYYY-MM-DD) of a stored balance build")
	daysTo := flag.String("days-to", "", "last day of the build, default yesterday (UTC)")
	daysBatch := flag.Int("days-batch", 2000, "addresses read per batch of the build")
	daysWorkers := flag.Int("days-workers", 8, "addresses built in parallel")
	daysAppend := flag.Bool("days-append", false, "append the finished days after the stored balance build")
	daysAppendSlash := flag.Bool("days-append-slash-scan", false, "with -days-append: then settle the slashes whose earlier state the ledger node still holds")
	daysWalkDry := flag.String("days-walkback-dry-run", "", "read only: with -days-from and -days-to (the first day of the built span), walk the wallets of -days-walkback-wallets back over those days without storing anything, and compare the last day with its stored rows; writes counts to this new directory")
	daysWalkWallets := flag.String("days-walkback-wallets", "", "file of account addresses, one per line, -days-walkback-dry-run walks")
	daysWalletLimit := flag.Duration("days-wallet-limit", 0, "a backward build's main pass (and -days-walkback-dry-run) cancels a wallet's walk past this and leaves the wallet to the tail queue; 0 walks every wallet to the end")
	daysFeedAhead := flag.Int("days-feed-ahead", 0, "a backward build lists at most this many addresses past its saved cursor while an earlier wallet is still walking; 0 sizes it from -days-workers and -days-wallet-limit")
	daysBackTail := flag.Bool("days-backward-tail", false, "build the tail queue of the unfinished backward build once its main pass is done (heavy wallets -days-tail-group at a time, -days-segment blocks and -days-readers segments at once; slow wallets -days-workers at a time), then join its days to the built span")
	daysTailGroup := flag.Int("days-tail-group", 64, "heavy wallets -days-backward-tail walks together")
	daysWalkTail := flag.Bool("days-walkback-tail", false, "-days-walkback-dry-run walks the wallets as -days-backward-tail does")
	slashScan := flag.Bool("slash-scan", false, "settle the delegator losses of the indexed slashes from -slash-scan-from to -slash-scan-to, from the state before each slash (an archive node with -archive-rest, -archive-rpc and -cache, else the ledger node)")
	slashFrom := flag.Int64("slash-scan-from", 0, "with -slash-scan: lowest slash height, exclusive")
	slashTo := flag.Int64("slash-scan-to", 0, "with -slash-scan: highest slash height, default the latest indexed block")
	daysAppendDry := flag.String("days-append-dry-run", "", "read only: plan the next append into this new directory and run the full rebuild, without storing it, for a sample of the stakers it skips and the wallets it rebuilds")
	daysAppendPreview := flag.Bool("days-append-dry-run-plan-only", false, "with a pinned past-day dry run: verify slash selection and write aggregate preview.json only, no wallet walks; does not cap archive planning")
	daysAppendSample := flag.Int("days-append-dry-run-sample", 500, "wallets of each kind -days-append-dry-run rebuilds")
	daysAppendSeed := flag.Int64("days-append-dry-run-seed", 1, "seed of the -days-append-dry-run sample")
	daysAppendNamed := flag.String("days-append-dry-run-wallets", "", "file of further account addresses, one per line, -days-append-dry-run rebuilds")
	daysAppendDay := flag.String("days-append-dry-run-day", "", "read only: with -days-append-dry-run, replay the append of this built day (YYYY-MM-DD) instead of planning the next one")
	daysAppendTip := flag.Int64("days-append-dry-run-tip-blocks", 600, "blocks past the end of -days-append-dry-run-day the replayed plan takes as the tip")
	daysAppendTimeout := flag.Duration("days-append-dry-run-statement-timeout", time.Minute, "read only: per-statement limit of -days-append-dry-run")
	daysRebuild := flag.String("days-rebuild", "", "file of address ids, account addresses or module:<name> lines for filtered module accounts, one per line, whose stored balance days are rebuilt over the built span")
	daysSeed := flag.Bool("days-seed", false, "with -days-rebuild: seed accounts that have no stored day at all over the built span, instead of rebuilding stored ones (refuses a listed account that has one)")
	daysUnseeded := flag.String("days-unseeded", "", "read only: new private file to write the unseeded accounts to, one per line: those -days-unseeded-candidates lists or blocks -days-unseeded-after-block-id to -days-unseeded-through-block-id name, with no stored day")
	daysUnseededCandidates := flag.String("days-unseeded-candidates", "", "file of account addresses, one per line, -days-unseeded checks (a holder list read from chain state)")
	daysUnseededAfter := flag.Int64("days-unseeded-after-block-id", -1, "with -days-unseeded: also check the accounts named in the blocks indexed after this block id")
	daysUnseededThrough := flag.Int64("days-unseeded-through-block-id", 0, "with -days-unseeded-after-block-id: the last block id read")
	daysRebuildTimeout := flag.Duration("days-rebuild-statement-timeout", time.Minute, "per-statement database limit for -days-rebuild and -days-invalidate-from")
	daysRebuildFrom := flag.String("days-rebuild-from", "", "first corrected UTC day for -days-rebuild; preserves all earlier rows")
	daysInvalidateFrom := flag.String("days-invalidate-from", "", "with -days-rebuild: fence these touched wallets from this UTC day before reindexing, rather than rebuilding; -days-rebuild-write applies it")
	daysInvalidateTo := flag.String("days-invalidate-to", "", "with -days-invalidate-from: the last UTC day fenced; the listed wallets are stored incomplete over those days only and every row after them is kept (each wallet needs a stored row on the next day); -days-rebuild-write applies it with both expect digests")
	daysRebuildSHA := flag.String("days-rebuild-sha256", "", "exact digest of -days-rebuild")
	daysRebuildOut := flag.String("days-rebuild-out", "", "new directory for the rebuild's before.jsonl, after.jsonl and rollback.sql")
	daysRebuildWrite := flag.Bool("days-rebuild-write", false, "replace the rows; without it the rebuild only writes its files")
	daysRebuildBefore := flag.String("days-rebuild-expect-before-sha256", "", "with -days-rebuild, store nothing unless the before.jsonl it writes has this digest")
	daysRebuildAfter := flag.String("days-rebuild-expect-after-sha256", "", "with -days-rebuild, store nothing unless the after.jsonl it writes, anchor_height fields removed, has this digest")
	daysRebuildThrough := flag.String("days-rebuild-expect-through", "", "with the -days-rebuild expect digests: compare only lines of UTC days up to this one, the last day the checked walk covered")
	daysSupply := flag.Bool("days-supply-rollup", false, "with -days-append: also store the per-day supply rollup of the appended days (tax_balance_supply_days)")
	daysStaleBudget := flag.Duration("days-stale-budget", taxapi.DefaultStaleOptions.Budget, "with -days-append: how long after its start the run rebuilds accounts whose history changed at a day already stored, a walk still going then being cut off; negative sets no limit, 0 only queues, for as long as a one-off job writes stored days or the supply rollup")
	daysStaleRows := flag.Int("days-stale-rows", taxapi.DefaultStaleOptions.Rows, "with -days-append: hold a queued account that names more event rows than this instead of rebuilding it; negative sets no limit")
	daysStaleHeld := flag.Bool("days-stale-held", false, "with -days-append: also try the queued accounts an earlier run held, but for those -days-stale-long is for")
	daysStaleLong := flag.Bool("days-stale-long", false, "rebuild the queued accounts whose walk outlasts the hourly run, with no time limit and each stored as it is done; run the hourly job with -days-stale-budget=0 meanwhile")
	daysStaleBaseline := flag.Bool("days-stale-baseline", false, "follow index changes to stored days from now on and clear the count of unnamed ones; changes before now are not looked for, so rebuild their accounts first")
	daysStaleDry := flag.Bool("days-stale-dry-run", false, "read only: print how many accounts the next -days-append would find with changed history at days already stored, and how many it would rebuild or hold by reason; takes -days-stale-rows and -days-stale-held")
	daysHold := flag.String("days-hold-add", "", "file of account addresses, one per line, whose stored days no -days-append may rebuild until -days-hold-release names them; needs -days-hold-reason and -days-hold-by, prints counts only")
	daysHoldReason := flag.String("days-hold-reason", "", "why -days-hold-add holds the accounts")
	daysHoldBy := flag.String("days-hold-by", "", "who holds them")
	daysHoldRelease := flag.String("days-hold-release", "", "file of held accounts, one per line, to release; one whose history changed meanwhile is rebuilt by the next run")
	daysSupplyBackfill := flag.Bool("days-supply-backfill", false, "sum the stored days of the built span into the per-day supply rollup; read only unless -days-supply-backfill-write")
	daysSupplyPages := flag.Int64("days-supply-backfill-pages", 20000, "table pages -days-supply-backfill reads per statement")
	daysSupplyWrite := flag.Bool("days-supply-backfill-write", false, "store the rollup -days-supply-backfill sums")
	daysSupplyQuiet := flag.String("days-supply-backfill-quiet", "", "with -days-supply-backfill: UTC minutes FROM-TO of each hour (FROM inclusive, TO exclusive) in which no statement starts, such as 19-40")
	daysDeferred := flag.Bool("days-deferred", false, "build the deferred heavy wallets over the stored balance build's span")
	daysSegment := flag.Int64("days-segment", 2000, "blocks read at a time by -days-deferred")
	daysReaders := flag.Int("days-readers", 1, "segments -days-deferred reads at once, each on its own connection")
	daysOnly := flag.String("days-only", "", "comma-separated deferred wallets -days-deferred builds, default all")
	daysWriteWait := flag.Duration("days-write-wait", time.Hour, "how long -days-deferred waits for a running append before it gives up without writing")
	flag.StringVar(&absentPath, "absent-proofs", "", "file of operator|height lines at which archive reads proved the validator did not exist")
	flag.StringVar(&absentSHA, "absent-proofs-sha256", "", "exact digest of -absent-proofs")
	flows := flag.Bool("commission-flows", false, "trace where each validator's commission went")
	flowsFrom := flag.String("commission-flows-from", "2023-01-01", "first day of the commission trace")
	flowsOnly := flag.String("commission-validators", "", "comma-separated valoper addresses to trace, default every validator")
	flowsExcept := flag.String("commission-validators-except", "", "comma-separated files of valoper lists, one per line: trace every commission validator none of them lists (the rest of a sharded run)")
	flowsWorkers := flag.Int("commission-workers", 1, "validators traced in parallel (every taxledger trace is versioned, so a job with more than one validator takes one)")
	flowsVersion := flag.String("commission-output-version", "", "required immutable output version, leaves existing serving rows untouched")
	flowsBuild := flag.String("commission-build", "", "required image digest or source build for this output version")
	flowsAsOf := flag.String("commission-as-of", "", "required exclusive end date (YYYY-MM-DD UTC) for this output version")
	flowsArchive := flag.String("commission-archive-config", "", "optional Secret-mounted probe.toml containing exact historical archive RPC")
	flowsProfile := flag.String("commission-private-profile", "", "source-bound read-only private staging profile; never enables ordinary readiness")
	flowsProfileSHA := flag.String("commission-private-profile-sha256", "", "exact immutable staging profile digest")
	flowsCorrections := flag.String("commission-source-corrections", "", "exact retained native source corrections for private commission reads only")
	flowsCorrectionsSHA := flag.String("commission-source-corrections-sha256", "", "exact immutable native correction manifest digest")
	flowsMaxHops := flag.Int("commission-max-hops", 0, "private versioned runs only: wallets followed past the receiving wallets (0 keeps the default 3); the version must name it, e.g. -hops5")
	flowsLabels := flag.String("commission-label-file", "", "private versioned runs only: an immutable label file whose digest the version names (-labels<first 12>)")
	flowsLabelsSHA := flag.String("commission-label-file-sha256", "", "exact digest of --commission-label-file")
	deriveLabels := flag.String("commission-derive-follow-labels", "", "read only: write the deposit-follow label file for --commission-flows-from to --commission-as-of to this path and exit")
	deriveTimeout := flag.Duration("commission-derive-statement-timeout", 2*time.Minute, "read only: per-query limit while deriving labels; a condition whose query hits it is recorded unmeasured")
	flowsPrefetch := flag.Int("commission-wallet-prefetch", 0, "opt-in private versioned wallets one trace reads from the index ahead of its queue, each on its own connection (0 reads each wallet only when asked; results do not depend on it)")
	flowsNodeRetry := flag.Duration("commission-node-retry", 40*time.Minute, "how long a commission flows read keeps retrying when our own node refuses, resets, times out or answers 5xx, before the job exits with nothing stored for that root (0 gives up on the first such error)")
	flowsArchiveRate := flag.Float64("commission-archive-rate", 0, "most archive requests a second this job sends, ahead or not (0 does not pace; results do not depend on it)")
	flowsArchiveAhead := flag.Int("commission-archive-ahead", 0, "archive requests this job may have in flight ahead of the trace (0 sends each only when the trace asks; results do not depend on it)")
	flowsArchiveCache := flag.String("commission-archive-cache-dir", "", "existing private directory that keeps every complete archive answer and answers a repeated request, so a rerun does not ask the archive again (empty keeps nothing; results do not depend on it)")
	flowsSharedMiB := flag.Int("commission-shared-history-mib", 0, "opt-in private versioned: share index reads across this process's traces, keeping up to this many MiB (0 shares nothing; results do not depend on it)")
	flowsHopPlan := flag.String("commission-hop-plan", "", "private versioned runs only: a file of '<hop limit> <validator>' lines, run hop limit by hop limit in file order in this process; --commission-output-version names each run with {hops}")
	flowsDryRun := flag.String("commission-dry-run-dir", "", "read only: write each versioned trace's run, rows and evidence here as <validator>.json.gz instead of saving it")
	flowsStateDir := flag.String("commission-state-dir", "", "private versioned runs only: keep each passing trace in this private directory and resume from the latest earlier one; with --commission-dry-run-dir it resumes and keeps nothing (results do not depend on it)")
	flowsAnswersDir := flag.String("commission-answers-dir", "", "private versioned runs only, in place of --commission-state-dir: keep the index answers of each trace in this private directory, shared by every day and shard, and read the unchanged ones of earlier runs there instead of the index (results do not depend on it)")
	flowsAnswersVerify := flag.Bool("commission-answers-verify", false, "with --commission-answers-dir: read every reused answer from the index too and fail a trace on the first difference")
	flowsStateAccept := flag.String("commission-state-accept-builds", "", "comma-separated earlier builds whose saved traces this build may resume (their rules must match this build's)")
	flowsDryRunKeep := flag.Bool("commission-dry-run-keep-state", false, "with --commission-dry-run-dir and --commission-state-dir or --commission-answers-dir: keep each passing trace's state in the state directory as a stored run would, to make a resume proof's prior trace; still writes nothing to the database")
	flowsDaily := flag.String("commission-daily-inputs-dir", "", "daily generation: derive the --commission-as-of profile and source corrections from the served base files into this private directory and name the version from them (needs --commission-state-dir or --commission-answers-dir, no --commission-output-version)")
	flowsReadTimeout := flag.Duration("commission-read-snapshot-timeout", 0, "opt-in private versioned read snapshot deadline (0 keeps 30s; does not change public API reads)")
	failedTo := flag.Int64("failed-fees-to", 0, "record failed-tx fee outcomes from -floor below this height, then stop")
	failedWrite := flag.Bool("failed-fees-write", false, "write the outcomes -failed-fees-to settles; without it the run only counts them")
	feeFix := flag.String("failed-fees-correct", "", "file of failed transaction ids, one per line, whose stored \"charged nothing\" outcomes are reread from the cached block their row is dated at and corrected when it shows a charge")
	feeFixSHA := flag.String("failed-fees-correct-sha256", "", "exact digest of -failed-fees-correct")
	feeFixOut := flag.String("failed-fees-correct-out", "", "new directory for the correction's before.jsonl, after.jsonl and rollback.sql")
	feeFixWrite := flag.Bool("failed-fees-correct-write", false, "update the rows; without it the correction only writes its files")
	feeFixBefore := flag.String("failed-fees-correct-expect-before-sha256", "", "store nothing unless the correction's before.jsonl has this digest")
	feeFixAfter := flag.String("failed-fees-correct-expect-after-sha256", "", "store nothing unless the correction's after.jsonl has this digest")
	recheck := flag.Bool("recheck-holes", false, "recheck recorded index holes against cached blocks (dry run unless --apply)")
	apply := flag.Bool("apply", false, "apply an index-hole recheck or a ledger scan back, requires --backup")
	backup := flag.String("backup", "", "new private JSONL backup file on durable storage for an index-hole recheck or a ledger scan back")
	repeated := flag.Bool("repeated-inclusions", false, "date transactions the chain included twice at the copy that took effect and clear the holes this proves (dry run unless --apply)")
	repeatedHeights := flag.String("hole-heights", "", "comma-separated recorded hole heights for --repeated-inclusions, default every uncleared hole")
	compareHeights := flag.String("compare-heights", "", "comma-separated hole heights whose accounts --repeated-inclusions also rebuilds the way the API answers and compares with chain state")
	compareAccounts := flag.Int("compare-accounts", 1, "accounts compared per --compare-heights hole")
	flag.Parse()
	var daily *taxapi.CommissionDailyInputs
	if *flowsDaily != "" {
		if !*flows || *flowsVersion != "" || (*flowsStateDir == "" && *flowsAnswersDir == "") || *flowsHopPlan != "" || *flowsLabels != "" || *flowsMaxHops != 10 {
			log.Fatal("a daily generation names its own version, keeps its trace state and traces 10 hops with the served rules")
		}
		asOf, err := time.Parse(time.DateOnly, *flowsAsOf)
		if err != nil {
			log.Fatalf("-commission-as-of: %v", err)
		}
		if *flowsProfileSHA != taxapi.CommissionDailyBaseProfile || *flowsCorrectionsSHA != taxapi.CommissionDailyBaseCorrections {
			log.Fatal("a daily generation derives only from the served profile and source corrections")
		}
		d, err := taxapi.DeriveCommissionDailyInputs(*flowsProfile, *flowsCorrections, asOf, *flowsDaily)
		if err != nil {
			log.Fatal(err)
		}
		daily = &d
		*flowsVersion = d.Version
		log.Printf("commission daily generation %s", d.Version)
	}
	if (*flowsProfile != "" || *flowsProfileSHA != "") && (!*flows || strings.TrimSpace(*flowsVersion) == "" || *flowsProfile == "" || *flowsProfileSHA == "") {
		log.Fatal("private profile requires versioned commission collection and exact digest")
	}
	if (*flowsCorrections != "" || *flowsCorrectionsSHA != "") && (!*flows || strings.TrimSpace(*flowsVersion) == "" || *flowsProfile == "" || *flowsCorrections == "" || *flowsCorrectionsSHA == "") {
		log.Fatal("native source corrections require exact manifests and private versioned commission collection")
	}
	if err := validateCommissionReadTimeout(*flows, *flowsVersion, *flowsReadTimeout); err != nil {
		log.Fatal(err)
	}
	if *flowsPrefetch != 0 && (!*flows || strings.TrimSpace(*flowsVersion) == "") {
		log.Fatal("commission wallet prefetch requires private versioned commission collection")
	}
	otherOp := *flows || *daysAppend || *daysFrom != "" || *failedTo > 0 || *deriveLabels != "" || *feeFix != ""
	if err := validateBalanceRebuildFlags(*daysRebuild, *daysRebuildFrom, *daysInvalidateFrom, *daysInvalidateTo, otherOp || *recheck || *repeated || *daysDeferred || *daysAppendDry != "" || *apply || *backup != "", *daysRebuildBefore, *daysRebuildAfter); err != nil {
		log.Fatal(err)
	}
	if *feeFix != "" && (*flows || *daysAppend || *daysFrom != "" || *failedTo > 0 || *deriveLabels != "" || *daysRebuild != "" || *daysDeferred) {
		log.Fatal("-failed-fees-correct cannot be combined with another ledger operation")
	}
	if *daysAppendDry != "" && (otherOp || *recheck || *repeated || *daysRebuild != "" || *daysDeferred || *apply || *backup != "") {
		log.Fatal("-days-append-dry-run cannot be combined with another ledger operation")
	}
	if err := validateAppendPreviewFlags(*daysAppendPreview, *daysAppendDry, *daysAppendDay, *daysAppendTip); err != nil {
		log.Fatal(err)
	}
	if *repeated && (otherOp || *recheck) {
		log.Fatal("--repeated-inclusions cannot be combined with another ledger operation")
	}
	if (*apply || *backup != "") && otherOp {
		log.Fatal("--apply and --backup are only supported with --recheck-holes, --repeated-inclusions or the ledger scan back")
	}
	if *recheck && otherOp {
		log.Fatal("--recheck-holes cannot be combined with another ledger operation")
	}
	if *apply && *backup == "" {
		log.Fatal("--apply requires --backup on durable storage")
	}
	if *flowsSharedMiB != 0 && (!*flows || strings.TrimSpace(*flowsVersion) == "" || *flowsSharedMiB < 0) {
		log.Fatal("commission shared history requires private versioned commission collection and a positive size")
	}
	exceptSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "commission-validators-except" {
			exceptSet = true
		}
	})
	if exceptSet && strings.TrimSpace(*flowsExcept) == "" {
		log.Fatal("--commission-validators-except names no shard list; an empty value would trace every validator")
	}
	if *flowsExcept != "" && (!*flows || *flowsOnly != "" || *flowsHopPlan != "") {
		log.Fatal("--commission-validators-except takes the place of --commission-validators and --commission-hop-plan")
	}
	if *flowsHopPlan != "" && (!*flows || !strings.Contains(*flowsVersion, "{hops}") || *flowsOnly != "" || *flowsMaxHops != 0) {
		log.Fatal("commission hop plan requires private versioned commission collection, {hops} in the version, and no --commission-only or --commission-max-hops")
	}

	// The commission trace runs thousands of small per-wallet queries whose
	// plans cross jit_above_cost; JIT compiling each took about 1 s for 40 ms
	// of work. The repeated-inclusion repair reads the same way, one account
	// and one block at a time. Session-only, so other jobs and the API keep
	// their settings.
	runtime := commissionRuntimeParams(*flows, *flowsVersion)
	if *repeated {
		runtime = append(runtime, "jit=off")
	}
	// The deferred build's segment reads take 2 to 4 s; their row estimates
	// are far off, so JIT compiled over 100 functions a read for about a
	// second of the time.
	if *daysDeferred {
		runtime = append(runtime, "jit=off")
	}
	// A build of days, and its walk-back dry run, read each wallet with the
	// same small queries; with JIT on, compiling the candidate and event
	// reads cost about 3.5 s of Postgres CPU per wallet for 0.1 s of work.
	if *daysFrom != "" {
		runtime = append(runtime, "jit=off", "application_name=taxledger-days")
	}
	if *daysBackTail {
		if otherOp || *daysFrom != "" || *daysDeferred || *daysAppendDry != "" || *daysAppend || *daysRebuild != "" || *apply || *backup != "" {
			log.Fatal("-days-backward-tail cannot be combined with another ledger operation")
		}
		runtime = append(runtime, "jit=off", "application_name=taxledger-days-tail")
	}
	if *flowsDryRun != "" {
		if !*flows || strings.TrimSpace(*flowsVersion) == "" {
			log.Fatal("a dry run requires versioned commission collection")
		}
		runtime = append(runtime, "default_transaction_read_only=on")
	}
	if *deriveLabels != "" {
		runtime = append(runtime, "default_transaction_read_only=on", fmt.Sprintf("statement_timeout=%d", deriveTimeout.Milliseconds()), "plan_cache_mode=force_custom_plan")
	}
	if *daysSeed && (*daysRebuild == "" || *daysRebuildFrom != "" || *daysInvalidateFrom != "") {
		log.Fatal("-days-seed seeds the whole built span of a -days-rebuild list")
	}
	if *daysUnseeded != "" && (otherOp || *daysRebuild != "" || *daysDeferred || *daysAppendDry != "" || *recheck || *repeated || *apply || *backup != "") {
		log.Fatal("-days-unseeded cannot be combined with another ledger operation")
	}
	if *daysUnseeded != "" {
		runtime = append(runtime, "default_transaction_read_only=on", fmt.Sprintf("statement_timeout=%d", daysRebuildTimeout.Milliseconds()))
	}
	if *daysStaleHeld && !*daysAppend && !*daysStaleDry {
		log.Fatal("-days-stale-held belongs to -days-append or -days-stale-dry-run")
	}
	if err := validateStaleFlags(*daysStaleDry, *daysStaleBaseline, *daysStaleLong, *daysHold, *daysHoldRelease, *daysHoldReason, *daysHoldBy,
		otherOp || *slashScan || *daysBackTail || *daysRebuild != "" || *daysDeferred || *daysAppendDry != "" || *daysUnseeded != "" || *daysSupplyBackfill || *recheck || *repeated || *apply || *backup != ""); err != nil {
		log.Fatal(err)
	}
	if *daysStaleDry {
		runtime = append(runtime, "default_transaction_read_only=on", fmt.Sprintf("statement_timeout=%d", daysRebuildTimeout.Milliseconds()))
	}
	if *daysStaleBaseline && *daysAppend {
		log.Fatal("-days-stale-baseline runs on its own, not with -days-append")
	}
	if *daysSupply && !*daysAppend {
		log.Fatal("-days-supply-rollup belongs to -days-append")
	}
	if *daysSupplyQuiet != "" && !*daysSupplyBackfill {
		log.Fatal("-days-supply-backfill-quiet needs -days-supply-backfill")
	}
	if *daysSupplyWrite && !*daysSupplyBackfill {
		log.Fatal("-days-supply-backfill-write belongs to -days-supply-backfill")
	}
	if *daysSupplyBackfill && (otherOp || *daysRebuild != "" || *daysDeferred || *daysAppendDry != "" || *daysUnseeded != "" || *recheck || *repeated || *apply || *backup != "") {
		log.Fatal("-days-supply-backfill cannot be combined with another ledger operation")
	}
	if *daysSupplyBackfill {
		runtime = append(runtime, fmt.Sprintf("statement_timeout=%d", daysRebuildTimeout.Milliseconds()))
		if !*daysSupplyWrite {
			runtime = append(runtime, "default_transaction_read_only=on")
		}
	}
	if *daysRebuild != "" {
		if *daysRebuildTimeout < time.Millisecond {
			log.Fatal("-days-rebuild-statement-timeout must be at least 1ms")
		}
		if *daysRebuildThrough != "" {
			if _, err := time.Parse(time.DateOnly, *daysRebuildThrough); err != nil {
				log.Fatal("-days-rebuild-expect-through must be YYYY-MM-DD")
			}
			if *daysRebuildBefore == "" || *daysRebuildAfter == "" {
				log.Fatal("-days-rebuild-expect-through limits the two expect digests and needs both")
			}
		}
		runtime = append(runtime, fmt.Sprintf("statement_timeout=%d", daysRebuildTimeout.Milliseconds()))
		if !*daysRebuildWrite {
			runtime = append(runtime, "default_transaction_read_only=on")
		}
	}
	if *feeFix != "" && !*feeFixWrite {
		runtime = append(runtime, "default_transaction_read_only=on")
	}
	if *daysAppendDry != "" {
		runtime = append(runtime, "default_transaction_read_only=on", fmt.Sprintf("statement_timeout=%d", daysAppendTimeout.Milliseconds()))
	}
	if *daysWalkDry != "" {
		if *daysFrom == "" || *daysTo == "" || *daysWalkWallets == "" {
			log.Fatal("-days-walkback-dry-run needs -days-from, -days-to and -days-walkback-wallets")
		}
		if *daysAppendDry != "" || *daysAppend || *daysRebuild != "" || *daysDeferred || *flows || *apply {
			log.Fatal("-days-walkback-dry-run cannot be combined with another ledger operation")
		}
		runtime = append(runtime, "default_transaction_read_only=on", fmt.Sprintf("statement_timeout=%d", daysAppendTimeout.Milliseconds()))
	}
	db, err := indexerDB.PostgresDbConnect(
		env("DB_HOST", "localhost"),
		env("DB_PORT", "5432"),
		env("DB_NAME", "indexer"),
		env("DB_USER", "postgres"),
		env("DB_PASS", "postgres"),
		env("DB_LOG_LEVEL", "warn"),
		runtime...,
	)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	if *daysFrom != "" || *daysBackTail {
		// Every worker keeps its session, so the build does not open and
		// close a backend for most of its queries.
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.SetMaxIdleConns(2**daysWorkers + *daysReaders + 4)
		}
	}
	if *deriveLabels != "" {
		deriveFollowLabels(db, *chain, *flowsFrom, *flowsAsOf, *deriveLabels)
		return
	}
	if *flows {
		var profile *taxapi.CommissionPrivateProfile
		if daily != nil {
			profile = daily.Profile
		} else if *flowsProfile != "" || *flowsProfileSHA != "" {
			profile, err = taxapi.LoadCommissionPrivateProfile(*flowsProfile, *flowsProfileSHA)
			if err != nil {
				log.Fatal(err)
			}
		}
		var corrections *taxapi.CommissionSourceCorrections
		if daily != nil {
			corrections = daily.Corrections
		} else if *flowsCorrections != "" {
			corrections, err = taxapi.LoadCommissionSourceCorrections(*flowsCorrections, *flowsCorrectionsSHA)
			if err != nil {
				log.Fatal(err)
			}
		}
		var labels *taxapi.CommissionLabelFile
		if *flowsLabels != "" || *flowsLabelsSHA != "" {
			if *flowsProfile == "" {
				log.Fatal("a label file requires private versioned commission collection")
			}
			labels, err = taxapi.LoadCommissionLabelFile(*flowsLabels, *flowsLabelsSHA, *chain)
			if err != nil {
				log.Fatal(err)
			}
		}
		var shared *taxapi.CommissionSharedHistory
		if *flowsSharedMiB > 0 {
			shared = taxapi.NewCommissionSharedHistory(int64(*flowsSharedMiB) << 20)
		}
		runs := []commissionHopRun{{hops: *flowsMaxHops, only: *flowsOnly, version: *flowsVersion}}
		if *flowsHopPlan != "" {
			if runs, err = readCommissionHopPlan(*flowsHopPlan, *flowsVersion); err != nil {
				log.Fatal(err)
			}
		}
		if *flowsDryRunKeep && (*flowsDryRun == "" || (*flowsStateDir == "" && *flowsAnswersDir == "")) {
			log.Fatal("--commission-dry-run-keep-state needs --commission-dry-run-dir and --commission-state-dir or --commission-answers-dir")
		}
		state := commissionState{dir: *flowsStateDir, answers: *flowsAnswersDir, verify: *flowsAnswersVerify, keep: *flowsDryRunKeep}
		if (*flowsStateDir != "" || *flowsAnswersDir != "") && profile == nil {
			log.Fatal("commission trace state requires private versioned commission collection")
		}
		for _, b := range strings.Split(*flowsStateAccept, ",") {
			if b = strings.TrimSpace(b); b != "" {
				state.accept = append(state.accept, b)
			}
		}
		var failed []string
		var except map[string]bool
		if *flowsExcept != "" {
			if except, err = readCommissionShardLists(*flowsExcept); err != nil {
				log.Fatal(err)
			}
		}
		for _, r := range runs {
			if err := commissionFlows(db, *chain, *flowsFrom, r.only, except, *flowsWorkers, r.version, *flowsBuild, *flowsAsOf, *flowsArchive, *flowsReadTimeout, profile, corrections, labels, r.hops, *flowsPrefetch, shared, *flowsDryRun, state, *flowsNodeRetry, taxapi.CommissionArchiveOptions{Rate: *flowsArchiveRate, Ahead: *flowsArchiveAhead, CacheDir: *flowsArchiveCache}); err != nil {
				if taxapi.CommissionSourceDown(err) {
					log.Fatalf("commission flows: %s: %v", r.version, err)
				}
				log.Printf("commission flows: %s: %v", r.version, err)
				failed = append(failed, r.version)
			}
			if shared != nil {
				hits, misses, evicted, bytes := shared.Stats()
				log.Printf("commission shared history after %s: %d hits, %d reads, %d dropped, %d MiB kept", r.version, hits, misses, evicted, bytes>>20)
			}
		}
		if len(failed) > 0 {
			log.Fatalf("commission flows failed: %s", strings.Join(failed, ", "))
		}
		return
	}
	if *daysAppendDry != "" {
		var past *taxapi.AppendDryRunPast
		if *daysAppendDay != "" {
			day, err := time.Parse(time.DateOnly, *daysAppendDay)
			if err != nil {
				log.Fatalf("-days-append-dry-run-day: %v", err)
			}
			past = &taxapi.AppendDryRunPast{Day: day, TipBlocks: *daysAppendTip}
		}
		dryRunAppend(db, *chain, *daysAppendDry, *daysAppendNamed, past, *daysAppendSample, *daysWorkers, *daysAppendSeed, *daysAppendPreview)
		return
	}
	if *daysAppend {
		appendDays(db, *chain, *daysWorkers, appendDaysOptions{Supply: *daysSupply, SlashScan: *daysAppendSlash, Stale: taxapi.StaleOptions{Budget: *daysStaleBudget, Rows: *daysStaleRows, Held: *daysStaleHeld}})
		return
	}
	if *daysStaleLong {
		rebuildLongDays(db, *chain, *daysWorkers)
		return
	}
	if *daysStaleDry {
		dryRunStale(db, *chain, taxapi.StaleOptions{Rows: *daysStaleRows, Held: *daysStaleHeld})
		return
	}
	if *daysHold != "" || *daysHoldRelease != "" {
		holdDays(db, *chain, *daysHold, *daysHoldRelease, *daysHoldReason, *daysHoldBy)
		return
	}
	if *daysStaleBaseline {
		if err := taxapi.BalanceHistoryMigrate(db); err != nil {
			log.Fatalf("migrate: %v", err)
		}
		if err := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset).StaleBaseline(*chain, log.Printf); err != nil {
			log.Fatalf("balance days: %v", err)
		}
		return
	}
	if *daysSupplyBackfill {
		if *daysSupplyQuiet != "" {
			from, to, err := quietMinutes(*daysSupplyQuiet)
			if err != nil {
				log.Fatalf("-days-supply-backfill-quiet: %v", err)
			}
			taxapi.SupplyBackfillWait = func() { waitQuiet(from, to, time.Now, time.Sleep, log.Printf) }
		}
		backfillSupply(db, *chain, *daysSupplyPages, *daysSupplyWrite)
		return
	}
	if *daysUnseeded != "" {
		unseededDays(db, *chain, *daysUnseeded, *daysUnseededCandidates, *daysUnseededAfter, *daysUnseededThrough)
		return
	}
	if *slashScan {
		scanSlashes(db, *chain, *slashFrom, *slashTo, *cache, *archive, *archiveRPC)
		return
	}
	if *daysRebuild != "" {
		rebuildDays(db, *chain, *daysRebuild, *daysRebuildSHA, *daysRebuildOut, *daysRebuildFrom, *daysInvalidateFrom, *daysInvalidateTo, *daysWorkers, *daysRebuildWrite, *daysSeed, taxapi.RebuildExpect{Before: *daysRebuildBefore, After: *daysRebuildAfter, Through: *daysRebuildThrough})
		return
	}
	if *daysDeferred {
		deferredDays(db, *chain, *daysSegment, *daysReaders, *daysOnly, *daysWriteWait)
		return
	}
	if *daysBackTail {
		backwardTail(db, *chain, *daysSegment, *daysReaders, *daysTailGroup, *daysWorkers)
		return
	}
	if *daysWalkDry != "" {
		walkBackDryRun(db, *chain, *daysFrom, *daysTo, *daysWalkWallets, *daysWalkDry, *daysWorkers, *daysReaders, taxapi.WalkBackOptions{Limit: *daysWalletLimit, Tail: *daysWalkTail, Group: *daysTailGroup})
		return
	}
	if *daysFrom != "" {
		buildDays(db, *chain, *daysFrom, *daysTo, *daysBatch, *daysWorkers, *daysWalletLimit, *daysFeedAhead)
		return
	}
	node, err := taxapi.NewArchiveLedgerNode(*cache, *archive)
	if err != nil {
		log.Fatal(err)
	}
	if *archiveRPC != "" {
		if err := node.UseArchiveRPC(*archiveRPC); err != nil {
			log.Fatal(err)
		}
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	if *feeFix != "" {
		expect := taxapi.RebuildExpect{Before: *feeFixBefore, After: *feeFixAfter}
		correctFailedFees(*feeFix, *feeFixSHA, *feeFixOut, *feeFixWrite, expect, func(ids []uint, before, after, rollback io.Writer) (taxapi.FailedFeeCorrection, error) {
			return srv.CorrectFailedTxFees(*chain, node, ids, *feeFixWrite, before, after, rollback, expect, log.Printf)
		})
		return
	}
	if *failedTo > 0 {
		n, err := srv.RecordFailedTxFees(*chain, node, *floor, *failedTo, *chunk, *workers, *failedWrite, log.Printf)
		if err != nil {
			log.Fatalf("failed-tx fees: %v", err)
		}
		log.Printf("failed-tx fees: %d charged, %d charged nothing, %d left unsettled (write=%v)", n.Charged, n.Uncharged, n.Unsettled, *failedWrite)
		return
	}
	if *repeated {
		useAbsent(srv)
		hs, err := heightList(*repeatedHeights)
		if err != nil {
			log.Fatal(err)
		}
		cs, err := heightList(*compareHeights)
		if err != nil {
			log.Fatal(err)
		}
		sum, err := srv.RepairRepeatedInclusions(*chain, node, taxapi.RepeatedInclusionsOptions{Apply: *apply, BackupPath: *backup, Heights: hs, Compare: cs, CompareAccounts: *compareAccounts, Workers: *workers}, log.Printf)
		if out, jerr := json.Marshal(sum); jerr == nil {
			log.Printf("repeated inclusions summary: %s", out)
		}
		if err != nil {
			log.Fatalf("repeated inclusions: %v", err)
		}
		if !*apply {
			log.Printf("repeated inclusions: dry run, nothing written")
		}
		return
	}
	if *recheck {
		if _, _, err := srv.RecheckIndexHoles(*chain, node, taxapi.RecheckIndexHolesOptions{Apply: *apply, BackupPath: *backup}, log.Printf); err != nil {
			log.Fatalf("index holes: %v", err)
		}
		return
	}
	from, sum, err := srv.ExtendLedgerScanBack(*chain, node, *floor, *chunk, *workers, taxapi.LedgerBackOptions{Apply: *apply, BackupPath: *backup}, log.Printf)
	if out, jerr := json.Marshal(sum); jerr == nil {
		log.Printf("ledger scan back summary: %s", out)
	}
	switch {
	case errors.Is(err, taxapi.ErrLedgerScanUnindexed):
		log.Printf("ledger scan back: stopped at the span start %d: %v", from, err)
	case err != nil:
		log.Fatalf("ledger scan back: stopped at the span start %d: %v", from, err)
	default:
		log.Printf("ledger scan back: span starts at the floor %d", from)
	}
	if !*apply {
		log.Printf("ledger scan back: dry run, nothing written; validator rates are recorded only with --apply")
		return
	}
	if *rates {
		if err := srv.BackfillValidatorRates(*chain, node, log.Printf); err != nil {
			log.Fatalf("validator rates: %v", err)
		}
		log.Printf("validator rates: recorded for every scanned day")
	}
}

func buildDays(db *gorm.DB, chain, fromText, toText string, batch, workers int, walletLimit time.Duration, feedAhead int) {
	from, err := time.Parse(time.DateOnly, fromText)
	if err != nil {
		log.Fatalf("-days-from: %v", err)
	}
	to := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	if toText != "" {
		if to, err = time.Parse(time.DateOnly, toText); err != nil {
			log.Fatalf("-days-to: %v", err)
		}
	}
	if err := taxapi.BalanceHistoryMigrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	srv.SetBackwardWalletLimit(walletLimit)
	srv.SetBackwardFeedAhead(feedAhead)
	go backwardHeartbeat("main")
	if err := srv.BuildBalanceDays(chain, "cosmos", node, from, to, batch, workers, log.Printf); err != nil {
		log.Fatalf("balance days: %v", err)
	}
}

func walkBackDryRun(db *gorm.DB, chain, fromText, toText, walletsPath, dir string, workers, readers int, opts taxapi.WalkBackOptions) {
	from, err := time.Parse(time.DateOnly, fromText)
	if err != nil {
		log.Fatalf("-days-from: %v", err)
	}
	to, err := time.Parse(time.DateOnly, toText)
	if err != nil {
		log.Fatalf("-days-to: %v", err)
	}
	raw, err := os.ReadFile(walletsPath)
	if err != nil {
		log.Fatal(err)
	}
	named := strings.Fields(string(raw))
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	srv.SetSegmentReaders(readers)
	go backwardHeartbeat("dryrun")
	if _, err := srv.DryRunWalkBack(chain, node, from, to, named, workers, dir, opts, log.Printf); err != nil {
		log.Fatalf("balance days walk-back dry run: %v", err)
	}
}

func rebuildDays(db *gorm.DB, chain, idsPath, wantSHA, outDir, fromText, invalidateText, invalidateToText string, workers int, write, seed bool, expect taxapi.RebuildExpect) {
	raw, err := os.ReadFile(idsPath)
	if err != nil {
		log.Fatal(err)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(raw)); wantSHA == "" || sum != wantSHA {
		log.Fatalf("-days-rebuild digest %s does not match -days-rebuild-sha256", sum)
	}
	var ids []int64
	var listed []string
	for n, line := range strings.Fields(string(raw)) {
		if strings.HasPrefix(line, "cosmos1") {
			listed = append(listed, line)
			continue
		}
		if name, ok := strings.CutPrefix(line, "module:"); ok {
			a := taxapi.FilteredModuleAddress(chain, name)
			if a == "" {
				log.Fatalf("-days-rebuild: line %d names no module account the index filters", n+1)
			}
			listed = append(listed, a)
			continue
		}
		id, err := strconv.ParseInt(line, 10, 64)
		if err != nil || id <= 0 {
			log.Fatalf("-days-rebuild: line %d is neither an address id nor an account address", n+1)
		}
		ids = append(ids, id)
	}
	if outDir == "" {
		log.Fatal("-days-rebuild requires -days-rebuild-out")
	}
	if err := os.Mkdir(outDir, 0o700); err != nil {
		log.Fatal(err)
	}
	create := func(name string) *os.File {
		f, err := os.OpenFile(filepath.Join(outDir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		return f
	}
	before, after, rollback := create("before.jsonl"), create("after.jsonl"), create("rollback.sql")
	files := []*os.File{before, after, rollback}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	var r taxapi.BalanceRebuild
	if seed && len(ids) > 0 {
		log.Fatal("-days-seed lists account addresses, not address ids")
	}
	if seed {
		node, nerr := taxapi.NewLedgerNode()
		if nerr != nil {
			log.Fatal(nerr)
		}
		r, err = srv.SeedBalanceDaysFor(chain, "cosmos", node, listed, workers, write, before, after, rollback, expect, log.Printf)
	} else if invalidateToText != "" {
		from, _ := time.Parse(time.DateOnly, invalidateText)
		to, _ := time.Parse(time.DateOnly, invalidateToText)
		rollup := create("rollup.jsonl")
		files = append(files, rollup)
		r, err = srv.FenceBalanceSpanFor(chain, "cosmos", ids, listed, from, to, write, before, after, rollback, rollup, expect)
	} else if invalidateText != "" {
		from, _ := time.Parse(time.DateOnly, invalidateText)
		r, err = srv.InvalidateBalanceDaysFor(chain, "cosmos", ids, listed, from, write, before, after, rollback)
	} else {
		var from time.Time
		if fromText != "" {
			from, _ = time.Parse(time.DateOnly, fromText)
		}
		node, nerr := taxapi.NewLedgerNode()
		if nerr != nil {
			log.Fatal(nerr)
		}
		r, err = srv.RebuildBalanceDaysFrom(chain, "cosmos", node, ids, listed, from, workers, write, before, after, rollback, expect, log.Printf)
	}
	for _, f := range files {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	if err != nil {
		log.Fatalf("balance rebuild: %v", err)
	}
	if invalidateToText != "" {
		log.Printf("span fence supply rollup: %d days corrected, %d fenced days without a rollup row", r.RollupDays, r.RollupMissing)
	}
	log.Printf("balance rebuild: %d addresses, %s to %s, %d rows before, %d after, written=%v", r.Addresses, r.From.Format(time.DateOnly), r.To.Format(time.DateOnly), r.Before, r.After, r.Written)
}

// correctFailedFees reads the listed failed transaction ids and corrects
// their stored fee outcomes (taxapi.CorrectFailedTxFees).
func correctFailedFees(idsPath, wantSHA, outDir string, write bool, expect taxapi.RebuildExpect, run func(ids []uint, before, after, rollback io.Writer) (taxapi.FailedFeeCorrection, error)) {
	raw, err := os.ReadFile(idsPath)
	if err != nil {
		log.Fatal(err)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(raw)); wantSHA == "" || sum != wantSHA {
		log.Fatalf("-failed-fees-correct digest %s does not match -failed-fees-correct-sha256", sum)
	}
	var ids []uint
	for n, line := range strings.Fields(string(raw)) {
		id, err := strconv.ParseUint(line, 10, 64)
		if err != nil || id == 0 {
			log.Fatalf("-failed-fees-correct: line %d is not a transaction id", n+1)
		}
		ids = append(ids, uint(id))
	}
	if outDir == "" {
		log.Fatal("-failed-fees-correct requires -failed-fees-correct-out")
	}
	if write && (expect.Before == "" || expect.After == "") {
		log.Fatal("-failed-fees-correct-write requires both expect digests")
	}
	if err := os.Mkdir(outDir, 0o700); err != nil {
		log.Fatal(err)
	}
	create := func(name string) *os.File {
		f, err := os.OpenFile(filepath.Join(outDir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		return f
	}
	before, after, rollback := create("before.jsonl"), create("after.jsonl"), create("rollback.sql")
	r, err := run(ids, before, after, rollback)
	for _, f := range []*os.File{before, after, rollback} {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	if err != nil {
		log.Fatalf("failed-fee correction: %v", err)
	}
	walk := create("wallets.txt")
	for _, a := range r.Walk {
		if _, err := fmt.Fprintln(walk, a); err != nil {
			log.Fatal(err)
		}
	}
	if err := walk.Close(); err != nil {
		log.Fatal(err)
	}
	log.Printf("failed-fee correction: %d listed, %d corrected, %d wallets to walk again, %d ready reports marked stale, written=%v", r.Listed, r.Corrected, r.Wallets, r.StaleMarked, r.Written)
}

var absentPath, absentSHA string

// useAbsent hands srv the proved validator absences named by -absent-proofs.
func useAbsent(srv *taxapi.Server) {
	if absentPath == "" && absentSHA == "" {
		return
	}
	absent, err := taxapi.LoadAbsentProofs(absentPath, absentSHA)
	if err != nil {
		log.Fatal(err)
	}
	srv.UseAbsentProofs(absent)
	log.Printf("absent proofs: %d validator heights", len(absent))
}

type appendDaysOptions struct {
	Supply    bool
	SlashScan bool
	Stale     taxapi.StaleOptions
}

func appendDays(db *gorm.DB, chain string, workers int, opts appendDaysOptions) {
	if err := taxapi.BalanceHistoryMigrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	srv.SetSupplyRollup(opts.Supply)
	srv.SetStaleOptions(opts.Stale)
	through := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	appendRun := srv.AppendBalanceDays
	if opts.SlashScan {
		appendRun = srv.AppendBalanceDaysWithSlashScan
	}
	// The run logs its own error, so its counts stay the last line.
	if appendRun(chain, "cosmos", node, through, workers, log.Printf) != nil {
		os.Exit(1)
	}
}

// rebuildLongDays rebuilds the accounts the hourly run leaves to a job.
func rebuildLongDays(db *gorm.DB, chain string, workers int) {
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	if srv.RebuildStaleLong(chain, node, workers, log.Printf) != nil {
		os.Exit(1)
	}
}

// scanSlashes settles slash losses for a span of slash heights. The daily
// append does the same for the slashes in the days it appends.
func scanSlashes(db *gorm.DB, chain string, lo, hi int64, cache, archiveREST, archiveRPC string) {
	// The archive origins are credentials: a transport error names its URL,
	// so every error is logged with them masked.
	redact := func(err error) string {
		msg := err.Error()
		for _, o := range []string{archiveRPC, archiveREST} {
			if o = strings.TrimRight(o, "/"); o != "" {
				msg = strings.ReplaceAll(msg, o, "archive")
			}
		}
		return msg
	}
	node, err := taxapi.NewSlashScanNode(cache, archiveREST, archiveRPC)
	if err != nil {
		log.Fatal(redact(err))
	}
	if hi == 0 {
		hi = 1<<63 - 1
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	n, err := srv.ScanSlashes(chain, node, lo, hi, log.Printf)
	if err != nil {
		log.Fatalf("slash scan: %s", redact(err))
	}
	log.Printf("slash scan: %d slashes settled exactly", n)
}

// dryRunAppend plans the next append and checks its plan against the full
// rebuild, through a connection that cannot write.
func dryRunAppend(db *gorm.DB, chain, dir, namedPath string, past *taxapi.AppendDryRunPast, sample, workers int, seed int64, preview bool) {
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	var named []string
	if namedPath != "" {
		raw, err := os.ReadFile(namedPath)
		if err != nil {
			log.Fatal(err)
		}
		named = strings.Fields(string(raw))
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	through := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	if preview {
		if _, err := srv.PreviewBalanceAppend(chain, "cosmos", node, past, sample, named, dir, log.Printf); err != nil {
			log.Fatalf("balance days plan preview: %v", err)
		}
		return
	}
	if _, err := srv.DryRunBalanceAppend(chain, "cosmos", node, through, past, sample, workers, seed, named, dir, log.Printf); err != nil {
		log.Fatalf("balance days dry run: %v", err)
	}
}
func commissionFlows(db *gorm.DB, chain, fromText, only string, except map[string]bool, workers int, version, build, asOfText, archiveConfig string, readTimeout time.Duration, profile *taxapi.CommissionPrivateProfile, corrections *taxapi.CommissionSourceCorrections, labels *taxapi.CommissionLabelFile, maxHops, prefetch int, shared *taxapi.CommissionSharedHistory, dryRun string, state commissionState, nodeRetry time.Duration, archive taxapi.CommissionArchiveOptions) error {
	if strings.TrimSpace(version) == "" || strings.TrimSpace(build) == "" || asOfText == "" {
		log.Fatal("commission flows require --commission-output-version, --commission-build and --commission-as-of; replacement of prior output is disabled")
	}
	asOf, err := time.Parse(time.DateOnly, asOfText)
	if err != nil {
		log.Fatalf("-commission-as-of: %v", err)
	}
	from, err := time.Parse(time.DateOnly, fromText)
	if err != nil {
		log.Fatalf("-commission-flows-from: %v", err)
	}
	archiveRPC := ""
	if archiveConfig != "" {
		config := viper.New()
		config.SetConfigFile(archiveConfig)
		if err := config.ReadInConfig(); err != nil {
			log.Fatal("cannot read commission archive configuration")
		}
		archiveRPC = config.GetString("probe.rpc")
		if archiveRPC == "" {
			log.Fatal("commission archive configuration has no RPC endpoint")
		}
		// The ledger archive is deliberately not started here. A balance our
		// node pruned comes back unread, and the wallet's holding is then read
		// from the commission archive, which keeps a receipt for every answer.
		// The ledger archive keeps none, so a holding it answered would lose
		// that evidence.
	}
	taxapi.SetLedgerNodeRetry(nodeRetry, log.Printf)
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	oracle := taxapi.NewOracle(env("ORACLE_URL", "http://wasm-indexer:8080"), os.Getenv("NODE_REST_API"))
	srv := taxapi.NewServer(db, oracle, taxapi.DefaultNativeAsset)
	var validators []string
	for _, v := range strings.Split(only, ",") {
		if v = strings.TrimSpace(v); v != "" {
			validators = append(validators, v)
		}
	}
	if except != nil {
		all, err := srv.CommissionValidators(chain)
		if err != nil {
			return err
		}
		validators = commissionValidatorsOutside(all, except)
		log.Printf("commission flows: %d of %d commission validators are in none of the shard lists", len(validators), len(all))
		if len(validators) == 0 {
			return nil
		}
	}
	if err := srv.BuildCommissionFlows(chain, node, from, validators, workers, log.Printf, taxapi.CommissionFlowBuildOptions{Version: version, Build: build, AsOf: asOf, ArchiveRPC: archiveRPC, ReadSnapshotTimeout: readTimeout, WalletPrefetch: prefetch, PrivateProfile: profile, SourceCorrections: corrections, Labels: labels, MaxHops: maxHops, SharedHistory: shared, DryRunDir: dryRun, StateDir: state.dir, AnswersDir: state.answers, AnswersVerify: state.verify, StateAcceptBuilds: state.accept, DryRunKeepState: state.keep, Archive: archive}); err != nil {
		return err
	}
	return nil
}

// readCommissionShardLists reads the validators a sharded run's other parts
// trace. A missing or empty list is refused: tracing "every validator not
// listed" against it would retrace every validator.
func readCommissionShardLists(paths string) (map[string]bool, error) {
	out := map[string]bool{}
	parts := strings.Split(paths, ",")
	for i, p := range parts {
		if p = strings.TrimSpace(p); p == "" {
			// One trailing comma is a list writer's habit; an empty slot
			// anywhere else is a list that went missing.
			if i > 0 && i == len(parts)-1 {
				continue
			}
			return nil, fmt.Errorf("commission shard list %d of %d is empty", i+1, len(parts))
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read commission shard list: %w", err)
		}
		n := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if v := strings.TrimSpace(line); v != "" {
				out[v] = true
				n++
			}
		}
		if n == 0 {
			return nil, fmt.Errorf("commission shard list %s lists no validator", p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no commission shard list given")
	}
	return out, nil
}

// commissionValidatorsOutside keeps, in order, the validators no shard list
// names.
func commissionValidatorsOutside(all []string, except map[string]bool) []string {
	var out []string
	for _, v := range all {
		if !except[v] {
			out = append(out, v)
		}
	}
	return out
}

// commissionState is where passing traces are kept for the next run, and
// the earlier builds whose kept traces this one may resume.
type commissionState struct {
	dir string
	// answers is where index answers are kept instead, and verify checks
	// each reused one.
	answers string
	verify  bool
	accept  []string
	keep    bool
}

// commissionHopRun is one versioned run of a hop plan.
type commissionHopRun struct {
	hops    int
	only    string
	version string
}

// readCommissionHopPlan groups a plan file's "<hop limit> <validator>" lines
// by hop limit, in the order each limit first appears.
func readCommissionHopPlan(path, version string) ([]commissionHopRun, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read commission hop plan: %w", err)
	}
	var runs []commissionHopRun
	at := map[int]int{}
	seen := map[string]bool{}
	for i, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		hops, err := strconv.Atoi(f[0])
		if len(f) != 2 || err != nil || hops < 1 {
			return nil, fmt.Errorf("commission hop plan line %d: want '<hop limit> <validator>'", i+1)
		}
		if seen[line] {
			return nil, fmt.Errorf("commission hop plan line %d repeats a run", i+1)
		}
		seen[line] = true
		j, ok := at[hops]
		if !ok {
			j = len(runs)
			at[hops] = j
			runs = append(runs, commissionHopRun{hops: hops, version: strings.ReplaceAll(version, "{hops}", strconv.Itoa(hops))})
		}
		if runs[j].only != "" {
			runs[j].only += ","
		}
		runs[j].only += f[1]
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("commission hop plan is empty")
	}
	return runs, nil
}

// deriveFollowLabels writes the deposit-follow label file and its digest.
func deriveFollowLabels(db *gorm.DB, chain, fromText, asOfText, out string) {
	from, err := time.Parse(time.DateOnly, fromText)
	if err != nil {
		log.Fatalf("-commission-flows-from: %v", err)
	}
	asOf, err := time.Parse(time.DateOnly, asOfText)
	if err != nil {
		log.Fatalf("-commission-as-of: %v", err)
	}
	lf, err := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset).DeriveDepositFollowLabels(chain, from, asOf)
	if err != nil {
		log.Fatalf("derive labels: %v", err)
	}
	digest, err := taxapi.WriteCommissionLabelFile(out, lf)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("label file %s: %d labels, %d unfollowed, %d profiles, sha256 %s", out, len(lf.Labels), len(lf.Unfollowed), len(lf.Profiles), digest)
}

func heightList(v string) ([]int64, error) {
	var out []int64
	for _, f := range strings.Split(v, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		h, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("height %q: %w", f, err)
		}
		out = append(out, h)
	}
	return out, nil
}

// backwardHeartbeat logs, once a minute, how much a backward build (op main)
// or its tail (op tail) has walked. The line is the build's watcher: its
// alerts fire when it stops (the process is gone or hung) or when walked stands
// still while it goes on.
func backwardHeartbeat(op string) {
	for range time.Tick(time.Minute) {
		log.Printf("balance days: backward progress op=%s walked=%d", op, taxapi.BackwardProgress())
	}
}

// backwardTail builds the tail queue of the unfinished backward build.
func backwardTail(db *gorm.DB, chain string, segment int64, readers, group, workers int) {
	if err := taxapi.BalanceHistoryMigrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	srv.SetSegmentReaders(readers)
	go backwardHeartbeat("tail")
	if err := srv.BuildBalanceDaysBackwardTail(chain, node, segment, group, workers, log.Printf); err != nil {
		log.Fatalf("balance days: %v", err)
	}
}

func deferredDays(db *gorm.DB, chain string, segment int64, readers int, only string, writeWait time.Duration) {
	if writeWait <= 0 {
		log.Fatal("-days-write-wait must be above zero")
	}
	if err := taxapi.BalanceHistoryMigrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	node, err := taxapi.NewLedgerNode()
	if err != nil {
		log.Fatal(err)
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	useAbsent(srv)
	srv.SetDeferredWriteWait(writeWait)
	srv.SetSegmentReaders(readers)
	var wallets []string
	for _, w := range strings.Split(only, ",") {
		if w = strings.TrimSpace(w); w != "" {
			wallets = append(wallets, w)
		}
	}
	if err := srv.BuildDeferredBalanceDays(chain, node, segment, wallets, log.Printf); err != nil {
		log.Fatalf("balance days: %v", err)
	}
}
