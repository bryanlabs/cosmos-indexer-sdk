package taxapi

import (
	"encoding/json"
	"slices"
	"sort"
	"time"

	"gorm.io/gorm"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Attribute values can be long (wasm payloads), so the lookup index is on a
// prefix and every query repeats the full-value comparison.
const blockEventValueIndex = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_block_event_attr_value ON block_event_attributes (left(value, 100))`

// BlockEventsMigrate creates the index that finds a wallet's block events.
func BlockEventsMigrate(db *gorm.DB) error {
	return db.Exec(blockEventValueIndex).Error
}

type blockLifecycle struct {
	BlockID           uint
	LifecyclePosition models.BlockLifecyclePosition
}

type blockEventAttrRow struct {
	EventID           uint
	EventIndex        uint64
	BlockID           uint
	LifecyclePosition models.BlockLifecyclePosition
	Height            int64
	TimeStamp         time.Time
	Type              string
	Key               *string
	Value             *string
}

// blockEventRows classifies every block lifecycle in [start,end) that names
// addr, plus the lifecycles that ended a proposal addr deposited on, and
// adds addr's slash losses in the span after them (slashrows.go).
func (s *Server) blockEventRows(chain, addr string, start, end time.Time) ([]tax.TaxableEvent, error) {
	rows, err := s.blockLifecycleRows(chain, addr, start, end)
	if err != nil || s.slashRowsOff {
		return rows, err
	}
	slashes, err := s.slashEventRows(chain, addr, start, end)
	if err != nil {
		return nil, err
	}
	return append(rows, slashes...), nil
}

// blockLifecycleRows is blockEventRows without the slash losses.
func (s *Server) blockLifecycleRows(chain, addr string, start, end time.Time) ([]tax.TaxableEvent, error) {
	scope := func(q *gorm.DB) *gorm.DB {
		return q.Joins("JOIN blocks b ON b.id = be.block_id").
			Joins("JOIN chains c ON c.id = b.chain_id").
			Where("c.chain_id IN ? AND b.time_stamp >= ? AND b.time_stamp < ?", chainIDs(chain), start, end)
	}
	var lifecycles []blockLifecycle
	if err := scope(s.db.Table("block_event_attributes a").
		Select("DISTINCT be.block_id, be.lifecycle_position").
		Joins("JOIN block_events be ON be.id = a.block_event_id")).
		Where("left(a.value, 100) = left(?, 100) AND a.value = ?", addr, addr).
		Scan(&lifecycles).Error; err != nil {
		return nil, err
	}

	deposits, err := s.walletGovDeposits(chain, addr, end)
	if err != nil {
		return nil, err
	}
	if len(deposits) > 0 {
		ids := map[string]bool{}
		for _, d := range deposits {
			ids[d.ProposalID] = true
		}
		proposals := make([]string, 0, len(ids))
		for id := range ids {
			proposals = append(proposals, id)
		}
		var ended []blockLifecycle
		if err := scope(s.db.Table("block_event_attributes a").
			Select("DISTINCT be.block_id, be.lifecycle_position").
			Joins("JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id").
			Joins("JOIN block_events be ON be.id = a.block_event_id").
			Joins("JOIN block_event_types t ON t.id = be.block_event_type_id")).
			Where("k.key = 'proposal_id' AND t.type IN ('active_proposal', 'inactive_proposal')").
			Where("left(a.value, 100) IN ? AND a.value IN ?", proposals, proposals).
			Scan(&ended).Error; err != nil {
			return nil, err
		}
		lifecycles = append(lifecycles, ended...)
	}
	if len(lifecycles) == 0 {
		return nil, nil
	}

	seen := map[blockLifecycle]bool{}
	blockIDs := []uint{}
	for _, l := range lifecycles {
		if !seen[l] {
			seen[l] = true
			blockIDs = append(blockIDs, l.BlockID)
		}
	}
	attrs, err := s.walletLifecycleAttrs(chain, addr, blockIDs)
	if err != nil {
		return nil, err
	}
	return tax.ApplyPoolPayoutTreatment(classifyBlockAttrs(attrs, seen, addr, deposits), s.poolPayoutTreatment), nil
}

// walletLifecycleAttrs is blockLifecycleAttrs without the other wallets'
// rebuilt events: a rebuilt block (tax.ReconstructedBlocks) holds every payout
// of an upgrade, about half a million attributes, so of those it reads only
// the slots that name addr. The events the chain returned are always read whole.
func (s *Server) walletLifecycleAttrs(chain, addr string, ids []uint) ([]blockEventAttrRow, error) {
	var rebuiltID uint
	var rebuilt tax.ReconstructedBlock
	var before, after []uint
	for _, b := range tax.ReconstructedBlocks {
		var found []uint
		if err := s.db.Table("blocks b").Select("b.id").Joins("JOIN chains c ON c.id = b.chain_id").
			Where("c.chain_id IN ? AND c.chain_id = ? AND b.height = ?", chainIDs(chain), b.ChainID, b.Height).Scan(&found).Error; err != nil {
			return nil, err
		}
		if len(found) == 1 && slices.Contains(ids, found[0]) {
			rebuiltID, rebuilt = found[0], b
		}
	}
	if rebuiltID == 0 {
		return s.blockLifecycleAttrs(ids)
	}
	for _, id := range ids {
		if id < rebuiltID {
			before = append(before, id)
		} else if id > rebuiltID {
			after = append(after, id)
		}
	}
	attrs, err := s.blockLifecycleAttrs(before)
	if err != nil {
		return nil, err
	}
	part, err := s.rebuiltBlockAttrs(rebuiltID, rebuilt, addr)
	if err != nil {
		return nil, err
	}
	attrs = append(attrs, part...)
	if part, err = s.blockLifecycleAttrs(after); err != nil {
		return nil, err
	}
	return append(attrs, part...), nil
}

// rebuiltBlockAttrs reads block id's attributes in lifecycle, event and
// attribute order: the events the chain returned, and the slots naming addr.
func (s *Server) rebuiltBlockAttrs(id uint, b tax.ReconstructedBlock, addr string) ([]blockEventAttrRow, error) {
	var named []uint64
	if err := s.db.Table("block_event_attributes a").Select("DISTINCT be.index").
		Joins("JOIN block_events be ON be.id = a.block_event_id").
		Where("left(a.value, 100) = left(?, 100) AND a.value = ?", addr, addr).
		Where("be.block_id = ? AND be.lifecycle_position = ? AND be.index >= ?", id, models.BeginBlockEvent, b.Emitted).
		Order("be.index").Scan(&named).Error; err != nil {
		return nil, err
	}
	var indexes []uint64
	for _, n := range named {
		if start := b.SlotStart(n); len(indexes) == 0 || indexes[len(indexes)-1] < start {
			for k := range uint64(tax.ReconstructedSlotSize) {
				indexes = append(indexes, start+k)
			}
		}
	}
	var attrs []blockEventAttrRow
	read := func(where string, args ...any) error {
		var part []blockEventAttrRow
		err := s.lifecycleAttrs().Where("be.block_id = ?", id).Where(where, args...).Scan(&part).Error
		attrs = append(attrs, part...)
		return err
	}
	if err := read("be.lifecycle_position = ? AND be.index < ?", models.BeginBlockEvent, b.Emitted); err != nil {
		return nil, err
	}
	if err := inChunks(indexes, func(chunk []uint64) error {
		return read("be.lifecycle_position = ? AND be.index IN ?", models.BeginBlockEvent, chunk)
	}); err != nil {
		return nil, err
	}
	err := read("be.lifecycle_position <> ?", models.BeginBlockEvent)
	return attrs, err
}

// lifecycleAttrs selects block event attributes in block, lifecycle, event and
// attribute order.
func (s *Server) lifecycleAttrs() *gorm.DB {
	return s.db.Table("block_events be").
		Select("be.id AS event_id, be.index AS event_index, be.block_id, be.lifecycle_position, b.height, b.time_stamp, t.type, k.key, a.value").
		Joins("JOIN blocks b ON b.id = be.block_id").
		Joins("JOIN block_event_types t ON t.id = be.block_event_type_id").
		Joins("LEFT JOIN block_event_attributes a ON a.block_event_id = be.id").
		Joins("LEFT JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id").
		Order("be.block_id, be.lifecycle_position, be.index, a.index")
}

// blockLifecycleAttrs reads every block event attribute of the blocks ids, in
// block, lifecycle, event and attribute order. A wallet can name more blocks
// than one statement may bind, so the ids are read in ascending chunks, which
// concatenate to the order one read of every id returns.
func (s *Server) blockLifecycleAttrs(ids []uint) ([]blockEventAttrRow, error) {
	seen := make(map[uint]bool, len(ids))
	blockIDs := make([]uint, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			blockIDs = append(blockIDs, id)
		}
	}
	sort.Slice(blockIDs, func(i, j int) bool { return blockIDs[i] < blockIDs[j] })
	var attrs []blockEventAttrRow
	err := inChunks(blockIDs, func(chunk []uint) error {
		var part []blockEventAttrRow
		if err := s.lifecycleAttrs().Where("be.block_id IN ?", chunk).Scan(&part).Error; err != nil {
			return err
		}
		attrs = append(attrs, part...)
		return nil
	})
	return attrs, err
}

// classifyBlockAttrs groups ordered attribute rows into lifecycles and
// classifies the ones in want. A rebuilt event goes by its place in the block
// (tax.RebuiltEventID), not the id its row was given when it was loaded, so
// rows order and read the same however a load was split or repeated.
func classifyBlockAttrs(attrs []blockEventAttrRow, want map[blockLifecycle]bool, addr string, deposits []tax.GovDeposit) []tax.TaxableEvent {
	var out []tax.TaxableEvent
	var current blockLifecycle
	var events []tax.BlockEvent
	flush := func() {
		if want[current] {
			out = append(out, tax.ClassifyBlockLifecycle(events, addr, deposits)...)
		}
		events = nil
	}
	for i, a := range attrs {
		l := blockLifecycle{BlockID: a.BlockID, LifecyclePosition: a.LifecyclePosition}
		if i == 0 || l != current {
			if i > 0 {
				flush()
			}
			current = l
		}
		if len(events) == 0 || attrs[i-1].EventID != a.EventID {
			phase := tax.BlockPhaseBegin
			if a.LifecyclePosition == models.EndBlockEvent {
				phase = tax.BlockPhaseEnd
			}
			events = append(events, tax.BlockEvent{ID: a.EventID, Height: a.Height, Timestamp: a.TimeStamp, Phase: phase, Type: a.Type})
		}
		if a.Key != nil && a.Value != nil {
			e := &events[len(events)-1]
			e.Attributes = append(e.Attributes, txlog.Attribute{Key: *a.Key, Value: *a.Value})
			if *a.Key == tax.AttributeReconstructed {
				e.ID = tax.RebuiltEventID(a.EventIndex)
			}
		}
	}
	if len(attrs) > 0 {
		flush()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out
}

// walletGovDeposits lists addr's governance deposits made before end.
func (s *Server) walletGovDeposits(chain, addr string, end time.Time) ([]tax.GovDeposit, error) {
	var rows []tax.TaxableEvent
	if err := s.scopedTaxEvents(chain).Select("taxable_events.*").
		Where("taxable_events.category = ? AND taxable_events.from_addr = ? AND taxable_events.timestamp < ?", string(tax.CategoryGovDeposit), addr, end).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]tax.GovDeposit, 0, len(rows))
	for _, r := range rows {
		if id := govDepositProposal(r.Detail); id != "" {
			out = append(out, tax.GovDeposit{ProposalID: id, Amount: r.Amount, Denom: r.Denom})
		}
	}
	return out, nil
}

// govDepositProposal is the proposal a deposit row's detail names, or "".
func govDepositProposal(detail string) string {
	var d struct {
		ProposalID string `json:"proposal_id"`
	}
	if json.Unmarshal([]byte(detail), &d) != nil {
		return ""
	}
	return d.ProposalID
}
