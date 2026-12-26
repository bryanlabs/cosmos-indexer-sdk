package tax

// Some state changes reached the chain without events. The Gaia v11 upgrade at
// cosmoshub-4 16596000 withdrew every Gravity DEX pool coin inside a cache
// context whose events SDK 0.45 discarded, so block_results shows pool coins
// burned and reserves paid out with nothing saying who got what. The events it
// would have emitted are rebuilt from archive balances and stored among the
// block's own BeginBlock events by taxpoolpayout (package poolpayout).

// ReconstructedBlock is a block whose stored BeginBlock events may include
// rebuilt ones. The chain returned Emitted BeginBlock events for it, so every
// event at that index or later is rebuilt.
type ReconstructedBlock struct {
	ChainID string
	Height  int64
	Emitted uint64
}

// ReconstructedSlotSize is how many indexes one rebuilt coin movement (a slot)
// takes. A slot holds every event of its movement and nothing else, so its
// bank debits and credits pair off within it and a wallet's rows classify the
// same from the slots that name the wallet as from the whole block.
const ReconstructedSlotSize = 8

// GaiaV11ForcedWithdrawal is the block the Gravity DEX pools were closed in.
var GaiaV11ForcedWithdrawal = ReconstructedBlock{ChainID: "cosmoshub-4", Height: 16596000, Emitted: 376}

// ReconstructedBlocks lists every such block.
var ReconstructedBlocks = []ReconstructedBlock{GaiaV11ForcedWithdrawal}

// SlotStart returns the first index of the slot the rebuilt event at index is in.
func (b ReconstructedBlock) SlotStart(index uint64) uint64 {
	return b.Emitted + (index-b.Emitted)/ReconstructedSlotSize*ReconstructedSlotSize
}

// rebuiltEventIDs is above every id the database gives a block event.
const rebuiltEventIDs = 1 << 40

// RebuiltEventID is the id reports know the rebuilt event at index by. It
// follows the ids of the events the chain returned and rises in the order the
// module ran, which the ids of rows loaded in several runs need not do.
func RebuiltEventID(index uint64) uint { return uint(rebuiltEventIDs + index) }

// PoolPayoutTreatment is how a report treats the coins the Gaia v11 upgrade
// paid for a wallet's pool coins. The stored events say only what moved, so a
// treatment is a reading of them and changing it reloads nothing.
type PoolPayoutTreatment string

// PoolPayoutTaxableSwap reports the pool coins as disposed of for the reserve
// coins: proceeds are the reserve coins' value that day, which is also their
// new basis.
const PoolPayoutTaxableSwap PoolPayoutTreatment = "taxable_swap"

// ParsePoolPayoutTreatment reads the setting; empty is PoolPayoutTaxableSwap.
func ParsePoolPayoutTreatment(v string) (PoolPayoutTreatment, bool) {
	switch PoolPayoutTreatment(v) {
	case "", PoolPayoutTaxableSwap:
		return PoolPayoutTaxableSwap, true
	}
	return "", false
}

// ApplyPoolPayoutTreatment is the one place the treatment decides anything.
// Each payout's rows share a swap_group and the forced withdrawal trigger, so
// another treatment can regroup or recategorize them here.
func ApplyPoolPayoutTreatment(rows []TaxableEvent, _ PoolPayoutTreatment) []TaxableEvent {
	return rows
}
