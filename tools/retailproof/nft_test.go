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
