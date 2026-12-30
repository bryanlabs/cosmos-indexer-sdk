package tax

// CategoryInfo documents one classification for the public catalog and the
// "What we track" page. Descriptions are written for a controller, not a
// developer: what the row means for the wallet owner's books.
type CategoryInfo struct {
	Category    string `json:"category"`
	Taxable     bool   `json:"taxable"`
	Group       string `json:"group"`
	Description string `json:"description"`
}

// Catalog lists every category the parser can emit with its tax meaning.
func Catalog() []CategoryInfo {
	desc := map[Category][2]string{
		CategoryTransfer:           {catalogGroupTransfers, "A bank send or receive between two addresses. A send is a disposal at fair market value unless you tag it as an internal transfer or a gift; a receive is an acquisition whose cost basis we cannot see."},
		CategoryReward:             {"staking", "Staking rewards actually withdrawn from the distribution module: an explicit claim, the auto-withdrawal that happens on delegate, undelegate and redelegate, or an LSM tokenize or redeem. Ordinary income at the USD price that day, split by validator."},
		CategoryCommission:         {"staking", "Validator commission withdrawn by the operator. Ordinary income at the USD price that day."},
		CategoryIBCOut:             {catalogGroupTransfers, "Coins sent to another chain over IBC. Treated as a send unless the memo shows a Skip Go swap, in which case the row carries the swap intent so you can match the receipt on the destination chain."},
		CategoryIBCIn:              {catalogGroupTransfers, "Coins received from another chain over IBC, including the Hub hop of a Skip Go route."},
		CategoryNFTSale:            {catalogGroupNFTs, "An NFT sold through a marketplace, auction or offer. A disposal of the NFT for the seller and an acquisition for the buyer, priced in the coin that changed hands."},
		CategoryNFTMint:            {catalogGroupNFTs, "An NFT minted for a price. The mint cost is the NFT's cost basis."},
		CategorySwap:               {"defi", "One leg of a swap or vault movement: the coin given up is a disposal, the coin received is an acquisition. Vault deposits and withdrawals on Inflow are recorded as swaps between ATOM and vault shares."},
		CategoryIncome:             {string(CategoryIncome), "Protocol income that is not a staking reward: Hydro tributes, DAO reward distributions, governance-score rewards, raffle and game prizes paid in coins. Ordinary income at the USD price that day; the source is named on the row."},
		CategoryExpense:            {string(CategoryIncome), "A payment to a protocol for a service with nothing coming back: a name registration, an upload fee, a game entry fee, a tribute paid into Hydro. A disposal of the coins paid."},
		CategoryGovDepositBurn:     {catalogGroupRecords, "A governance deposit the chain burned when its proposal ended, for example a vetoed proposal. A disposal of the deposited coins for no proceeds, so the loss is their cost basis."},
		CategorySlashLoss:          {catalogGroupRecords, "Staked ATOM the chain slashed because the validator it was bonded to, or unbonding or redelegating from, missed blocks or double signed. The coins leave the wallet's lots, and the cost basis they had is listed as a slash loss, apart from Form 8949 unless the filer puts it there. A row whose amount could not be settled from the chain state is marked incomplete and counted as 0."},
		CategoryProtocolDeposit:    {catalogGroupRecords, "Coins you still own moved into a contract: a Hydro lock, DAO staking, an auction bid held in escrow. Not a disposal. Kept out of tax-software imports so it is never read as a sale."},
		CategoryProtocolWithdrawal: {catalogGroupRecords, "The same coins coming back out of a contract: an unlock, an unstake, a refunded bid. Not income."},
		CategoryDelegate:           {catalogGroupRecords, "Staking principal bonded to a validator. Not a disposal; the wallet still owns the ATOM."},
		CategoryUndelegate:         {catalogGroupRecords, "Staking principal entering the 21-day unbonding queue, with the completion time."},
		CategoryRedelegate:         {catalogGroupRecords, "Staking principal moved between validators."},
		CategoryCancelUnbonding:    {catalogGroupRecords, "Unbonding principal re-bonded before the unbonding period finished."},
		CategoryTokenizeShares:     {catalogGroupRecords, "A delegation converted into transferable liquid staking share tokens. The tokens represent the same stake."},
		CategoryRedeemShares:       {catalogGroupRecords, "Liquid staking share tokens converted back into a native delegation."},
		CategoryShareRecord:        {catalogGroupRecords, "Ownership of a tokenize-share record transferred to another address."},
		CategoryGovDeposit:         {catalogGroupRecords, "A refundable governance proposal deposit. Not a disposal while the deposit can still be returned."},
		CategoryGovDepositRefund:   {catalogGroupRecords, "A governance deposit returned to you when its proposal ended. Not income; the coins were yours throughout."},
		CategoryUnbondingComplete:  {catalogGroupRecords, "Unbonding principal released back to your wallet when the 21-day unbonding period ended, after any slashing. Not income."},
		CategoryNFTTransfer:        {catalogGroupNFTs, "An NFT moved without a payment: a gift, a listing moved into marketplace escrow, a raffle entry or prize, a bridge transfer over ICS721. Review and tag if it was actually a sale off chain."},
		CategoryNFTBurn:            {catalogGroupNFTs, "An NFT destroyed by its owner."},
	}
	out := make([]CategoryInfo, 0, len(desc))
	for _, c := range AllCategories() {
		d := desc[c]
		out = append(out, CategoryInfo{Category: string(c), Taxable: c.Taxable(), Group: d[0], Description: d[1]})
	}
	return out
}

// TriggerInfo documents a RewardTrigger value: the specific source of an
// income, expense or record row.
type TriggerInfo struct {
	Trigger     string `json:"trigger"`
	Categories  string `json:"categories"`
	Description string `json:"description"`
}

// Triggers lists every RewardTrigger the parser emits.
func Triggers() []TriggerInfo {
	return []TriggerInfo{
		{actionClaim, "reward, commission", "An explicit MsgWithdrawDelegatorReward or MsgWithdrawValidatorCommission."},
		{"delegate", string(CategoryReward), "Reward auto-withdrawn when the delegator added stake to the same validator."},
		{"undelegate", string(CategoryReward), "Reward auto-withdrawn when the delegator started unbonding."},
		{"redelegate", string(CategoryReward), "Reward auto-withdrawn from both validators when stake moved between them."},
		{"authz", string(CategoryReward), "Reward withdrawn by a grantee on the delegator's behalf, typically REStake auto-compounding."},
		{"tokenize", string(CategoryReward), "Reward auto-withdrawn when a delegation was tokenized into liquid staking shares."},
		{"redeem", string(CategoryReward), "Reward paid out when liquid staking shares were redeemed, including the tokenize-share-record reward."},
		{protocolTribute, string(CategoryIncome), "A Hydro tribute claimed by a voter."},
		{"tribute_paid", string(CategoryExpense), "A tribute added to a Hydro proposal by its sponsor."},
		{"dao_rewards", string(CategoryIncome), "A DAO DAO rewards distributor payout."},
		{TriggerDAOPayment, string(CategoryIncome), "A DAO treasury payment a passed proposal made to a named payee: a grant, a contributor or service payment. The proposal title and id are in the detail."},
		{TriggerAirdrop, string(CategoryIncome), "Tokens a DAO sent to holders of another token by a published snapshot while the holders kept the old token: ordinary income at fair value on receipt, basis that value, holding period from receipt (Rev. Rul. 2019-24). The detail names the published terms."},
		{"governance_score", string(CategoryIncome), "A Governance Score reward claim."},
		{protocolPrize, "income, nft_transfer", "A raffle, pack or game prize."},
		{"name_registration", string(CategoryExpense), "An atom.names registration or renewal fee."},
		{"upload_fee", string(CategoryExpense), "A payment to the Hub upload payment contract."},
		{"game_fee", string(CategoryExpense), "A Mad Gumball play fee."},
		{"denom_creation_fee", string(CategoryExpense), "The fee for creating a tokenfactory denom."},
		{triggerListingFee, string(CategoryExpense), "The fee a marketplace charges to list an NFT for sale, forwarded by the marketplace to its fee address."},
		{"auction_bid", string(CategoryProtocolDeposit), "A bid placed into a reserve auction's or the Stargaze marketplace's escrow."},
		{"auction_refund", string(CategoryProtocolWithdrawal), "A bid's escrow returned: the bidder was outbid, removed the bid or replaced it."},
		{triggerBidFilled, string(CategoryProtocolWithdrawal), "A Stargaze marketplace bid accepted by the seller: the escrow is released to the buyer, who pays for the NFT with it in the nft_sale row."},
		{TriggerStreamSubscribe, string(CategoryProtocolDeposit), "Coins subscribed to a streamswap stream. They stay the subscriber's until the stream spends them."},
		{TriggerStreamWithdraw, string(CategoryProtocolWithdrawal), "Unspent coins taken back out of a streamswap stream."},
		{TriggerStreamRefund, string(CategoryProtocolWithdrawal), "A subscription taken back whole from a cancelled streamswap stream, or one that missed its threshold."},
		{TriggerStreamExit, string(CategorySwap), "The tokens a finished streamswap stream paid its subscriber: the purchase the subscription paid for. Detail spent is what the stream used when the contract reports it."},
		{TriggerLPProvide, string(CategorySwap), "Coins put into a contract liquidity pool for pool shares."},
		{TriggerLPWithdraw, string(CategorySwap), "Coins a contract liquidity pool paid out for burned pool shares."},
		{TriggerLimitOrder, string(CategoryProtocolDeposit), "The part of a limit order left waiting in an order book contract."},
		{TriggerLimitFill, string(CategorySwap), "A limit order matched by the order book: the part matched when it was placed, and what a resting order's owner received when a later order filled it."},
		{TriggerLimitFee, string(CategoryExpense), "The fee reserve an order book keeps of a buy order cancelled before it was filled: the reserve of the cancelled quantity, which no trade paid for."},
		{TriggerLimitCancel, string(CategoryProtocolWithdrawal), "What was left of a cancelled limit order, returned by the order book contract."},
		{"hydro_lock", string(CategoryProtocolDeposit), "ATOM or liquid staking tokens locked in Hydro."},
		{"hydro_unlock", string(CategoryProtocolWithdrawal), "A Hydro lock released."},
		{"dao_stake", string(CategoryProtocolDeposit), "Tokens staked in a DAO voting module."},
		{"dao_unstake", string(CategoryProtocolWithdrawal), "Tokens claimed back from a DAO voting module."},
		{actionVaultDeposit, string(CategorySwap), "An Inflow vault deposit: ATOM out, vault shares in."},
		{actionVaultWithdraw, string(CategorySwap), "An Inflow vault withdrawal: vault shares out, ATOM in."},
		{"skip_swap", string(CategoryIBCOut), "An IBC transfer whose memo instructs a Skip Go swap on the destination chain. Detail carries the venue, destination asset, minimum amount and final receiver."},
		{"skip_action", string(CategoryIBCOut), "An IBC transfer whose memo runs another Skip Go action on arrival."},
		{TriggerSkipBridge, string(CategoryIBCOut), "A coin a wallet sent out of the Hub through the Skip Go entry point, which passed it to its IBC adapter for one IBC transfer. Detail names the destination receiver, the route and the fee kept."},
		{TriggerBridgeFee, string(CategoryExpense), "The fee the Skip Go entry point kept from a bridged coin and paid to its fee receiver."},
		{triggerSkipForward, "ibc_in, ibc_out", "A Skip Go route that passed through the Hub: the adapter received the coins and forwarded them on."},
		{"ibc_hook", string(CategoryIBCOut), "An IBC transfer that calls a contract on arrival (ibc-hooks)."},
		{"pfm_forward", string(CategoryIBCOut), "An IBC transfer forwarded onward by packet-forward middleware."},
		{"ibc_callback", string(CategoryIBCOut), "An IBC transfer with a callback contract."},
		{"ics721_out", "nft_transfer", "An NFT sent to another chain over the ICS721 bridge."},
		{"ics721_in", "nft_transfer", "An NFT received from another chain over the ICS721 bridge."},
		{TriggerStargazeMigration, "nft_transfer", "An NFT Stargaze minted on Cosmos Hub to the holder who already owned it on Stargaze (March 2026 migration). Not a purchase: its cost basis and acquired date are the original Stargaze purchase."},
		{TriggerCommunityPoolSpend, string(CategoryIncome), "A community pool payout made by a passed governance proposal at the end of a block."},
		{TriggerWithdrawAddress, string(CategoryTransfer), "A delegator's reward paid by the chain to the withdraw address the delegator set: the reward row books the income to the delegator, and this row moves the coins on to the address that received them. Detail names the reward's own trigger."},
		{TriggerBlockWithdrawal, string(CategoryReward), "A staking reward the chain withdrew for the delegator at the start or end of a block, outside any transaction."},
		{TriggerConsumerRewardDenomFee, string(CategoryExpense), "The community pool fee for registering a consumer chain reward denom (ICS v1 to v3)."},
		{TriggerGravityDEXSwap, string(CategorySwap), "A Gravity DEX swap order settled at the end of its block: the offer coin plus the swap fee out, the demand coin in."},
		{TriggerGravityDEXDeposit, string(CategorySwap), "A Gravity DEX pool deposit settled at the end of its block: the accepted coins out, pool coins (LP tokens) in. Unaccepted coins are returned and not booked."},
		{TriggerGravityDEXWithdraw, string(CategorySwap), "A Gravity DEX pool withdrawal settled at the end of its block: pool coins out, the reserve coins in."},
		{TriggerGravityDEXCreatePool, string(CategorySwap), "A Gravity DEX pool created: the deposit coins out, the first pool coins in."},
		{TriggerGravityDEXPoolCreationFee, string(CategoryExpense), "The Gravity DEX pool creation fee, paid to the community pool."},
		{TriggerGravityDEXForcedWithdraw, string(CategorySwap), "The Gaia v11 upgrade (cosmoshub-4 block 16596000) withdrew every Gravity DEX pool coin held by an account that had signed a transaction: pool coins out, the reserve coins in, no fee. The chain emitted no events for it; the rows are rebuilt from archive balances and carry detail reconstructed=gaia_v11_forced_withdrawal."},
	}
}
