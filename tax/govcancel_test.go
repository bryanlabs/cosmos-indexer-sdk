package tax

import (
	"errors"
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
)

func cancelLog(burn string, refunds ...[2]string) *txlog.LogMessage {
	log := &txlog.LogMessage{Events: []txlog.LogMessageEvent{signedBy(del, TypeURLGovCancelProposal)}}
	for _, r := range refunds {
		log.Events = append(log.Events, ev(eventTransfer, [2]string{"recipient", r[0]}, [2]string{attributeSender, govModuleAddress}, [2]string{attributeAmount, r[1]}))
	}
	if burn != "" {
		log.Events = append(log.Events, ev(eventBurn, [2]string{"burner", govModuleAddress}, [2]string{attributeAmount, burn}))
	}
	log.Events = append(log.Events, ev("cancel_proposal", [2]string{attributeSender, del}, [2]string{attributeProposalID, "1062"}))
	return log
}

func parseCancel(t *testing.T, log *txlog.LogMessage) ([]TaxableEvent, error) {
	t.Helper()
	msg, err := ReconstructMsg(TypeURLGovCancelProposal, log)
	if err != nil {
		t.Fatal(err)
	}
	out, err := (&Parser{ID: "test"}).ParseMessage(msg, log, cfgForTests())
	if err != nil {
		return nil, err
	}
	return (*out).([]TaxableEvent), nil
}

func TestCancelProposalBooksRefundAndBurn(t *testing.T) {
	rows, err := parseCancel(t, cancelLog("250500000uatom", [2]string{del, "250500000uatom"}))
	if err != nil || len(rows) != 2 {
		t.Fatalf("%v %+v", err, rows)
	}
	const detail = `{"proposal_id":"1062","proposal_result":"proposal_cancelled"}`
	if r := rows[0]; r.Category != string(CategoryGovDepositRefund) || r.FromAddr != govModuleAddress || r.ToAddr != del || r.Amount != "250500000" || r.Detail != detail {
		t.Fatalf("refund %+v", r)
	}
	if r := rows[1]; r.Category != string(CategoryGovDepositBurn) || r.FromAddr != del || r.ToAddr != govModuleAddress || r.Amount != "250500000" || r.Detail != detail {
		t.Fatalf("burn %+v", r)
	}
}

// Whose deposit burned is in the log only when one account was refunded.
func TestCancelProposalHoldsWhatItCannotSplit(t *testing.T) {
	for name, log := range map[string]*txlog.LogMessage{
		"two depositors": cancelLog("5uatom", [2]string{del, "3uatom"}, [2]string{other, "2uatom"}),
		"no refund":      cancelLog("5uatom"),
		"no burn":        cancelLog("", [2]string{del, "3uatom"}),
	} {
		rows, err := parseCancel(t, log)
		var incomplete *ClassificationIncompleteError
		if !errors.As(err, &incomplete) {
			t.Fatalf("%s: err %v rows %+v", name, err, rows)
		}
	}
}

func TestCancelProposalDecodesFromItsBytes(t *testing.T) {
	m := &MsgCancelProposal{}
	if err := m.Unmarshal(append([]byte{0x08, 0xa6, 0x08, 0x12, 0x03}, "abc"...)); err != nil || m.ProposalID != 1062 || m.Proposer != "abc" {
		t.Fatalf("%v %+v", err, m)
	}
}
