package taxapi

import (
	"net/http"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// handleCatalog publishes what the indexer watches for, in one machine
// readable document: categories with their tax meaning, the message types
// parsed, the Hub contracts recognised by name, the trigger vocabulary, the
// user tag vocabulary, the export formats and the Gaia releases reviewed. The
// web "What we track" page and llms.txt render from this.
func (s *Server) handleCatalog(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(apiContentType, apiJSONContentType)
	writeJSON(w, map[string]any{
		apiMethodologyVersion: MethodologyVersion,
		"methodology_date":    MethodologyDate,
		apiChain:              apiHubChainID,
		"native_asset":        s.native,
		"categories":          tax.Catalog(),
		"triggers":            tax.Triggers(),
		"message_types":       tax.MessageTypeURLs,
		"contracts":           tax.KnownContracts,
		apiTags:               TagVocabulary(),
		"export_formats": []map[string]string{
			{apiFormat: apiKoinly, apiScope: apiTaxableRows, apiNotes: "Label column carries staking, income, cost, gift, lost, airdrop."},
			{apiFormat: apiCointracker, apiScope: apiTaxableRows, apiNotes: "Fixed eight columns; Tag carries staked, payment, airdrop, gift, lost. No description field."},
			{apiFormat: apiCoinledger, apiScope: apiTaxableRows, apiNotes: "Universal manual import; Type uses Deposit, Withdrawal, Staking, Income, Airdrop, Gift, Lost."},
			{apiFormat: apiCryptotaxcalculator, apiScope: "taxable rows plus staking-deposit and staking-withdrawal records", apiNotes: "Also accepted by Summ. Carries the reference price per unit."},
			{apiFormat: apiCryptio, apiScope: apiTaxableRows, apiNotes: "Enterprise sub-ledger custom CSV."},
			{apiFormat: apiBitwave, apiScope: apiTaxableRows, apiNotes: "Enterprise accounting import."},
			{apiFormat: apiGeneric, apiScope: "every row", apiNotes: "Audit CSV: category, taxable flag, detail JSON, user tag, implied price flag, validator attribution, asset review decisions."},
		},
		"reports": []map[string]string{
			{apiPath: apiIncome, apiPurpose: "Income report: staking rewards, commission, protocol income and tagged receipts, with validator jurisdiction subtotals."},
			{apiPath: api8949Path, apiPurpose: "IRS Form 8949 disposals per asset, per wallet: FIFO, or highest cost first with lot_method=hifo from lot_method_since."},
			{apiPath: apiScheduleD, apiPurpose: "Schedule D short and long term totals, with the basis lost to slashing beside them (slash_losses)."},
			{apiPath: apiSlashLossesPath, apiPurpose: "The lots validator slashes took from a wallet, with their basis, dates and holding period. They are not on Form 8949 unless the request says slash_losses=form_8949."},
			{apiPath: apiGiftsGivenPath, apiPurpose: "The lots of coins and NFTs a wallet gave away (transfers sent and tagged gift), with amount, date given, basis and acquisition date for the recipient. They are never on Form 8949."},
			{apiPath: api990TPath, apiPurpose: "Form 990-T unrelated business taxable income estimate for retirement account wallets."},
			{apiPath: "/journal", apiPurpose: "Double-entry general ledger journal in USD for a controller's books."},
			{apiPath: "/positions", apiPurpose: "Open lots and unrealized gain or loss per asset as of a date."},
			{apiPath: "/validator-statement", apiPurpose: "A validator operator's statement: commission earned, rewards paid to delegators, unique delegators, by month."},
			{apiPath: "/balance", apiPurpose: "Current balance, or with date= the holdings at the end of that UTC day rebuilt from indexed events (409 with the reason when the index cannot rebuild it exactly)."},
			{apiPath: "/balance-statement", apiPurpose: "Quarter-end and year-end holdings for a wallet (year=) or listed dates (dates=), JSON or format=csv, each date with its own status."},
			{apiPath: "/delegator-report", apiPurpose: "Embeddable per-delegator summary for a validator's website."},
			{apiPath: "/staking/inflation", apiPurpose: "ATOM minted per day, month or year from every block's mint event, where it went, and stated, paid and real staking APR, with the proposals that changed them."},
			{apiPath: "/staking/validator-income", apiPurpose: "Commission the Hub's validators earned and withdrew per month or year, in ATOM and in dollars at each day's price, the spread across the set and groups by stake rank. No validator is named."},
			{apiPath: "/staking/validator-income/break-even", apiPurpose: "For a month, a monthly running cost and an inflation rate: how many validators would earn less commission than the cost, with the count across inflation rates from 0% to 20%."},
			{apiPath: "/staking/where-atom-goes", apiPurpose: "What happened to the rewards delegators withdrew each month or year: restaked, liquid staking, moved over IBC by destination chain, fees, other sends or left in the wallet, under first in first out and pro-rata, with the share not followed and the rewards still unclaimed. No wallet or validator is named."},
			{apiPath: "/staking/my-staking", apiPurpose: "For your own wallets and a period, per validator: rewards (the income report's own rows, with a proof they add up), estimated commission paid, yield after commission, how the validator voted on proposals that ended, and commission rate changes. Slashing is not shown until it is recorded."},
			{apiPath: "/index-coverage", apiPurpose: "Which blocks are indexed, per calendar year: block range, indexed and expected counts, fully covered dates and gaps. Reports for a period that is not fully indexed carry an X-Index-Coverage warning."},
			{apiPath: "/coverage-statement", apiPurpose: "The coverage statement every report and export carries (also index_coverage.statement and X-Coverage-Statement): chains and heights read, indexed-through height and time, and known open items. JSON, or format=text."},
		},
		"gaia_releases":    tax.GaiaReleases,
		"upcoming_changes": tax.UpcomingChainChanges,
	})
}
