package tax

// GaiaRelease records what a Cosmos Hub binary release changed that matters
// to an indexer: new message types to parse, removed modules whose rows stop
// appearing, and anything that interrupted the chain. The release watcher
// compares this registry with GitHub and the node so a new release that is
// not described here raises attention before it is applied on chain.
type GaiaRelease struct {
	Version       string `json:"version"`
	Date          string `json:"date"`
	SDK           string `json:"cosmos_sdk"`
	UpgradeHeight int64  `json:"upgrade_height,omitempty"`
	Summary       string `json:"summary"`
	IndexerImpact string `json:"indexer_impact"`
	// Reviewed is true once the tax layer has been checked against this
	// release. The watcher treats an unreviewed or unknown release as
	// needing attention.
	Reviewed bool `json:"reviewed"`
}

// GaiaReleases is ordered oldest to newest. Dates are the CHANGELOG dates.
var GaiaReleases = []GaiaRelease{
	{"v21.0.1", "2024-11-21", "0.50.9-lsm", 22953640, "Carry-in release for 2025: SDK LSM fork, ibc-go 8.5.1, ICS 6.3.0 and wasmd 0.53.0. The upgrade sets the refund share of a cancelled governance proposal.", "One change is not handled, so this release stays unreviewed: MsgCancelProposal works from v21 on, refunds part of each deposit and burns the rest, and has no row. None ran from v21 through v24; the only one indexed is at height 34125589. The report of every wallet it names is held back. Everything else is checked (2026-12-31): consumer reward denominations, legacy cosmos.staking and cosmos.distribution LSM messages and block events from 22953640 through 24180999.", false},
	{"v22.0.0", "2025-01-10", "0.50.11-lsm", 24181000, "SDK LSM fork, ibc-go 8.5.2, ICS 6.4.0 and wasmd 0.53.2.", "None (reviewed 2026-12-31 through v22.3.1, heights 24181000 to 25002499). MsgMultiSend transfer events gain a sender, which the parser does not need. Consumer downtime packets jail a validator inside MsgRecvPacket and slashed nothing. Packet-forward 8.1.1 drops its fee, which was zero on chain. Legacy LSM messages and consumer reward denominations decode, and in the messages sampled the rows of wallets match the bank movements.", true},
	{"v23.0.0", "2025-03-14", "0.50.11-lsm", 25002500, "ibc-go 10.1.0, ICS 7.0.0 and wasmd 0.55.0. The declared SDK 0.50.13 is replaced by the LSM fork.", "One change is not handled, so this release stays unreviewed: a received IBC packet can now call a contract, and when the Skip router forwards such a packet it pays a relay fee to a wallet that no row credits. 133 transactions from 25209425 through 26124226 and 77 more under v24. Everything else is checked (2026-12-31, through v23.3.0): every IBC v2 message was compared with the bank movements, and the parser reads the packet itself, so the event attributes ibc-go 10 drops or renames are not needed.", false},
	{"v24.0.0", "2025-05-30", "0.50.11-lsm.0.20250523173923-11578258172e", 26131400, "Moves LSM messages to Gaia x/liquid; ibc-go 10.1.1 and ICS 7.0.1.", "Both LSM namespaces are parsed (reviewed 2026-12-31, heights 26131400 to 26440899). The upgrade copies share records and moves no coins, x/liquid keeps the event names, attributes and coin movements, and no legacy LSM message succeeds after it. Every gaia.liquid message that moves coins in the range was compared with the bank movements. The relay fee gap of v23 continues in this range.", true},
	{"v25.0.0", "2025-06-20", "0.53.2", 26440900, "Cosmos SDK 0.53, wasmd 0.60.1. Continues x/liquid introduced in v24.", "Liquid staking message types (/gaia.liquid.v1beta1.*) are parsed for rewards and share records.", true},
	{"v25.1.0", "2025-07-08", "0.53.3", 0, dependencyReleaseNotes, noReleaseChanges, true},
	{"v25.2.0", "2025-11-06", "0.53.3", 0, "Dependency release, wasmd 0.60.2.", noReleaseChanges, true},
	{"v25.3.0", "2025-12-19", gaiaSDK0534, 0, dependencyReleaseNotes, noReleaseChanges, true},
	{"v25.3.1", "2026-01-15", gaiaSDK0534, 0, "Binary-only security fix.", noReleaseChanges, true},
	{"v25.3.2", "2026-01-23", gaiaSDK0534, 0, "CometBFT 0.38.21.", noReleaseChanges, true},
	{"v26.0.0", "2026-02-09", gaiaSDK0534, 0, "Adds x/tokenfactory. Stake validation on wasm vote messages.", "Token factory denoms (factory/<creator>/<subdenom>) appear as bank coins and are priced through the oracle when known; token factory message types are registered.", true},
	{"v27.0.0", "2026-02-20", gaiaSDK0534, 0, "Gas surcharge on multi-send, stake validation for ICA votes, no new consumer chains.", "None. Multi-send rows unchanged.", true},
	{"v27.1.0", "2026-03-13", gaiaSDK0534, 0, "Go 1.25, wasmd 0.60.5.", noReleaseChanges, true},
	{"v27.2.0", "2026-04-06", gaiaSDK0534, 0, dependencyReleaseNotes, noReleaseChanges, true},
	{"v27.3.0", "2026-04-30", gaiaSDK0534, 0, "ibc-go 10.6, packet-forward-middleware 10.6, 08-wasm 10.5.", "None. PFM forwards are tagged from the memo.", true},
	{"v27.4.0", "2026-05-21", gaiaSDK0534, 0, dependencyReleaseNotes, noReleaseChanges, true},
	{"v27.5.0", "2026-06-19", gaiaSDK0534, 0, "ibc-go 10.7.", noReleaseChanges, true},
	{"v27.6.0", "2026-07-17", gaiaSDK0534, 0, "Max wasm contract size 1.6 MiB; contracts can query validators and proposals.", noReleaseChanges, true},
	{"v28.0.0", "2026-08-07", gaiaSDK0534, 0, "Interchain Security provider module removed.", "Provider (ICS) queries return stubs. Preserve historical provider messages and consumer reward denominations. Module reward allocation is not a second wallet income event; actual reward withdrawals remain classified by distribution events.", true},
	{"v28.1.1", "2026-09-30", gaiaSDK0534, 0, "CWA-2026-006 response: CosmWasm code upload and instantiation disabled.", "None. Existing contracts kept executing; coverage of execute events is unchanged.", true},
	{"v28.2.1", "2026-10-01", gaiaSDK0534, 33073000, "Re-enables CosmWasm upload and instantiation (Prop 1055). Adds the v28.2.0 upgrade handler.", noReleaseChanges, true},
	{"v28.3.1", "2026-10-01", gaiaSDK0534, 33086741, "One-time bank balance migration on cosmoshub-4 at height 33,086,741 after the 24.8 hour halt.", "The migration changed balances without transactions. Balance reconstruction treats the halt block as a boundary; no taxable rows are affected.", true},
	{"v29.0.0", "2026-10-09", gaiaSDK0538, 33618500, "Removes x/params and the legacy ParameterChangeProposal governance route; deletes the deprecated provider store; CometBFT 0.38.25; Cosmos SDK 0.53.4 to 0.53.8.", "None (reviewed 2026-10-31 after the upgrade). Attribute keys of withdraw_rewards, withdraw_commission, delegate, unbond, redelegate, cancel_unbonding_delegation and proposal_deposit are unchanged in SDK 0.53.8. New withdraw_addr_redirected event: staking messages now fail instead of paying rewards to a blocked withdraw address, and module-driven withdrawals reroute to the owner or the community pool; neither path applies to a wallet that signs its own transactions, and none fired in the first 53,364 blocks. Every height since the upgrade is indexed with no failed blocks, and a taxrepair dry run over those messages matched the stored rows.", true},
	{"v29.0.1", "2026-10-23", gaiaSDK0538, 0, "Binary-only release: Go 1.26.10.", "None. No state or event changes.", true},
	{"v29.1.0", "2026-10-30", gaiaSDK0538, 33935300, "Restores decoding of historical ParameterChangeProposal content (gaia#4199, #4200); legacy ParameterChangeProposal submissions now reach ante before governance rejects them, so they pay fees and use sequences; v29.1.0 upgrade handler (#4209); wasmd 0.60.10.", "None (reviewed 2026-11-28, OPS-760; vault Operations/Systems/Cosmos-Tax-Gaia-v29-SDK-054-055-Review.md). Failed legacy proposal submissions now pay fees, and failed transactions already keep their fee rows. The codec registers the params proposal types, so old and new proposals decode. No new message type, event, protocolpool or bank send restriction between v28.3.1 and v29.1.0. Upgrade height 33,935,300 confirmed against the chain's applied upgrade plan.", true},
	{"v29.2.0", "2026-12-01", "0.53.9-rc1", 0, "Binary-only patch release, IBC-Go 10.7.", "Reviewed 2026-12-20 (INF-757): production block-results decoding of a finalized MsgUpdateClient and MsgRecvPacket preserved original bytes, fee, signer and events; only the packet generated the expected inbound voucher row. An isolated PostgreSQL test preserved opaque nested header bytes on insert and reindex. This is a tax compatibility review, not a change to the indexer.", true},
	{"v29.2.1", "2026-12-07", "0.53.9", 0, "Published-source release of the v29.2.0 patch set with final dependency versions.", "Reviewed 2026-12-20 (INF-757) by source compatibility with the tested v29.2.0: same IBC-Go version and nested wire field, and no changes in sampled bank, staking, distribution, transaction, Wasm or block-result declarations. No separate live v29.2.1 replay performed.", true},
}

// LatestKnownGaiaRelease is the newest reviewed release.
func LatestKnownGaiaRelease() GaiaRelease {
	return GaiaReleases[len(GaiaReleases)-1]
}

// KnownGaiaRelease looks a release up by tag ("v29.0.0").
func KnownGaiaRelease(tag string) (GaiaRelease, bool) {
	for _, r := range GaiaReleases {
		if r.Version == tag {
			return r, true
		}
	}
	return GaiaRelease{}, false
}

// UpcomingChainChanges records announced changes that are not yet released,
// so a reviewer knows what to watch for.
var UpcomingChainChanges = []string{
	"Cosmos SDK 0.54 or 0.55 is not adopted yet: v29.1.0 and gaia main remain on SDK 0.53.8 (checked 2026-11-28, OPS-760). Event attribute keys for withdraw_rewards, withdraw_commission, delegate, redelegate, unbond and cancel_unbonding_delegation are unchanged through SDK 0.54.5 and 0.55.1; 0.54 adds a delegator attribute to redelegate, which the parser already reads. Before adoption: SDK 0.55 MsgRotateConsPubKey burns a key_rotation_fee that must be booked as an operator expense (until then it lands opaque and that report fails closed), and transactions signed with the new mldsa65, secp256k1eth or bls12_381 keys are kept as opaque evidence that holds back the signers' reports until those key types are registered (this build's SDK v0.47 has none of them).",
}
