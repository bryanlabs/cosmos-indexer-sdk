package taxapi

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// nodeTx is one transaction of a block as the chain has it.
// The bank events naming coins an account received and spent.
const (
	ledgerCoinReceived = "coin_received"
	ledgerCoinSpent    = "coin_spent"
)

type nodeTx struct {
	Hash     string
	Code     uint32
	Accounts []string
	// Charged is the coins a failed transaction's fee deduction moved, and
	// ChargeKnown says the block results settle it. Only a failed
	// transaction has either.
	Charged     string
	ChargeKnown bool
	// Granter is the account whose fee grant paid the fee, if any.
	Granter string
	// Rejected is a failed transaction with no events: the ante handler
	// turned it away, so it changed nothing, not even the fee, and the same
	// bytes can be included again in a later block. Before Gaia v7 a failed
	// transaction had no events even when its fee was charged;
	// settlePreEventBlock then decides it from the transaction's result, and
	// a failed transaction it cannot settle has ChargeKnown unset.
	Rejected bool
	// PayerUnknown is a failed transaction that may have paid its fee
	// (before Gaia v7, with no events) whose bytes do not name the payer, so
	// the accounts it changed are not all known.
	PayerUnknown bool
}

// failedTxResult is what the block results say about one failed
// transaction, read where the SDK emitted no coin events (before Gaia v6 on
// cosmoshub-4).
type failedTxResult struct {
	Code      uint32
	Codespace string
	Log       string
	GasWanted int64
	TxBytes   int
	Signers   int
	// Fee is the fee the transaction declared, "" for none, and FeeRead
	// says the transaction's bytes decoded.
	Fee     string
	FeeRead bool
	// Payer is the account the fee was taken from, as the bytes name it:
	// the fee's payer, else the first signer. "" when they do not say.
	Payer string
}

// Before SDK 0.44 a failed transaction's result carries no events at all, so
// the fee it paid follows from where it failed. runTx in SDK 0.41 and 0.42
// decodes the transaction and checks its messages' ValidateBasic first, then
// runs the ante handler, which deducts the fee, on a cached store that is
// written only when the whole ante chain passes, and runs the messages after
// that. So a transaction turned away before or inside the ante handler paid
// nothing, and one whose message failed paid its declared fee. runMsgs names
// the failing message's index in every error it returns, and nothing before
// it does, so the log tells the two apart, except for three cases: an
// out-of-gas panic, which reads the same in the ante handler and in a
// message; a panic, whose log is redacted; and an error with no ABCI code,
// which is redacted to "internal".
const (
	msgFailurePrefix  = "failed to execute message; message index: "
	msgUnroutedPrefix = "unrecognized message "
	msgIndexMarker    = "; message index: "
	outOfGasPrefix    = "out of gas in location: "
	// sdkInternalCode and sdkPanicCode are the redacted errors.
	sdkInternalCode = 1
	sdkPanicCode    = 111222
	// preCoinEventsAnteGas bounds the gas the SDK 0.42 ante handler spends
	// on one signature beyond the transaction size charge of ten gas a
	// byte. An out-of-gas panic in a transaction whose gas limit reaches
	// that for every signature came from a message: the ante handler had
	// finished within the limit.
	preCoinEventsAnteGas = 100000
)

// preCoinEventsCharge settles a failed transaction's fee from its result in
// a block without coin events. ok is false when the result does not settle
// it.
func preCoinEventsCharge(r failedTxResult) (charged string, ok bool) {
	switch {
	case strings.HasPrefix(r.Log, msgFailurePrefix),
		strings.HasPrefix(r.Log, msgUnroutedPrefix) && strings.Contains(r.Log, msgIndexMarker):
		return r.Fee, r.FeeRead
	case r.Codespace == "sdk" && strings.HasPrefix(r.Log, outOfGasPrefix):
		limit := int64(10*r.TxBytes) + int64(max(r.Signers, 1))*preCoinEventsAnteGas
		if r.FeeRead && (r.Fee == "" || r.GasWanted >= limit) {
			return r.Fee, true
		}
		return "", false
	case r.Codespace == "undefined" && r.Code == sdkInternalCode,
		r.Codespace == "undefined" && r.Code == sdkPanicCode:
		return "", false
	}
	return "", true
}

// rpcResult reads one RPC response at height, from the block cache when the
// node has one. The cache keeps each response whole, gzipped, under the
// height's ten-thousand-block folder.
func (n *ledgerNode) rpcResult(method string, height int64, out any) error {
	if n.cache == "" {
		return n.note(n.rpc.GetJSON("/"+method, url.Values{rpcHeightParam: {strconv.FormatInt(height, 10)}}, out))
	}
	f, err := os.Open(filepath.Join(n.cache, strconv.FormatInt(height/10000, 10), fmt.Sprintf("%d-%s.raw.gz", height, method)))
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%s %d: %w", method, height, err)
	}
	if err := json.NewDecoder(gz).Decode(out); err != nil {
		return fmt.Errorf("%s %d: %w", method, height, err)
	}
	return nil
}

// blockTxs reads a block's transactions from the node with every account
// each one names in its bytes or any of its events, the fee a failed one was
// charged and the granter of a fee grant that paid.
func (n *ledgerNode) blockTxs(height int64) ([]nodeTx, error) {
	b, err := n.blockScan(height, false)
	if err != nil {
		return nil, err
	}
	return b.txs, nil
}

// chainBlockTxs is blockTxs with each failed transaction of a cosmoshub-4
// block before Gaia v7 settled from its result (settlePreEventBlock). Those
// blocks carry no events on a failed transaction whether or not it paid, so
// unsettled every one of them reads as turned away, and a fee-paying copy
// missing from the index would never count as a hole.
func (n *ledgerNode) chainBlockTxs(chain string, height int64) ([]nodeTx, error) {
	pre := chainParam(chain) == apiMainnet && height < hubFailedTxEventsFrom
	b, err := n.blockScan(height, pre)
	if err != nil {
		return nil, err
	}
	if pre {
		settlePreEventBlock(height, b)
	}
	return b.txs, nil
}

// scannedBlock is one block as blockScan read it.
type scannedBlock struct {
	txs []nodeTx
	// raw holds each transaction's codespace and, when decoded, its declared
	// fee and fee granter, in block order.
	raw []rawTxInfo
}

// blockScan reads a block's transactions and results once. With decodeFees
// it also decodes each transaction's declared fee and granter from its bytes.
func (n *ledgerNode) blockScan(height int64, decodeFees bool) (scannedBlock, error) {
	var blk struct {
		Result struct {
			Block struct {
				Header struct {
					Height string `json:"height"`
				} `json:"header"`
				Data struct {
					Txs []string `json:"txs"`
				} `json:"data"`
			} `json:"block"`
		} `json:"result"`
	}
	var none scannedBlock
	if err := n.rpcResult("block", height, &blk); err != nil {
		return none, err
	}
	if h := blk.Result.Block.Header.Height; h != strconv.FormatInt(height, 10) {
		return none, fmt.Errorf("block %d: response is for height %q", height, h)
	}
	var res struct {
		Result struct {
			Height     string `json:"height"`
			TxsResults []struct {
				Code      uint32     `json:"code"`
				Codespace string     `json:"codespace"`
				Log       string     `json:"log"`
				GasWanted string     `json:"gas_wanted"`
				Events    []rpcEvent `json:"events"`
			} `json:"txs_results"`
			BeginBlockEvents    []rpcEvent `json:"begin_block_events"`
			FinalizeBlockEvents []rpcEvent `json:"finalize_block_events"`
		} `json:"result"`
	}
	if err := n.rpcResult("block_results", height, &res); err != nil {
		return none, err
	}
	if h := res.Result.Height; h != strconv.FormatInt(height, 10) {
		return none, fmt.Errorf("block results %d: response is for height %q", height, h)
	}
	txs, results := blk.Result.Block.Data.Txs, res.Result.TxsResults
	if len(txs) != len(results) {
		return none, fmt.Errorf("block %d has %d txs and %d results", height, len(txs), len(results))
	}
	// SDK 0.44 and later emit coin events in every block's own events (the
	// mint at least). A failed transaction that paid its fee carries the
	// bank's coin_spent, or on Gaia v7 to v17 only the ante's tx fee event.
	coinEvents := false
	for _, e := range append(res.Result.BeginBlockEvents, res.Result.FinalizeBlockEvents...) {
		if e.Type == ledgerCoinSpent || e.Type == ledgerCoinReceived || e.Type == "coinbase" {
			coinEvents = true
			break
		}
	}
	pat := regexp.MustCompile(sdk.GetConfig().GetBech32AccountAddrPrefix() + `1[02-9ac-hj-np-z]{38,58}`)
	out := make([]nodeTx, 0, len(txs))
	infos := make([]rawTxInfo, 0, len(txs))
	for i, t := range results {
		raw, err := base64.StdEncoding.DecodeString(txs[i])
		if err != nil {
			return none, err
		}
		info := rawTxInfo{Codespace: t.Codespace}
		if decodeFees {
			info.Fee, info.FeeGranter, info.FeeDecoded = decodeTxFee(raw)
		}
		infos = append(infos, info)
		sum := sha256.Sum256(raw)
		found := map[string]bool{}
		for _, m := range pat.FindAll(raw, -1) {
			found[string(m)] = true
		}
		var spent []string
		granter, feeEvent := "", ""
		for _, e := range t.Events {
			for _, a := range e.Attributes {
				vals := []string{a.Value}
				if v, err := base64.StdEncoding.DecodeString(a.Value); err == nil {
					vals = append(vals, string(v))
				}
				for _, v := range vals {
					for _, m := range pat.FindAllString(v, -1) {
						found[m] = true
					}
				}
				switch k, v := a.decoded(); {
				case e.Type == "coin_spent" && k == "amount":
					spent = append(spent, v)
				case e.Type == "use_feegrant" && k == "granter":
					granter = v
				case e.Type == "tx" && k == "fee" && feeEvent == "":
					feeEvent = v
				}
			}
		}
		tx := nodeTx{Hash: strings.ToUpper(hex.EncodeToString(sum[:])), Code: t.Code, Granter: granter, Rejected: t.Code != 0 && len(t.Events) == 0}
		if tx.Rejected {
			gw, _ := strconv.ParseInt(t.GasWanted, 10, 64)
			fee, signers, read := declaredFee(raw)
			infos[i].Failed = &failedTxResult{
				Code: t.Code, Codespace: t.Codespace, Log: t.Log, GasWanted: gw,
				TxBytes: len(raw), Signers: signers, Fee: fee, FeeRead: read, Payer: txFeePayer(raw),
			}
		}
		switch {
		case t.Code == 0:
		case len(spent) == 0 && feeEvent != "":
			// The ante handler names the fee only once it has deducted it.
			// Gaia v7 to v17 failed transactions carry that tx fee event
			// without the bank's coin_spent, so the event settles it. A fee
			// of only zero amounts is nothing charged; one that does not
			// read as coins stays unsettled.
			tx.Charged, tx.ChargeKnown = feeEventCharge(feeEvent)
		case coinEvents || len(t.Events) > 0:
			tx.Charged, tx.ChargeKnown = strings.Join(spent, ","), true
		default:
			tx.Charged, tx.ChargeKnown = preCoinEventsCharge(*infos[i].Failed)
		}
		for a := range found {
			tx.Accounts = append(tx.Accounts, a)
		}
		sort.Strings(tx.Accounts)
		out = append(out, tx)
	}
	return scannedBlock{txs: out, raw: infos}, nil
}

// pubKeyRegistry decodes signers' public keys.
var pubKeyRegistry = func() codectypes.InterfaceRegistry {
	r := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(r)
	return r
}()

// txFeePayer names the account a transaction's fee is taken from: the fee's
// payer when it sets one, else the first signer, read from its public key.
// It returns "" when the bytes do not say (a signer whose key the chain
// already held may leave it out).
func txFeePayer(raw []byte) (payer string) {
	// A malformed key makes the SDK panic when it derives the address.
	defer func() {
		if recover() != nil {
			payer = ""
		}
	}()
	var tx txtypes.TxRaw
	if err := tx.Unmarshal(raw); err != nil {
		return ""
	}
	var auth txtypes.AuthInfo
	if err := auth.Unmarshal(tx.AuthInfoBytes); err != nil {
		return ""
	}
	if auth.Fee != nil && auth.Fee.Payer != "" {
		return canonicalAccount(auth.Fee.Payer)
	}
	if len(auth.SignerInfos) == 0 || auth.SignerInfos[0].PublicKey == nil {
		return ""
	}
	var pk cryptotypes.PubKey
	if err := pubKeyRegistry.UnpackAny(auth.SignerInfos[0].PublicKey, &pk); err != nil || pk == nil {
		return ""
	}
	addr, err := sdk.Bech32ifyAddressBytes(sdk.GetConfig().GetBech32AccountAddrPrefix(), pk.Address())
	if err != nil {
		return ""
	}
	return addr
}

// canonicalAccount is an account address as the wallet reads spell it, or ""
// when it does not parse.
func canonicalAccount(addr string) string {
	a, err := sdk.AccAddressFromBech32(addr)
	if err != nil {
		return ""
	}
	return a.String()
}

// declaredFee reads the fee, without zero coins, and the number of
// signatures from a transaction's bytes. ok is false for bytes that do not
// decode.
func declaredFee(raw []byte) (fee string, signers int, ok bool) {
	var tx txtypes.TxRaw
	if err := tx.Unmarshal(raw); err != nil {
		return "", 0, false
	}
	var auth txtypes.AuthInfo
	if err := auth.Unmarshal(tx.AuthInfoBytes); err != nil {
		return "", 0, false
	}
	var coins sdk.Coins
	if auth.Fee != nil {
		for _, c := range auth.Fee.Amount {
			if c.Amount.IsNil() || !c.Amount.IsPositive() {
				continue
			}
			coins = append(coins, c)
		}
	}
	return coins.String(), len(tx.Signatures), true
}

type indexedTx struct {
	Height   int64
	Indexed  bool
	Hash     string
	Code     uint32
	Messages bool
}

// scanHole compares one block's transactions on chain with the index. It
// returns the hole to record, if any: the distinct transactions the chain
// holds, and every account named by a transaction the index lacks or holds
// without its messages. A rejected transaction needs no index row, since it
// changed nothing; the index keeps its hash at the block that included it
// again.
func scanHole(chain []nodeTx, index []indexedTx) (int, []string, bool) {
	have := map[string]indexedTx{}
	for _, x := range index {
		if x.Hash != "" {
			have[strings.ToUpper(x.Hash)] = x
		}
	}
	distinct := map[string]bool{}
	accounts := map[string]bool{}
	short, known := false, true
	for _, t := range chain {
		if t.Rejected || distinct[t.Hash] {
			continue
		}
		distinct[t.Hash] = true
		x, ok := have[t.Hash]
		if ok && (x.Code != 0 || x.Messages) {
			continue
		}
		short = true
		known = known && !t.PayerUnknown
		for _, a := range t.Accounts {
			accounts[a] = true
		}
	}
	if !short {
		return 0, nil, true
	}
	out := make([]string, 0, len(accounts))
	for a := range accounts {
		out = append(out, a)
	}
	sort.Strings(out)
	return len(distinct), out, known
}

// SweepIndexScan extends the scanned span over up to limit newly indexed
// blocks, recording a hole for each block missing a transaction or holding a
// successful one without its messages, so balances can be rebuilt up to the
// newest scanned block. It stops at the first block not yet indexed.
func (s *Server) SweepIndexScan(chain string, ids []int64, limit int64, logf func(string, ...any)) {
	scan, err := s.ledgerScan(chain)
	if err != nil || scan.FeeGrantsTo == 0 {
		return
	}
	node, err := newLedgerNode()
	if err != nil {
		return
	}
	latest, err := node.latestHeight()
	if err != nil {
		logf("index scan: node height: %v", err)
		return
	}
	lo, hi := scan.FeeGrantsTo+1, min(scan.FeeGrantsTo+limit, latest)
	if lo > hi {
		return
	}
	var rows []indexedTx
	if err := s.db.Raw(`
SELECT b.height, b.tx_indexed AND b.block_events_indexed AS indexed, COALESCE(x.hash, '') AS hash, COALESCE(x.code, 0) AS code,
       EXISTS (SELECT 1 FROM messages m WHERE m.tx_id = x.id) AS messages
FROM blocks b LEFT JOIN txes x ON x.block_id = b.id
WHERE b.chain_id IN @ids AND b.height BETWEEN @lo AND @hi
ORDER BY b.height`, map[string]any{"ids": ids, "lo": lo, "hi": hi}).Scan(&rows).Error; err != nil {
		logf("index scan: %v", err)
		return
	}
	byHeight := map[int64][]indexedTx{}
	for _, r := range rows {
		byHeight[r.Height] = append(byHeight[r.Height], r)
	}
	done, holes := scan.FeeGrantsTo, 0
	for h := lo; h <= hi; h++ {
		idx, ok := byHeight[h]
		if !ok || !idx[0].Indexed {
			break
		}
		txs, err := node.chainBlockTxs(chain, h)
		if err != nil {
			logf("index scan: block %d: %v", h, err)
			break
		}
		if n, accounts, known := scanHole(txs, idx); n > 0 {
			if err := s.recordIndexHole(chain, h, n, accounts, known); err != nil {
				logf("index scan: record hole at %d: %v", h, err)
				break
			}
			holes++
		}
		done = h
	}
	if done == scan.FeeGrantsTo {
		return
	}
	if err := s.db.Model(&LedgerScan{}).Where("chain = ?", chain).Update("fee_grants_to", done).Error; err != nil {
		logf("index scan: advance span: %v", err)
		return
	}
	if holes > 0 {
		logf("index scan: scanned to height %d, %d blocks with missing transactions", done, holes)
	}
}

// holeUpsert records a hole again. A retry may learn that a payer is
// unnamed; it never restores certainty an earlier record lacked.
func holeUpsert() clause.OnConflict {
	return clause.OnConflict{
		Columns:   []clause.Column{{Name: apiChain}, {Name: rpcHeightParam}},
		DoUpdates: clause.Set{{Column: clause.Column{Name: "addresses_known"}, Value: gorm.Expr("tax_index_holes.addresses_known AND excluded.addresses_known")}},
	}
}

func (s *Server) recordIndexHole(chain string, height int64, chainTxs int, accounts []string, known bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		// A retry over a hole a repair has since cleared may not widen it:
		// the clearance checked only the accounts recorded then.
		var prev []IndexHole
		if err := tx.Where("chain = ? AND height = ?", chain, height).Find(&prev).Error; err != nil {
			return err
		}
		if len(prev) > 0 {
			change := indexHoleChange{Before: prev[0], After: &IndexHole{AddressesKnown: known}}
			if err := tx.Where("chain = ? AND height = ?", chain, height).Find(&change.BeforeAddresses).Error; err != nil {
				return err
			}
			for _, a := range accounts {
				change.AfterAddresses = append(change.AfterAddresses, IndexHoleAddress{Address: a})
			}
			if widened(change) {
				cleared, err := holeCleared(tx, chain, height)
				if err != nil {
					return err
				}
				if cleared {
					return fmt.Errorf("index hole at %d: cleared hole names accounts its clearance did not check; review it", height)
				}
			}
		}
		if err := tx.Clauses(holeUpsert()).Create(&IndexHole{Chain: chain, Height: height, ChainTxs: chainTxs, AddressesKnown: known}).Error; err != nil {
			return err
		}
		if len(accounts) == 0 {
			return nil
		}
		rows := make([]IndexHoleAddress, 0, len(accounts))
		for _, a := range accounts {
			rows = append(rows, IndexHoleAddress{Chain: chain, Height: height, Address: a})
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 500).Error
	})
}

var feeEventCoin = regexp.MustCompile(`^([0-9]+)([a-zA-Z][a-zA-Z0-9/:._-]*)$`)

// feeEventCharge reads a tx fee event's value as the charge: the coins it
// names, "" when every amount is zero, and not known when a part is not a
// coin.
func feeEventCharge(v string) (string, bool) {
	paid := false
	for _, c := range strings.Split(v, ",") {
		m := feeEventCoin.FindStringSubmatch(strings.TrimSpace(c))
		if m == nil {
			return "", false
		}
		if strings.TrimLeft(m[1], "0") != "" {
			paid = true
		}
	}
	if !paid {
		return "", true
	}
	return v, true
}
