package main

import "testing"

func TestParse8949NFTLine(t *testing.T) {
	head := "Address,Part,Description of property,Date acquired,Date sold,Proceeds (USD),Cost basis (USD),Gain or loss (USD),Basis unknown,Proceeds unknown\n"
	got, err := parse8949([]byte(head + "a,I (short-term),\"NFT stars1x/7 (basis unknown, complete in your aggregator)\",,01/02/2026,5.00,0.00,5.00,true,false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Asset != "stars1x/7" || got[0].Quantity.String() != "1" {
		t.Fatalf("got %+v", got)
	}
}

func TestNFTCoinsMoveOppositeToTheNFT(t *testing.T) {
	bought, sold := row(categoryNFTSale, "in", "2"), row(categoryNFTSale, "out", "5")
	bought.NFTAsset, sold.NFTAsset = "c/1", "c/1"
	if c := conservation(hold(10_000_000, 0), hold(13_000_000, 0), []eventRow{bought, sold}, "uatom", atomDecimals); c.Status != statusPass {
		t.Fatalf("got %+v", c)
	}
	// Royalties the sale row does not show leave a residual.
	if c := conservation(hold(10_000_000, 0), hold(12_900_000, 0), []eventRow{bought, sold}, "uatom", atomDecimals); c.Status != statusFail {
		t.Fatalf("got %+v", c)
	}
}

func TestNFTSaleIsOneItemAndItsPaymentIsADisposal(t *testing.T) {
	bought, sold := row(categoryNFTSale, "in", "2"), row(categoryNFTSale, "out", "5")
	bought.NFTAsset, sold.NFTAsset = "c/1", "c/1"
	bought.Asset, sold.Asset = "ATOM", "ATOM"
	bought.Taxable, sold.Taxable, bought.Value, sold.Value = true, true, "4", "10"
	rows := []eventRow{bought, sold}
	nft := form8949Line{Address: testWallet, Part: "I (short-term)", Asset: "c/1", Quantity: dec("1"), Proceeds: dec("10"), Basis: dec("4"), Gain: dec("6")}
	sd := scheduleD{STProceeds: "10", STBasis: "4", STGain: "6", LTProceeds: "0", LTBasis: "0", LTGain: "0", Net: "6"}
	if c := formTies([]form8949Line{nft}, sd, rows, testWallet); c.Status != statusFail || !hasReason(c, "NFT_PAYMENT_NOT_ON_8949") || hasReason(c, "DISPOSAL_QUANTITY_MISMATCH") {
		t.Fatalf("got %+v", c)
	}
	nft.Quantity = dec("2")
	if c := formTies([]form8949Line{nft}, sd, rows, testWallet); !hasReason(c, "DISPOSAL_QUANTITY_MISMATCH") {
		t.Fatalf("got %+v", c)
	}
}

func TestNFTPaymentsOnTheFormTie(t *testing.T) {
	bought, sold, gift := row(categoryNFTSale, "in", "2"), row(categoryNFTSale, "out", "5"), row(categoryNFTSale, "in", "9")
	bought.NFTAsset, sold.NFTAsset, gift.NFTAsset = "c/1", "c/1", "c/2"
	gift.Detail = `{"nft_coin":"other_address"}`
	bought.Taxable, sold.Taxable, gift.Taxable, bought.Value, sold.Value, gift.Value = true, true, true, "4", "10", "18"
	line := func(asset, qty, proceeds, basis, gain string) form8949Line {
		return form8949Line{Address: testWallet, Part: "I (short-term)", Asset: asset, Quantity: dec(qty), Proceeds: dec(proceeds), Basis: dec(basis), Gain: dec(gain)}
	}
	lines := []form8949Line{line(bought.Asset, "2", "4", "1", "3"), line("c/1", "1", "10", "4", "6")}
	sd := scheduleD{STProceeds: "14", STBasis: "5", STGain: "9", LTProceeds: "0", LTBasis: "0", LTGain: "0", Net: "9"}
	if c := formTies(lines, sd, []eventRow{bought, sold, gift}, testWallet); c.Status != statusPass {
		t.Fatalf("got %+v", c)
	}
}

func TestStreamExitDoesNotSpendTheSubscriptionTwice(t *testing.T) {
	in, out := row("protocol_deposit", "out", "6"), row("swap", "out", "6")
	in.RewardTrigger, out.RewardTrigger = "stream_subscribe", "stream_exit"
	if c := conservation(hold(10_000_000, 0), hold(4_000_000, 0), []eventRow{in, out}, "uatom", atomDecimals); c.Status != statusPass {
		t.Fatalf("got %+v", c)
	}
	out.RewardTrigger = ""
	if c := conservation(hold(10_000_000, 0), hold(4_000_000, 0), []eventRow{in, out}, "uatom", atomDecimals); c.Status != statusFail {
		t.Fatalf("got %+v", c)
	}
}
