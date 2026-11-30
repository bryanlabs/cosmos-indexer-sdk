package taxapi

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
)

const (
	sourceHeld      = "held"
	sourceEffective = "effective"
	sourceRecipient = "recipient"
)

// sourceInclusionCase is one transaction the cosmoshub-4 archive holds twice,
// read from the cached block and block_results of both blocks. Wallets are
// placeholders ({W1}, {W2}, ...), amounts are scaled, and signatures,
// sequences and packet fields are replaced; codes, codespaces, log classes,
// gas and the event layout are the chain's. The transaction bytes are
// rebuilt with the same fee and wallets, so both copies share one hash.
type sourceInclusionCase struct {
	Name       string   `json:"name"`
	Fee        string   `json:"fee"`
	TxWallets  []string `json:"tx_wallets"`
	Inclusions []struct {
		Role   string `json:"role"`
		Offset int64  `json:"offset"`
		Result struct {
			Code      uint32  `json:"code"`
			Codespace string  `json:"codespace"`
			Log       string  `json:"log"`
			GasWanted string  `json:"gas_wanted"`
			Events    []event `json:"events"`
		} `json:"result"`
		BlockEvents []event `json:"begin_block_events"`
	} `json:"inclusions"`
}

// Heights the source cases are placed at, in the era each was read from: a
// sequence reject and a funds reject (both code 32/5 with no events) before
// a copy that ran, an out-of-gas copy turned away before one that paid its
// fee, and, before Gaia v6, a sequence reject before a message failure that
// paid its fee.
var sourceCaseBase = map[string]int64{
	"rejected-sequence-then-ran":           18000010,
	"rejected-funds-then-ran":              18000110,
	"out-of-gas-twice":                     19000010,
	"pre-v6-sequence-then-message-failure": 8100010,
}

type sourceCase struct {
	sourceInclusionCase
	wallets  map[string]string
	tx       []byte
	held     int64
	eff      int64
	payer    string
	heldCode uint32
	effCode  uint32
	// feeCollector is set when the effective copy's events credit the fee.
	feeCollector string
}

func (c sourceCase) fill(s string) string {
	for k, v := range c.wallets {
		s = strings.ReplaceAll(s, k, v)
	}
	return s
}

func (c sourceCase) events(in []event) []event {
	out := make([]event, len(in))
	for i, e := range in {
		out[i] = event{Type: e.Type, Attributes: make([]attr, len(e.Attributes))}
		for j, a := range e.Attributes {
			out[i].Attributes[j] = attr{Key: a.Key, Value: c.fill(a.Value)}
		}
	}
	return out
}

// loadSourceCases reads the fixture, gives each case its own wallets and
// writes both of its blocks to the cache dir.
func loadSourceCases(t *testing.T, dir string) []sourceCase {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "repeated-inclusions-source.jsonl"))
	require.NoError(t, err)
	defer f.Close()
	var out []sourceCase
	next := byte(200)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var c sourceCase
		require.NoError(t, json.Unmarshal(sc.Bytes(), &c.sourceInclusionCase))
		base, ok := sourceCaseBase[c.Name]
		require.True(t, ok, c.Name)
		c.wallets = map[string]string{}
		for i := 1; i <= 9; i++ {
			c.wallets[fmt.Sprintf("{W%d}", i)] = testAddress(t, next)
			next++
		}
		// The fee went to the fee collector: the account the fee-sized
		// transfer of the effective copy credits. It is the real module
		// account here, so the block checks treat it as the chain does.
		for _, inc := range c.Inclusions {
			for _, e := range inc.Result.Events {
				var to, amt string
				for _, a := range e.Attributes {
					switch a.Key {
					case sourceRecipient:
						to = a.Value
					case apiAmount:
						amt = a.Value
					}
				}
				if inc.Role == sourceEffective && e.Type == apiTransfer && amt == c.Fee && to != "" {
					fc, err := sdk.Bech32ifyAddressBytes(sdk.GetConfig().GetBech32AccountAddrPrefix(), authtypes.NewModuleAddress(moduleFeeCollector))
					require.NoError(t, err)
					c.wallets[to], c.feeCollector = fc, fc
				}
			}
		}
		// The first wallet in the bytes signed and paid; its key is in the
		// transaction, as on chain.
		key := secp256k1.GenPrivKeyFromSecret([]byte(c.Name))
		signer, err := sdk.Bech32ifyAddressBytes(sdk.GetConfig().GetBech32AccountAddrPrefix(), key.PubKey().Address())
		require.NoError(t, err)
		c.wallets[c.TxWallets[0]] = signer
		var named []string
		for _, w := range c.TxWallets {
			named = append(named, c.fill(w))
		}
		c.tx = signedWalletTx(t, key, c.Name, c.Fee, named...)
		c.payer = named[0]
		require.Len(t, c.Inclusions, 2)
		for _, inc := range c.Inclusions {
			h := base + inc.Offset
			res := pgTxResult{Code: inc.Result.Code, Codespace: inc.Result.Codespace, Log: c.fill(inc.Result.Log), GasWanted: inc.Result.GasWanted, Events: c.events(inc.Result.Events)}
			if res.Events == nil {
				res.Events = []event{}
			}
			for _, e := range res.Events {
				for _, a := range e.Attributes {
					if e.Type == "tx" && a.Key == "fee_payer" {
						c.payer = a.Value
					}
				}
			}
			var blk cachedBlockBody
			blk.Block.Header.Height, blk.Block.Data.Txs = strconv.FormatInt(h, 10), []string{base64.StdEncoding.EncodeToString(c.tx)}
			writeCached(t, dir, h, cachedBlock, blk)
			writeCached(t, dir, h, "block_results", map[string]any{pgHeightKey: strconv.FormatInt(h, 10), pgResultsKey: []pgTxResult{res}, "finalize_block_events": c.events(inc.BlockEvents)})
			switch inc.Role {
			case sourceHeld:
				c.held, c.heldCode = h, inc.Result.Code
			case sourceEffective:
				c.eff, c.effCode = h, inc.Result.Code
			}
		}
		require.NotZero(t, c.held, c.Name)
		require.NotZero(t, c.eff, c.Name)
		out = append(out, c)
	}
	require.NoError(t, sc.Err())
	require.Len(t, out, len(sourceCaseBase))
	return out
}

// The chain's own results decide which copy counts. A copy turned away by
// the ante handler (no events, or before Gaia v6 a sequence reject) changed
// nothing and paid nothing, so the ledger scan never calls its block short.
// The copy that ran, or that failed after paying its fee, is the one the
// index must hold, and the fee it paid is what its events (or before Gaia
// v7 its declared fee) say.
func TestRepeatedInclusionsSourceScan(t *testing.T) {
	dir := t.TempDir()
	node := &ledgerNode{cache: dir}
	for _, c := range loadSourceCases(t, dir) {
		hash := txHash(string(c.tx))
		// The sweep and the hole recheck read blocks this way.
		scan := func(h int64) nodeTx {
			txs, err := node.chainBlockTxs(apiMainnet, h)
			require.NoError(t, err, c.Name)
			require.Len(t, txs, 1, c.Name)
			require.Equal(t, hash, txs[0].Hash, c.Name)
			return txs[0]
		}
		held := scan(c.held)
		require.Equal(t, c.heldCode, held.Code, c.Name)
		require.True(t, held.Rejected, "%s: the copy turned away is rejected", c.Name)
		require.Empty(t, held.Charged, "%s: the copy turned away paid nothing", c.Name)
		n, _, _ := scanHole([]nodeTx{held}, nil)
		require.Zero(t, n, "%s: a rejected copy missing from the index is no hole", c.Name)

		eff := scan(c.eff)
		require.Equal(t, c.effCode, eff.Code, c.Name)
		require.False(t, eff.Rejected, c.Name)
		if c.effCode != 0 {
			require.True(t, eff.ChargeKnown, c.Name)
			require.Equal(t, c.Fee, eff.Charged, "%s: the failed copy paid its declared fee", c.Name)
		}
		n, accounts, known := scanHole([]nodeTx{eff}, nil)
		require.Equal(t, 1, n, "%s: the copy that took effect must be indexed at its block", c.Name)
		require.Contains(t, accounts, c.payer, c.Name)
		require.True(t, known, c.Name)
		if c.effCode != 0 {
			require.Contains(t, accounts, feeCollectorAddress(), "%s: the fee went to the fee collector", c.Name)
		}
		n, _, _ = scanHole([]nodeTx{eff}, []indexedTx{{Height: c.eff, Indexed: true, Hash: hash, Code: c.effCode, Messages: true}})
		require.Zero(t, n, c.Name)
	}
}

// The repair run over the source cases: each index row sits at the copy the
// chain turned away, as the hash upsert left it. The dry run plans the copy
// that took effect with the kind and fee its results show, the apply records
// both copies and clears the holes, and afterwards every payer's fee is read
// once, at the block that charged it, and the transfer that ran is read once,
// at the block it ran.
func TestRepairRepeatedInclusionsSourcePostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres repeated inclusion verification")
	}
	dir := t.TempDir()
	cases := loadSourceCases(t, dir)
	f := newInclusionFixture(t)

	sqls := []string{
		"DELETE FROM blocks", "DELETE FROM txes", "DELETE FROM messages", "DELETE FROM message_events",
		"DELETE FROM message_event_types", "DELETE FROM message_event_attributes", "DELETE FROM message_event_attribute_keys",
		"DELETE FROM block_events", "DELETE FROM block_event_attributes", "DELETE FROM addresses", "DELETE FROM fees",
		"DELETE FROM tax_failed_tx_fees", "DELETE FROM tax_index_holes", "DELETE FROM tax_index_hole_addresses",
	}
	types, keys := map[string]int{}, map[string]int{}
	id := func(m map[string]int, k string) int {
		if v, ok := m[k]; ok {
			return v
		}
		m[k] = len(m) + 1
		return m[k]
	}
	deltas := map[string]map[int64]int64{}
	move := func(addr string, h, v int64) {
		if deltas[addr] == nil {
			deltas[addr] = map[int64]int64{}
		}
		deltas[addr][h] += v
	}
	amount := func(s string) int64 {
		v, err := strconv.ParseInt(strings.TrimSuffix(s, apiUatom), 10, 64)
		require.NoError(t, err, s)
		return v
	}
	wallets := map[string]string{}
	msgID, evID := 0, 0
	for i, c := range cases {
		tx := i + 1
		for _, h := range []int64{c.held, c.eff} {
			sqls = append(sqls, fmt.Sprintf("INSERT INTO blocks VALUES (%d,1,%d,timestamptz '2022-03-01' + %d * interval '6 seconds',true,true)", h, h, h-8000000))
		}
		sqls = append(sqls,
			fmt.Sprintf("INSERT INTO txes VALUES (%d,%d,'%s',%d)", tx, c.held, txHash(string(c.tx)), c.heldCode),
			fmt.Sprintf("INSERT INTO addresses VALUES (%d,'%s')", tx, c.payer),
			fmt.Sprintf("INSERT INTO fees VALUES (%d,1,%d,%d)", tx, amount(c.Fee), tx),
		)
		if c.heldCode != 0 {
			sqls = append(sqls, fmt.Sprintf("INSERT INTO tax_failed_tx_fees VALUES (%d,'')", tx))
		}
		// The row keeps the messages and events of the copy that ran.
		for _, inc := range c.Inclusions {
			if inc.Role != sourceEffective || inc.Result.Code != 0 {
				continue
			}
			var msgs []struct {
				Events []event `json:"events"`
			}
			require.NoError(t, json.Unmarshal([]byte(c.fill(inc.Result.Log)), &msgs), c.Name)
			for _, m := range msgs {
				msgID++
				sqls = append(sqls, fmt.Sprintf("INSERT INTO messages VALUES (%d,%d)", msgID, tx))
				for j, e := range m.Events {
					evID++
					sqls = append(sqls, fmt.Sprintf("INSERT INTO message_events VALUES (%d,%d,%d,%d)", evID, msgID, id(types, e.Type), j))
					for k, a := range e.Attributes {
						sqls = append(sqls, fmt.Sprintf("INSERT INTO message_event_attributes VALUES (%d,%d,'%s',%d)", evID, id(keys, a.Key), a.Value, k))
					}
				}
			}
		}
		// The chain's balances move as the results that took effect say;
		// before Gaia v6 there are no coin events and the payer pays the fee
		// to the fee collector.
		for _, inc := range c.Inclusions {
			if inc.Role != sourceEffective {
				continue
			}
			if len(inc.Result.Events) == 0 {
				move(c.payer, c.eff, -amount(c.Fee))
				move(feeCollectorAddress(), c.eff, amount(c.Fee))
			}
			for _, e := range c.events(inc.Result.Events) {
				var who string
				var v int64
				for _, a := range e.Attributes {
					switch a.Key {
					case attrSpender, attrReceiver:
						who = a.Value
					case apiAmount:
						v = amount(a.Value)
					}
				}
				switch e.Type {
				case ledgerCoinSpent:
					move(who, c.eff, -v)
				case ledgerCoinReceived:
					move(who, c.eff, v)
				}
			}
		}
		sqls = append(sqls, fmt.Sprintf("INSERT INTO tax_index_holes VALUES ('mainnet',%d,1,true)", c.eff))
		// The hole names what the scanner names: every account in the
		// transaction's bytes and events, the fee collector included.
		effTxs, err := (&ledgerNode{cache: dir}).chainBlockTxs(apiMainnet, c.eff)
		require.NoError(t, err, c.Name)
		short, named, known := scanHole(effTxs, nil)
		require.Equal(t, 1, short, c.Name)
		require.Contains(t, named, c.payer, c.Name)
		require.True(t, known, c.Name)
		if c.feeCollector != "" || c.effCode != 0 {
			require.Contains(t, named, feeCollectorAddress(), c.Name)
		}
		for _, a := range named {
			sqls = append(sqls, fmt.Sprintf("INSERT INTO tax_index_hole_addresses VALUES ('mainnet',%d,'%s')", c.eff, a))
		}
		wallets[c.Name] = c.payer
	}
	for k, v := range types {
		sqls = append(sqls, fmt.Sprintf("INSERT INTO message_event_types VALUES (%d,'%s')", v, k))
	}
	for k, v := range keys {
		sqls = append(sqls, fmt.Sprintf("INSERT INTO message_event_attribute_keys VALUES (%d,'%s')", v, k))
	}
	for _, sql := range sqls {
		require.NoError(t, f.db.Exec(sql).Error, sql)
	}
	f.node = inclusionTestNode{deltas: deltas}.serve(t, dir)
	f.w = wallets
	s := &Server{db: f.db, native: DefaultNativeAsset}
	ids := []int64{1}

	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	// Rechecking the holes keeps every one: the copy that took effect, or
	// paid its fee, is not in the index at its block.
	dropped, kept, err := s.RecheckIndexHoles(apiMainnet, f.node, RecheckIndexHolesOptions{}, logf)
	require.NoError(t, err)
	require.Zero(t, dropped)
	require.Equal(t, len(cases), kept)
	dry := filepath.Join(t.TempDir(), "dry.jsonl")
	sum, err := s.RepairRepeatedInclusions("mainnet", f.node, RepeatedInclusionsOptions{BackupPath: dry, Workers: 2}, logf)
	require.NoError(t, err, strings.Join(logs, "\n"))
	require.Equal(t, len(cases), sum.Holes)
	require.Equal(t, len(cases), sum.Proven, "%v\n%s", sum.Blockers, strings.Join(logs, "\n"))
	require.Equal(t, map[string]int{inclusionRanBefore: 2, inclusionPaidFee: 1, inclusionPrePaid: 1}, sum.Kinds)
	plans := f.plans(t, sum, dry)
	for _, c := range cases {
		p := plans[c.eff]
		require.True(t, p.Proven, "%s: %v %v %v", c.Name, p.PlaceBlockers, p.Blockers, p.Checks)
		require.Len(t, p.Effective, 1, c.Name)
		require.Len(t, p.Held, 1, c.Name)
		require.Equal(t, int64(c.effCode), p.Effective[0].Code, c.Name)
		require.Equal(t, int64(c.heldCode), p.Held[0].Code, c.Name)
		require.Equal(t, c.held, p.Held[0].Height, c.Name)
		require.Empty(t, p.Held[0].Charged, "%s: the copy turned away paid nothing", c.Name)
		if c.effCode == 0 {
			require.Empty(t, p.Effective[0].Charged, c.Name)
		} else {
			require.Equal(t, c.Fee, p.Effective[0].Charged, "%s: the charged fee is the chain's", c.Name)
		}
	}
	var n int64
	require.NoError(t, f.db.Model(&TxInclusion{}).Count(&n).Error)
	require.Zero(t, n, "the dry run writes nothing")

	applied := filepath.Join(t.TempDir(), "apply.jsonl")
	sum, err = s.RepairRepeatedInclusions("mainnet", f.node, RepeatedInclusionsOptions{Apply: true, BackupPath: applied, Workers: 2}, logf)
	require.NoError(t, err, strings.Join(logs, "\n"))
	require.Equal(t, len(cases), sum.Proven)
	require.NoError(t, f.db.Model(&TxInclusion{}).Count(&n).Error)
	require.Equal(t, int64(2*len(cases)), n, "both copies of each are kept")
	require.NoError(t, f.db.Model(&TxInclusion{}).Where("effective").Count(&n).Error)
	require.Equal(t, int64(len(cases)), n)
	for i, c := range cases {
		var rows []TxInclusion
		require.NoError(t, f.db.Where("hash = ?", txHash(string(c.tx))).Order("height").Find(&rows).Error)
		require.Len(t, rows, 2, c.Name)
		byRole := map[bool]TxInclusion{}
		for _, r := range rows {
			require.Equal(t, uint(i+1), r.TxID, "%s: both copies point at the one stored row", c.Name)
			byRole[r.Effective] = r
		}
		require.Equal(t, c.held, byRole[false].Height, c.Name)
		require.Equal(t, int64(c.heldCode), byRole[false].Code, c.Name)
		require.Empty(t, byRole[false].Charged, c.Name)
		require.Equal(t, c.eff, byRole[true].Height, c.Name)
		require.Equal(t, int64(c.effCode), byRole[true].Code, c.Name)
	}
	require.NoError(t, f.db.Model(&IndexHoleClearance{}).Count(&n).Error)
	require.Equal(t, int64(len(cases)), n)

	for _, c := range cases {
		fees, unknown, err := s.ledgerFees(apiMainnet, ids, c.payer, 0, 20000000, nil)
		require.NoError(t, err, c.Name)
		require.Zero(t, unknown, c.Name)
		require.Len(t, fees, 1, "%s: one fee, not one per copy", c.Name)
		require.Equal(t, c.eff, fees[0].Height, c.Name)
		require.Equal(t, amount(c.Fee), fees[0].Coins.AmountOf(apiUatom).Int64(), c.Name)
		events, _, err := s.ledgerEvents(ids, c.payer, "", 0, 20000000)
		require.NoError(t, err, c.Name)
		for _, e := range events {
			require.Equal(t, c.eff, e.Height, "%s: a movement is read at the block it ran", c.Name)
		}
		// Each coin movement of the copy that ran is read exactly once.
		require.Equal(t, sourceCoinEvents(t, c, c.payer), readCoinEvents(events), c.Name)
		if c.effCode != 0 {
			require.Empty(t, events, "%s: a failed copy moves nothing but its fee", c.Name)
		}
		reason, err := s.checkAccountAcross("mainnet", ids, f.node, c.payer, c.eff, &rateCache{})
		require.NoError(t, err, c.Name)
		require.Empty(t, reason, c.Name)
		reason, err = s.checkAccountAcross("mainnet", ids, f.node, c.payer, c.held, &rateCache{})
		require.NoError(t, err, c.Name)
		require.Empty(t, reason, c.Name)
	}
	requireSameBlockReads(t, f, s)

	// A second run finds nothing left to do.
	again := filepath.Join(t.TempDir(), "again.jsonl")
	sum, err = s.RepairRepeatedInclusions("mainnet", f.node, RepeatedInclusionsOptions{Apply: true, BackupPath: again, Workers: 2}, logf)
	require.NoError(t, err)
	require.Zero(t, sum.Holes)
	require.NoError(t, f.db.Model(&TxInclusion{}).Count(&n).Error)
	require.Equal(t, int64(2*len(cases)), n)
}

// sourceCoinEvents is each coin event of the effective copy's message log
// that names addr, as "type key=value ...", sorted.
func sourceCoinEvents(t *testing.T, c sourceCase, addr string) []string {
	t.Helper()
	var out []string
	for _, inc := range c.Inclusions {
		if inc.Role != sourceEffective || inc.Result.Code != 0 {
			continue
		}
		var msgs []struct {
			Events []event `json:"events"`
		}
		require.NoError(t, json.Unmarshal([]byte(c.fill(inc.Result.Log)), &msgs), c.Name)
		for _, m := range msgs {
			for _, e := range m.Events {
				var attrs []ledgerAttr
				for _, a := range e.Attributes {
					attrs = append(attrs, ledgerAttr(a))
				}
				if line, ok := coinEventLine(e.Type, attrs, addr); ok {
					out = append(out, line)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// readCoinEvents is each coin event the ledger read, in the same form.
func readCoinEvents(events []ledgerEvent) []string {
	var out []string
	for _, e := range events {
		if line, ok := coinEventLine(e.Type, e.Attrs, ""); ok {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out
}

func coinEventLine(typ string, attrs []ledgerAttr, addr string) (string, bool) {
	if typ != ledgerCoinSpent && typ != ledgerCoinReceived {
		return "", false
	}
	parts, names := []string{typ}, addr == ""
	for _, a := range attrs {
		parts = append(parts, a.Key+"="+a.Value)
		names = names || a.Value == addr
	}
	return strings.Join(parts, " "), names
}

// signedWalletTx is walletTx signed by key, whose public key the signer info
// carries as a first-time signer's does.
func signedWalletTx(t *testing.T, key *secp256k1.PrivKey, memo, fee string, wallets ...string) []byte {
	t.Helper()
	body := txtypes.TxBody{Memo: memo + " " + strings.Join(wallets, " ")}
	bodyBytes, err := body.Marshal()
	require.NoError(t, err)
	pk, err := codectypes.NewAnyWithValue(key.PubKey())
	require.NoError(t, err)
	auth := txtypes.AuthInfo{
		SignerInfos: []*txtypes.SignerInfo{{PublicKey: pk, Sequence: 6}},
		Fee:         &txtypes.Fee{Amount: coins(t, fee), GasLimit: 200000},
	}
	authBytes, err := auth.Marshal()
	require.NoError(t, err)
	raw := txtypes.TxRaw{BodyBytes: bodyBytes, AuthInfoBytes: authBytes, Signatures: [][]byte{[]byte("sig")}}
	out, err := raw.Marshal()
	require.NoError(t, err)
	return out
}
