package taxapi

import (
	"fmt"
	"sync"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"gorm.io/gorm"
)

// hubFilteredModules are the module accounts whose block-level coin
// movements the cosmoshub-4 indexer's block event filter leaves out (the
// deployed block-filters.json excludes coin_spent, coin_received or transfer
// events naming them, since every block's mint, fee and reward flows pass
// through them). A balance walked back from their indexed events misses
// those movements, so it is refused rather than rebuilt.
var hubFilteredModules = []string{
	"mint",
	"fee_collector",
	"distribution",
	stakingtypes.BondedPoolName,
	"consumer_rewards_pool",
	// The feemarket module (Gaia v22 on) takes each fee into its own
	// collector in the ante handler and pays the base fee and tip out of it
	// in the same transaction, in transaction-level events the index does not
	// keep, so its indexed events never meet its balance either.
	moduleFeeMarketCollector,
}

// filteredModuleAccount names the module account addr is when its block
// movements are left out of the index on chain, or returns "".
func filteredModuleAccount(chain, addr string) string {
	if chainParam(chain) != apiMainnet {
		return ""
	}
	for _, name := range hubFilteredModules {
		if a := moduleAccount(name); a != "" && a == addr {
			return name
		}
	}
	return ""
}

// filteredModuleReason is the incomplete reason a filtered module account's
// days carry.
func filteredModuleReason(name string) string {
	if name == moduleFeeMarketCollector {
		return fmt.Sprintf("this is the %s module account; the index leaves out the fee and tip movements in and out of it inside each transaction, so its balance cannot be rebuilt from indexed events", name)
	}
	return fmt.Sprintf("this is the %s module account; the index leaves out its block-level coin movements (every block's mint, fee and reward flows), so its balance cannot be rebuilt from indexed events", name)
}

// FilteredModuleAddress is the address of the named module account when the
// index filters its block movements on chain, or "".
func FilteredModuleAddress(chain, name string) string {
	a := moduleAccount(name)
	if a == "" || filteredModuleAccount(chain, a) != name {
		return ""
	}
	return a
}

// storedDayServed reports whether a stored balance day is served as the
// rebuilt balance. A filtered module account's or a consensus account's
// stored day can predate the refusal, so it is walked again, and
// ledgerTargets marks it incomplete. consensus is whether addr is a
// validator's consensus-key account (see consensusAccounts).
func storedDayServed(chain, addr string, row BalanceDay, consensus bool) bool {
	return row.Status == "" && filteredModuleAccount(chain, addr) == "" && !consensus
}

// consensusAccountReason is the incomplete reason a consensus account's days
// carry.
const consensusAccountReason = "this is the account of a validator's consensus key, which receives the block proposer's feemarket tips in transaction-level events the index does not keep, so its balance cannot be rebuilt from indexed events"

// consensusAccounts is the account addresses whose 20 bytes are a consensus
// address the Hub's validator set has held, read from the recorded validator
// set (tax_validator_consensus, which the ledger sweeper keeps current and
// the rate backfill fills for every built day). The feemarket pays each
// block's tips to sdk.AccAddress(proposer consensus address) in events
// outside any message, so those accounts take coins the index never sees.
// It is reread when older than consensusAccountsTTL.
type consensusAccounts struct {
	mu   sync.Mutex
	at   time.Time
	set  map[string]bool
	cons int
}

const consensusAccountsTTL = 10 * time.Minute

// consensusAccount reports whether addr, on chain, is a validator's
// consensus-key account. A read failure is returned, so no stored day is
// served as exact on a guess.
func (s *Server) consensusAccount(chain, addr string) (bool, error) {
	if chainParam(chain) != apiMainnet {
		return false, nil
	}
	set, err := s.consensusAccountSet()
	if err != nil {
		return false, fmt.Errorf("recorded validator consensus addresses: %w", err)
	}
	return set[addr], nil
}

// consensusAccountSet is the consensus accounts, cached when the Server has a
// cache. A Server without a database (a unit test's) has none recorded.
func (s *Server) consensusAccountSet() (map[string]bool, error) {
	if s.db == nil {
		return nil, nil
	}
	c := s.consensus
	if c == nil {
		set, _, err := readConsensusAccounts(s.db)
		return set, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set == nil || time.Since(c.at) > consensusAccountsTTL {
		set, n, err := readConsensusAccounts(s.db)
		if err != nil {
			return nil, err
		}
		c.set, c.cons, c.at = set, n, time.Now()
	}
	return c.set, nil
}

// readConsensusAccounts reads the recorded consensus addresses as account
// addresses, with the number of rows read. A row that is not a bech32
// address fails the read.
func readConsensusAccounts(db *gorm.DB) (map[string]bool, int, error) {
	var cons []string
	if err := db.Model(&ValidatorConsensus{}).Pluck("cons_address", &cons).Error; err != nil {
		return nil, 0, err
	}
	set, err := ConsensusAccounts(cons)
	return set, len(cons), err
}

// ConsensusAccounts is the account addresses of the recorded consensus
// addresses cons (tax_validator_consensus.cons_address), the rule the API
// refuses stored days by, for the offline supply check.
func ConsensusAccounts(cons []string) (map[string]bool, error) {
	prefix := sdk.GetConfig().GetBech32AccountAddrPrefix()
	set := make(map[string]bool, len(cons))
	for _, c := range cons {
		_, raw, err := bech32.DecodeAndConvert(c)
		if err != nil {
			return nil, fmt.Errorf("consensus address is not bech32: %w", err)
		}
		a, err := bech32.ConvertAndEncode(prefix, raw)
		if err != nil {
			return nil, err
		}
		set[a] = true
	}
	return set, nil
}
