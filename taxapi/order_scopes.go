package taxapi

import "strconv"

// orderScopes is the stretches of rows whose order the stored facts do not
// give, within which a take may have run before or after an acquisition.
// MarkOwnTransfers pairs no carry with a leg in one, before the carry check
// (order_oracle.go) computes anything: a fast refusal only, which never
// makes a carry safe.
type orderScopes struct {
	blocks map[blockRef]bool
	txs    map[txRef]bool
	msgs   map[msgRef]bool
	loose  map[looseRef]int
}

type blockRef struct {
	chain string
	at    int64
}

type txRef struct{ chain, hash string }

type msgRef struct {
	chain, hash string
	msg         uint
}

type looseRef struct {
	wallet, chain string
	at            int64
	phase         int
}

// scopesOf finds the stretches of rows: blocks whose transaction order is
// unconfirmed (unconfirmedBlocks) or with rows of no transaction among the
// transactions, transactions with rows that name no message besides their
// fee, beside another such row or beside rows that do, or with two or more
// messages one of whose rows has no stored index, messages whose order is
// not given in the joint calculation (orderGroups), and a wallet's rows of
// no transaction at one instant and phase.
func scopesOf(rows []Row) orderScopes {
	s := orderScopes{blocks: map[blockRef]bool{}, txs: map[txRef]bool{}, msgs: map[msgRef]bool{}, loose: map[looseRef]int{}}
	for b := range unconfirmedBlocks(rows) {
		s.blocks[blockRef{b.chain, b.at}] = true
	}
	for i, g := range orderGroups(rows, true) {
		if r := rows[i]; (g == orderMessageOpen || g == orderMessageMarked) && r.MessageID != 0 {
			s.msgs[msgRef{r.ChainID, r.TxHash, r.MessageID}] = true
		}
	}
	zero, msgs, missing := map[txRef]int{}, map[txRef]map[uint]bool{}, map[txRef]bool{}
	withTx, looseTx := map[blockRef]bool{}, map[blockRef]bool{}
	for _, r := range rows {
		if engineSkips(r) {
			continue
		}
		b := blockRef{r.ChainID, r.Time.UnixNano()}
		if r.TxHash == "" {
			s.loose[looseRef{rowWalletKey(r), r.ChainID, b.at, rowPhase(r)}]++
			if rowPhase(r) == execTransactions {
				looseTx[b] = true
			}
			continue
		}
		withTx[b] = true
		t := txRef{r.ChainID, r.TxHash}
		switch {
		case r.MessageID == 0 && r.Category != apiFee:
			zero[t]++
		case r.MessageID != 0:
			if msgs[t] == nil {
				msgs[t] = map[uint]bool{}
			}
			msgs[t][r.MessageID] = true
			missing[t] = missing[t] || !r.hasMessageIndex
		}
	}
	for b := range looseTx {
		if withTx[b] {
			s.blocks[b] = true
		}
	}
	for t, n := range zero {
		if n > 1 || len(msgs[t]) > 0 {
			s.txs[t] = true
		}
	}
	for t, m := range msgs {
		if len(m) > 1 && missing[t] {
			s.txs[t] = true
		}
	}
	return s
}

// of is the stretches r is in, by name.
func (s orderScopes) of(r Row) []string {
	var out []string
	at := r.Time.UnixNano()
	if s.blocks[blockRef{r.ChainID, at}] && (r.TxHash != "" || rowPhase(r) == execTransactions) {
		out = append(out, "b "+r.ChainID+" "+strconv.FormatInt(at, 10))
	}
	if r.TxHash == "" {
		if l := (looseRef{rowWalletKey(r), r.ChainID, at, rowPhase(r)}); s.loose[l] > 1 {
			out = append(out, "l "+l.wallet+" "+r.ChainID+" "+strconv.FormatInt(at, 10)+" "+strconv.Itoa(l.phase))
		}
		return out
	}
	if s.txs[txRef{r.ChainID, r.TxHash}] {
		out = append(out, "t "+r.ChainID+" "+r.TxHash)
	}
	if r.MessageID != 0 && s.msgs[msgRef{r.ChainID, r.TxHash, r.MessageID}] {
		out = append(out, "m "+r.ChainID+" "+r.TxHash+" "+strconv.FormatUint(uint64(r.MessageID), 10))
	}
	return out
}
