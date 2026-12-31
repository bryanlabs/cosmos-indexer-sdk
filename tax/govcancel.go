package tax

// Cancelling a governance proposal arrived with cosmos-sdk v0.50 (Gaia v21),
// so this build's v0.47 codec does not have the message and its wire shape is
// declared here. Field numbers: proto/cosmos/gov/v1/tx.proto.
//
// The module splits every deposit by the proposal_cancel_ratio parameter: it
// sends the kept part back to its depositor and burns the rest, unless
// proposal_cancel_dest names an account to receive it instead. The events name
// the refunds by recipient but the burn only as one total.

import (
	"fmt"

	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const TypeURLGovCancelProposal = "/cosmos.gov.v1.MsgCancelProposal"

const proposalCancelled = "proposal_cancelled"

// GovMsgTypes maps the governance type URLs newer than this build's SDK to
// registrable instances.
func GovMsgTypes() map[string]sdk.Msg {
	return map[string]sdk.Msg{TypeURLGovCancelProposal: &MsgCancelProposal{}}
}

type MsgCancelProposal struct {
	rawMsg
	ProposalID uint64 `protobuf:"varint,1,opt,name=proposal_id,json=proposalId,proto3" json:"proposal_id,omitempty"`
	Proposer   string `protobuf:"bytes,2,opt,name=proposer,proto3" json:"proposer,omitempty"`
}

func (m *MsgCancelProposal) Reset()        { *m = MsgCancelProposal{} }
func (m *MsgCancelProposal) ProtoMessage() {}
func (m *MsgCancelProposal) String() string {
	return fmt.Sprintf("MsgCancelProposal{%d}", m.ProposalID)
}
func (m *MsgCancelProposal) ValidateBasic() error         { return nil }
func (m *MsgCancelProposal) GetSigners() []sdk.AccAddress { return signerOf(m.Proposer) }

//revive:disable-next-line var-naming -- gogoproto requires this exact interface method name.
func (*MsgCancelProposal) XXX_MessageName() string { return TypeURLGovCancelProposal[1:] }

func (m *MsgCancelProposal) Unmarshal(b []byte) error {
	m.Reset()
	m.keep(b)
	return scanFields(b, func(f wireField) error {
		switch f.num {
		case 1:
			m.ProposalID = f.varint
		case 2:
			m.Proposer = string(f.bytes)
		}
		return nil
	})
}

// cancelProposalEvents books what a cancelled proposal did to its deposits.
// A burn belongs to the one depositor the module refunded. With several, or
// none, whose coins burned is not in the log, and without a burn a payment may
// be the cut proposal_cancel_dest receives and no refund, so those messages
// are reported as an issue and hold the reports they touch back.
func cancelProposalEvents(log *indexerTxTypes.LogMessage) ([]TaxableEvent, string) {
	proposal := ""
	burned := sdk.NewCoins()
	for _, e := range log.Events {
		a := attrMap(e)
		switch {
		case e.Type == "cancel_proposal":
			proposal = a[attributeProposalID]
		case e.Type == eventBurn && a["burner"] == govModuleAddress:
			coins, err := sdk.ParseCoinsNormalized(a[attributeAmount])
			if err != nil {
				return nil, fmt.Sprintf("cancelled proposal %s: burn does not parse", proposal)
			}
			burned = burned.Add(coins...)
		}
	}
	detail := detailJSON(map[string]string{attributeProposalID: proposal, "proposal_result": proposalCancelled})
	var out []TaxableEvent
	depositors := map[string]bool{}
	for _, p := range transferRuns(log, govModuleAddress) {
		depositors[p.recipient] = true
		for _, c := range p.coins {
			out = append(out, TaxableEvent{Category: string(CategoryGovDepositRefund), FromAddr: govModuleAddress, ToAddr: p.recipient, Amount: c.Amount.String(), Denom: c.Denom, Detail: detail})
		}
	}
	if burned.IsZero() || len(depositors) != 1 {
		return nil, fmt.Sprintf("cancelled proposal %s: %d accounts paid, burned %t", proposal, len(depositors), !burned.IsZero())
	}
	for who := range depositors {
		for _, c := range burned {
			out = append(out, TaxableEvent{Category: string(CategoryGovDepositBurn), FromAddr: who, ToAddr: govModuleAddress, Amount: c.Amount.String(), Denom: c.Denom, Detail: detail})
		}
	}
	return out, ""
}
