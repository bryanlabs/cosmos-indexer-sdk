package taxapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/sanctions"
	"golang.org/x/crypto/sha3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrSanctionsBusy is returned when another taxsanctions run holds the lock.
var ErrSanctionsBusy = errors.New("sanctions screen: another run holds the lock")

const sanctionsLockKey = 849_0001

// SanctionsLock takes the run's session advisory lock (one connection).
func SanctionsLock(ctx context.Context, db *gorm.DB) (func(), error) {
	var ok bool
	if err := db.WithContext(ctx).Raw(`SELECT pg_try_advisory_lock(?)`, sanctionsLockKey).Scan(&ok).Error; err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrSanctionsBusy
	}
	return func() { db.Exec(`SELECT pg_advisory_unlock(?)`, sanctionsLockKey) }, nil
}

// SanctionsListOptions controls a list refresh.
type SanctionsListOptions struct {
	Day   time.Time
	Fetch func(ctx context.Context, url string) ([]byte, error)
	Logf  func(string, ...any)
}

// DefaultSanctionsFetch downloads with a generous timeout and a size bound.
func DefaultSanctionsFetch(ctx context.Context, url string) ([]byte, error) {
	client := &http.Client{Timeout: 5 * time.Minute}
	return sanctions.Fetch(ctx, client, url, 512<<20)
}

// RefreshSanctionsLists downloads every list, keeps the day's copy (files
// are stored once per distinct content) and updates the address table. A
// list that fails keeps its last good copy; the error names it.
func RefreshSanctionsLists(ctx context.Context, db *gorm.DB, opts SanctionsListOptions) error {
	day := opts.Day.UTC().Format("2006-01-02")
	var failed []string
	for _, src := range sanctions.Sources {
		n, err := refreshSanctionsSource(ctx, db, src, day, opts)
		if err != nil {
			opts.Logf("sanctions list %s FAILED: %v", src.ID, err)
			failed = append(failed, src.ID)
			continue
		}
		opts.Logf("sanctions list %s: %d crypto addresses for %s", src.ID, n, day)
	}
	if len(failed) > 0 {
		return fmt.Errorf("lists not refreshed: %s", strings.Join(failed, ", "))
	}
	return nil
}

func refreshSanctionsSource(ctx context.Context, db *gorm.DB, src sanctions.SourceInfo, day string, opts SanctionsListOptions) (int, error) {
	raw, err := opts.Fetch(ctx, src.URL)
	if err != nil {
		return 0, err
	}
	list, err := src.Parse(raw)
	if err != nil {
		return 0, err
	}
	// A file that suddenly lists far fewer addresses is a format change,
	// not a mass delisting; keep the last good copy until a person looks.
	var prev struct{ Addresses int }
	if err := db.WithContext(ctx).Raw(`SELECT addresses FROM tax_sanctions_list_days WHERE source = ? AND day < ? ORDER BY day DESC LIMIT 1`, src.ID, day).Scan(&prev).Error; err != nil {
		return 0, err
	}
	if prev.Addresses >= 10 && len(list.Addresses) < prev.Addresses/2 {
		return 0, fmt.Errorf("parsed %d crypto addresses, last copy had %d; refusing the drop", len(list.Addresses), prev.Addresses)
	}
	sum := sha256.Sum256(raw)
	sha := hex.EncodeToString(sum[:])
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	if _, err := zw.Write(raw); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	cross := ""
	if src.ID == sanctions.SourceOFAC {
		cross = sanctionsCrossCheck(ctx, list, opts)
	}
	var published any
	if list.Published != "" {
		published = list.Published
	}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO tax_sanctions_files (sha256, source, bytes, gz) VALUES (?, ?, ?, ?) ON CONFLICT (sha256) DO NOTHING`,
			sha, src.ID, len(raw), gz.Bytes()).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO tax_sanctions_list_days (day, source, sha256, published, entries, addresses, cross_check, fetched_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, now())
			ON CONFLICT (day, source) DO UPDATE SET sha256 = EXCLUDED.sha256, published = EXCLUDED.published,
			  entries = EXCLUDED.entries, addresses = EXCLUDED.addresses, cross_check = EXCLUDED.cross_check, fetched_at = now()`,
			day, src.ID, sha, published, list.Entries, len(list.Addresses), cross).Error; err != nil {
			return err
		}
		for _, a := range list.Addresses {
			var listedOn any
			if a.ListedOn != "" {
				listedOn = a.ListedOn
			}
			if err := tx.Exec(`
				INSERT INTO tax_sanctions_addresses (source, match_key, address, coin, entity, program, listed_on, first_seen, last_seen, last_sha256)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (source, match_key) DO UPDATE SET address = EXCLUDED.address, coin = EXCLUDED.coin,
				  entity = EXCLUDED.entity, program = EXCLUDED.program, listed_on = EXCLUDED.listed_on,
				  last_seen = GREATEST(tax_sanctions_addresses.last_seen, EXCLUDED.last_seen), last_sha256 = EXCLUDED.last_sha256`,
				src.ID, a.Key, a.Address, a.Coin, a.Entity, a.Program, listedOn, day, day, sha).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return len(list.Addresses), err
}

// sanctionsCrossCheck compares our reading of the OFAC file with 0xB10C's.
func sanctionsCrossCheck(ctx context.Context, list *sanctions.List, opts SanctionsListOptions) string {
	ours := map[string]bool{}
	coins := map[string]bool{}
	for _, a := range list.Addresses {
		ours[a.Key] = true
		coins[a.Coin] = true
	}
	theirs := map[string]bool{}
	read := 0
	for coin := range coins {
		raw, err := opts.Fetch(ctx, fmt.Sprintf(sanctions.CrossCheckURL, coin))
		if err != nil {
			continue
		}
		read++
		for _, k := range sanctions.ParseCrossCheck(raw) {
			theirs[k] = true
		}
	}
	if read == 0 {
		return "0xB10C cross-check unavailable"
	}
	onlyThere, onlyHere := 0, 0
	for k := range theirs {
		if !ours[k] {
			onlyThere++
		}
	}
	for k := range ours {
		if !theirs[k] {
			onlyHere++
		}
	}
	return fmt.Sprintf("0xB10C extraction: %d addresses; %d only there, %d only in the OFAC file as we read it", len(theirs), onlyThere, onlyHere)
}

// canonicalKey is the key memos and routing mentions are stored and matched
// under: a bech32 address of 20 account bytes becomes its 0x form, so a
// listed 0x address and the same account under any bech32 prefix meet.
func canonicalKey(key string) string {
	if _, payload, ok := sanctions.Bech32Payload(key); ok && len(payload) == 20 {
		return sanctions.EVMKey(payload)
	}
	return key
}

func isHubAddress(addr string) bool {
	hrp, _, ok := sanctions.Bech32Payload(addr)
	return ok && hrp == "cosmos"
}

// SanctionsScanOptions controls the memo and routing-instruction scan.
type SanctionsScanOptions struct {
	Budget time.Duration // stop after this long with progress kept (0 = until current)
	Batch  int64         // id range per query
	Pause  time.Duration // sleep between queries, so the scan never crowds other readers
	Logf   func(string, ...any)
}

type sanctionsPlace struct {
	name  string
	table string
	query string
}

// The scan reads IBC routing instructions and transaction memos in id order.
// Routing instructions are read from the IBC message itself (the forward,
// swap and callback fields of its memo) as well as the event detail. The ibc
// filter is written so the planner walks the id range instead of the whole
// category index.
var sanctionsPlaces = []sanctionsPlace{
	{"ibc_routing", "taxable_events", `SELECT e.id, e.detail AS text, m.message_bytes AS raw FROM taxable_events e LEFT JOIN messages m ON m.id = e.message_id
		WHERE e.id > ? AND e.id <= ? AND substr(e.category, 1, 4) = 'ibc_'`},
	{"tx_memo", "txes", `SELECT id, memo AS text FROM txes WHERE id > ? AND id <= ? AND memo <> ''`},
}

// sanctionsRereadAfter is how long a finished pass stands before the scan
// reads everything again, so a row corrected in place is read again too.
const sanctionsRereadAfter = 90 * 24 * time.Hour

type sanctionsMention struct {
	MatchKey string
	Place    string
	RefID    int64
	Token    string
}

func (sanctionsMention) TableName() string { return "tax_sanctions_mentions" }

// evmKeyHRPs are chains whose accounts use Ethereum-style keys, so their
// bech32 addresses are the same accounts as 0x addresses.
var evmKeyHRPs = map[string]bool{
	"evmos": true, "inj": true, "crc": true, "kava": true, "canto": true, "dym": true, "haqq": true, "xpla": true,
	"zeta": true, "mantra": true, "nibi": true, "ethm": true, "shido": true, "plq": true, "acre": true, "bera": true,
	"story": true, "union": true, "sei": true, "cronos": true,
}

// mentionsIn extracts the mentions worth keeping from one text: every
// address of a kind the lists publish (0x, bitcoin-family, base58check),
// bech32 addresses of chains with Ethereum-style keys, and any string that
// is exactly a listed address (a listed Cosmos address, or a form with no
// checksum we read, such as XRP or Monero). Other Cosmos addresses (millions
// of IBC receivers) are left out.
func mentionsIn(place string, id int64, text string, listed map[string]bool) []sanctionsMention {
	var out []sanctionsMention
	seen := map[string]bool{}
	for _, t := range sanctions.Tokens(text) {
		key := canonicalKey(t.Keys[0])
		if t.Kind == sanctions.KindBech32 {
			hrp, _, _ := sanctions.Bech32Payload(t.Text)
			if !listed[key] && (hrp == "cosmos" || !evmKeyHRPs[hrp]) {
				continue
			}
		}
		seen[t.Text] = true
		out = append(out, sanctionsMention{MatchKey: key, Place: place, RefID: id, Token: t.Text})
	}
	for _, w := range sanctions.Words(text) {
		if !seen[w] && listed[w] {
			seen[w] = true
			out = append(out, sanctionsMention{MatchKey: w, Place: place, RefID: id, Token: w})
		}
	}
	return out
}

// exactOnlyKeys are the listed keys mentionsIn finds only because they are
// listed. When this set grows, text already read must be read again.
func exactOnlyKeys(keys []string) string {
	var only []string
	for _, k := range keys {
		kind, _ := sanctions.Classify(k)
		if kind == "" {
			only = append(only, k)
			continue
		}
		if kind == sanctions.KindBech32 {
			if hrp, _, _ := sanctions.Bech32Payload(k); hrp == "cosmos" || !evmKeyHRPs[hrp] {
				only = append(only, k)
			}
		}
	}
	sort.Strings(only)
	sum := sha256.Sum256([]byte(strings.Join(only, "\n")))
	return hex.EncodeToString(sum[:])
}

// ScanSanctionsMentions advances both scans. It returns whether both reached
// the frontier they saw when the run started.
func ScanSanctionsMentions(ctx context.Context, db *gorm.DB, opts SanctionsScanOptions) (bool, error) {
	if opts.Batch <= 0 {
		opts.Batch = 50_000
	}
	began := time.Now()
	current := true
	var keys []string
	if err := db.WithContext(ctx).Raw(`SELECT match_key FROM tax_sanctions_addresses`).Scan(&keys).Error; err != nil {
		return false, err
	}
	listed := map[string]bool{}
	for _, k := range keys {
		listed[canonicalKey(k)] = true
		listed[k] = true
	}
	exact := exactOnlyKeys(keys)
	for _, p := range sanctionsPlaces {
		var target int64
		if err := db.WithContext(ctx).Raw(`SELECT COALESCE(max(id), 0) FROM ` + p.table).Scan(&target).Error; err != nil {
			return false, err
		}
		if err := db.WithContext(ctx).Exec(`
			INSERT INTO tax_sanctions_scan (place, through, target, exact_keys, recheck_reason) VALUES (?, 0, ?, ?, 'first pass')
			ON CONFLICT (place) DO UPDATE SET target = GREATEST(tax_sanctions_scan.target, EXCLUDED.target)`, p.name, target, exact).Error; err != nil {
			return false, err
		}
		var st struct {
			Through       int64
			ExactKeys     string
			RecheckDoneAt time.Time
			RecheckReason string
		}
		if err := db.WithContext(ctx).Raw(`SELECT through, exact_keys, recheck_done_at, recheck_reason FROM tax_sanctions_scan WHERE place = ?`, p.name).Scan(&st).Error; err != nil {
			return false, err
		}
		through := st.Through
		// Read everything again when addresses only found by exact match
		// were added, or when the last full pass is old.
		reason := ""
		switch {
		case st.ExactKeys != exact:
			reason = "listed addresses added"
		case st.RecheckReason == "" && time.Since(st.RecheckDoneAt) > sanctionsRereadAfter:
			reason = "periodic reread"
		}
		if reason != "" {
			if err := db.WithContext(ctx).Exec(`UPDATE tax_sanctions_scan SET recheck = GREATEST(recheck, through), through = 0, exact_keys = ?, recheck_reason = ?, updated_at = now() WHERE place = ?`,
				exact, reason, p.name).Error; err != nil {
				return false, err
			}
			opts.Logf("sanctions scan %s: reading again from the start (%s)", p.name, reason)
			through = 0
		}
		found := 0
		for through < target {
			if opts.Budget > 0 && time.Since(began) > opts.Budget {
				current = false
				break
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			hi := through + opts.Batch
			if hi > target {
				hi = target
			}
			var rows []struct {
				ID   int64
				Text string
				Raw  []byte
			}
			if err := db.WithContext(ctx).Raw(p.query, through, hi).Scan(&rows).Error; err != nil {
				return false, err
			}
			var batch []sanctionsMention
			for _, r := range rows {
				text := r.Text
				if len(r.Raw) > 0 {
					text += " " + string(r.Raw)
				}
				batch = append(batch, mentionsIn(p.name, r.ID, text, listed)...)
			}
			// A range read again replaces what it held, so a corrected row
			// loses a mention it no longer has.
			lo := through
			err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`DELETE FROM tax_sanctions_mentions WHERE place = ? AND ref_id > ? AND ref_id <= ?`, p.name, lo, hi).Error; err != nil {
					return err
				}
				if len(batch) > 0 {
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(batch, 1000).Error; err != nil {
						return err
					}
				}
				done := ""
				if hi >= target {
					done = ", recheck = 0, recheck_done_at = CASE WHEN recheck_reason <> '' THEN now() ELSE recheck_done_at END, recheck_reason = ''"
				}
				return tx.Exec(`UPDATE tax_sanctions_scan SET through = ?, updated_at = now()`+done+` WHERE place = ?`, hi, p.name).Error
			})
			if err != nil {
				return false, err
			}
			found += len(batch)
			through = hi
			if opts.Pause > 0 {
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(opts.Pause):
				}
			}
		}
		opts.Logf("sanctions scan %s: through id %d of %d, %d addresses stored this run", p.name, through, target, found)
		if through < target {
			current = false
		}
	}
	return current, nil
}

// SanctionsExposureOptions bounds the transfer walk.
type SanctionsExposureOptions struct {
	MaxHops    int // 3
	BusyLimit  int // a wallet with more transfers than this in the followed direction is not followed
	MaxWallets int // stop adding wallets past this, and say so
	Day        time.Time
	// PublicTable is the cosmoshub-4 event table; LegacySchema holds the
	// events of cosmoshub-1 to 3, read only for eras in reports.
	PublicTable  string
	LegacySchema string
	Logf         func(string, ...any)
}

// SanctionsExposureResult summarizes a run.
type SanctionsExposureResult struct {
	ListedKeys  int
	MatchedKeys int
	Wallets     int
	NotFollowed int
	Capped      bool
}

type listedKey struct {
	Source   string
	Key      string
	Address  string
	Coin     string
	Entity   string
	Program  string
	ListedOn *time.Time
}

type sanctionsNode struct {
	wallet      string
	relation    string
	listed      listedKey
	hops        int
	category    string    // the recorded event of a hop-1 link
	at          time.Time // when funds reached (received) or left toward (sent) the listed side
	linkTx      string
	linkAmount  string
	linkDenom   string
	originAt    time.Time
	originTx    string
	originPlace string
	path        []SanctionsLinkStep
}

// sanctionsFundFlows are the categories that move funds between their two
// parties; only these are followed past the first link.
var sanctionsFundFlows = map[string]bool{"transfer": true, "ibc_in": true, "ibc_out": true}

// sanctionsEvents is one event table as the walk reads it: events are
// aliased e, and where/args keep out rows reports leave out.
type sanctionsEvents struct {
	from  string
	where string
	args  []any
}

func (t sanctionsEvents) query(cols, cond string) string {
	q := `SELECT ` + cols + ` FROM ` + t.from + ` WHERE ` + cond
	if t.where != "" {
		q += ` AND ` + t.where
	}
	return q
}

// sanctionsEventSources reads the eras in reports, as legacyWalletRows does:
// published eras only, no row past an era's export height, and a genesis
// row only on the earliest era.
func sanctionsEventSources(ctx context.Context, db *gorm.DB, opts SanctionsExposureOptions) ([]sanctionsEvents, error) {
	out := []sanctionsEvents{{from: opts.PublicTable + ` e`}}
	if opts.LegacySchema == "" {
		return out, nil
	}
	st, err := loadLegacyEras(ctx, db, opts.LegacySchema)
	if err != nil {
		return nil, fmt.Errorf("legacy eras: %w", err)
	}
	if !st.active() {
		return out, nil
	}
	q := func(table string) string { return fmt.Sprintf("%q.%s", opts.LegacySchema, table) }
	return append(out, sanctionsEvents{
		from:  q("taxable_events") + ` e JOIN ` + q("eras") + ` r ON r.chain_id = e.chain_id`,
		where: `e.chain_id IN ? AND e.height <= r.export_height AND (e.phase <> 0 OR e.chain_id = ?)`,
		args:  []any{st.chainIDs(), st.earliest().ChainID},
	}), nil
}

func eip55(key string) string {
	addr := strings.ToLower(strings.TrimPrefix(key, "0x"))
	h := sha3.NewLegacyKeccak256()
	h.Write([]byte(addr))
	sum := h.Sum(nil)
	out := []byte(addr)
	for i := range out {
		if out[i] >= 'a' && out[i] <= 'f' && (sum[i/2]>>(4*(1-uint(i%2))))&0x0f >= 8 {
			out[i] -= 32
		}
	}
	return "0x" + string(out)
}

// sanctionsHRPs lists the bech32 prefixes of the 20-byte accounts that
// appear as transfer parties, one index probe per prefix. Strings that are
// not valid bech32 accounts (free text in IBC receiver fields) are skipped.
func sanctionsHRPs(ctx context.Context, db *gorm.DB) ([]string, error) {
	set := map[string]bool{}
	for _, col := range []string{"from_addr", "to_addr"} {
		cur, prev := "", ""
		for i := 0; i < 20000; i++ {
			var v []string
			if err := db.WithContext(ctx).Raw(`SELECT `+col+` FROM taxable_events WHERE `+col+` > ? ORDER BY `+col+` LIMIT 1`, cur).Scan(&v).Error; err != nil {
				return nil, err
			}
			if len(v) == 0 {
				break
			}
			val := v[0]
			switch {
			case strings.HasPrefix(val, "0x"):
				cur = "0x" + strings.Repeat("z", 80)
			default:
				pos := strings.LastIndexByte(val, '1')
				if pos > 0 {
					if hrp, p, ok := sanctions.Bech32Payload(val); ok && len(p) == 20 && hrpRe.MatchString(hrp) {
						set[hrp] = true
					}
					cur = val[:pos+1] + strings.Repeat("z", 120)
				} else {
					cur = val
				}
			}
			// The column collates by locale, not bytes; when a jump lands
			// before the value just read, step past it one value at a time.
			if val == prev {
				cur = val
			}
			prev = val
		}
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

var hrpRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,19}$`)

// spellings are the exact strings a listed address can appear as in a
// transfer party column. An Ethereum-style key is the same account under
// the prefix of each chain that uses such keys; a listed Cosmos-style key is
// the same account under each Cosmos prefix seen.
func spellings(l listedKey, hrps []string) []string {
	set := map[string]bool{l.Address: true, l.Key: true}
	var payload []byte
	evmKey := false
	if strings.HasPrefix(l.Key, "0x") && len(l.Key) == 42 {
		payload, _ = hex.DecodeString(l.Key[2:])
		evmKey = true
	} else if hrp, p, ok := sanctions.Bech32Payload(l.Key); ok && len(p) == 20 {
		payload, evmKey = p, evmKeyHRPs[hrp]
	}
	if len(payload) == 20 && evmKey {
		evm := sanctions.EVMKey(payload)
		set[evm] = true
		set[eip55(evm)] = true
		set["0x"+strings.ToUpper(evm[2:])] = true
		for h := range evmKeyHRPs {
			set[sanctions.Bech32Encode(h, payload)] = true
		}
	} else if len(payload) == 20 {
		for _, h := range hrps {
			if !evmKeyHRPs[h] {
				set[sanctions.Bech32Encode(h, payload)] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	return out
}

type partyRow struct {
	FromAddr  string
	ToAddr    string
	Timestamp time.Time
	TxHash    string
	Amount    string
	Denom     string
	Category  string
}

const sanctionsPartyCols = `e.from_addr, e.to_addr, e.timestamp, e.tx_hash, e.amount, e.denom, e.category`

// sanctionsListDay is the list file a screen used for one source, kept
// with the run so a later download the same day does not change it.
type sanctionsListDay struct {
	Source     string `json:"source"`
	Day        string `json:"day"`
	SHA256     string `json:"sha256" gorm:"column:sha256"`
	Published  string `json:"published,omitempty"`
	Addresses  int    `json:"addresses"`
	CrossCheck string `json:"cross_check,omitempty"`
}

// ComputeSanctionsExposure finds every Hub wallet linked to a listed address
// and rewrites the exposure table in one transaction.
func ComputeSanctionsExposure(ctx context.Context, db *gorm.DB, opts SanctionsExposureOptions) (SanctionsExposureResult, error) {
	var res SanctionsExposureResult
	if opts.MaxHops <= 0 {
		opts.MaxHops = sanctionsMaxHops
	}
	if opts.BusyLimit <= 0 {
		opts.BusyLimit = 1000
	}
	if opts.MaxWallets <= 0 {
		opts.MaxWallets = 50_000
	}
	if opts.PublicTable == "" {
		opts.PublicTable = "public.taxable_events"
	}
	// The addresses in each source's latest file, not ones a later copy of
	// the same day dropped.
	var lists []sanctionsListDay
	if err := db.WithContext(ctx).Raw(`
		SELECT DISTINCT ON (source) source, to_char(day, 'YYYY-MM-DD') AS day, sha256,
		       COALESCE(to_char(published, 'YYYY-MM-DD'), '') AS published, addresses, cross_check
		FROM tax_sanctions_list_days ORDER BY source, day DESC`).Scan(&lists).Error; err != nil {
		return res, err
	}
	var listed []listedKey
	if err := db.WithContext(ctx).Raw(`
		WITH d AS (SELECT DISTINCT ON (source) source, sha256 FROM tax_sanctions_list_days ORDER BY source, day DESC)
		SELECT a.source, a.match_key AS key, a.address, a.coin, a.entity, a.program, a.listed_on
		FROM tax_sanctions_addresses a JOIN d ON d.source = a.source AND d.sha256 = a.last_sha256`).Scan(&listed).Error; err != nil {
		return res, err
	}
	res.ListedKeys = len(listed)
	if len(listed) == 0 {
		return res, errors.New("no list has been downloaded")
	}
	sources, err := sanctionsEventSources(ctx, db, opts)
	if err != nil {
		return res, err
	}
	hrps, err := sanctionsHRPs(ctx, db)
	if err != nil {
		return res, fmt.Errorf("prefixes: %w", err)
	}
	opts.Logf("sanctions exposure: %d listed addresses, %d bech32 prefixes, %d event tables", len(listed), len(hrps), len(sources))

	bySpelling := map[string][]listedKey{}
	byCanon := map[string][]listedKey{}
	for _, l := range listed {
		for _, s := range spellings(l, hrps) {
			bySpelling[s] = append(bySpelling[s], l)
		}
		c := canonicalKey(l.Key)
		byCanon[c] = append(byCanon[c], l)
		if c != l.Key {
			byCanon[l.Key] = append(byCanon[l.Key], l)
		}
	}
	// nodes keeps, per wallet and listed address, the closest link to show:
	// fewest transfers, then a fund flow over another recorded event, then
	// the earliest.
	nodes := map[string]*sanctionsNode{}
	matched := map[string]bool{}
	keep := func(n *sanctionsNode) {
		id := n.wallet + "|" + n.relation + "|" + n.listed.Source + "|" + n.listed.Key
		if old, ok := nodes[id]; ok {
			of, nf := n.category == "" || sanctionsFundFlows[old.category], n.category == "" || sanctionsFundFlows[n.category]
			switch {
			case old.hops < n.hops:
				return
			case old.hops == n.hops && of && !nf:
				return
			case old.hops == n.hops && of == nf && !n.originAt.Before(old.originAt):
				return
			}
		}
		nodes[id] = n
		matched[n.listed.Source+"|"+n.listed.Key] = true
	}

	// Hop 0: a listed address that is itself a Cosmos Hub wallet.
	for _, l := range listed {
		if isHubAddress(l.Address) {
			keep(&sanctionsNode{wallet: strings.ToLower(l.Address), relation: sanctionsListed, listed: l})
		}
	}

	// Hop 1: recorded events whose other party is a listed address.
	all := make([]string, 0, len(bySpelling))
	for s := range bySpelling {
		all = append(all, s)
	}
	sort.Strings(all)
	var seeds []*sanctionsNode
	for _, src := range sources {
		for i := 0; i < len(all); i += 500 {
			chunk := all[i:min(i+500, len(all))]
			for _, side := range []string{"from_addr", "to_addr"} {
				var rows []partyRow
				// Common party values make a long IN list look cheaper as a
				// full scan of the event table; these are index lookups.
				err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`SET LOCAL enable_seqscan = off`).Error; err != nil {
						return err
					}
					return tx.Raw(src.query(sanctionsPartyCols, `e.`+side+` IN ?`), append([]any{chunk}, src.args...)...).Scan(&rows).Error
				})
				if err != nil {
					return res, fmt.Errorf("%s %s: %w", src.from, side, err)
				}
				for _, r := range rows {
					listedSide, wallet, rel := r.FromAddr, r.ToAddr, sanctionsReceived
					if side == "to_addr" {
						listedSide, wallet, rel = r.ToAddr, r.FromAddr, sanctionsSent
					}
					if !isHubAddress(wallet) {
						continue
					}
					fund := sanctionsFundFlows[r.Category]
					step := SanctionsLinkStep{From: r.FromAddr, To: r.ToAddr, At: r.Timestamp.UTC().Format(time.RFC3339), TxHash: r.TxHash}
					if fund {
						step.Amount, step.Denom = r.Amount, r.Denom
					}
					for _, l := range bySpelling[listedSide] {
						n := &sanctionsNode{wallet: wallet, relation: rel, listed: l, hops: 1, category: r.Category, at: r.Timestamp,
							linkTx: r.TxHash, originAt: r.Timestamp, originTx: r.TxHash, originPlace: "transfer", path: []SanctionsLinkStep{step}}
						if fund {
							n.linkAmount, n.linkDenom = r.Amount, r.Denom
							seeds = append(seeds, n)
						} else {
							n.originPlace = "event"
						}
						keep(n)
					}
				}
			}
		}
	}

	// Hop 1: memos and IBC routing instructions that named a listed address.
	canon := make([]string, 0, len(byCanon))
	for c := range byCanon {
		canon = append(canon, c)
	}
	sort.Strings(canon)
	var mentions []sanctionsMention
	for i := 0; i < len(canon); i += 2000 {
		var part []sanctionsMention
		if err := db.WithContext(ctx).Raw(`SELECT match_key, place, ref_id, token FROM tax_sanctions_mentions WHERE match_key IN ?`, canon[i:min(i+2000, len(canon))]).Scan(&part).Error; err != nil {
			return res, err
		}
		mentions = append(mentions, part...)
	}
	for _, m := range mentions {
		var named []struct {
			Wallet string
			At     time.Time
			TxHash string
			Place  string
		}
		switch m.Place {
		case "ibc_routing":
			// The routing instructions of a transfer this wallet sent are
			// its own; those of one it received were written by the sender.
			if err := db.WithContext(ctx).Raw(`
				SELECT CASE WHEN category = 'ibc_in' THEN to_addr ELSE from_addr END AS wallet, timestamp AS at, tx_hash,
				       CASE WHEN category = 'ibc_in' THEN 'ibc_routing_received' ELSE 'ibc_routing' END AS place
				FROM taxable_events WHERE id = ?`, m.RefID).Scan(&named).Error; err != nil {
				return res, err
			}
		case "tx_memo":
			if err := db.WithContext(ctx).Raw(`
				SELECT a.address AS wallet, b.time_stamp AS at, t.hash AS tx_hash, 'tx_memo' AS place
				FROM txes t JOIN blocks b ON b.id = t.block_id
				JOIN tx_signer_addresses s ON s.tx_id = t.id JOIN addresses a ON a.id = s.address_id
				WHERE t.id = ?`, m.RefID).Scan(&named).Error; err != nil {
				return res, err
			}
		}
		for _, w := range named {
			if !isHubAddress(w.Wallet) {
				continue
			}
			for _, l := range byCanon[m.MatchKey] {
				keep(&sanctionsNode{wallet: w.Wallet, relation: sanctionsNamed, listed: l, hops: 1, at: w.At,
					linkTx: w.TxHash, originAt: w.At, originTx: w.TxHash, originPlace: w.Place})
			}
		}
	}

	// Hops 2 and 3: follow Cosmos Hub transfers of the same asset in later
	// blocks (received) or earlier ones (sent).
	var labelled []string
	if err := db.WithContext(ctx).Raw(`SELECT address FROM tax_address_labels WHERE chain = 'mainnet' AND kind IN ?`,
		[]string{labelExchange, labelExchangeLike, labelModule, "ibc_escrow"}).Scan(&labelled).Error; err != nil {
		return res, err
	}
	stop := map[string]bool{}
	for _, a := range labelled {
		stop[a] = true
	}
	notFollowed := map[string]bool{}
	// expanded holds, per wallet, listed address and asset, the times the
	// walk already went on from. Funds that arrived earlier reach every
	// transfer a later arrival reaches, so a later one adds nothing.
	expanded := map[string][]time.Time{}
	covered := func(n *sanctionsNode) bool {
		id := n.wallet + "|" + n.relation + "|" + n.listed.Source + "|" + n.listed.Key + "|" + n.linkDenom
		for _, t := range expanded[id] {
			if (n.relation == sanctionsReceived && !t.After(n.at)) || (n.relation == sanctionsSent && !t.Before(n.at)) {
				return true
			}
		}
		expanded[id] = append(expanded[id], n.at)
		return false
	}
	frontier := seeds
	for hop := 2; hop <= opts.MaxHops && len(frontier) > 0 && !res.Capped; hop++ {
		sort.SliceStable(frontier, func(i, j int) bool {
			if frontier[i].relation == sanctionsSent {
				return frontier[i].at.After(frontier[j].at)
			}
			return frontier[i].at.Before(frontier[j].at)
		})
		var next []*sanctionsNode
		for _, n := range frontier {
			if stop[n.wallet] {
				notFollowed[n.wallet] = true
				continue
			}
			if covered(n) {
				continue
			}
			rows, busy, err := sanctionsFollow(ctx, db, sources, n, opts.BusyLimit)
			if err != nil {
				return res, err
			}
			if busy {
				notFollowed[n.wallet] = true
				continue
			}
			for _, r := range rows {
				step := SanctionsLinkStep{From: r.FromAddr, To: r.ToAddr, At: r.Timestamp.UTC().Format(time.RFC3339), TxHash: r.TxHash, Amount: r.Amount, Denom: r.Denom}
				c := &sanctionsNode{relation: n.relation, listed: n.listed, hops: hop, at: r.Timestamp,
					linkTx: r.TxHash, linkAmount: r.Amount, linkDenom: r.Denom, originAt: n.originAt, originTx: n.originTx, originPlace: n.originPlace}
				if n.relation == sanctionsReceived {
					c.wallet = r.ToAddr
					c.path = append(append([]SanctionsLinkStep{}, n.path...), step)
				} else {
					c.wallet = r.FromAddr
					c.path = append([]SanctionsLinkStep{step}, n.path...)
				}
				if !isHubAddress(c.wallet) || c.wallet == n.wallet {
					continue
				}
				if len(nodes) >= opts.MaxWallets {
					res.Capped = true
					break
				}
				keep(c)
				next = append(next, c)
			}
		}
		frontier = next
	}
	res.NotFollowed = len(notFollowed)
	res.MatchedKeys = len(matched)

	var indexedThrough *time.Time
	if err := db.WithContext(ctx).Raw(`SELECT max(timestamp) FROM ` + opts.PublicTable).Scan(&indexedThrough).Error; err != nil {
		return res, err
	}
	note, err := sanctionsScanNote(ctx, db)
	if err != nil {
		return res, err
	}
	if res.Capped {
		note = strings.TrimSpace(note + fmt.Sprintf(" The transfer walk stopped at %d wallets; links further out were not followed.", opts.MaxWallets))
	}
	wallets := map[string]bool{}
	ordered := make([]*sanctionsNode, 0, len(nodes))
	for _, n := range nodes {
		ordered = append(ordered, n)
		wallets[n.wallet] = true
	}
	res.Wallets = len(wallets)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		return a.wallet+a.relation+a.listed.Source+a.listed.Key < b.wallet+b.relation+b.listed.Source+b.listed.Key
	})
	listsJSON, _ := json.Marshal(lists)
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM tax_sanctions_exposure`).Error; err != nil {
			return err
		}
		for _, n := range ordered {
			path, _ := json.Marshal(n.path)
			if n.path == nil {
				path = []byte("[]")
			}
			if err := tx.Exec(`
				INSERT INTO tax_sanctions_exposure (wallet, relation, source, match_key, hops, address, coin, entity, program, listed_on, category,
				  link_at, link_tx, link_amount, link_denom, origin_at, origin_tx, origin_place, path)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb)`,
				n.wallet, n.relation, n.listed.Source, n.listed.Key, n.hops, n.listed.Address, n.listed.Coin, n.listed.Entity, n.listed.Program,
				n.listed.ListedOn, n.category, nullTime(n.at), n.linkTx, n.linkAmount, n.linkDenom,
				nullTime(n.originAt), n.originTx, n.originPlace, string(path)).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`
			INSERT INTO tax_sanctions_runs (finished_at, list_day, indexed_through, listed_keys, matched_keys, wallets, not_followed, capped, lists, note)
			VALUES (now(), ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?)`,
			opts.Day.UTC().Format("2006-01-02"), indexedThrough, res.ListedKeys, res.MatchedKeys, res.Wallets, res.NotFollowed, res.Capped, string(listsJSON), note).Error
	})
	return res, err
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// sanctionsFollow reads the next transfers of the same asset from
// (received) or into (sent) a wallet, in later or earlier blocks, in time
// order. busy means the wallet has more than limit of them.
func sanctionsFollow(ctx context.Context, db *gorm.DB, sources []sanctionsEvents, n *sanctionsNode, limit int) ([]partyRow, bool, error) {
	var out []partyRow
	for _, src := range sources {
		var rows []partyRow
		q := src.query(sanctionsPartyCols, `e.from_addr = ? AND e.denom = ? AND e.category = 'transfer' AND e.timestamp > ?`) + ` ORDER BY e.timestamp LIMIT ?`
		if n.relation == sanctionsSent {
			q = src.query(sanctionsPartyCols, `e.to_addr = ? AND e.denom = ? AND e.category = 'transfer' AND e.timestamp < ?`) + ` ORDER BY e.timestamp DESC LIMIT ?`
		}
		args := append(append([]any{n.wallet, n.linkDenom, n.at}, src.args...), limit+1)
		if err := db.WithContext(ctx).Raw(q, args...).Scan(&rows).Error; err != nil {
			return nil, false, err
		}
		out = append(out, rows...)
		if len(out) > limit {
			return nil, true, nil
		}
	}
	return out, false, nil
}

// sanctionsScanNote says which part of the memo and routing scan is unread.
func sanctionsScanNote(ctx context.Context, db *gorm.DB) (string, error) {
	var scans []struct {
		Place         string
		Through       int64
		Target        int64
		Recheck       int64
		RecheckReason string
	}
	if err := db.WithContext(ctx).Raw(`SELECT place, through, target, recheck, recheck_reason FROM tax_sanctions_scan ORDER BY place`).Scan(&scans).Error; err != nil {
		return "", err
	}
	read := map[string]bool{}
	var notes []string
	for _, s := range scans {
		read[s.Place] = true
		what := "Transaction memos"
		if s.Place == "ibc_routing" {
			what = "IBC routing instructions"
		}
		// A periodic reread leaves the earlier pass standing.
		upTo := s.Through
		if s.RecheckReason == "periodic reread" {
			upTo = max(upTo, s.Recheck)
		}
		if upTo >= s.Target {
			continue
		}
		var at []time.Time
		var err error
		if s.Place == "tx_memo" {
			err = db.WithContext(ctx).Raw(`SELECT b.time_stamp FROM txes t JOIN blocks b ON b.id = t.block_id WHERE t.id <= ? ORDER BY t.id DESC LIMIT 1`, upTo).Scan(&at).Error
		} else {
			err = db.WithContext(ctx).Raw(`SELECT timestamp FROM taxable_events WHERE id <= ? ORDER BY id DESC LIMIT 1`, upTo).Scan(&at).Error
		}
		if err != nil {
			return "", err
		}
		through := ""
		if len(at) > 0 {
			through = at[0].UTC().Format("2006-01-02")
		}
		switch {
		case s.RecheckReason == "listed addresses added" && through != "":
			notes = append(notes, what+" are being read again for addresses newly added to the lists; read through "+through+" so far.")
		case s.RecheckReason == "listed addresses added":
			notes = append(notes, what+" are being read again for addresses newly added to the lists.")
		case through == "":
			notes = append(notes, what+" are still being read.")
		default:
			notes = append(notes, what+" are screened through "+through+"; later ones are still being read.")
		}
	}
	for _, p := range sanctionsPlaces {
		if !read[p.name] {
			what := "Transaction memos"
			if p.name == "ibc_routing" {
				what = "IBC routing instructions"
			}
			notes = append(notes, what+" have not been read yet.")
		}
	}
	return strings.Join(notes, " "), nil
}

func decodeSanctionsPath(raw string) []SanctionsLinkStep {
	var steps []SanctionsLinkStep
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), &steps); err != nil {
		return nil
	}
	return steps
}

// SanctionsStatus is the one-line state of the screen for logs.
func SanctionsStatus(ctx context.Context, db *gorm.DB) (string, error) {
	var days []struct {
		Source    string
		Day       time.Time
		Addresses int
	}
	if err := db.WithContext(ctx).Raw(`SELECT DISTINCT ON (source) source, day, addresses FROM tax_sanctions_list_days ORDER BY source, day DESC`).Scan(&days).Error; err != nil {
		return "", err
	}
	parts := []string{}
	for _, d := range days {
		parts = append(parts, fmt.Sprintf("%s %s (%d)", d.Source, d.Day.Format("2006-01-02"), d.Addresses))
	}
	var scans []struct {
		Place   string
		Through int64
		Target  int64
	}
	if err := db.WithContext(ctx).Raw(`SELECT place, through, target FROM tax_sanctions_scan ORDER BY place`).Scan(&scans).Error; err != nil {
		return "", err
	}
	for _, s := range scans {
		parts = append(parts, fmt.Sprintf("scan %s %d/%d", s.Place, s.Through, s.Target))
	}
	var run struct {
		FinishedAt time.Time
		Wallets    int
		Capped     bool
	}
	if err := db.WithContext(ctx).Raw(`SELECT finished_at, wallets, capped FROM tax_sanctions_runs ORDER BY id DESC LIMIT 1`).Scan(&run).Error; err != nil {
		return "", err
	}
	if !run.FinishedAt.IsZero() {
		parts = append(parts, fmt.Sprintf("screen %s: %d wallets linked, capped=%t", run.FinishedAt.UTC().Format(time.RFC3339), run.Wallets, run.Capped))
	} else {
		parts = append(parts, "screen not run yet")
	}
	return "sanctions status: " + strings.Join(parts, "; "), nil
}
