package taxapi

import (
	"encoding/json"
	"net/http"
)

// RecognitionPolicyDefault is the only implemented income-recognition policy
// today. "at-sale" (deferring recognition to disposal) is a named, documented
// extension point (INF-206) for if pending legislation changes when staking
// income is realized — not implemented yet, requests for it are rejected
// rather than silently falling back to at-claim.
const RecognitionPolicyDefault = apiAtClaim

// RecognitionPolicy documents when staking/commission income is recognized,
// for the /tax/methodology page and as a citation on income reports.
type RecognitionPolicy struct {
	Policy        string `json:"policy"`
	EffectiveDate string `json:"effective_date"`
	Explanation   string `json:"explanation"`
}

func currentRecognitionPolicy() RecognitionPolicy {
	return RecognitionPolicy{
		Policy:        RecognitionPolicyDefault,
		EffectiveDate: "2026-07-04",
		Explanation: "Staking rewards and validator commission are income when the recipient has " +
			"dominion and control over them (Rev. Rul. 2023-14). On Cosmos, earned rewards accrue " +
			"in the distribution module and reach the recipient's balance only when withdrawn: a " +
			"manual claim, an auto-withdraw triggered by delegate, undelegate, redelegate, tokenize " +
			"or redeem, or a REStake auto-compound claim. Before that withdrawal the delegator cannot " +
			"spend or transfer the reward. We recognize income at that withdrawal event " +
			"(\"at-claim\"), valued at its USD price that day. The ruling does not say when a reward " +
			"that can be claimed at any time is income, and no IRS guidance addresses Cosmos " +
			"withdrawals, so at-claim is this site's reading, not an IRS position. The architecture " +
			"is ready for an \"at-sale\" policy " +
			"(deferring recognition to disposal) without reindexing, since every reward's own claim " +
			"date and amount is already stored; only the query-time recognition rule would change. " +
			"Pending legislation (e.g. the Lummis bill, House Ways & Means drafts) could move " +
			"staking rewards to taxed-at-sale; if enacted, that will be added as a selectable policy.",
	}
}

func (s *Server) handleRecognitionPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(apiContentType, apiJSONContentType)
	_ = json.NewEncoder(w).Encode(currentRecognitionPolicy())
}
