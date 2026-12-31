// taxindexer runs the cosmos-indexer SDK with the tax classification layer
// registered: it indexes a chain generically AND writes TaxableEvent rows for
// the events that matter for Cosmos tax reporting (bank transfers, staking
// rewards, validator commission, IBC in/out). Fees come from the SDK's generic
// Fee model. Run like the base indexer (config.toml or --flags), e.g.:
//
//	tax-indexer index --config config.toml
package main

import (
	"log"

	"github.com/DefiantLabs/cosmos-indexer/cmd"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/cosmos/cosmos-sdk/types/module"
	ica "github.com/cosmos/ibc-go/v7/modules/apps/27-interchain-accounts"
)

func main() {
	indexer := cmd.GetBuiltinIndexer()

	// Custom table for classified taxable events (auto-migrated on startup).
	indexer.RegisterCustomModels([]any{&tax.TaxableEvent{}})

	// Gaia's x/liquid (LSM) messages are not in the SDK v0.47 codec this build
	// links, so without these the decoder cannot read them. See tax/gaialiquid.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.GaiaLiquidMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering x/liquid message types: %v", err)
	}

	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.LegacyLSMMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering legacy LSM message types: %v", err)
	}

	// IBC channel v2 (ibc-go v10) likewise post-dates this build's ibc-go v7.
	// A v2 receive is an inbound transfer, so it has to decode. See tax/ibcv2.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.IBCChannelV2MsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering IBC channel v2 message types: %v", err)
	}

	// Cosmos Hub's tokenfactory, which reuses the osmosis proto package name.
	// MsgMint credits real balances, so it has to decode. See tax/tokenfactory.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.TokenFactoryMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering tokenfactory message types: %v", err)
	}

	// Interchain Security's provider and IBC v2's client messages move no coins,
	// but left undecoded they are opaque rows that hold back the signer's
	// reports. See tax/ccv.go and tax/ibcclientv2.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.ProviderMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering provider message types: %v", err)
	}
	// Cancelling a governance proposal came with SDK v0.50. It returns part of
	// each deposit and burns the rest. See tax/govcancel.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.GovMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering governance message types: %v", err)
	}
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.IBCClientV2MsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering IBC client v2 message types: %v", err)
	}
	// The 08-wasm light client's code uploads and migrations, sent by the
	// governance authority through authz. See tax/ibcwasm.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.IBCWasmMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering 08-wasm message types: %v", err)
	}

	// Gravity DEX (x/liquidity, Gaia v5 to v10). Its batch messages escrow
	// coins and pool creation swaps them. See tax/liquidity.go.
	if err := indexer.RegisterCustomMsgTypesByTypeURLs(tax.LiquidityMsgTypes()); err != nil {
		log.Fatalf("tax-indexer: registering liquidity message types: %v", err)
	}

	// Interchain accounts ship in this build's ibc-go but not in probe's
	// default module set.
	indexer.RegisterCustomModuleBasics([]module.AppModuleBasic{ica.AppModuleBasic{}})

	// The SDK requires each registered parser to have a globally-unique
	// identifier, so register a distinct instance (same logic) per type URL.
	for _, url := range tax.MessageTypeURLs {
		indexer.RegisterCustomMessageParser(url, &tax.Parser{ID: "tax:" + url})
	}

	// No message-type filter: the SDK still indexes ALL messages/events
	// generically (needed for the completeness/reconciliation guarantee), and
	// our parser layers taxable events on top of the handled types.

	if err := cmd.Execute(); err != nil {
		log.Fatalf("tax-indexer failed: %v", err)
	}
}
