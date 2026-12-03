package taxapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeProofs writes body to a proof file and returns its path and digest.
func writeProofs(t *testing.T, body string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "absent-proofs.txt")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, privateSHA([]byte(body))
}

func TestLoadAbsentProofs(t *testing.T) {
	path, sum := writeProofs(t, ledgerTestVal+"|20\n"+ledgerTestVal2+"|7\n")
	got, err := LoadAbsentProofs(path, sum)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[AbsentAt{ledgerTestVal, 20}] || !got[AbsentAt{ledgerTestVal2, 7}] {
		t.Fatalf("got %v", got)
	}
	if _, err := LoadAbsentProofs(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("a wrong digest was accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAbsentProofs(link, sum); err == nil {
		t.Fatal("a symlink was accepted")
	}
	for _, bad := range []string{ledgerTestVal + "|0\n", "|20\n", ledgerTestVal + "\n", ledgerTestVal + "|x\n"} {
		p, s := writeProofs(t, bad)
		if _, err := LoadAbsentProofs(p, s); err == nil {
			t.Fatalf("bad line %q was accepted", bad)
		}
	}
}

// proofInput is absentInput with no archive answer: only a pinned proof
// says ledgerTestVal was absent.
func proofInput(absent map[AbsentAt]bool) ledgerInput {
	in := absentInput(errArchiveFailed)
	in.Absent = absent
	return in
}

// The walk counts a proved absence as zero by the archive rule, and refuses
// the same date without the proof.
func TestWalkBackZeroOnProvedAbsence(t *testing.T) {
	got, err := walkBack(proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: true}), []int64{50, 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[20].Delegations[ledgerTestVal]; ok {
		t.Fatalf("a validator that did not exist shows a delegation: %v", got[20].Delegations)
	}
	intsEqual(t, "other validator", got[20].Delegations, map[string]int64{ledgerTestVal2: 10})

	got, err = walkBack(proofInput(nil), []int64{50, 20})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatalf("want the rate refusal without a proof, got %v", err)
	}
	if _, ok := got[20]; ok {
		t.Fatal("the date was answered without a proof")
	}

	// A proof is for one height.
	if _, err := walkBack(proofInput(map[AbsentAt]bool{{ledgerTestVal, 21}: true}), []int64{50, 20}); !errors.As(err, &unk) {
		t.Fatalf("a neighbouring proof answered the date: %v", err)
	}
}

// After its removal a validator holds no delegations either. Here it was
// emptied by 5 and created again before 30: the rate recorded at 5 has no
// delegator shares, so the recorded rates around 20 cannot value it and no
// read is made, but the proof still answers zero.
func TestWalkBackZeroOnProvedAbsenceAfterRemoval(t *testing.T) {
	in := proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: true})
	in.Samples[ledgerTestVal] = append([]rateSample{{5, rate(0, 0)}}, in.Samples[ledgerTestVal]...)
	got, err := walkBack(in, []int64{50, 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[20].Delegations[ledgerTestVal]; ok {
		t.Fatalf("a validator that did not exist shows a delegation: %v", got[20].Delegations)
	}
}

// A proof does not lift the archive rule's refusals: a span that cannot be
// zero, or a staking record on the validator naming no delegator.
func TestWalkBackProvedAbsenceKeepsRefusals(t *testing.T) {
	in := proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: true})
	in.Events = in.Events[1:]
	var inc ledgerInconsistent
	if got, err := walkBack(in, []int64{50, 20}); !errors.As(err, &inc) || got != nil {
		t.Fatalf("want inconsistent and nothing answered, got %v %v", got, err)
	}
	in = proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: true})
	in.Events = append(in.Events, ev(3, 45, phaseTx, "delegate", "validator", ledgerTestVal, "amount", "5uatom"))
	got, err := walkBack(in, []int64{50, 20})
	if err == nil {
		t.Fatal("an unnamed staking record was answered as zero")
	}
	if _, ok := got[20]; ok {
		t.Fatal("the date was answered")
	}
}

func TestBalanceReaderKeepsProofs(t *testing.T) {
	s := &Server{}
	s.UseAbsentProofs(map[AbsentAt]bool{{ledgerTestVal, 20}: true})
	r := s.balanceReader()
	if !r.readOnlyLedger || !r.ledgerAbsent[AbsentAt{ledgerTestVal, 20}] {
		t.Fatalf("reader: read-only %v, proofs %v", r.readOnlyLedger, r.ledgerAbsent)
	}
}

// A proof settles the day before any rate: it reads nothing, shows an exact
// zero even where recorded rates bracket the height, and refuses shares a
// one-per-share validator would otherwise value.
func TestWalkBackProofBeforeRates(t *testing.T) {
	in := proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: true})
	reads := 0
	in.RateAt = func(string, int64) (validatorRate, error) { reads++; return validatorRate{}, errArchiveFailed }
	in.Samples[ledgerTestVal] = append([]rateSample{{10, rate(999, 1000)}}, in.Samples[ledgerTestVal]...)
	got, err := walkBack(in, []int64{50, 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[20].Delegations[ledgerTestVal]; ok {
		t.Fatalf("bracketing rates valued a validator that did not exist: %v", got[20].Delegations)
	}
	if _, ok := got[20].DelegationError[ledgerTestVal]; ok {
		t.Fatalf("a proved zero carries an error bound: %v", got[20].DelegationError)
	}
	if reads != 0 {
		t.Fatalf("%d rate reads for a proved height", reads)
	}

	in = proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: true, {ledgerTestVal2, 20}: true})
	var inc ledgerInconsistent
	if got, err := walkBack(in, []int64{50, 20}); !errors.As(err, &inc) || got != nil {
		t.Fatalf("shares on a one-per-share validator that did not exist: %v %v", got, err)
	}
}

// Only a true entry is a proof.
func TestWalkBackFalseProofIsNoProof(t *testing.T) {
	_, err := walkBack(proofInput(map[AbsentAt]bool{{ledgerTestVal, 20}: false}), []int64{50, 20})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatalf("want the rate refusal, got %v", err)
	}
}

// Shares on a proved-absent validator refuse the wallet even when another
// validator's missing rate would stop the walk first.
func TestWalkBackProvedSharesRefuseBeforeMissingRates(t *testing.T) {
	in := proofInput(map[AbsentAt]bool{{ledgerTestVal2, 20}: true})
	for i := 0; i < 64; i++ {
		got, err := walkBack(in, []int64{50, 20})
		var inc ledgerInconsistent
		if !errors.As(err, &inc) || got != nil {
			t.Fatalf("want inconsistent and nothing answered, got %v %v", got, err)
		}
	}
}
